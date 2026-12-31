package timetravel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Point states. Only a point that is done is ever used.
const (
	PointTaking   = "taking"
	PointDone     = "done"
	PointDeleting = "deleting"
)

// Why a point was taken.
const (
	BySchedule = "schedule"
	ByHand     = "manual"
	ByDeploy   = "deploy"
	BySwitch   = "switch" // the last moment before a run switched; it goes when the undo is over
	ByUndo     = "undo"   // the last moment before one was taken back; it goes with what was written until then
)

// Point is one moment of an environment whose data is kept.
type Point struct {
	ID            string    `json:"id"`
	ProjectID     string    `json:"projectId"`
	EnvironmentID string    `json:"environmentId"`
	Seq           int64     `json:"seq" doc:"Its place in the order they were taken. Times can be out of order when the server's clock was set back."`
	At            time.Time `json:"at"`
	Revision      int64     `json:"revision" doc:"The settings of that moment."`
	Reason        string    `json:"reason" enum:"schedule,manual,deploy,switch,undo" doc:"switch: the last moment before the environment went back. undo: the last one before that was undone."`
	Name          string    `json:"name"`
	Kept          bool      `json:"kept" doc:"Kild never deletes it by itself."`
	State         string    `json:"state" enum:"taking,done,deleting" doc:"Only a point that is done can be gone back to."`
	Parts         []Part    `json:"parts" nullable:"false"`
	Missed        []Missed  `json:"missed" nullable:"false" doc:"What it should have and does not."`
	Empty         []string  `json:"empty,omitempty" doc:"Volumes that had no data yet."`
	Stray         []Part    `json:"stray,omitempty" doc:"Snapshots of what it missed that could not be deleted yet. They go with it."`
	SpreadMs      int64     `json:"spreadMs" doc:"How far apart its parts are at most."`
	Wide          bool      `json:"wide" doc:"Its parts are further apart than timetravel.max_spread."`
	By            string    `json:"by,omitempty" doc:"Who took it."`
	Run           string    `json:"run,omitempty" doc:"The run it was taken for."`
	Deployment    string    `json:"deploymentId,omitempty" doc:"The deployment it was taken right before. Those that were made together with it share it."`
}

// Part is the data of one volume or key-value store in a point.
type Part struct {
	Resource   string    `json:"resourceId" doc:"Whose data it is."`
	Name       string    `json:"name"`
	Volume     string    `json:"volumeId,omitempty"`
	VolumeName string    `json:"volumeName,omitempty"`
	Driver     string    `json:"driver,omitempty"`
	Node       string    `json:"node,omitempty" doc:"The machine it is on, when there are several."`
	Snapshot   string    `json:"snapshotId,omitempty"`
	Store      string    `json:"store,omitempty"`        // a key-value store: the copy
	Of         string    `json:"of,omitempty"`           // and the store it was copied from
	Deployment string    `json:"deploymentId,omitempty"` // what ran on it, or can
	At         time.Time `json:"at" doc:"Nothing in it is newer than this."`
	Bytes      int64     `json:"bytes,omitempty" doc:"What it holds that nothing else does, as far as Kild can tell."`
}

// Missed is a resource a point could not have.
type Missed struct {
	Resource string `json:"resourceId"`
	Name     string `json:"name"`
	Why      string `json:"why"`
}

// note is what Kild remembers about an environment's scheduled points.
type note struct {
	Paused *Problem  `json:"paused,omitempty"` // no points are taken now
	Failed *Problem  `json:"failed,omitempty"` // what was wrong with the last one
	At     time.Time `json:"at"`
	Times  int       `json:"times,omitempty"` // in a row
	Told   []string  `json:"told,omitempty"`  // the codes people heard of since the last good one
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// parseSchedule reads timetravel.schedule. nil: there is none.
func parseSchedule(s string) (cron.Schedule, error) {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "", "off":
		return nil, nil
	case "hourly", "daily", "weekly":
		s = "@" + s
	}
	sc, err := cronParser.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %q is not a schedule (%v). Use hourly, daily, weekly, or five cron fields (minute hour day month weekday) such as \"*/15 * * * *\"", store.ErrInvalid, s, err)
	}
	return sc, nil
}

// due says whether a scheduled point should be taken now. list is in the order they were taken.
func due(sc cron.Schedule, list []*Point, now time.Time) bool {
	if sc == nil {
		return false
	}
	i := len(list) - 1
	for i >= 0 && list[i].Reason != BySchedule {
		i--
	}
	// None yet, or the last one is from the future: the clock was set back, and waiting for its time to come again would leave a hole.
	return i < 0 || list[i].At.After(now) || !sc.Next(list[i].At.In(now.Location())).After(now)
}

