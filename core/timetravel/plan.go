package timetravel

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Modes and what goes back.
const (
	ModeCopy   = "copy" // a new environment beside this one
	ModeBack   = "back" // this environment, in place
	Everything = "everything"
	OnlyData   = "data"
)

// What a resource does when the environment goes back.
const (
	DoesReturn  = "returns"    // with its data of then
	DoesRevive  = "comes_back" // it was deleted since
	DoesRemove  = "removed"    // it did not exist then
	DoesStay    = "stays"
	DoesEmpty   = "empty" // it comes back without data
	DoesSetting = "settings"
	DoesLeave   = "left_out"
	DoesBlock   = "blocked" // its data can't come back
)

// Plan is what going back to a moment would do. Nothing is changed by it.
type Plan struct {
	EnvironmentID string     `json:"environmentId"`
	At            time.Time  `json:"at" doc:"The moment asked for."`
	What          string     `json:"what" enum:"everything,data"`
	Token         string     `json:"token" doc:"Names this plan. Send it with the run: when something changed since, the run is refused and a new plan has to be looked at."`
	Point         string     `json:"pointId,omitempty" doc:"The point that was taken at exactly that moment."`
	Same          *time.Time `json:"same" doc:"Where the data would be of different moments: the newest one that is not newer than at, of which one point has all of it. Ask for the plan of it to have everything from the same moment."`
	Revision      int64      `json:"revision" doc:"The settings of that moment."`
	RevisionAt    time.Time  `json:"revisionAt"`
	Head          int64      `json:"head" doc:"The settings of now."`
	Rows          []Row      `json:"rows" nullable:"false"`
	Back          Verdict    `json:"back" doc:"Go back here, in place."`
	Copy          Verdict    `json:"copy" doc:"Open as a copy."`
	CopyNotes     []string   `json:"copyNotes" nullable:"false" doc:"What a copy leaves out, such as sealed variables, own domains and public ports, and what waits in it."`
	Rotated       []string   `json:"rotated" nullable:"false" doc:"Variables Kild rotated since, as resource.NAME or shared.NAME. In place, their values of then are in use again: rotate them once more afterwards."`
	UndoKeepMs    int64      `json:"undoKeepMs" doc:"How long the data from before stays after going back."`
}

// Verdict says whether something can be done, and what is in the way.
type Verdict struct {
	OK       bool       `json:"ok"`
	Problems []Obstacle `json:"problems" nullable:"false"`
}

// Obstacle is one thing in the way.
type Obstacle struct {
	Resource string `json:"resourceId,omitempty"`
	Name     string `json:"name,omitempty"`
	Code     string `json:"code"`
	Why      string `json:"why"`
	Fix      string `json:"fix"`
}

// Row is one resource of a plan.
type Row struct {
	Resource   string              `json:"resourceId"`
	Name       string              `json:"name"`
	Kind       domain.ResourceKind `json:"kind"`
	Engine     string              `json:"engine,omitempty"`
	Does       string              `json:"does" enum:"returns,comes_back,removed,stays,empty,settings,left_out,blocked" doc:"In place. returns: with its data of at. comes_back: the same, and it was deleted since. removed: it did not exist then; its data stays until the undo is over. stays: it is not touched. empty: it comes back without data. settings: it has no data. left_out: it is not in the settings that stay. blocked: its data can't come back."`
	InCopy     string              `json:"inCopy" enum:"returns,empty,settings,absent" doc:"In a copy."`
	Source     string              `json:"source,omitempty" enum:"moment,point,backup" doc:"Where its data comes from. moment: its archive, to the second. backup: its last good backup before that."`
	At         *time.Time          `json:"at,omitempty" doc:"Of when its data is."`
	Point      string              `json:"pointId,omitempty"`
	Volumes    []string            `json:"volumes,omitempty"`
	Runs       string              `json:"runs,omitempty" enum:"same,then,build,missing" doc:"What it runs afterwards. same: the version of now. then: the version of that moment. build: that version's image is gone, so its commit is built again. missing: gone, and it can't be built."`
	Deployment string              `json:"deploymentId,omitempty" doc:"The deployment that ran at that moment."`
	Commit     string              `json:"commitSha,omitempty"`
	Starts     string              `json:"starts,omitempty" enum:"running,paused,stopped" doc:"What it did at that moment, and does afterwards. stopped: it had never run by then, had crashed, or somebody had stopped it. The notes say so when it runs today."`
	InCopyRuns string              `json:"inCopyStarts,omitempty" enum:"running,paused,stopped" doc:"paused: it runs on a schedule, and a copy starts none by itself."`
	Why        string              `json:"why,omitempty"`
	Fix        string              `json:"fix,omitempty"`
	Before     *time.Time          `json:"before,omitempty" doc:"The nearest moment before at that can be reached, when at itself can't. With left_out: the last one at which it was there."`
	After      *time.Time          `json:"after,omitempty" doc:"The nearest one after it."`
	Notes      []string            `json:"notes,omitempty"`
}

// Ask is what a plan is asked for.
type Ask struct {
	EnvironmentID string
	At            time.Time
	What          string // Everything, OnlyData
}

// draft is a plan with what a run needs to do it.
type draft struct {
	Plan
	p         *place
	asOf      time.Time // of when the settings and the deployments are: at, or right before a run stopped the environment
	runs      []*run    // of the environment, in the order they were started
	was, is   layout    // only the data: where that was at that moment, and is now
	made      maker
	restored  restorer
	on        map[string][]string // the deployments made by then, by volume, newest first; read when somebody asks
	now, then *domain.Revision
	served    map[string]*domain.Deployment // at that moment
	ran       map[string]then               // the same, as a run keeps it
	today     map[string]*domain.Deployment // now
	picks     []*choice
	image     map[string]Image // by resource, of the deployment of then
}