// inOrder sorts points the way they were taken.
func inOrder(list []*Point) []*Point {
	slices.SortFunc(list, func(a, b *Point) int {
		switch {
		case a.Seq != b.Seq:
			return int(max(-1, min(1, a.Seq-b.Seq)))
		default:
			return strings.Compare(a.ID, b.ID)
		}
	})
	return list
}

// judged is a point that Kild may let go. last: not this one. It is the newest,
// or has the newest data of something that the points after it miss.
type judged struct {
	*Point
	at   time.Time
	last bool
}

// judge says which points nobody kept or needs, newest first, and which are
// over whatever retention says. Those are the ones a run took: their snapshots
// would keep the volumes that are out of use.
func judge(list []*Point, needed func(*Point) bool) (loose []judged, over []*Point) {
	have, lack := map[string]bool{}, map[string]bool{} // resources whose data a newer point has that stays, or should have and does not
	for _, p := range slices.Backward(list) {
		switch {
		case p.State != PointDone, !p.Kept && needed(p):
			continue
		case !p.Kept && p.Run != "":
			over = append(over, p)
			continue
		}
		has := map[string]bool{}
		for _, x := range p.Parts {
			has[x.Resource] = true
		}
		for _, x := range p.Missed {
			delete(has, x.Resource)
			lack[x.Resource] = lack[x.Resource] || !have[x.Resource]
		}
		j := judged{Point: p, at: p.At, last: len(loose) == 0}
		for id := range has {
			j.last = j.last || lack[id]
			have[id], lack[id] = true, false
		}
		if p.Kept {
			continue
		}
		if n := len(loose); n > 0 && j.at.After(loose[n-1].at) { // it says it is newer than its successor: the clock was ahead then
			j.at = loose[n-1].at
		}
		loose = append(loose, j)
	}
	return loose, over
}

// expired are the points retention lets go.
func expired(list []*Point, keep backup.Retention, loc *time.Location, needed func(*Point) bool) []*Point {
	loose, out := judge(list, needed)
	items := make([]backup.RetentionItem, len(loose))
	for i, p := range loose {
		items[i] = backup.RetentionItem{ID: p.ID, Time: p.at, Protected: p.last}
	}
	_, remove := backup.ApplyRetention(keep, items, loc)
	for _, p := range loose {
		if slices.Contains(remove, p.ID) {
			out = append(out, p.Point)
		}
	}
	return out
}

// points does what is due for the points of every environment: takes one,
// deletes what is over. One environment never waits for another.
func (m *Manager) points(ctx context.Context, runs []*run) error {
	// shortcut: reads every point on each look; keep the due times in memory if servers get tens of thousands of them.
	list, err := all[Point](ctx, m.Store, KindPoint)
	if err != nil {
		return err
	}
	by := map[string][]*Point{}
	for _, p := range list {
		by[p.EnvironmentID] = append(by[p.EnvironmentID], p)
	}
	places, err := m.places(ctx)
	if err != nil {
		return err
	}
	for envID, pts := range by {
		if places[envID] == nil {
			m.orphans(ctx, pts, runs)
		}
	}
	if !SetEnabled.Get(m.Config, config.Instance) {
		return nil
	}
	for envID, p := range places {
		if m.idle(p, inOrder(by[envID]), runs) {
			continue
		}
		m.wg.Go(func() {
			if err := m.tend(ctx, p); err != nil && ctx.Err() == nil {
				m.Logger.Warn("points of an environment", "environment", envID, "err", err)
			}
		})
	}
	return nil
}

// places is every environment with its settings, in three queries at most.
func (m *Manager) places(ctx context.Context) (map[string]*place, error) {
	projects := map[string]*domain.Project{}
	var ids []string
	for p := (store.Page{Limit: 1000}); ; {
		l, err := m.Store.ListProjects(ctx, store.ProjectFilter{}, p)
		if err != nil {
			return nil, err
		}
		for _, pr := range l.Items {
			projects[pr.ID], ids = pr, append(ids, pr.ID)
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	out := map[string]*place{}
	if len(ids) == 0 {
		return out, nil
	}
	envs, err := m.Store.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		out[e.ID] = placed(e, projects[e.ProjectID])
	}
	return out, nil
}

// todo is what an environment's points need now.
type todo struct {
	left, over []*Point // half taken or half deleted; let go by retention
	due        bool
}

func (m *Manager) todo(p *place, list []*Point, runs []*run) (t todo) {
	for _, x := range list {
		if x.State != PointDone {
			t.left = append(t.left, x)
		}
	}
	loc := backup.Timezone(m.Config, p.chain)
	t.over = expired(list, retention(m.Config, p.chain), loc, func(x *Point) bool { return m.needed(x, runs) })
	sc, _ := parseSchedule(SetSchedule.Get(m.Config, p.chain)) // checked when it was set
	t.due = due(sc, list, m.now().In(loc))
	return t
}

func (m *Manager) idle(p *place, list []*Point, runs []*run) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.taking[p.env.ID] {
		return true
	}
	t := m.todo(p, list, runs)
	return len(t.left) == 0 && len(t.over) == 0 && (!t.due || m.later[p.env.ID].After(m.now()))
}

// wait puts the next scheduled try off after one that failed. On a full disk
// each try gives up a point, so there is time to do something about it.
func (m *Manager) wait(envID string, failed error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if delete(m.later, envID); failed != nil {
		m.later[envID] = m.now().Add(10 * setCheck.Get(m.Config, config.Instance))
	}
}

// Again takes the point that is due now, also when the last one failed a moment
// ago: somebody saved the schedule.
func (m *Manager) Again(envID string) {
	m.mu.Lock()
	delete(m.later, envID)
	m.mu.Unlock()
	m.Wake()
}

// claim makes the caller the only one who works with an environment's points.
func (m *Manager) claim(ctx context.Context, envID string) (func(), error) {
	for {
		m.mu.Lock()
		if !m.taking[envID] {
			m.taking[envID] = true
			m.mu.Unlock()
			return func() {
				m.mu.Lock()
				delete(m.taking, envID)
				m.mu.Unlock()
			}, nil
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(setPoll.Get(m.Config, config.Instance)):
		}
	}
}

func (m *Manager) tend(ctx context.Context, p *place) error {
	done, err := m.claim(ctx, p.env.ID)
	if err != nil {
		return err
	}
	defer done()
	runs, err := all[run](ctx, m.Store, KindRun, p.env.ID)
	if err != nil {
		return err
	}
	list, err := all[Point](ctx, m.Store, KindPoint, p.env.ID)
	if err != nil {
		return err
	}
	t := m.todo(p, inOrder(list), runs)
	var errs error
	for _, x := range append(t.left, t.over...) { // nobody else takes one now, so what is half taken was left by a crash
		errs = errors.Join(errs, m.dropPoint(ctx, x, true))
	}
	if !t.due || slices.ContainsFunc(runs, func(r *run) bool { return r.Mode == ModeBack && (r.State == Switching || r.State == Undoing) }) {
		return errs // right after a restart its run may not have gone on yet: some of it would be from then and some from now
	}
	pt, err := m.take(ctx, p, Point{Reason: BySchedule})
	m.wait(p.env.ID, err)
	return errors.Join(errs, m.noted(ctx, p, pt, err))
}