// choice is the data of one resource, chosen.
type choice struct {
	t       *thing
	volumes []domain.VolumeAttachment // of then, that come back
	h       *have
	src     *source // nil: none
	row     int
	d       *domain.Deployment // what reads the data
	wrote   *domain.Deployment // what ran on its volumes then
	// login: the data has another password than the settings, and gets theirs.
	login bool
}

// Plan says what going back would do.
func (m *Manager) Plan(ctx context.Context, a Ask) (*Plan, error) {
	d, err := m.draft(ctx, a)
	if err != nil {
		return nil, err
	}
	if _, err := m.back(ctx, d, nil); err != nil {
		return nil, err
	}
	if _, err := m.copied(ctx, d, "copy"); err != nil {
		return nil, err
	}
	if !SetEnabled.Get(m.Config, config.Instance) { // Start refuses it too
		off := Obstacle{Code: errOff.Code, Why: errOff.What + ". " + errOff.Why, Fix: errOff.Fix}
		d.Back.Problems, d.Copy.Problems = slices.Insert(d.Back.Problems, 0, off), slices.Insert(d.Copy.Problems, 0, off)
	}
	d.seal()
	return &d.Plan, nil
}

// seal names the plan by everything a person decides on when they read it.
func (d *draft) seal() {
	d.Back.OK, d.Copy.OK = len(d.Back.Problems) == 0, len(d.Copy.Problems) == 0
	is := []any{d.At, d.What, d.Revision, d.Head, d.Back.OK, d.Copy.OK, d.Rotated, d.UndoKeepMs}
	for _, r := range d.Rows {
		is = append(is, []any{r.Resource, r.Does, r.InCopy, r.Source, r.At, r.Point, r.Runs, r.Deployment, r.Starts, r.InCopyRuns})
	}
	raw, _ := json.Marshal(is)
	sum := sha256.Sum256(raw)
	d.Token = hex.EncodeToString(sum[:8])
}