// noted writes down how the last scheduled point went. People hear of each kind
// of trouble once, until a point was good again: at once when no more are taken,
// and the second time in a row when one could not be taken or lacks something.
func (m *Manager) noted(ctx context.Context, p *place, pt *Point, failed error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	was, err := get[note](ctx, m.Store, KindNote, p.env.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if was == nil {
		was = &note{}
	}
	next, title := note{At: m.now()}, "Points of "+p.env.Name+" can't be taken"
	var x *Problem
	switch {
	case failed != nil:
		x = asProblem(failed, "point_failed", "The last point could not be taken")
	case len(pt.Missed) > 0:
		title = "Points of " + p.env.Name + " are not complete"
		x = problem("point_incomplete", "The last point does not have everything", lacking(pt), "Fix that, or pick what a point has under Data in a point (timetravel.resources).", nil)
	case was.Paused == nil && was.Failed == nil:
		return nil
	}
	if x != nil {
		if next.Times, next.Told = was.Times+1, was.Told; x.Code == "disk_low" {
			next.Paused, title = x, "Points of "+p.env.Name+" are paused"
		} else {
			next.Failed = x
		}
		if (next.Paused != nil || next.Times > 1) && !slices.Contains(next.Told, x.Code) {
			next.Told = append(next.Told, x.Code)
			m.Notify(ctx, Notice{Event: "timetravel.points_paused", Title: title, Body: x.Why + " " + x.Fix, Bad: true, ProjectID: p.proj.ID, EnvironmentID: p.env.ID})
		}
	}
	return m.Store.Tx(ctx, func(tx store.Tx) error { return put(ctx, tx, KindNote, p.env.ID, p.env.ID, next) })
}

// lacking is what a point could not have, and why.
func lacking(p *Point) string {
	out := make([]string, len(p.Missed))
	for i, x := range p.Missed {
		out[i] = x.Name + ": " + x.Why
	}
	return strings.Join(out, " ")
}

// needed says that a run needs a point: one that is open and copies from it, or
// one that took it, for as long as what it took out of use stays.
func (m *Manager) needed(p *Point, runs []*run) bool {
	return slices.ContainsFunc(runs, func(r *run) bool {
		return r.open() && r.uses(p.ID) || r.ID == p.Run && (r.open() || r.Work.After != 0 && !m.over(r))
	})
}

// Take takes a point now. keep: it stays until somebody deletes it.
func (m *Manager) Take(ctx context.Context, envID, by, name string, keep bool) (*Point, error) {
	if !SetEnabled.Get(m.Config, config.Instance) {
		return nil, errOff
	}
	p, err := m.placeOf(ctx, m.Store, envID)
	if err != nil {
		return nil, err
	}
	if r, err := m.Open(ctx, m.Store, envID); err != nil {
		return nil, err
	} else if r != nil && r.Mode == ModeBack && (r.State == Switching || r.State == Undoing) { // half of it is stopped
		return nil, running(p.env.Name, r)
	}
	done, err := m.claim(ctx, envID)
	if err != nil {
		return nil, err
	}
	defer done()
	return m.take(ctx, p, Point{Reason: ByHand, By: by, Name: strings.TrimSpace(name), Kept: keep})
}

// BeforeDeploy takes the point an environment may want before a deployment
// starts. Several that were made together share one.
func (m *Manager) BeforeDeploy(ctx context.Context, d *domain.Deployment) error {
	envID := d.EnvironmentID
	p, err := m.placeOf(ctx, m.Store, envID)
	if err != nil || !SetEnabled.Get(m.Config, config.Instance) || !SetBeforeDeploy.Get(m.Config, p.chain) {
		return err
	}
	if r, err := m.Open(ctx, m.Store, envID); err != nil || r != nil && r.Mode == ModeBack { // a run's own deployments: it took one
		return err
	}
	limit := setPoint.Get(m.Config, p.chain)
	sub, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done, err := m.claim(sub, envID)
	if err != nil {
		return problem("point_failed", "The point could not be taken", "Another one is still being taken after "+Length(limit)+" (timetravel.point.timeout).", "Look at the points: kild environment travel list", err)
	}
	defer done()
	list, err := m.Points(ctx, envID)
	if err != nil {
		return err
	}
	for _, x := range list {
		if x.State != PointDone || x.Deployment == "" || x.At.Before(d.CreatedAt) {
			continue
		}
		// One that was made later and built at the same time has another moment before it.
		if a, err := m.Store.GetDeployment(ctx, x.Deployment); err == nil && a.CreatedAt.Sub(d.CreatedAt).Abs() <= setMaxSpread.Get(m.Config, p.chain) {
			return nil
		}
	}
	pt, err := m.take(ctx, p, Point{Reason: ByDeploy, Deployment: d.ID})
	if err == nil && slices.ContainsFunc(pt.Missed, func(x Missed) bool { return x.Resource == d.ResourceID }) {
		return problem("point_incomplete", "The point from before this deployment does not have its data", lacking(pt), "Fix that before the next one.", nil)
	}
	return err
}

var errOff = problem("time_travel_off", "Time travel is off", "An administrator turned it off for this server (timetravel.enabled).", "Turn it on: kild config set timetravel.enabled true", store.ErrConflict)

// take takes a point like want. The caller has claimed the environment.
func (m *Manager) take(ctx context.Context, p *place, want Point) (*Point, error) {
	ctx, cancel := context.WithTimeout(ctx, setPoint.Get(m.Config, p.chain))
	defer cancel()
	head, err := m.Store.GetRevision(ctx, p.env.ID, 0)
	if err != nil {
		return nil, err
	}
	served, err := m.lastOf(ctx, p.env.ID)
	if err != nil {
		return nil, err
	}
	doc, _, err := m.asRan(ctx, head, ranAt(head, served)) // the settings can be ahead of what writes to the volumes
	if err != nil {
		return nil, err
	}
	things, err := m.look(ctx, p, doc, head.Document, served, false)
	if err != nil {
		return nil, err
	}
	var list []string
	if want.Run == "" { // the way back from a run needs all there is
		list = listed(SetResources.Get(m.Config, p.chain))
	}
	pt := want
	pt.ID, pt.ProjectID, pt.EnvironmentID, pt.Revision, pt.State, pt.At = domain.NewID("tpt"), p.proj.ID, p.env.ID, head.Number, PointTaking, m.now()
	pt.Parts, pt.Missed = []Part{}, []Missed{}
	made := m.makers(ctx, p.env.ID)
	var cannot []string
	for _, t := range things {
		switch {
		case !chosen(list, t.Resource), t.Stays && !t.points && !t.unsure: // the data of what stays is in there where it can be: the mark may go again
		case t.unsure: // it may have data, and a point that says nothing of it would look complete
			pt.Missed = append(pt.Missed, Missed{Resource: t.Resource, Name: t.Name, Why: t.Why})
		case !t.points:
			cannot = append(cannot, t.Name+": "+t.Why)
		case t.store != "":
			pt.Parts = append(pt.Parts, Part{Resource: t.Resource, Name: t.Name, Store: domain.NewID("kvd")})
		default:
			parts, empty, err := m.partsNow(ctx, p, doc, t, served[t.holder], made)
			if err != nil {
				pt.Missed = append(pt.Missed, Missed{Resource: t.Resource, Name: t.Name, Why: asProblem(err, "", "").Why})
				continue
			}
			pt.Parts, pt.Empty = append(pt.Parts, parts...), append(pt.Empty, empty...)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(pt.Parts) == 0 {
		if len(pt.Missed) > 0 {
			return nil, problem("point_failed", "The point could not be taken", lacking(&pt), "Take one again when that is fixed.", nil)
		}
		why := "No service, database or key-value store in it has data yet."
		if len(cannot) > 0 {
			why = strings.Join(cannot, " ")
		}
		return nil, problem("nothing_to_keep", "There is nothing to take a point of", why, "The history of the environment's settings goes back without points. A point needs data that is on volumes with snapshots (btrfs, ZFS) or in a key-value store.", store.ErrConflict)
	}
	if err := m.room(ctx, p, &pt); err != nil {
		return nil, err
	}
	if err := m.Store.Tx(ctx, func(tx store.Tx) error {
		list, err := all[Point](ctx, tx, KindPoint, p.env.ID)
		if err != nil {
			return err
		}
		for _, x := range list {
			pt.Seq = max(pt.Seq, x.Seq)
		}
		pt.Seq++
		return m.savePoint(ctx, tx, &pt)
	}); err != nil {
		return nil, err
	}
	if err := m.at("point"); err != nil {
		return nil, err
	}
	m.shoot(ctx, p, &pt)
	if err := m.at("point taken"); err != nil {
		return nil, err
	}
	if len(pt.Parts) == 0 || ctx.Err() != nil {
		why := "It took longer than " + Length(setPoint.Get(m.Config, p.chain)) + " (timetravel.point.timeout)."
		if len(pt.Missed) > 0 {
			why = lacking(&pt)
		}
		after, cancel := m.after(ctx, p)
		defer cancel()
		return nil, errors.Join(problem("point_failed", "The point could not be taken", why, "Take one again when that is fixed.", ctx.Err()), m.dropPoint(after, &pt, true))
	}
	for _, x := range pt.Parts {
		pt.At = maxTime(pt.At, x.At)
	}
	pt.State, pt.Wide = PointDone, time.Duration(pt.SpreadMs)*time.Millisecond > setMaxSpread.Get(m.Config, p.chain)
	if err := m.Store.Tx(ctx, func(tx store.Tx) error {
		if cur, err := get[Point](ctx, tx, KindPoint, pt.ID); err != nil {
			return err
		} else if cur.State != PointTaking {
			return fmt.Errorf("%w: somebody deleted it meanwhile", store.ErrConflict)
		}
		return m.savePoint(ctx, tx, &pt)
	}); err != nil {
		after, cancel := m.after(ctx, p)
		defer cancel()
		cur, lost := get[Point](after, m.Store, KindPoint, pt.ID)
		if lost == nil && cur.State == PointDone { // only the answer was lost
			return cur, nil
		}
		if errors.Is(lost, store.ErrNotFound) { // its record is gone, so nobody else would find its snapshots
			for _, x := range slices.Concat(pt.Parts, pt.Stray) {
				err = errors.Join(err, m.erase(after, pt.ProjectID, x))
			}
		}
		return nil, err // the loop deletes the rest
	}
	return &pt, nil
}

// partsNow is what a point takes of a resource with volumes: what runs on them
// has them all. What does not run can have data too, from before it stopped or
// because a run put it there, and there the driver says which volumes exist.
func (m *Manager) partsNow(ctx context.Context, p *place, doc *domain.Document, t *thing, d *domain.Deployment, made maker) (parts []Part, empty []string, err error) {
	var on []deploy.Mount
	if d != nil {
		on = deploy.ReadSnapshot(d).Volumes
	}
	runs := d != nil && (d.State == domain.DeployActive || d.State == domain.DeploySleeping)
	for _, v := range t.held {
		x := Part{Resource: t.Resource, Name: t.Name, Volume: v.Volume, VolumeName: doc.Resources[v.Volume].Name, Driver: t.place.Driver, Node: t.place.Node, Snapshot: strings.ReplaceAll(domain.NewID("snap"), "_", "-")}
		if slices.ContainsFunc(on, func(x deploy.Mount) bool { return x.VolumeID == v.Volume }) {
			x.Deployment = d.ID
		} else if runs {
			return nil, nil, errors.New("It runs on other volumes than its settings name. Deploy it once.") //nolint:staticcheck // a sentence of the message
		}
		if !runs {
			there, err := m.volume(ctx, x.Driver, p.env.ID, v.Volume)
			if err != nil {
				return nil, nil, fmt.Errorf("Kild can't look at its volume %s: %w", x.VolumeName, err) //nolint:staticcheck // a sentence of the message
			}
			if there == nil {
				empty = append(empty, v.Volume)
				continue
			}
			if x.Deployment == "" {
				it, _, err := made(v.Volume)
				if err != nil {
					return nil, nil, err
				}
				if it != nil {
					x.Deployment = it.Deployment
				}
			}
		}
		parts = append(parts, x)
	}
	return parts, empty, nil
}

// shoot copies every part, all at the same time, and leaves in the point what
// worked. What did not is in Missed: a driver takes all of its own or none.
func (m *Manager) shoot(ctx context.Context, p *place, pt *Point) {
	type job struct {
		parts []int
		run   func() (spreadMs int64, err error)
	}
	var jobs []*job
	drivers := map[string]*job{}
	for i, x := range pt.Parts {
		if x.Store != "" {
			jobs = append(jobs, &job{parts: []int{i}, run: func() (int64, error) {
				from, err := m.storeOf(ctx, x.Resource)
				if pt.Parts[i].Of = from; err == nil {
					pt.Parts[i].Bytes, err = m.Stores.CopyStore(ctx, pt.ProjectID, from, x.Store)
				}
				return 0, err
			}})
			continue
		}
		j := drivers[x.Driver]
		if j == nil {
			j = &job{}
			drivers[x.Driver], jobs = j, append(jobs, j)
			j.run = func() (int64, error) { return m.snapshot(ctx, pt, j.parts) }
		}
		j.parts = append(j.parts, i)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	start, inside, failed := time.Now(), int64(0), map[int]error{} // not m.now: a clock that is set meanwhile would make them look closer
	for _, j := range jobs {
		wg.Go(func() {
			spread, err := j.run()
			end := m.now()
			mu.Lock()
			defer mu.Unlock()
			inside = max(inside, spread)
			for _, i := range j.parts {
				pt.Parts[i].At = end
				if err != nil {
					failed[i] = err
				}
			}
		})
	}
	wg.Wait()
	pt.SpreadMs = inside
	if len(jobs) > 1 { // several calls: from before the first to after the last
		pt.SpreadMs = max(inside, time.Since(start).Milliseconds())
	}
	have := []Part{}
	told := map[string]bool{}
	after, cancel := m.after(ctx, p)
	defer cancel()
	for i, x := range pt.Parts {
		err := failed[i]
		if err == nil {
			have = append(have, x)
			continue
		}
		if m.erase(after, pt.ProjectID, x) != nil { // a call can fail and still have made it
			pt.Stray = append(pt.Stray, x)
		}
		if !told[x.Resource] {
			told[x.Resource] = true
			pt.Missed = append(pt.Missed, Missed{Resource: x.Resource, Name: x.Name, Why: asProblem(err, "", "").Why})
		}
	}
	pt.Parts = have
}

// after is a context to clean up in once ctx is over.
func (m *Manager) after(ctx context.Context, p *place) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), setPoint.Get(m.Config, p.chain))
}

// erase deletes what a part of a point has. That it is not there is fine.
func (m *Manager) erase(ctx context.Context, projectID string, x Part) error {
	if x.Store != "" {
		return m.Stores.DropStore(ctx, projectID, x.Store)
	}
	v, err := m.Host.Volumes(x.Driver)
	if err == nil {
		_, err = v.DeleteSnapshot(ctx, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: x.Snapshot}))
	}
	if err != nil && !isGone(err) {
		return fmt.Errorf("the snapshot of %s: %w", x.VolumeName, plain(err))
	}
	return nil
}

// snapshot takes the snapshots of parts, in one step where the driver can.
func (m *Manager) snapshot(ctx context.Context, pt *Point, parts []int) (spreadMs int64, err error) {
	v, err := m.Host.Volumes(pt.Parts[parts[0]].Driver)
	if err != nil {
		return 0, err
	}
	reqs := make([]*volumev1.SnapshotRequest, len(parts))
	for i, n := range parts {
		x := pt.Parts[n]
		reqs[i] = &volumev1.SnapshotRequest{VolumeId: deploy.VolumeKey(pt.EnvironmentID, x.Volume), SnapshotId: x.Snapshot, Labels: map[string]string{
			deploy.LabelProject: pt.ProjectID, deploy.LabelEnvironment: pt.EnvironmentID, deploy.LabelResource: x.Volume, LabelPoint: pt.ID,
			"kild/name": cmp.Or(pt.Name, "Point in time"), "kild/reason": "point"}} // as the volume's list of snapshots shows it
	}
	res, err := v.SnapshotGroup(ctx, connect.NewRequest(&volumev1.SnapshotGroupRequest{Snapshots: reqs}))
	if err == nil {
		return res.Msg.SpreadMs, nil
	}
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		return 0, plain(err)
	}
	start := time.Now()
	for _, r := range reqs { // a driver without groups, or an older agent
		if _, err := v.Snapshot(ctx, connect.NewRequest(r)); err != nil {
			return 0, plain(err) // shoot deletes the ones before it
		}
	}
	return time.Since(start).Milliseconds(), nil
}