func (m *Manager) draft(ctx context.Context, a Ask) (*draft, error) {
	if a.What == "" {
		a.What = Everything
	}
	if a.What != Everything && a.What != OnlyData {
		return nil, fmt.Errorf("%w: what goes back is %q or %q, not %q", store.ErrInvalid, Everything, OnlyData, a.What)
	}
	p, err := m.placeOf(ctx, m.Store, a.EnvironmentID)
	if err != nil {
		return nil, err
	}
	a.At = a.At.UTC().Truncate(time.Millisecond)
	if a.At.After(m.now()) {
		return nil, problem("moment_ahead", "That moment has not come yet", "It is "+a.At.Format(time.RFC3339)+", and now is "+m.now().Format(time.RFC3339)+".", "Pick a moment in the past.", store.ErrInvalid)
	}
	d := &draft{p: p, asOf: a.At, made: m.makers(ctx, p.env.ID), restored: m.restorers(ctx, p.env.ID), image: map[string]Image{}}
	if d.now, err = m.Store.GetRevision(ctx, p.env.ID, 0); err != nil {
		return nil, err
	}
	if d.runs, err = all[run](ctx, m.Store, KindRun, p.env.ID); err != nil {
		return nil, err
	}
	slices.SortStableFunc(d.runs, func(a, b *run) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, r := range d.runs { // while one had everything stopped, "then" is what it stopped: the point it took meanwhile has the data of that
		if from, down := r.downAt(a.At); down && !from.After(d.asOf) {
			d.asOf = from.Add(-time.Millisecond)
		}
	}
	if d.then, err = m.Store.RevisionAt(ctx, p.env.ID, d.asOf); errors.Is(err, store.ErrNotFound) {
		return nil, problem("moment_too_early", "The environment did not exist then", p.env.Name+" was made on "+p.env.CreatedAt.UTC().Format(time.RFC3339)+".", "Pick a later moment.", store.ErrInvalid)
	} else if err != nil {
		return nil, err
	}
	if a.What == OnlyData {
		if d.was, d.is, err = layouts(ctx, m.Store, p.env.ID, d.runs, d.then.Number, d.now.Number, d.now.Document); err != nil {
			return nil, err
		}
	}
	d.Plan = Plan{EnvironmentID: p.env.ID, At: a.At, What: a.What, Revision: d.then.Number, RevisionAt: d.then.CreatedAt, Head: d.now.Number, Rows: []Row{},
		Back: Verdict{Problems: []Obstacle{}}, Copy: Verdict{Problems: []Obstacle{}}, CopyNotes: []string{}, Rotated: []string{}, UndoKeepMs: SetUndoKeep.Get(m.Config, p.chain).Milliseconds()}
	if d.served, err = m.Store.DeploymentsAt(ctx, p.env.ID, d.asOf); err != nil {
		return nil, err
	}
	if d.today, err = m.lastOf(ctx, p.env.ID); err != nil {
		return nil, err
	}
	d.ran = ranAt(d.then, d.served)
	ran := *d.then // from here on the settings of then are those that ran
	var older []string
	if ran.Document, older, err = m.asRan(ctx, d.then, d.ran); err != nil {
		return nil, err
	}
	d.then = &ran
	points, err := m.Points(ctx, p.env.ID)
	if err != nil {
		return nil, err
	}
	for _, x := range points {
		if x.State == PointDone && x.At.Equal(a.At) {
			d.Point = x.ID
		}
	}
	there, silent, err := m.snapshotsThere(ctx, p, points)
	if err != nil {
		return nil, err
	}
	things, err := m.look(ctx, p, d.then.Document, d.now.Document, nil, true)
	if err != nil {
		return nil, err
	}
	with := map[string]bool{}
	for _, t := range things {
		with[t.Resource] = true
		if err := m.choose(ctx, d, t, points, there, silent); err != nil {
			return nil, err
		}
	}
	if err := m.rest(ctx, d, with); err != nil {
		return nil, err
	}
	pending := []string{} // only the data: it starts with the settings of now
	if d.What == OnlyData {
		if _, pending, err = m.asRan(ctx, d.now, ranAt(d.now, d.today)); err != nil {
			return nil, err
		}
	}
	for i := range d.Rows {
		switch row := &d.Rows[i]; {
		case d.What == Everything && row.Does != DoesStay && row.Does != DoesLeave && slices.Contains(older, row.Resource):
			row.Notes = append(row.Notes, "Its settings had a change by then that did not run yet. It comes back as it ran.")
		case row.Does == DoesReturn && slices.Contains(pending, row.Resource):
			row.Notes = append(row.Notes, "Its settings have a change that does not run yet. It takes effect with this.")
		}
	}
	d.logins()
	active, err := m.Host.ActiveRuns(ctx, p.env.ID)
	if err != nil { // they are paused before anything stops, or it does not begin
		m.Logger.Warn("the workflow runs in progress could not be counted", "environment", p.env.ID, "err", err)
	}
	for i := range d.Rows {
		row := &d.Rows[i]
		if n := active[row.Resource]; n > 0 {
			does := "Each waits for an undo, and is deleted when that is not possible any more."
			if row.Does != DoesRemove && row.Does != DoesLeave {
				does = "Going back in place, " + d.waits(row) + " What it did since is not done again. Cancel those that should not go on."
			}
			row.Notes = append(row.Notes, fmt.Sprintf("Workflow runs in progress: %d. %s", n, does))
		}
	}
	var need []*have
	moments := map[int64]bool{}
	for _, c := range d.picks {
		if c.src == nil {
			continue
		}
		at := c.src.at
		if c.src.point != nil {
			at = c.src.point.At // its parts are milliseconds apart
		}
		need, moments[at.UnixNano()] = append(need, c.h), true
	}
	if len(moments) > 1 {
		if s := sameMoment(a.At, need); s != nil {
			d.Same = &s.At
		}
	}
	if d.What == Everything {
		err = m.justGone(ctx, d)
	}
	return d, err
}

// justGone names what was deleted shortly before the moment, and when it was
// there last: somebody who goes back because of that may well mean that moment.
// A change deletes at once, also when the rest of it is still being built.
func (m *Manager) justGone(ctx context.Context, d *draft) error {
	// shortcut: of the last 100 changes. More of them within the hour are a script's, and need reading in parts.
	revs, err := m.Store.RevisionsSince(ctx, d.p.env.ID, d.then.Number, d.asOf.Add(-setJustGone.Get(m.Config, d.p.chain)), 100)
	if err != nil {
		return err
	}
	named := map[string]bool{}
	for i := range len(revs) - 1 {
		next, prev := revs[i], revs[i+1]
		for _, id := range sortedIDs(prev.Document) {
			r := prev.Document.Resources[id]
			if named[id] || r.Kind == domain.KindVolume || isPart(r) || next.Document.Resources[id] != nil || d.then.Document.Resources[id] != nil || d.now.Document.Resources[id] != nil {
				continue
			}
			named[id] = true
			last := next.CreatedAt.UTC().Add(-time.Millisecond)
			d.Rows = append(d.Rows, Row{Resource: id, Name: r.Name, Kind: r.Kind, Does: DoesLeave, InCopy: "absent", Why: "It was deleted " + shortly(d.asOf.Sub(next.CreatedAt)) + " before that.", Before: &last})
		}
	}
	return nil
}

// shortly is about how long, in words.
func shortly(d time.Duration) string {
	for _, unit := range []time.Duration{time.Hour, time.Minute, time.Second} {
		if d >= unit {
			return Length(d.Truncate(unit))
		}
	}
	return "right"
}

// waits says what the workflow runs in progress of a service do in place: what
// the engine will say of the deployment that serves then (core/api, workflowApps).
// The one they are in now stays beside it if it can (core/deploy/hold.go).
func (d *draft) waits(row *Row) string {
	x, cur := d.served[row.Resource], d.today[row.Resource]
	on, off := d.then.Document.Resources[row.Resource], "it was off then."
	keeps := row.Does == DoesStay || d.What == OnlyData && row.Does != DoesReturn // the deployment it has now
	if keeps || d.What == OnlyData {
		x, on, off = cur, d.now.Document.Resources[row.Resource], "it is off now."
	}
	kept := false
	if cur != nil {
		snap := deploy.ReadSnapshot(cur)
		if kept = deploy.KeepsRuns(&snap); keeps {
			on = snap.Resource
		}
	}
	switch {
	case !flows(on) && !kept: // also when it does not start: that alone would not be enough
		return "each waits until you turn Workflows on in its settings and deploy it, because " + off
	case row.Starts == "stopped", row.Starts == "paused", row.Starts == "" && cur != nil && (pausedAt(cur) || stopped(cur) || crashed(cur)):
		return "each waits until the service runs again."
	case !keeps && !kept && (x == nil || cur == nil || !deploy.SameCode(cur, x)):
		return "each waits meanwhile. The program of then is another one, or Kild can't tell, so each then stops and asks you, or moves to it (workflows.versions.on_gone)."
	}
	return "each waits meanwhile and then goes on with the data of then."
}

func (d *draft) block(v *Verdict, resID, name, code, why, fix string) {
	v.Problems = append(v.Problems, Obstacle{Resource: resID, Name: name, Code: code, Why: why, Fix: fix})
}

// choose finds the data of one resource of then and writes its row.
func (m *Manager) choose(ctx context.Context, d *draft, t *thing, points []*Point, there map[string]*volumev1.VolumeSnapshot, silent map[string]string) (err error) {
	then, now := d.then.Document, d.now.Document
	row := Row{Resource: t.Resource, Name: t.Name, Kind: t.Kind, Engine: t.Engine, Does: DoesReturn, InCopy: DoesReturn}
	named := func(volumes []domain.VolumeAttachment) []string { return volumeNames(then, volumes) }
	row.Volumes = named(t.volumes)
	today := now.Resources[t.Resource]
	c := &choice{t: t, volumes: t.volumes, row: len(d.Rows)}
	defer func() { d.Rows = append(d.Rows, row) }()
	block := func(code, why, fix string) {
		row.Does, row.InCopy, row.Why, row.Fix = DoesBlock, DoesEmpty, why, fix
		d.block(&d.Back, t.Resource, t.Name, code, why, fix)
	}
	switch {
	case today != nil && Keeps(now, t.Resource), today == nil && (t.Stays || t.Kind == domain.KindVM):
		row.Does, row.InCopy = DoesStay, DoesEmpty // a person marked it, in these words: no more to explain
		if !t.Stays {
			row.Why = t.Why
		}
		if today == nil {
			row.Does, row.InCopy = DoesLeave, "absent"
		} else if t.Kind != domain.KindVM && !t.Stays { // a bucket or a queue nobody spoke about
			d.block(&d.Back, t.Resource, t.Name, "can_not_go_back", t.Name+" can't go back. "+t.Why, t.Fix)
		}
		return nil
	case today == nil && (t.Kind == domain.KindBucket || t.Kind == domain.KindQueue):
		row.Does, row.InCopy, row.Why = DoesEmpty, DoesEmpty, t.Why
		return nil
	case t.Kind == domain.KindVM:
		row.Does, row.InCopy, row.Why, row.Fix = DoesBlock, DoesEmpty, t.Why, t.Fix
		d.block(&d.Back, t.Resource, t.Name, "can_not_go_back", t.Name+" can't go back. "+t.Why, t.Fix)
		return nil
	case today == nil:
		row.Does = DoesRevive
		if d.What == OnlyData {
			row.Does, row.InCopy, row.Why = DoesLeave, "absent", "It was deleted since, and the settings of now stay."
			return nil
		}
		if t.over {
			row.Notes = append(row.Notes, fmt.Sprintf(`Its archive is over, and does not begin again by itself. When it is back: kild backup pitr on "%s" --env "%s"`, t.Name, d.p.env.Name))
		}
	}
	if d.What == OnlyData && t.store == "" { // a volume goes where the one of now is
		at := places(t.volumes, today.Volumes, d.where(t.Resource))
		homeless := func(v domain.VolumeAttachment) bool { return at[v.Volume] == "" }
		c.volumes = slices.DeleteFunc(slices.Clone(t.volumes), homeless)
		lost := named(slices.DeleteFunc(slices.Clone(t.volumes), func(v domain.VolumeAttachment) bool { return !homeless(v) }))
		switch row.Volumes = named(c.volumes); {
		case len(c.volumes) == 0:
			row.Does, row.InCopy, row.Why = DoesStay, DoesEmpty, "None of the volumes it had then is mounted now. It keeps the data it has."
			return nil
		case len(lost) > 0 && t.Engine != "":
			block("data_does_not_fit", t.Name+" had its data on "+names(named(t.volumes))+" then, and nothing mounts "+names(lost)+" now. A database needs all of its files.", "Go back with everything.")
			return nil
		case len(lost) > 0:
			row.Notes = append(row.Notes, "Nothing mounts "+names(lost)+" now, so the data it had then stays out.")
		}
	}
	c.h = &have{resource: t.Resource, volumes: c.volumes, group: t.r.HA != nil, engine: t.Engine != ""}
	x := d.served[t.Resource]
	had := t.store != "" || c.h.group && x != nil
	if c.h.group {
		c.wrote = x
	} else if t.store == "" {
		if c.wrote, err = m.reader(ctx, d.made, x, t.volumes); err != nil {
			return err
		}
		if had = ranOn(x, c.volumes) && !pausedAt(x) && !deploy.ReadSnapshot(x).Hold; !had { // one that was made paused wrote nothing until somebody resumed it
			if had, err = m.filled(ctx, d, c, points); err != nil {
				return err
			}
		}
	}
	if c.d = c.wrote; d.What == OnlyData && t.store == "" {
		if c.d, err = m.reader(ctx, d.made, d.today[t.Resource], today.Volumes); err != nil {
			return err
		}
	}
	for _, x := range points { // a point's part counts while its snapshot exists
		for _, part := range x.Parts {
			if part.Resource == t.Resource && part.Snapshot != "" && there[part.Snapshot] == nil {
				x = without(x, t.Resource)
				row.Notes = appendOnce(row.Notes, gone(part, silent))
				break
			}
		}
		c.h.points = append(c.h.points, x)
	}
	logins, other := map[string]bool{}, map[string]bool{} // by the deployment that wrote a part, when it is an older one: few of them wrote many points
	switch {
	case t.store != "":
		if id := storeAt(d.runs, t.Resource, d.then.Number); id != "" {
			c.h.fits = func(x Part) bool { return x.Of == id }
		}
	case c.h.engine:
		c.h.fits = func(x Part) bool {
			if x.Deployment == "" || c.d == nil {
				return false
			}
			if x.Deployment == c.d.ID {
				return true
			}
			if _, seen := other[x.Deployment]; !seen {
				fits, login := m.wrote(ctx, c, x.Deployment)
				other[x.Deployment], logins[x.Deployment] = !fits, login
			}
			return !other[x.Deployment]
		}
	}
	if err := m.past(d, c); err != nil {
		return err
	}
	switch {
	case !had:
	case c.h.engine && c.wrote == nil:
		block("data_does_not_fit", t.Name+" had data then and was not running on it, so Kild can't tell what can read it.", "Pick a moment when it ran. Or mark it in its Settings: stays as it is when going back.")
		return nil
	default:
		if why := m.unreadable(ctx, d, c); why != "" {
			block("data_does_not_fit", why, "Go back with everything, or pick a later moment.")
			return nil
		}
	}
	var before, after *time.Time
	if had && (t.store == "" || t.points) {
		c.src, before, after = pick(d.At, c.h)
	}
	if c.src != nil && !c.src.at.Equal(d.At) || c.src == nil {
		row.Before, row.After = before, after
	}
	switch s := c.src; {
	case s != nil:
		row.Source, row.At = s.from, &s.at
		if s.point != nil {
			row.Point = s.point.ID
			c.login = slices.ContainsFunc(s.parts, func(x Part) bool { return logins[x.Deployment] })
			if s.point.Wide {
				row.Notes = append(row.Notes, fmt.Sprintf("The parts of that point are up to %.1f seconds apart.", float64(s.point.SpreadMs)/1000))
			}
		}
	case !had && d.What == OnlyData:
		row.Does, row.InCopy, row.Why = DoesStay, DoesEmpty, "It had no data yet by then, so there is nothing to bring back. It keeps the data it has."
	case !had:
		row.Does, row.InCopy, row.Why = DoesEmpty, DoesEmpty, "It had no data yet by then."
	default: // it had data then, and there is none of it any more: going back would lose what it has now for nothing
		row.InCopy, row.Why, row.Fix = DoesEmpty, "There is no data of it from then or before.", "Pick a later moment."
		if c.h.others {
			row.Why = "Its archive and backups from then or before are of another volume than the one it had then, so they are not the past of that data."
		}
		if slices.ContainsFunc(c.h.points, func(p *Point) bool {
			return p.State == PointDone && !p.At.After(d.At) && slices.ContainsFunc(p.Parts, func(x Part) bool { return x.Resource == t.Resource && other[x.Deployment] })
		}) {
			row.Why = "Its data from then or before was written by another version or with another password, and what ran then can't use it."
		}
		if t.Way == WayNone {
			row.Why, row.Fix = t.Why, t.Fix
		} else if after != nil {
			row.Why = "The first data Kild can use is from " + after.UTC().Format(time.RFC3339) + "."
		}
		if today == nil {
			if row.Does = DoesEmpty; t.store != "" { // nothing is lost: it is gone already
				row.Why += " It comes back with the keys it had when it was deleted, as long as Kild still has them. A copy has none."
			}
			break
		}
		row.Does = DoesBlock
		d.block(&d.Back, t.Resource, t.Name, "no_data", t.Name+" can't go back. "+row.Why, row.Fix)
	}
	if t.r.HA != nil || today != nil && today.HA != nil {
		row.Notes = append(row.Notes, "A copy has it as a single Postgres.")
		d.block(&d.Back, t.Resource, t.Name, "group", t.Name+" is or was a high-availability group, and Kild can't take one back in place.", "Open it as a copy. Or make it a single Postgres first (its High availability settings), or mark it in its Settings: stays as it is when going back.")
	}
	if t.place.Lost != "" && today != nil {
		d.block(&d.Back, t.Resource, t.Name, "machine_away", t.Name+" can't go back now: "+t.place.Lost+".", "Bring that machine back. If it is gone for good: restore a backup of "+t.Name+" first, open it all as a copy, or mark "+t.Name+" in its Settings: stays as it is when going back.")
	}
	if t.place.Claims && c.src != nil && c.src.from == FromPoint {
		row.InCopy = DoesEmpty
		d.block(&d.Copy, t.Resource, t.Name, "claims", t.Name+" is on Kubernetes volume claims, and a snapshot of one can't leave its environment.", "Go back in place, or restore its backup into another environment.")
	}
	d.picks = append(d.picks, c)
	return nil
}

// past gives c the archive and the backups that are of the volume a resource had
// then. After going back it has another one, and the last state of the one
// before is not the past of what came after it.
func (m *Manager) past(d *draft, c *choice) error {
	t := c.t
	if t.store != "" || c.h.group {
		c.h.windows, c.h.backups = t.Windows, t.backups
		return nil
	}
	volume := c.volumes[0].Volume
	key := deploy.VolumeKey(d.p.env.ID, volume)
	mine := func(began *time.Time, of ...string) (bool, error) {
		if len(of) > 0 {
			return slices.Contains(of, key), nil
		}
		it, _, err := d.made(volume) // it names none, so it is from before Kild wrote that down: not of what a run or a restore filled since
		if err != nil || it != nil {
			return false, err
		}
		at, err := d.restored(volume)
		return at.IsZero() || began != nil && began.After(at), err
	}
	for _, w := range t.Windows {
		if is, err := mine(&w.From, w.Volumes...); err != nil {
			return err
		} else if is {
			c.h.windows = append(c.h.windows, w)
		} else if !w.From.After(d.At) {
			c.h.others = true
		}
	}
	for _, b := range t.backups {
		var of []string
		switch name := b.Meta[backup.MetaVolume]; {
		case b.ResourceID != t.Resource: // of a volume by itself
			of = []string{key}
		case name != "" || t.Engine == "" && len(t.volumes) > 1: // no name, and several volumes: nobody knows which one it is of
			of = []string{name}
		}
		if is, err := mine(b.StartedAt, of...); err != nil {
			return err
		} else if is {
			c.h.backups = append(c.h.backups, b)
		} else if !b.FinishedAt.After(d.At) {
			c.h.others = true
		}
	}
	return nil
}

func gone(x Part, silent map[string]string) string {
	on := ""
	if x.Node != "" {
		on = " on " + x.Node
	}
	if why := silent[x.Driver]; why != "" {
		return "Its points" + on + " can't be looked at: " + why + "."
	}
	return "Some points" + on + " have no data of it any more: their snapshots were deleted, or their machine does not answer."
}

func appendOnce(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

func without(p *Point, resID string) *Point {
	c := *p
	c.Parts = slices.DeleteFunc(slices.Clone(p.Parts), func(x Part) bool { return x.Resource == resID })
	return &c
}

// unreadable says why what a database runs now can't use its data of then.
func (m *Manager) unreadable(ctx context.Context, d *draft, c *choice) string {
	then, today := c.wrote, c.d
	if d.What != OnlyData || !c.h.engine || then == nil {
		return ""
	}
	if today == nil {
		return c.t.Name + " has not run with the settings of now, so there is nothing to put its data into."
	}
	image := func(x *domain.Deployment) string { return deploy.ReadSnapshot(x).Image }
	if !sameServer(then, today, image) {
		return fmt.Sprintf("%s ran %s then and runs %s now, which may not read that data.", c.t.Name, image(then), image(today))
	}
	if then.ID == today.ID {
		return ""
	}
	a, err := m.Host.Vars(ctx, then)
	b, berr := m.Host.Vars(ctx, today)
	if err = errors.Join(err, berr); err != nil {
		return "Kild can't tell whether " + c.t.Name + "'s password is the one of then: " + err.Error() + "."
	}
	if k := changed(a, b); k != "" {
		return fmt.Sprintf("%s's %s was changed since. Its data has the old one, and Kild can't change it there.", c.t.Name, k)
	}
	return ""
}

func volumeNames(doc *domain.Document, l []domain.VolumeAttachment) (out []string) {
	for _, v := range l {
		if r := doc.Resources[v.Volume]; r != nil {
			out = append(out, r.Name)
		}
	}
	return out
}

// rest writes the rows of what has no data, and of what did not exist then, and
// says of each what it runs afterwards.
func (m *Manager) rest(ctx context.Context, d *draft, with map[string]bool) error {
	then, now := d.then.Document, d.now.Document
	for _, id := range sortedIDs(then) {
		r := then.Resources[id]
		if with[id] || r.Kind == domain.KindVolume || r.HA != nil && r.HA.Part != domain.HADatabase {
			continue
		}
		row := Row{Resource: id, Name: r.Name, Kind: r.Kind, Does: DoesSetting, InCopy: DoesSetting}
		switch gone := now.Resources[id] == nil; {
		case !gone && Keeps(now, id):
			row.Does = DoesStay
		case gone && (d.What == OnlyData || stays(then, id)):
			row.Does, row.InCopy, row.Why = DoesLeave, "absent", "It was deleted since."
		case gone:
			row.Does = DoesRevive
		}
		d.Rows = append(d.Rows, row)
	}
	for _, id := range sortedIDs(now) {
		r := now.Resources[id]
		if then.Resources[id] != nil || r.Kind == domain.KindVolume || r.HA != nil && r.HA.Part != domain.HADatabase {
			continue
		}
		row := Row{Resource: id, Name: r.Name, Kind: r.Kind, Does: DoesRemove, InCopy: "absent", Volumes: volumeNames(now, r.Volumes), Why: "It did not exist then."}
		switch code, why, fix := mustStay(now, then, id); {
		case Keeps(now, id), d.What == OnlyData && code != "group":
			row.Does = DoesStay
		case code != "":
			if code == "group" && d.What == Everything {
				fix += " Or open it as a copy."
			}
			row.Does, row.Fix = DoesBlock, fix
			d.block(&d.Back, id, r.Name, code, why, fix)
		}
		d.Rows = append(d.Rows, row)
	}
	for _, id := range sortedIDs(now) {
		owner := ownerOf(now, id)
		if d.What != Everything || !spare(then, id) || owner == "" || Keeps(now, owner) {
			continue
		}
		for i := range d.Rows {
			if d.Rows[i].Resource == owner {
				d.Rows[i].Notes = append(d.Rows[i].Notes, "Nothing used its volume "+now.Resources[id].Name+" then. That stays in the project, unused and with what is in it now.")
			}
		}
	}
	for i := range d.Rows {
		if err := m.version(ctx, d, &d.Rows[i]); err != nil {
			return err
		}
	}
	return nil
}

// version says what a row's containers run afterwards.
func (m *Manager) version(ctx context.Context, d *draft, row *Row) error {
	r := d.then.Document.Resources[row.Resource]
	if r == nil || !runs(r.Kind) || row.Does == DoesLeave {
		return nil
	}
	x, cur := d.served[row.Resource], d.today[row.Resource]
	same := d.What == OnlyData || row.Does == DoesStay // it goes on with what it runs now
	row.Starts, row.InCopyRuns = "stopped", "stopped"
	if same && cur != nil {
		if row.Runs = "same"; row.Does == DoesStay || !crashed(cur) && !stopped(cur) {
			row.Starts = ""
		}
	}
	// The page looks for "so it is not started" (web/src/envs/travel/logic.ts).
	runsNow := !same && cur != nil && !crashed(cur) && !stopped(cur) && !pausedAt(cur)
	if x == nil {
		if runsNow {
			row.Notes = append(row.Notes, "It had not run yet by then, so it is not started. Deploy it to run it.")
		}
		return nil
	}
	row.Deployment, row.Commit = x.ID, deploy.ReadSnapshot(x).CommitSha
	if crashed(x) || stopped(x) {
		switch {
		case same:
		case stopped(x):
			row.Notes = append(row.Notes, "It was stopped by then, so it is not started. Deploy it to run it.")
		default:
			row.Notes = append(row.Notes, "It had crashed by then, so it is not started. When you know why it did, deploy it.")
		}
		return nil
	}
	if row.InCopyRuns = "running"; pausedAt(x) {
		if row.InCopyRuns = "paused"; runsNow {
			row.Notes = append(row.Notes, "It was paused by then, so it is not started. Resume it to run it.")
		}
	}
	if !same {
		row.Starts = row.InCopyRuns
	}
	if scheduled(r) {
		row.InCopyRuns = "paused"
	}
	if r.HA != nil {
		return nil // a copy runs what the settings say
	}
	img, err := m.Host.Image(ctx, x)
	if err != nil {
		return err
	}
	if d.image[row.Resource] = img; img == ImageGone {
		row.InCopyRuns = "stopped"
		row.Notes = append(row.Notes, "The image it ran then is gone: a copy has it without a deployment.")
	}
	switch {
	case row.Runs != "":
	case img == ImageBuild:
		row.Runs = "build"
	case img == ImageGone:
		row.Runs, row.Fix = "missing", "Go back with only the data, or deploy it again afterwards."
		why := "The image " + row.Name + " ran then was deleted, and Kild does not know a commit to build it from."
		d.block(&d.Back, row.Resource, row.Name, "image_gone", why, row.Fix)
		row.Why = strings.TrimSpace(row.Why + " " + why)
	case cur != nil && row.Does != DoesRevive && (cur.ID == x.ID || cur.ImageDigest != "" && cur.ImageDigest == x.ImageDigest):
		row.Runs = "same"
	default:
		row.Runs = "then"
	}
	return nil
}

// runs says that a kind of resource has deployments a run stops and starts.
func runs(k domain.ResourceKind) bool {
	switch k {
	case domain.KindVolume, domain.KindBucket, domain.KindQueue, domain.KindKV, domain.KindVM:
		return false
	}
	return true
}

// scheduled says that a resource starts work by the clock. A copy would do it a second time.
func scheduled(r *domain.Resource) bool {
	var s struct {
		Function struct {
			Schedules []json.RawMessage `json:"schedules"`
		} `json:"function"`
	}
	_ = json.Unmarshal(r.Spec, &s) // a malformed spec reads as no schedule, as in core/functions
	return envs.HasCron(r) || len(s.Function.Schedules) > 0
}

// flows says that a service runs workflows (config.workflows, D380).
func flows(r *domain.Resource) bool {
	var s struct {
		Config struct {
			Workflows bool `json:"workflows"`
		} `json:"config"`
	}
	return r != nil && json.Unmarshal(r.Spec, &s) == nil && s.Config.Workflows
}

func anyFlows(doc *domain.Document) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(doc.Resources)), flows)
}