// LabelPoint marks the snapshots of a point, by its id.
const LabelPoint = "kild.point"

// room refuses a point on a disk that is nearly full, and gives the oldest one up for it.
func (m *Manager) room(ctx context.Context, p *place, pt *Point) error {
	want := setMinFree.Get(m.Config, p.chain)
	seen := map[string]bool{}
	for _, x := range pt.Parts {
		if x.Volume == "" || seen[x.Driver+" "+x.Node] || want == 0 {
			continue // shortcut: key-value stores are on the server's own disk, which nobody measures here; add it when they get large
		}
		seen[x.Driver+" "+x.Node] = true
		v, err := m.Host.Volumes(x.Driver)
		if err != nil {
			continue
		}
		u, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: deploy.VolumeKey(pt.EnvironmentID, x.Volume)}))
		if err != nil || u.Msg.TotalBytes == 0 { // it can't tell
			continue
		}
		free := float64(u.Msg.FreeBytes) / float64(u.Msg.TotalBytes) * 100
		if free >= float64(want) {
			continue
		}
		on := x.Node
		if on == "" {
			on = "the disk"
		}
		gone, err := m.giveUp(ctx, pt.EnvironmentID)
		if err != nil {
			return err
		}
		what, fix := "There is no older point left that Kild may delete.", "Delete points you no longer need (kild environment travel list), free"
		if gone != nil {
			what, fix = "Kild deletes the oldest points that nobody kept, one at a time, until there is room again.", "Free"
		}
		return problem("disk_low", "No points are taken: the disk is nearly full", fmt.Sprintf("%.0f%% of %s is free, and points need %d%%. %s", free, on, want, what),
			fix+" space on it, or lower the limit: kild config set timetravel.disk.min_free 5", store.ErrConflict)
	}
	return nil
}

// giveUp deletes the oldest point of an environment that nobody kept or needs.
// The newest one stays, and so does the last one that has the data of something.
func (m *Manager) giveUp(ctx context.Context, envID string) (*Point, error) {
	list, err := all[Point](ctx, m.Store, KindPoint, envID)
	if err != nil {
		return nil, err
	}
	runs, err := all[run](ctx, m.Store, KindRun, envID)
	if err != nil {
		return nil, err
	}
	loose, _ := judge(inOrder(list), func(p *Point) bool { return m.needed(p, runs) })
	for _, p := range slices.Backward(loose) {
		if !p.last {
			return p.Point, m.dropPoint(ctx, p.Point, true)
		}
	}
	return nil, nil
}

// Points are an environment's points in the order they were taken.
func (m *Manager) Points(ctx context.Context, envID string) ([]*Point, error) {
	list, err := all[Point](ctx, m.Store, KindPoint, envID)
	return inOrder(list), err
}

// Point is one of an environment's points.
func (m *Manager) Point(ctx context.Context, st store.Ops, envID, id string) (*Point, error) {
	p, err := get[Point](ctx, st, KindPoint, id)
	if err == nil && p.EnvironmentID != envID {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem("point_gone", "That point does not exist", "It was deleted, or it belongs to another environment.", "Look at the points there are: kild environment travel list", store.ErrNotFound)
	}
	return p, err
}

var errTaking = problem("point_taking", "That point is being taken", "It is not finished.", "Try again in a moment: kild environment travel list shows when it is done.", store.ErrConflict)

// Drops says whether the next look deletes a point that is kept once nobody
// keeps it any more.
func (m *Manager) Drops(ctx context.Context, envID, id string) (bool, error) {
	p, err := m.placeOf(ctx, m.Store, envID)
	if err != nil {
		return false, err
	}
	list, err := m.Points(ctx, envID)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(list, func(x *Point) bool { return x.ID == id && x.Kept })
	if i < 0 {
		return false, nil
	}
	runs, err := all[run](ctx, m.Store, KindRun, envID)
	if err != nil {
		return false, err
	}
	list[i].Kept = false
	over := expired(list, retention(m.Config, p.chain), backup.Timezone(m.Config, p.chain), func(x *Point) bool { return m.needed(x, runs) })
	return slices.Contains(over, list[i]), nil
}