// items are what a run has to prepare, one per resource, with new ids for all of it.
func (d *draft) items(newID func(old string) string) (items []*Item, fresh map[string]string) {
	fresh = map[string]string{}
	for _, c := range d.picks {
		row := d.Rows[c.row]
		it := &Item{Resource: c.t.Resource, Name: c.t.Name, Kind: c.t.Kind, Engine: c.t.Engine, Source: FromNone, Login: c.login, State: ItemWaiting, Copies: []Copy{}}
		if c.d != nil {
			it.Deployment = c.d.ID
		}
		if c.src != nil {
			it.Source, it.At, it.Point = c.src.from, row.At, row.Point
		}
		if c.t.store != "" {
			if c.src != nil {
				it.Copies = append(it.Copies, Copy{Store: c.src.parts[0].Store, New: newID("")})
			}
			items = append(items, it)
			continue
		}
		for i, v := range c.volumes {
			x := Copy{Volume: v.Volume, MountPath: v.MountPath, New: newID(v.Volume)}
			if r := d.then.Document.Resources[v.Volume]; r != nil {
				x.Name = r.Name
			}
			fresh[v.Volume] = x.New
			switch s := c.src; {
			case s == nil, s.from == FromPoint && s.parts[i].Snapshot == "":
			case s.from == FromPoint:
				x.Driver, x.Snapshot, x.Of = s.parts[i].Driver, s.parts[i].Snapshot, s.parts[i].Volume
				if c.h.group {
					it.Deployment = s.parts[i].Deployment // the member that led: its files say it was one
				}
			case s.from == FromMoment:
				if i == 0 {
					x.Chain, x.Whose = s.chain, c.t.Resource
				}
			default:
				if i < len(s.backups) {
					x.Backup, x.Whose = s.backups[i].ID, s.backups[i].ResourceID
				}
			}
			it.Copies = append(it.Copies, x)
		}
		if x := cmp.Or(c.wrote, d.served[c.t.Resource]); it.Engine == "" && x != nil {
			it.Deployment = x.ID // files are read as what wrote them, whatever runs on them later
		}
		items = append(items, it)
	}
	return items, fresh
}

// back is the settings after going back in place, and what has to be prepared
// for that. What is in the way goes into the plan. Ids are new each time.
func (m *Manager) back(ctx context.Context, d *draft, st store.Ops) (*next, error) {
	if st == nil {
		st = m.Store
	}
	n := &next{}
	n.items, n.fresh = d.items(func(string) string { return domain.NewID(domain.PrefixResource) })
	for _, it := range n.items {
		if it.Kind == domain.KindKV && len(it.Copies) > 0 {
			it.Copies[0].New = domain.NewID("kvd")
		}
	}
	label := "before " + m.now().In(backup.Timezone(m.Config, d.p.chain)).Format("2 Jan 15:04")
	if n.doc = goBack(d.then.Document, d.now.Document, n.fresh, label, keptBy(d.now.Document)); d.What == OnlyData {
		n.doc, n.items = d.dataOnly(label, n.items)
	}
	if err := n.doc.Validate(); err != nil {
		d.block(&d.Back, "", "", "settings_do_not_fit", "The settings of then don't go together with what stays: "+inWords(err, n.doc)+".", "Rename or remove what is named there, or go back with only the data.")
		return n, nil
	}
	if err := m.Host.Fits(ctx, st, d.p.env, d.now.Document, n.doc); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		x := asProblem(err, "settings_do_not_fit", "The settings of then can't be deployed now")
		d.block(&d.Back, "", "", x.Code, strings.TrimSpace(x.What+". "+x.Why), x.Fix)
	}
	m.drivers(ctx, d, &d.Back, d.p.env, n)
	return n, nil
}