// Mark names a point or keeps it from being deleted. One that nobody keeps any
// more goes at once when the schedule has no room for it.
func (m *Manager) Mark(ctx context.Context, envID, id string, name *string, keep *bool) (*Point, error) {
	var p *Point
	err := m.Store.Tx(ctx, func(tx store.Tx) (err error) {
		if p, err = m.Point(ctx, tx, envID, id); err != nil {
			return err
		}
		switch p.State {
		case PointDeleting:
			return problem("point_deleting", "That point is being deleted", "Its data may be gone already.", "Pick another one.", store.ErrConflict)
		case PointTaking: // the one who takes it writes it once more
			return errTaking
		}
		if name != nil {
			p.Name = strings.TrimSpace(*name)
		}
		if keep != nil {
			p.Kept = *keep
		}
		return m.savePoint(ctx, tx, p)
	})
	if err == nil && !p.Kept {
		m.Wake()
	}
	return p, err
}

// DeletePoint deletes a point and its data, kept or not.
func (m *Manager) DeletePoint(ctx context.Context, envID, id string) error {
	p, err := m.Point(ctx, m.Store, envID, id)
	if err != nil {
		return err
	}
	if p.State == PointTaking {
		return errTaking
	}
	return m.dropPoint(ctx, p, false)
}

// dropPoint deletes a point. From the first step on nobody can choose it, and
// one that a run needs is refused, in the same transaction. auto: nobody asked
// for it, so one that somebody kept just now stays.
func (m *Manager) dropPoint(ctx context.Context, p *Point, auto bool) error {
	kept := false
	if err := m.Store.Tx(ctx, func(tx store.Tx) error {
		cur, err := get[Point](ctx, tx, KindPoint, p.ID)
		if err != nil {
			return err
		}
		runs, err := all[run](ctx, tx, KindRun, p.EnvironmentID)
		if err != nil {
			return err
		}
		if cur.State == PointDone && m.needed(cur, runs) {
			return problem("point_in_use", "A run needs that point", "The environment is going back to it, or went back and can still be undone.", "Wait until that is over, or end it: kild environment travel list", store.ErrConflict)
		}
		if kept = auto && cur.State == PointDone && cur.Kept; kept {
			return nil
		}
		cur.State = PointDeleting
		*p = *cur
		return m.savePoint(ctx, tx, cur)
	}); err != nil || kept {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if err := m.at("point deleting"); err != nil {
		return err
	}
	var errs error
	for _, x := range slices.Concat(p.Parts, p.Stray) {
		errs = errors.Join(errs, m.erase(ctx, p.ProjectID, x))
	}
	if errs != nil {
		return asProblem(errs, "point_not_deleted", "The point is not deleted yet") // the loop tries again
	}
	return m.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindPoint, p.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(p.EnvironmentID), EventPointDeleted, p.ID, nil))
	})
}

// orphans deletes the points of an environment that is gone, once an undo of
// anything would be over too. Kept ones stay: somebody said so.
func (m *Manager) orphans(ctx context.Context, list []*Point, runs []*run) {
	old := m.now().Add(-SetUndoKeep.Get(m.Config, config.Instance))
	for _, p := range list {
		if p.Kept || p.At.After(old) || m.needed(p, runs) {
			continue
		}
		if err := m.dropPoint(ctx, p, true); err != nil && ctx.Err() == nil {
			m.Logger.Warn("a point of a deleted environment stays", "point", p.ID, "err", err)
		}
	}
}

func (m *Manager) savePoint(ctx context.Context, tx store.Tx, p *Point) error {
	if err := put(ctx, tx, KindPoint, p.ID, p.EnvironmentID, p); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(p.EnvironmentID), EventPoint, p.ID, p))
}

// storeOf is the store a key-value resource has its keys in.
func (m *Manager) storeOf(ctx context.Context, resID string) (string, error) {
	rec, err := m.Stores.Record(ctx, resID)
	if errors.Is(err, store.ErrNotFound) { // just added, or its component is away
		return "", problem("", "", "Kild has not made this store yet. Take a point again in a moment.", "", err)
	} else if err != nil {
		return "", err
	}
	return rec.StoreID(), nil
}

// chosen says whether list, the value of timetravel.resources, has a resource:
// it names it, or it only names others that are left out.
func chosen(list []string, id string) bool {
	if slices.Contains(list, "-"+id) {
		return false
	}
	return slices.Contains(list, id) || !slices.ContainsFunc(list, func(x string) bool { return !strings.HasPrefix(x, "-") })
}

func listed(s string) (out []string) {
	for _, x := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		out = append(out, strings.TrimSpace(x))
	}
	return out
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// isGone says that a driver was asked for something that is not there any more:
// it said so, or its machine was removed from Kild.
func isGone(err error) bool {
	return connect.CodeOf(err) == connect.CodeNotFound || errors.Is(err, component.ErrNotFound)
}

// isAway says that a driver does not answer now.
func isAway(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable || connect.CodeOf(err) == connect.CodeDeadlineExceeded
}

// plain is a driver's error without the words of the transport.
func plain(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return errors.New(ce.Message())
	}
	return err
}