// next is what an environment is after a run, before anything of it exists.
type next struct {
	doc   *domain.Document
	items []*Item
	fresh map[string]string
	ids   map[string]string // a copy: resource of then → its id there
	notes []envs.Note
}

// dataOnly keeps the settings of now and puts each new volume where the volume
// is that a resource mounts at the same place now.
func (d *draft) dataOnly(label string, items []*Item) (*domain.Document, []*Item) {
	swaps := map[string]string{}
	for _, it := range items {
		r := d.now.Document.Resources[it.Resource]
		if r == nil || r.Kind == domain.KindKV || it.Source == FromNone {
			continue
		}
		at := places(it.mounts(), r.Volumes, d.where(it.Resource))
		for i := range it.Copies { // choose left out those without a place
			c := &it.Copies[i]
			c.Place = at[c.Volume]
			swaps[c.Place] = c.New
		}
	}
	items = slices.DeleteFunc(items, func(it *Item) bool { return it.Source == FromNone })
	return onlyData(d.now.Document, swaps, label), items
}

// where says of what a resource mounted then which volume has that data now.
func (d *draft) where(id string) func(v domain.VolumeAttachment) string {
	return func(v domain.VolumeAttachment) string { return d.is.today(d.was, v.Volume, mount{id, v.MountPath}) }
}

// drivers refuses data that is on another volume driver than the one the
// deployment afterwards looks for it on: it would start empty.
func (m *Manager) drivers(ctx context.Context, d *draft, v *Verdict, env *domain.Environment, n *next) {
	for _, it := range n.items {
		id := it.Resource
		if to, ok := n.ids[id]; ok {
			id = to
		}
		if it.Kind == domain.KindKV || it.Source == FromNone || n.doc.Resources[id] == nil {
			continue
		}
		pl, err := m.Host.Where(ctx, env, n.doc, id)
		if err != nil {
			d.block(v, it.Resource, it.Name, "no_driver", "Kild can't tell where "+it.Name+"'s volumes will be: "+asProblem(err, "", "").Why, "Fix that, then look at the plan again.")
			continue
		}
		for i := range it.Copies {
			c := &it.Copies[i]
			if c.Named = pl.Named; c.empty() {
				continue
			}
			has := c.Driver
			if has == "" { // a restore makes its volume where the deployment it reads as had its own
				if x := d.deployment(it.Deployment); x != nil {
					if was, err := m.Host.Ran(ctx, x); err == nil {
						c.Driver, has = was.Driver, was.ID
					}
				}
			}
			if has == "" || has != pl.ID {
				d.block(v, it.Resource, it.Name, "other_driver", fmt.Sprintf("The data of %s from then is on %s, and its settings look for it on %s.", it.Name, first(has, "a driver that is gone"), pl.ID), "Set its container backend and volume driver back in its Settings, then look at the plan again.")
				break
			}
		}
	}
}

func (d *draft) deployment(id string) *domain.Deployment {
	for _, all := range []map[string]*domain.Deployment{d.served, d.today} {
		for _, x := range all {
			if x.ID == id {
				return x
			}
		}
	}
	for _, c := range d.picks {
		for _, x := range []*domain.Deployment{c.d, c.wrote} {
			if x != nil && x.ID == id {
				return x
			}
		}
	}
	return nil
}

// copied is the settings of a copy in an environment of its own. nil: only the
// data was asked for, which there is no copy of.
func (m *Manager) copied(ctx context.Context, d *draft, name string) (*next, error) {
	if d.What != Everything {
		d.block(&d.Copy, "", "", "only_everything", "A copy has the settings and the data of then.", "Ask for everything.")
		return nil, nil
	}
	n := &next{}
	doc, m2, notes := m.copyOf(d.then.Document, nil, name)
	n.doc, n.ids = doc, m2
	n.items, n.fresh = d.items(func(old string) string { return m2[old] })
	for _, it := range n.items {
		if it.Kind == domain.KindKV && len(it.Copies) > 0 {
			it.Copies[0].New = m2[it.Resource] // a new store keeps its keys under its own id
		}
	}
	n.items = slices.DeleteFunc(n.items, func(it *Item) bool { return m2[it.Resource] == "" })
	has := map[string]bool{} // what comes with data after all
	for _, it := range n.items {
		if it.Source != FromNone {
			has[m2[it.Resource]] = true
			for _, c := range it.Copies {
				has[c.New] = !c.empty()
			}
		}
	}
	for _, x := range notes {
		if x.Kind != envs.NoteEmpty || !has[x.ResourceID] {
			n.notes = append(n.notes, x)
		}
	}
	for _, x := range n.notes {
		if x.Kind != envs.NoteDomain && x.Kind != envs.NoteEmpty { // a new address is what a copy is for, and the rows say what is empty
			d.CopyNotes = append(d.CopyNotes, x.Detail)
		}
	}
	if anyFlows(doc) {
		d.CopyNotes = append(d.CopyNotes, "Its workflows wait until you let them go on, so that nothing is done twice.")
	}
	if err := doc.Validate(); err != nil {
		d.block(&d.Copy, "", "", "settings_do_not_fit", "The settings of then can't be copied: "+inWords(err, doc)+".", "Pick another moment.")
	}
	env := &domain.Environment{ProjectID: d.p.proj.ID, Name: name, Protected: d.p.env.Protected, Protection: d.p.env.Protection}
	m.drivers(ctx, d, &d.Copy, env, n)
	return n, nil
}
