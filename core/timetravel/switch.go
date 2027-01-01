package timetravel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// The switch. What a crash between two steps leaves:
//
//	stop    some services are paused. Going on pauses the rest.
//	point   everything is paused; the point may be half taken (points.go).
//	apply   one transaction: the settings, the key-value stores and the run's own
//	        step change together, or not at all.
//	start   some deployments are made, each in one transaction with the note of it.
//
// Until apply the way back is to start what was paused. After it, it is the
// same switch with the settings from before, whose volumes nobody touched since,
// and what was written meanwhile stays beside them for a while.

// when is the moment a run goes back to, for titles and messages of revisions.
func (r *run) when() string { return r.At.UTC().Format("2006-01-02 15:04:05") + " UTC" }

// Switch lets a run that is ready do what it prepared.
func (m *Manager) Switch(ctx context.Context, id string, onTx func(tx store.Tx, r *Run) error) (*Run, error) {
	r, err := m.begin(ctx, id, onTx)
	if err != nil {
		return nil, err
	}
	m.Wake()
	return &r.Run, nil
}

func (m *Manager) begin(ctx context.Context, id string, onTx func(tx store.Tx, r *Run) error) (*run, error) {
	r, err := m.load(ctx, m.Store, id)
	if err != nil {
		return nil, err
	}
	if r.State == Ready && r.Mode == ModeBack { // all that takes time, before anything is stopped
		if err := m.still(ctx, r); err != nil {
			return nil, err
		}
	}
	return m.change(ctx, id, func(tx store.Tx, r *run) error {
		switch r.State {
		case Ready:
		case Preparing:
			return problem("not_ready", "It is not ready to switch", "Some copies are still being made or checked.", "Wait until it says ready: kild environment travel show "+id, store.ErrConflict)
		default:
			return problem("too_late", "It can't switch any more", "It is "+r.State+".", "Start again: kild environment travel back", store.ErrConflict)
		}
		if r.Step = StepApply; r.Mode == ModeBack {
			head, err := tx.GetRevision(ctx, r.EnvironmentID, 0)
			if err != nil {
				return err
			}
			if head.Number != r.Work.Head {
				return stale(r, head.Number)
			}
			if err := m.Host.Busy(ctx, tx, r.EnvironmentID); err != nil {
				return err
			}
			if r.Work.Was, err = m.serving(ctx, tx, r.EnvironmentID, head.Document, keptBy(head.Document)); err != nil {
				return err
			}
			r.Step = StepStop
		}
		r.State = Switching
		if onTx != nil {
			return onTx(tx, &r.Run)
		}
		return nil
	})
}

func stale(r *run, head int64) *Problem {
	return problem("plan_stale", "The settings changed since this was prepared", fmt.Sprintf("It was made for revision %d, and the environment is at %d.", r.Work.Head, head),
		"End it and look at the plan again: kild environment travel stop "+r.ID, store.ErrConflict)
}

// still checks once more what the plan checked: the copies are there, on the
// driver that will be asked for them, and the settings fit.
func (m *Manager) still(ctx context.Context, r *run) error {
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return err
	}
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return err
	}
	if head.Number != r.Work.Head {
		return stale(r, head.Number)
	}
	doc, _, err := m.target(ctx, r, head)
	if err != nil {
		return err
	}
	for _, it := range r.Items {
		if it.Source == FromNone {
			continue
		}
		if _, err := m.check(ctx, r, &Item{Name: it.Name, Kind: it.Kind, Copies: it.Copies}); err != nil { // no database is started for it again
			return err
		}
		if it.Kind == domain.KindKV || doc.Resources[it.Resource] == nil {
			continue
		}
		pl, err := m.Host.Where(ctx, p.env, doc, it.Resource)
		if err != nil {
			return err
		}
		if pl.Lost != "" {
			return problem("machine_away", it.Name+" can't go back now", pl.Lost+".", "Bring that machine back, then switch. If it is gone for good, end this run and restore a backup of "+it.Name+" first.", store.ErrConflict)
		}
		for _, c := range it.Copies {
			if c.Driver != "" && c.Driver != pl.Driver {
				return problem("other_driver", it.Name+" would not find its data", "Its copy is on "+c.Driver+", and its settings look for it on "+pl.Driver+".", "End this run, set its volume driver back, and start again.", store.ErrConflict)
			}
		}
	}
	return m.Host.Fits(ctx, m.Store, p.env, head.Document, doc)
}

// target is the settings a run in place switches to, and those of the moment (nil for only the data).
func (m *Manager) target(ctx context.Context, r *run, now *domain.Revision) (next, then *domain.Document, err error) {
	if r.What == OnlyData {
		return onlyData(now.Document, r.swaps(), r.Work.Label), nil, nil
	}
	if then, err = m.settings(ctx, r); err != nil {
		return nil, nil, err
	}
	return goBack(then, now.Document, r.Work.Fresh, r.Work.Label, keptBy(now.Document)), then, nil
}

// settings are those of the moment, as they ran.
func (m *Manager) settings(ctx context.Context, r *run) (*domain.Document, error) {
	rev, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Revision)
	if err != nil {
		return nil, err
	}
	doc, _, err := m.asRan(ctx, rev, r.Work.Then)
	return doc, err
}

// keptBy says of a resource whether it stays as it is by one of docs.
func keptBy(docs ...*domain.Document) func(id string) bool {
	return func(id string) bool {
		return slices.ContainsFunc(docs, func(d *domain.Document) bool { return Keeps(d, id) })
	}
}

// kept is what a run leaves as it is. After its switch that is what was marked
// right before it, because the switch did not touch it, and what somebody
// marked since: they want what is there now.
func (m *Manager) kept(ctx context.Context, r *run, now *domain.Document) (func(id string) bool, error) {
	if r.Work.Before == 0 {
		return keptBy(now), nil
	}
	before, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
	if err != nil {
		return nil, err
	}
	return keptBy(before.Document, now), nil
}

// serving is what runs of an environment, or was paused, in the order it
// starts. What stays as it is is not touched, so it is not in there.
func (m *Manager) serving(ctx context.Context, st store.Ops, envID string, doc *domain.Document, kept func(id string) bool) ([]was, error) {
	by := map[string]*domain.Deployment{}
	for p := (store.Page{Limit: 1000}); ; {
		l, err := st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused}}, p)
		if err != nil {
			return nil, err
		}
		for _, d := range l.Items { // newest first
			if by[d.ResourceID] == nil {
				by[d.ResourceID] = d
			}
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	var out []was
	for _, id := range envs.StartOrder(doc) {
		if d := by[id]; d != nil && !kept(id) {
			out = append(out, was{Resource: id, Deployment: d.ID, Paused: d.State == domain.DeployPaused})
		}
	}
	return out, nil
}

func (m *Manager) switching(ctx context.Context, r *run) error {
	if r.Mode == ModeCopy {
		return m.opening(ctx, r)
	}
	var err error
	switch r.Step {
	case StepStop:
		if err = m.halt(ctx, r, Switching, StepPoint); err == nil {
			return nil
		}
	case StepPoint: // everything is stopped: this is the last thing anybody wrote
		m.lastPoint(ctx, r, BySwitch)
		if err = m.at("point"); err != nil {
			return err
		}
		_, err := m.step(ctx, r.ID, Switching, func(r *run) { r.Step = StepApply })
		return err
	case StepApply:
		if err = m.apply(ctx, r); err == nil {
			return m.at("applied")
		}
	case StepStart:
		if err = m.start(ctx, r); err == nil {
			return m.finish(ctx, r)
		}
	}
	return m.turn(ctx, r, err)
}

// turn has a run go back because of err. A server that stops is no reason: it goes on when it is back.
func (m *Manager) turn(ctx context.Context, r *run, err error) error {
	if ctx.Err() != nil || errors.Is(err, errCrash) || errors.Is(err, errGivenUp) {
		return err
	}
	m.Logger.Warn("a switch goes back", "run", r.ID, "step", r.Step, "err", err)
	x := asProblem(err, "switch_failed", r.IntoName+" could not go back to that moment")
	_, serr := m.step(ctx, r.ID, Switching, func(r *run) {
		if i := slices.IndexFunc(r.Services, func(s *Service) bool { return s.State == "failed" }); i >= 0 { // the way back gives it another deployment
			s := *r.Services[i]
			r.NotStarted = &s
		}
		r.State, r.Error, r.Work.Made = Undoing, x, nil
		if r.Step = StepStop; r.Work.After == 0 { // nothing was changed yet
			r.Step = StepStart
		}
	})
	return serr
}

// halt stops what runs, what depends on others first, and goes to the next step.
// On a way back that nobody asked for, what can't be stopped does not keep the
// rest down: what it still writes to is out of use after it.
func (m *Manager) halt(ctx context.Context, r *run, state, next string) error {
	alone := state == Undoing && !r.Work.ByHand
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return err
	}
	if err := m.Host.PauseRuns(ctx, r.EnvironmentID); err != nil {
		if !alone {
			return problem("workflows_not_paused", "The workflows could not be paused", strings.TrimSuffix(plain(err).Error(), ".")+".", `Start again in a moment. If it happens again, pause them yourself first: kild workflows pause-environment --env "`+r.IntoName+`"`, err)
		}
		m.Logger.Warn("the way back goes on without pausing the workflows", "run", r.ID, "err", err)
	}
	kept, err := m.kept(ctx, r, head.Document)
	if err != nil {
		return err
	}
	if _, err := m.step(ctx, r.ID, state, func(r *run) {
		if r.DownFrom == nil {
			now := m.now()
			r.DownFrom = &now
		}
	}); err != nil {
		return err
	}
	list := envs.StartOrder(head.Document)
	slices.Reverse(list)
	for _, id := range list {
		if kept(id) {
			continue
		}
		if err := m.at("stop " + head.Document.Resources[id].Name); err != nil {
			return err
		}
		late := m.stop(ctx, r, head.Document, id, false)
		if late != nil && (!alone || ctx.Err() != nil) {
			return late
		}
		if _, err := m.step(ctx, r.ID, state, func(r *run) {
			if late != nil {
				r.Work.Late, r.Notes = appendOnce(r.Work.Late, id), appendOnce(r.Notes, goesOn(late).Error())
				return
			}
			s := r.service(id)
			s.Name, s.State = head.Document.Resources[id].Name, "stopped"
		}); err != nil {
			return err
		}
	}
	if err := m.at("stopped"); err != nil {
		return err
	}
	_, err = m.step(ctx, r.ID, state, func(r *run) { r.Step = next })
	return err
}

// stop is the host's Stop with a limit: what never ends must not keep the rest
// down. A machine that does not answer may still run something: nothing switches
// under that, but the way back goes on, because what runs there has only data
// that is out of use after it.
func (m *Manager) stop(ctx context.Context, r *run, doc *domain.Document, id string, forGood bool) error {
	limit, name, fix := setStop.Get(m.Config, config.Instance), doc.Resources[id].Name, "Stop it yourself, then start again."
	sub, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var silent error
	for {
		err := m.Host.Stop(sub, r.EnvironmentID, id, forGood)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if silent != nil && sub.Err() != nil {
			err = silent // the time ran out in the middle of asking again: this is still why
		}
		if errors.Is(err, ErrSilent) {
			silent = err
			if r.State == Undoing {
				m.Logger.Warn("the way back goes on without a machine", "run", r.ID, "resource", id, "err", err)
				return nil
			}
			if sleep(sub, setPoll.Get(m.Config, config.Instance)) {
				continue
			}
			fix = "Bring that machine back, or remove it under Settings, Machines, then start again."
		}
		why := strings.TrimSuffix(plain(err).Error(), ".") + "."
		if sub.Err() != nil {
			why = fmt.Sprintf("It did not end within %s (timetravel.stop.timeout): %s", Length(limit), why)
		}
		return problem("not_stopped", name+" could not be stopped", why, fix, err)
	}
}

// sleep is false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// lastPoint keeps the last moment before a switch or an undo as a point. The
// volumes stay for a while anyway, so one that fails stops nothing.
func (m *Manager) lastPoint(ctx context.Context, r *run, reason string) {
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return
	}
	list, err := m.Points(ctx, r.EnvironmentID)
	if err != nil || slices.ContainsFunc(list, func(p *Point) bool { // the server died right after it
		return p.Run == r.ID && p.Reason == reason && p.State == PointDone && r.DownFrom != nil && !p.At.Before(*r.DownFrom)
	}) {
		return
	}
	if _, err := m.take(ctx, p, Point{Reason: reason, Run: r.ID, By: first(r.UndoneBy, r.By)}); err != nil && ctx.Err() == nil {
		m.Logger.Info("no point right before the switch", "run", r.ID, "reason", reason, "err", err)
	}
}

// apply is the switch itself: one transaction, and nothing outside it.
func (m *Manager) apply(ctx context.Context, r *run) error {
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return err
	}
	if head.Number != r.Work.Head {
		return stale(r, head.Number)
	}
	doc, then, err := m.target(ctx, r, head)
	if err != nil {
		return err
	}
	for _, id := range envs.StartOrder(head.Document) { // once more: Kild may have been down for hours since
		if !Keeps(head.Document, id) {
			if err := m.stop(ctx, r, head.Document, id, false); err != nil {
				return err
			}
		}
	}
	unused, loose, err := m.unused(ctx, r, head.Document, doc, then)
	if err != nil {
		return err
	}
	runs, err := all[run](ctx, m.Store, KindRun, r.EnvironmentID)
	if err != nil {
		return err
	}
	was, is, err := layouts(ctx, m.Store, r.EnvironmentID, runs, r.Work.Revision, head.Number, head.Document)
	if err != nil {
		return err
	}
	if then != nil {
		was.change(then, r.Work.Revision) // as they ran
	}
	kept := func(id string) bool { // as goBack does it
		return Keeps(head.Document, id) || head.Document.Resources[id] == nil && then != nil && stays(then, id)
	}
	var records []kvs.Record
	for _, it := range r.Items {
		if it.Kind != domain.KindKV || len(it.Copies) == 0 {
			continue
		}
		rec, err := m.record(ctx, r, doc, it)
		if err != nil {
			return err
		}
		records = append(records, *rec)
	}
	if err := m.at("apply"); err != nil {
		return err
	}
	return m.commit(ctx, r, Switching, doc, head.Number, "Went back to "+r.when(), records, func(tx store.Tx, r *run, rev int64, before map[string]*kvs.Record) error {
		for _, it := range r.Items {
			if err := m.carry(ctx, tx, r, it, head.Document.Resources[it.Resource], was, is); err != nil {
				return err
			}
		}
		r.Step, r.Work.Before, r.Work.After, r.Work.Stores, r.Work.Made = StepStart, head.Number, rev, before, nil
		r.Work.Old, r.Work.Loose, r.Work.Data = slices.Clone(unused), loose, r.lay(was, is, then, head.Document, doc, kept, rev)
		for _, rec := range before { // where the keys from before are
			if rec != nil {
				r.Work.Old = append(r.Work.Old, old{Store: rec.StoreID()})
			}
		}
		order := envs.StartOrder(doc)
		for _, s := range r.Services {
			if doc.Resources[s.Resource] == nil {
				s.State = "gone"
			} else if !slices.Contains(order, s.Resource) {
				s.State = "waiting"
			}
		}
		return nil
	})
}

// carry gives the new volumes of a resource the backup schedules of the ones
// whose places they take. Those keep theirs, for the undo.
func (m *Manager) carry(ctx context.Context, tx store.Tx, r *run, it *Item, now *domain.Resource, was, is layout) error {
	if it.Kind == domain.KindKV {
		return nil
	}
	at := map[string]string{}
	if now != nil {
		at = places(it.mounts(), now.Volumes, func(v domain.VolumeAttachment) string {
			return is.today(was, v.Volume, mount{it.Resource, v.MountPath})
		})
	}
	for _, c := range it.Copies {
		if err := backup.CarryPolicy(ctx, tx, r.EnvironmentID, first(c.Place, at[c.Volume], c.Volume), c.New); err != nil {
			return err
		}
	}
	return nil
}

// mounts are the volumes a resource had then.
func (it *Item) mounts() []domain.VolumeAttachment {
	out := make([]domain.VolumeAttachment, len(it.Copies))
	for i, c := range it.Copies {
		out[i] = domain.VolumeAttachment{Volume: c.Volume, MountPath: c.MountPath}
	}
	return out
}

// record is a key-value resource's record with the keys of a copy.
func (m *Manager) record(ctx context.Context, r *run, doc *domain.Document, it *Item) (*kvs.Record, error) {
	rec, err := m.Stores.Record(ctx, it.Resource)
	if errors.Is(err, store.ErrNotFound) {
		rec, err = &kvs.Record{ResourceID: it.Resource, EnvironmentID: r.EnvironmentID, ProjectID: r.ProjectID, CreatedAt: m.now()}, nil
	}
	if err != nil {
		return nil, err
	}
	next := *rec
	next.Name, next.DeletedAt, next.Data, next.Settings = doc.Resources[it.Resource].Name, nil, it.Copies[0].New, nil // its limits are read from doc again
	next.Instance, _ = m.Stores.BuiltInFor(r.ProjectID, r.EnvironmentID, doc, doc.Resources[it.Resource])
	return &next, nil
}

// commit writes doc as the next settings together with the records of the
// key-value stores and what note writes down in the run.
func (m *Manager) commit(ctx context.Context, r *run, state string, doc *domain.Document, head int64, message string, records []kvs.Record, note func(tx store.Tx, r *run, rev int64, before map[string]*kvs.Record) error) error {
	defer m.Stores.Lock(r.EnvironmentID)()
	before := map[string]*kvs.Record{}
	err := m.Host.Commit(ctx, Commit{EnvironmentID: r.EnvironmentID, By: r.By, Message: message,
		Edit: func(now *domain.Revision) (*domain.Document, error) {
			if now.Number != head {
				return nil, stale(r, now.Number)
			}
			return doc, nil
		},
		After: func(tx store.Tx, rev int64) error {
			cur, err := m.load(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			if cur.State != state || cur.Step != StepApply {
				return errGivenUp
			}
			for _, rec := range records {
				was, err := m.Stores.Exchange(ctx, tx, rec)
				if err != nil {
					return err
				}
				before[rec.ResourceID] = was
			}
			if err := note(tx, cur, rev, before); err != nil {
				return err
			}
			return m.saveRun(ctx, tx, cur)
		}})
	if err != nil {
		if cur, lerr := m.load(ctx, m.Store, r.ID); lerr != nil || cur.State != state || cur.Step != StepStart {
			return err
		} // else it went through, and only the answer was lost
	}
	for _, rec := range records {
		m.Stores.Exchanged(before[rec.ResourceID], rec)
	}
	return nil
}

// unused are the volumes that something mounts now and nothing mounts in next,
// and where each has its data. One that nothing mounted then either was part of
// the project without being used, and stays that: it is loose, and only leaves
// its size group.
func (m *Manager) unused(ctx context.Context, r *run, now, next, then *domain.Document) (out, loose []old, err error) {
	for _, id := range sortedIDs(now) {
		stays := spare(then, id)
		if now.Resources[id].Kind != domain.KindVolume || !mounted(now, id) || mounted(next, id) || stays && now.Resources[id].VolumeGroup == "" {
			continue
		}
		o, err := m.oldOf(ctx, r, now, id)
		if err != nil {
			return nil, nil, err
		}
		if stays {
			loose = append(loose, o)
		} else {
			out = append(out, o)
		}
	}
	return out, loose, nil
}

// oldOf says where a volume of doc has its data: with the deployment that ran on
// it, whatever the settings say by now.
func (m *Manager) oldOf(ctx context.Context, r *run, doc *domain.Document, volume string) (old, error) {
	o := old{Volume: volume}
	owner := ownerOf(doc, volume)
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return o, err
	}
	var pl Place
	if i := slices.IndexFunc(r.Work.Was, func(w was) bool { return w.Resource == owner }); i >= 0 && r.Work.After == 0 {
		d, err := m.Store.GetDeployment(ctx, r.Work.Was[i].Deployment)
		if err != nil {
			return o, err
		}
		pl, err = m.Host.Ran(ctx, d)
		if err != nil {
			return o, err
		}
	} else if pl, err = m.Host.Where(ctx, p.env, doc, owner); err != nil {
		return o, err
	}
	if o.Named = pl.Named; o.Named {
		return o, nil
	}
	v, err := m.volume(ctx, pl.Driver, r.EnvironmentID, volume)
	if err == nil && v != nil { // else nothing ever ran on it
		o.Driver = pl.Driver
	}
	return o, err
}

// volume is what a driver says of a volume of an environment. nil: there is none.
func (m *Manager) volume(ctx context.Context, driver, envID, volume string) (*volumev1.Volume, error) {
	v, err := m.Host.Volumes(driver)
	if err != nil {
		return nil, err
	}
	res, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: deploy.VolumeKey(envID, volume)}))
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		return nil, nil
	case err != nil:
		return nil, plain(err)
	}
	return cmp.Or(res.Msg.GetVolume(), &volumev1.Volume{}), nil
}

// start starts everything again, one after the other, what others need first.
func (m *Manager) start(ctx context.Context, r *run) error {
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return err
	}
	if err := m.at("start"); err != nil {
		return err
	}
	if err := m.Host.PauseRuns(ctx, r.EnvironmentID); err != nil { // the settings of then may be the first that have workflows
		m.Logger.Warn("workflows may begin before all of the environment runs", "run", r.ID, "err", err)
	}
	later, err := m.ungroup(ctx, r, head.Document)
	if err != nil {
		return err
	}
	if later {
		if r, err = m.grouped(ctx, r); err != nil {
			return err
		}
	}
	kept, err := m.kept(ctx, r, head.Document)
	if err != nil {
		return err
	}
	for _, id := range envs.StartOrder(head.Document) {
		if kept(id) {
			continue
		}
		d, wait, err := m.next(ctx, r, id)
		if err != nil {
			return err
		}
		if d == nil && wait == "" && r.What == Everything { // it did not run then: what is paused has the data from before
			if err := m.stop(ctx, r, head.Document, id, true); err != nil {
				return err
			}
			continue
		}
		if err := m.run(ctx, r, Switching, id, head.Document.Resources[id].Name, d, wait); err != nil {
			return err
		}
	}
	return nil
}

// ungroup takes what a switch took out of use out of its size group at the
// driver too: it would fill the group for what starts now. Each machine has its
// own part of a group, so one that does not answer keeps nobody waiting: later
// says that it is left for loosen.
func (m *Manager) ungroup(ctx context.Context, r *run, doc *domain.Document) (later bool, err error) {
	for _, o := range slices.Concat(r.Work.Old, r.Work.Loose) {
		if x := doc.Resources[o.Volume]; o.Driver == "" || x != nil && x.VolumeGroup != "" { // somebody put it into one since
			continue
		}
		key := deploy.VolumeKey(r.EnvironmentID, o.Volume)
		v, failed := m.Host.Volumes(o.Driver)
		if failed == nil {
			var res *connect.Response[volumev1.GetResponse]
			if res, failed = v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: key})); failed == nil && res.Msg.GetVolume().GetGroupId() != "" {
				_, failed = v.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: key, SizeBytes: sizeOf(doc.Resources[o.Volume])}))
			}
		}
		switch {
		case ctx.Err() != nil:
			return later, ctx.Err()
		case failed == nil, isGone(failed):
		case isAway(failed):
			later = true
		default: // the others leave all the same
			err = problem("size_group", "A volume could not leave its size group", plain(failed).Error()+".", "Look at its volume driver under Settings, Components, then start again.", failed)
		}
	}
	return later, err
}

// grouped notes that something is still in a size group it should have left.
func (m *Manager) grouped(ctx context.Context, r *run) (*run, error) {
	if r.Work.Grouped != nil {
		return r, nil
	}
	now := m.now()
	return m.step(ctx, r.ID, r.State, func(r *run) { r.Work.Grouped = &now })
}

// next is what a resource runs after a run in place. nil and "": nothing. wait
// is a deployment that only has to go on.
func (m *Manager) next(ctx context.Context, r *run, id string) (d *Deploy, wait string, err error) {
	title := "Went back to " + r.when()
	if r.What == OnlyData {
		i := slices.IndexFunc(r.Work.Was, func(w was) bool { return w.Resource == id })
		if i < 0 {
			return nil, "", nil
		}
		w, it := r.Work.Was[i], r.item(id)
		if it == nil || !slices.ContainsFunc(it.Copies, func(c Copy) bool { return c.Place != "" }) { // it has the volumes it had
			if w.Paused {
				return nil, "", nil
			}
			return nil, w.Deployment, nil
		}
		x, err := m.Store.GetDeployment(ctx, w.Deployment)
		return &Deploy{EnvironmentID: r.EnvironmentID, ResourceID: id, Reuse: x, Hold: w.Paused, Let: true, By: r.By, Title: title}, "", err
	}
	t := r.Work.Then[id]
	if t.idle() {
		return nil, "", nil
	}
	x, err := m.Store.GetDeployment(ctx, t.Deployment)
	if err != nil {
		return nil, "", err
	}
	d = &Deploy{EnvironmentID: r.EnvironmentID, ResourceID: id, Reuse: x, Hold: t.Paused, Let: true, By: r.By, Title: title}
	if t.Image == ImageBuild {
		d.Reuse, d.Build = nil, x
	}
	return d, "", nil
}

// run makes one deployment, unless this switch made it already, and waits until it serves.
func (m *Manager) run(ctx context.Context, r *run, state, id, name string, d *Deploy, wait string) error {
	if d == nil && wait == "" {
		return nil
	}
	hold := false
	if d != nil {
		hold = d.Hold
		cur, err := m.load(ctx, m.Store, r.ID)
		if err != nil {
			return err
		}
		if wait = cur.Work.Made[id]; wait == "" {
			if err := m.Host.Deploy(ctx, *d, func(tx store.Tx, dep string) error {
				cur, err := m.load(ctx, tx, r.ID)
				if err != nil {
					return err
				}
				if cur.State != state {
					return errGivenUp
				}
				if cur.Work.Made == nil {
					cur.Work.Made = map[string]string{}
				}
				s := cur.service(id)
				cur.Work.Made[id], s.Name, s.State, s.Deployment, s.Message = dep, name, "starting", dep, ""
				wait = dep
				return m.saveRun(ctx, tx, cur)
			}); err != nil {
				return err
			}
			if err := m.at("deployed " + name); err != nil {
				return err
			}
		}
	}
	set := func(to, msg string) error {
		_, err := m.step(ctx, r.ID, state, func(r *run) {
			s := r.service(id)
			s.Name, s.State, s.Deployment, s.Message = name, to, wait, msg
		})
		return err
	}
	limit, told := setWait.Get(m.Config, config.Instance), ""
	end := m.now().Add(limit)
	for {
		err := m.Host.Start(ctx, d.env(r), id, wait, hold)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			break
		}
		why := plain(err).Error()
		for _, x := range []error{ErrNotStarted, ErrWaiting} {
			why = strings.TrimPrefix(why, x.Error()+": ")
		}
		waits := errors.Is(err, ErrWaiting)
		why = strings.TrimSuffix(why, ".") + "."
		switch {
		case !waits:
			then := "start again."
			if r.Mode == ModeCopy { // that stays
				then = "deploy it there."
			}
			return errors.Join(problem("not_started", name+" did not start", why, "Its deployment's logs say more. Then "+then, err), set("failed", why))
		case r.Mode == ModeCopy: // nobody is without it meanwhile
			return errors.Join(problem("waits", name+" does not run yet", why, "It starts by itself after that.", err), set("waiting", why))
		case !m.now().Before(end):
			return errors.Join(problem("not_started", name+" did not start", "It still waited after "+Length(limit)+" (timetravel.wait.timeout): "+why, "Do what it waits for, then start again.", err), set("failed", why))
		}
		if why != told {
			if err := set("waiting", why); err != nil {
				return err
			}
			told = why
		}
		if !sleep(ctx, setPoll.Get(m.Config, config.Instance)) {
			return ctx.Err()
		}
	}
	if hold {
		return set("paused", "")
	}
	if err := set("running", ""); err != nil {
		return err
	}
	return m.at("started " + name)
}

func (d *Deploy) env(r *run) string {
	if d == nil {
		return r.Into
	}
	return d.EnvironmentID
}

// finish ends a run whose environment runs again.
func (m *Manager) finish(ctx context.Context, r *run) error {
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return err
	}
	var held error // it is no reason to go back: clean tries again
	if r.Mode == ModeBack {
		if held = m.Host.ResumeRuns(ctx, r.EnvironmentID); ctx.Err() != nil {
			return ctx.Err()
		}
	}
	until := m.now().Add(SetUndoKeep.Get(m.Config, p.chain))
	earlier := until // an older run can only be undone after this one, so this one can be for as long
	if r.Mode == ModeBack {
		runs, err := all[run](ctx, m.Store, KindRun, r.EnvironmentID)
		if err != nil {
			return err
		}
		for _, x := range runs {
			if x.ID != r.ID && x.undoable(m.now()) {
				earlier = maxTime(earlier, *x.UndoUntil)
			}
		}
	}
	was := r.State
	var left, drops []string // as it is, by an undo
	if was == Undoing && r.Work.ByHand && !r.Work.GaveUp {
		before, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
		if err != nil {
			return err
		}
		head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
		if err != nil {
			return err
		}
		for _, id := range markedSince(before.Document, head.Document) {
			name := head.Document.Resources[id].Name
			if left = append(left, name); r.hadOther(before.Document, id) {
				drops = append(drops, name)
			}
		}
	}
	r, err = m.step(ctx, r.ID, was, func(r *run) {
		now, done := m.now(), r.DoneAt
		r.Step, r.DoneAt = "", &now
		if held != nil {
			r.Work.Held, r.Notes = true, append(r.Notes, runsHeld+strings.TrimSuffix(plain(held).Error(), ".")+`. Kild tries again. To let them go on now: kild workflows resume-environment --force --env "`+r.IntoName+`"`)
		}
		if r.Mode == ModeBack {
			if r.DownTo = &now; r.DownFrom != nil {
				r.Work.Downs = append(r.Work.Downs, [2]time.Time{*r.DownFrom, now})
			}
		}
		switch {
		case was == Switching:
			if r.State = Done; r.Mode == ModeBack {
				r.UndoUntil = &earlier
			}
		case r.Work.GaveUp: // it is what it was before somebody asked for the undo
			r.State, r.UndoUntil, r.UndoneBy, r.DoneAt = Done, &earlier, "", done
			w := cmp.Or(r.Work.Went, &went{})
			for _, x := range r.Work.Ran { // what the switch made and is made again since is still of the switch
				if again := r.Work.Made[x.Resource]; again != "" && w.Made[x.Resource] == x.Deployment {
					w.Made[x.Resource] = again
				}
			}
			r.DownFrom, r.DownTo, r.Work.Made = w.From, w.To, w.Made
			r.Work.ByHand, r.Work.GaveUp, r.Work.Ran, r.Work.Went = false, false, nil, nil
		case r.Work.ByHand:
			if r.State, r.KeptUntil = Undone, &until; len(left) > 0 {
				note := "Marked since, so left as it is: " + strings.Join(left, ", ") + "."
				if len(drops) > 0 {
					note += " What " + strings.Join(drops, ", ") + " had before is deleted with the rest."
				}
				r.Notes = append(r.Notes, note)
			}
		default:
			if r.State = Failed; r.Work.After != 0 {
				r.KeptUntil = &until
			}
		}
	})
	if err == nil {
		m.tell(ctx, r)
	}
	return err
}

// ---- a copy ----

// opening makes the environment of a copy, with its data already in place, and
// starts it. What does not start there is said, and the rest goes on.
func (m *Manager) opening(ctx context.Context, r *run) error {
	then, err := m.settings(ctx, r)
	if err != nil {
		return err
	}
	if r.Step == StepApply {
		src, err := m.Store.GetEnvironment(ctx, r.EnvironmentID)
		if err != nil {
			return err
		}
		if err := m.at("open"); err != nil {
			return err
		}
		name := r.IntoName
		for i := 2; ; i++ {
			doc, _, _ := m.copyOf(then, r.Work.IDs, name)
			e := &domain.Environment{ID: r.Into, ProjectID: r.ProjectID, Name: name, Protected: src.Protected, Protection: src.Protection}
			err = m.Host.Open(ctx, e, doc, r.Work.IDs, r.By, "A copy of "+src.Name+" as of "+r.when(), func(tx store.Tx) error {
				cur, err := m.load(ctx, tx, r.ID)
				if err != nil {
					return err
				}
				if cur.State != Switching || cur.Step != StepApply {
					return errGivenUp
				}
				cur.Step, cur.IntoName = StepStart, name
				if err := deploy.CopyOwnCaches(ctx, tx, r.EnvironmentID, r.Into, r.Work.IDs); err != nil { // D481
					return err
				}
				return m.saveRun(ctx, tx, cur)
			})
			if !errors.Is(err, store.ErrConflict) || i > 20 {
				break
			}
			name = fmt.Sprintf("%s %d", r.IntoName, i) // somebody took the name while the copies were made
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, errGivenUp) {
				return err
			}
			if cur, lerr := m.load(ctx, m.Store, r.ID); lerr != nil || cur.Step == StepStart { // it is open, and only the answer was lost
				return lerr
			}
			return m.fail(ctx, r, asProblem(err, "not_opened", "The copy could not be opened"))
		}
		return m.at("opened")
	}
	doc, err := m.Store.GetRevision(ctx, r.Into, 0)
	if errors.Is(err, store.ErrNotFound) {
		return m.fail(ctx, r, problem("environment_gone", "The copy was deleted", "Somebody deleted the environment while it started.", "Start again if you still need it.", nil))
	}
	if err != nil {
		return err
	}
	if len(r.Work.Made) == 0 && anyFlows(doc.Document) { // before anything starts that would do a second time what the original does
		if err := m.Host.HoldRuns(ctx, r.Into); err != nil {
			if _, serr := m.step(ctx, r.ID, Switching, func(r *run) {
				r.Notes = appendOnce(r.Notes, "It waits: its workflows could not be paused, and must not run here by themselves. "+strings.TrimSuffix(plain(err).Error(), ".")+".")
			}); serr != nil {
				return serr
			}
			return err
		}
		if r, err = m.step(ctx, r.ID, Switching, func(r *run) {
			r.Notes = appendOnce(r.Notes, `Its workflows wait until you let them go on: kild workflows resume-environment --env "`+r.IntoName+`"`)
		}); err != nil {
			return err
		}
	}
	from := map[string]string{}
	for a, b := range r.Work.IDs {
		from[b] = a
	}
	for _, id := range envs.StartOrder(doc.Document) {
		res, t := doc.Document.Resources[id], r.Work.Then[from[id]]
		if t.idle() || t.Image == ImageGone {
			continue
		}
		x, err := m.Store.GetDeployment(ctx, t.Deployment)
		if err != nil {
			return err
		}
		d := &Deploy{EnvironmentID: r.Into, ResourceID: id, Reuse: x, Hold: t.Paused || scheduled(res), By: r.By, Title: "A copy as of " + r.when()}
		switch old := then.Resources[from[id]]; {
		case old != nil && old.HA != nil: // a group's image runs a group
			d.Reuse = nil
		case t.Image == ImageBuild:
			d.Reuse, d.Build = nil, x
		}
		if err := m.run(ctx, r, Switching, id, res.Name, d, ""); err != nil {
			if ctx.Err() != nil || errors.Is(err, errCrash) || errors.Is(err, errGivenUp) {
				return err
			}
			if _, err := m.step(ctx, r.ID, Switching, func(r *run) { r.Notes = appendOnce(r.Notes, asProblem(err, "", "").Error()) }); err != nil {
				return err
			}
		}
	}
	return m.finish(ctx, r)
}

// copyOf is the settings of then as an environment of its own has them.
func (m *Manager) copyOf(then *domain.Document, ids map[string]string, name string) (*domain.Document, map[string]string, []envs.Note) {
	keyed, all := envs.Rekey(then, func(old string, r *domain.Resource) string { return first(ids[old], envs.FreshIDs(old, r)) })
	doc, notes := envs.Copy(keyed, envs.CopyOptions{DomainSuffix: name, NotHost: config.PublicHost(m.Config)})
	return doc, all, notes
}

// ---- undo ----

// Since is what an undo takes back besides the run: what was changed after it.
type Since struct {
	Revisions  int      `json:"revisions" doc:"Changes of settings since."`
	Resources  []string `json:"resources" nullable:"false" doc:"What was changed or deployed since, by name."`
	Added      []string `json:"added" nullable:"false" doc:"What was added since, by name. An undo removes it. Its volumes stay, and nothing uses them."`
	Stays      []string `json:"stays" nullable:"false" doc:"What an undo leaves as it is, by name: somebody marked it since (config.timeTravel)."`
	Drops      []string `json:"drops" nullable:"false" doc:"What of that had other data before the environment went back. It is deleted when undoKeepMs is over."`
	UndoKeepMs int64    `json:"undoKeepMs" doc:"How long what was written since stays after an undo, in volumes beside the rest."`
	Problem    *Problem `json:"problem" doc:"Why it can't be undone now, and how to fix that."`
}

// Newer says what was done in an environment since a run went back, and
// whether that run can be undone.
func (m *Manager) Newer(ctx context.Context, id string) (*Since, error) {
	r, err := m.load(ctx, m.Store, id)
	if err != nil {
		return nil, err
	}
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return nil, err
	}
	out := &Since{Resources: []string{}, Added: []string{}, Stays: []string{}, Drops: []string{}, UndoKeepMs: SetUndoKeep.Get(m.Config, p.chain).Milliseconds()}
	if err = m.canUndo(ctx, m.Store, r); err == nil {
		_, err = m.undoFits(ctx, r, false)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		out.Problem = asProblem(err, "undo_unknown", "Kild can't tell whether it can be undone")
	}
	if r.Work.After == 0 {
		return out, nil
	}
	then, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.After)
	if err != nil {
		return nil, err
	}
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return nil, err
	}
	before, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
	if err != nil {
		return nil, err
	}
	kept := keptBy(before.Document, head.Document)
	added := func(id string) bool { // what was there before comes back as it was then
		return then.Document.Resources[id] == nil && before.Document.Resources[id] == nil && head.Document.Resources[id] != nil
	}
	out.Revisions = int(head.Number - then.Number)
	named := map[string]bool{}
	for _, x := range domain.Diff(then.Document, head.Document).Resources {
		if !kept(x.ID) && !added(x.ID) {
			named[x.Name] = true
		}
	}
	list, err := m.serving(ctx, m.Store, r.EnvironmentID, head.Document, kept)
	if err != nil {
		return nil, err
	}
	for _, w := range list {
		if !added(w.Resource) && w.Deployment != r.Work.Made[w.Resource] && !slices.ContainsFunc(r.Work.Was, func(b was) bool { return b.Deployment == w.Deployment }) {
			named[head.Document.Resources[w.Resource].Name] = true
		}
	}
	out.Resources = append(out.Resources, slices.Sorted(maps.Keys(named))...)
	for _, id := range markedSince(before.Document, head.Document) {
		name := head.Document.Resources[id].Name
		if out.Stays = append(out.Stays, name); r.hadOther(before.Document, id) {
			out.Drops = append(out.Drops, name)
		}
	}
	for _, id := range sortedIDs(head.Document) {
		if x := head.Document.Resources[id]; added(id) && !kept(id) && x.Kind != domain.KindVolume && !isPart(x) {
			out.Added = append(out.Added, x.Name)
		}
	}
	return out, nil
}

// isPart says that a group is made of it, which goes and stays with its
// database and is not named beside it.
func isPart(x *domain.Resource) bool { return x.HA != nil && x.HA.Of != "" }

// markedSince is what somebody marked after a run went back. An undo leaves it
// as it is.
func markedSince(before, now *domain.Document) (ids []string) {
	for _, id := range sortedIDs(now) {
		if stays(now, id) && !stays(before, id) && !isPart(now.Resources[id]) {
			ids = append(ids, id)
		}
	}
	return ids
}

// hadOther says that a run took data of a resource out of use.
func (r *run) hadOther(before *domain.Document, id string) bool {
	x := before.Resources[id]
	return r.Work.Stores[id] != nil || x != nil && slices.ContainsFunc(x.Volumes, func(v domain.VolumeAttachment) bool {
		return slices.ContainsFunc(r.Work.Old, func(o old) bool { return o.Volume == v.Volume })
	})
}

// Undo takes a run back: the settings and the data from right before it. What
// was written since stays as volumes beside it, for as long as an undo can be.
func (m *Manager) Undo(ctx context.Context, id, by string, onTx func(tx store.Tx, r *Run) error) (*Run, error) {
	r, err := m.load(ctx, m.Store, id)
	if err != nil {
		return nil, err
	}
	if err := m.canUndo(ctx, m.Store, r); err != nil {
		return nil, err
	}
	head, err := m.undoFits(ctx, r, true)
	if err != nil {
		return nil, err
	}
	r, err = m.change(ctx, id, func(tx store.Tx, r *run) error {
		if err := m.canUndo(ctx, tx, r); err != nil {
			return err
		}
		if x, err := m.Open(ctx, tx, r.EnvironmentID); err != nil {
			return err
		} else if x != nil {
			return running(r.IntoName, x)
		}
		if err := m.Host.Busy(ctx, tx, r.EnvironmentID); err != nil {
			return err
		}
		e, err := tx.GetEnvironment(ctx, r.EnvironmentID)
		if err != nil {
			return err
		}
		r.IntoName = e.Name // it may have been renamed since, and the news of the undo names it
		now, err := tx.GetRevision(ctx, r.EnvironmentID, 0)
		if err != nil {
			return err
		}
		if now.Number != head {
			return problem("settings_changed", "The settings changed just now", "Somebody changed them while Kild looked whether it can be undone.", "Undo it again.", store.ErrConflict)
		}
		before, err := tx.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
		if err != nil {
			return err
		}
		kept := keptBy(before.Document, now.Document)
		if r.Work.Ran, err = m.serving(ctx, tx, r.EnvironmentID, now.Document, kept); err != nil {
			return err
		}
		r.Work.Went, r.Work.Told = &went{r.DownFrom, r.DownTo, r.Work.Made}, false
		r.State, r.Step, r.UndoneBy, r.DownFrom, r.DownTo, r.UndoUntil, r.Error = Undoing, StepStop, by, nil, nil, nil, nil
		r.Work.ByHand, r.Work.Made = true, nil
		for _, s := range r.Services {
			if !kept(s.Resource) {
				s.State, s.Message, s.Deployment = "waiting", "", ""
			}
		}
		if onTx != nil {
			return onTx(tx, &r.Run)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.Wake()
	return &r.Run, nil
}

func (m *Manager) canUndo(ctx context.Context, st store.Ops, r *run) error {
	switch {
	case r.Mode != ModeBack:
		return problem("nothing_to_undo", "A copy has no undo", "It changed nothing in the environment it was made of.", "Delete the copy if you don't need it.", store.ErrConflict)
	case r.State != Done:
		return problem("nothing_to_undo", "There is nothing to undo", "That run is "+r.State+".", "See the runs: kild environment travel list", store.ErrConflict)
	case !r.undoable(m.now()):
		return problem("undo_over", "The undo is over", "It was possible until "+r.UndoUntil.UTC().Format(time.RFC3339)+". The data from before is deleted after that.", "Go back to a point from before instead: kild environment travel list", store.ErrConflict)
	}
	runs, err := all[run](ctx, st, KindRun, r.EnvironmentID)
	if err != nil {
		return err
	}
	for _, x := range runs {
		if x.ID != r.ID && x.Mode == ModeBack && x.State == Done && x.CreatedAt.After(r.CreatedAt) {
			return problem("undo_newer_first", "A newer run comes first", "The environment went back once more after that, to "+x.At.UTC().Format(time.RFC3339)+".", "Undo that one first: kild environment travel undo "+x.ID, store.ErrConflict)
		}
	}
	return nil
}

// before is the settings after an undo, and what it leaves as it is.
func (m *Manager) before(ctx context.Context, r *run, head *domain.Document) (next *domain.Document, kept func(id string) bool, err error) {
	rev, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
	if err != nil {
		return nil, nil, err
	}
	kept = keptBy(rev.Document, head)
	return goBack(rev.Document, head, nil, "from "+r.At.In(backup.Timezone(m.Config, nil)).Format("2 Jan 15:04"), kept), kept, nil
}

// undoFits refuses an undo that could not be done, before anything is stopped
// for it, and gives the revision it looked at. deep reads the key-value stores
// too, which takes a moment.
func (m *Manager) undoFits(ctx context.Context, r *run, deep bool) (head int64, err error) {
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return 0, err
	}
	now, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return 0, err
	}
	next, kept, err := m.before(ctx, r, now.Document)
	if err != nil {
		return 0, err
	}
	const not = "It can't be undone now"
	for _, id := range sortedIDs(now.Document) {
		if code, why, fix := mustStay(now.Document, next, id); code != "" && !kept(id) {
			return 0, problem(code, not, why, fix, store.ErrConflict)
		}
	}
	if err := next.Validate(); err != nil {
		return 0, problem("settings_do_not_fit", not, "The settings from before don't go together with what stays as it is: "+inWords(err, next)+".", "Rename or remove what is named there, then undo it.", store.ErrConflict)
	}
	if err := m.undoThere(ctx, r, next, kept, deep); err != nil {
		return 0, err
	}
	return now.Number, m.Host.Fits(ctx, m.Store, p.env, now.Document, next)
}

// undoThere refuses an undo whose data is not there, with the names. next is
// the settings after it.
func (m *Manager) undoThere(ctx context.Context, r *run, next *domain.Document, kept func(id string) bool, deep bool) error {
	var gone, away []string
	seen := map[string]bool{}
	look := func(name, driver, volume string) {
		switch v, err := m.volume(ctx, driver, r.EnvironmentID, volume); {
		case isGone(err), err == nil && v == nil:
			gone = append(gone, name)
		case err != nil:
			away = append(away, name+" ("+strings.TrimSuffix(err.Error(), ".")+")")
		}
	}
	for _, o := range r.Work.Old {
		if o.Volume == "" || !mounted(next, o.Volume) { // else what it belonged to stays as it is now
			continue
		}
		if seen[o.Volume] = true; o.Driver != "" { // else it has no data, or Docker has it, and nothing in Kild deletes that
			look(next.Resources[o.Volume].Name, o.Driver, o.Volume)
		}
	}
	for id, rec := range r.Work.Stores {
		if deep && rec != nil && !kept(id) {
			if err := m.Stores.CheckStore(ctx, r.ProjectID, rec.StoreID()); err != nil {
				gone = append(gone, rec.Name+" ("+strings.TrimSuffix(err.Error(), ".")+")")
			}
		}
	}
	var ids []string
	for _, w := range r.Work.Was {
		if !kept(w.Resource) {
			ids = append(ids, w.Deployment)
		}
	}
	if len(ids) > 0 {
		l, err := m.Store.ListDeployments(ctx, store.DeploymentFilter{IDs: ids}, store.Page{Limit: 1000})
		if err != nil {
			return err
		}
		for _, d := range l.Items { // they start again on what they had, also when the settings were ahead of them: a new volume would be an empty one
			for _, v := range deploy.ReadSnapshot(d).Volumes {
				if seen[v.VolumeID] {
					continue
				}
				seen[v.VolumeID] = true
				pl, err := m.Host.Ran(ctx, d)
				if err != nil {
					return err
				}
				if !pl.Named {
					look(v.Name, pl.Driver, v.VolumeID)
				}
			}
		}
	}
	slices.Sort(gone)
	slices.Sort(away)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case len(gone) > 0:
		return problem("undo_gone", "It can't be undone", "The data from before is not all there any more: "+names(gone)+".", "Go back to a point from before instead: kild environment travel list", store.ErrConflict)
	case len(away) > 0:
		return problem("machine_away", "It can't be undone now", "Kild can't reach the data from before: "+names(away)+".", "Bring back the machine it is on, then undo it.", store.ErrConflict)
	}
	return nil
}

func (m *Manager) undoing(ctx context.Context, r *run) error {
	switch r.Step {
	case StepStop:
		return m.again(ctx, r, m.halt(ctx, r, Undoing, StepPoint))
	case StepPoint: // what was written since the switch
		m.lastPoint(ctx, r, ByUndo)
		if err := m.at("undo point"); err != nil {
			return err
		}
		_, err := m.step(ctx, r.ID, Undoing, func(r *run) { r.Step = StepApply })
		return err
	case StepApply:
		if err := m.at("undo apply"); err != nil {
			return err
		}
		if err := m.revert(ctx, r); err != nil {
			return m.again(ctx, r, err)
		}
		return m.at("undo applied")
	}
	if err := m.at("undo start"); err != nil {
		return err
	}
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return err
	}
	kept, err := m.kept(ctx, r, head.Document)
	if err != nil {
		return err
	}
	list, title := slices.Clone(r.Work.Was), "As before going back"
	if r.Work.GaveUp { // nothing was changed: what was stopped for the undo starts again
		list, title = slices.Clone(r.Work.Ran), "As before the undo"
	}
	late := func(w was) int {
		if slices.Contains(r.Work.Late, w.Resource) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(list, func(a, b was) int { return late(a) - late(b) }) // nobody waits for those again
	back := r.Work.After != 0 && !r.Work.GaveUp
	var stuck error // something can't go on yet: the rest starts all the same
	full := false   // a size group may still have what is out of use, and no room for what starts in it
	if back {
		later, err := m.ungroup(ctx, r, head.Document)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if later || err != nil {
			var nerr error
			if r, nerr = m.grouped(ctx, r); nerr != nil {
				return nerr
			}
		}
		if err != nil && m.now().Before(r.Work.Grouped.Add(setWait.Get(m.Config, config.Instance))) { // after that it is worth a try all the same
			stuck, full = err, true
		}
	}
	var failed, down []string
	for _, w := range list {
		if kept(w.Resource) {
			continue
		}
		name := w.Resource
		if s := r.service(w.Resource); s.Name != "" {
			name = s.Name
		}
		x, err := m.Store.GetDeployment(ctx, w.Deployment)
		if err != nil {
			return err
		}
		var d *Deploy
		wait, is := "", ""
		switch x.State {
		case domain.DeployActive, domain.DeploySleeping: // it was never stopped
			is = "running"
		case domain.DeployPaused:
			if wait = x.ID; w.Paused {
				is = "paused"
			}
		default: // something took its place: it runs again as it was, with its variables and its volumes
			if head.Document.Resources[w.Resource] != nil && r.Work.Made[w.Resource] == "" { // and that is over, also if this one does not start: resumed, it would write to data that is out of use
				if err := m.stop(ctx, r, head.Document, w.Resource, true); ctx.Err() != nil {
					return ctx.Err()
				} else if err != nil {
					stuck = err
					continue
				}
				if err := m.at("ended " + name); err != nil {
					return err
				}
			}
			d = &Deploy{EnvironmentID: r.EnvironmentID, ResourceID: w.Resource, Again: x, Hold: w.Paused, Let: true, By: first(r.UndoneBy, r.By), Title: title}
		}
		if is != "" {
			if _, err := m.step(ctx, r.ID, Undoing, func(r *run) {
				s := r.service(w.Resource)
				s.Name, s.State, s.Deployment, s.Message = name, is, x.ID, ""
			}); err != nil {
				return err
			}
			continue
		}
		if full && grouped(head.Document, w.Resource) {
			continue
		}
		if err := m.run(ctx, r, Undoing, w.Resource, name, d, wait); err != nil {
			if ctx.Err() != nil || errors.Is(err, errCrash) || errors.Is(err, errGivenUp) {
				return err
			}
			failed, down = append(failed, asProblem(err, "", "").Error()), append(down, w.Resource) // the others start all the same
		}
	}
	for _, id := range envs.StartOrder(head.Document) { // it did not run before, so what does is from the run
		if !back || kept(id) || slices.ContainsFunc(list, func(w was) bool { return w.Resource == id }) {
			continue
		}
		if err := m.stop(ctx, r, head.Document, id, true); ctx.Err() != nil {
			return ctx.Err()
		} else if err != nil {
			stuck = err
		}
	}
	if stuck != nil {
		return m.again(ctx, r, stuck)
	}
	if len(failed) > 0 && len(r.Work.Late) > 0 { // what did not stop may have been in their way, and it has by now
		_, err := m.step(ctx, r.ID, Undoing, func(r *run) {
			r.Work.Late = nil
			for _, id := range down {
				delete(r.Work.Made, id)
			}
		})
		return err
	}
	if len(failed) > 0 {
		if _, err := m.step(ctx, r.ID, Undoing, func(r *run) {
			for _, s := range failed {
				r.Notes = appendOnce(r.Notes, s)
			}
		}); err != nil {
			return err
		}
	}
	return m.finish(ctx, r)
}

// again is what a step of a way back does when it failed. An undo that somebody
// asked for is given up while nothing is changed: what ran starts again, and
// they can ask once more. A switch that goes back by itself has nothing better
// to be, so it tries until it works and says why it waits.
func (m *Manager) again(ctx context.Context, r *run, err error) error {
	if err == nil || ctx.Err() != nil || errors.Is(err, errCrash) || errors.Is(err, errGivenUp) {
		return err
	}
	given, told, why := false, false, goesOn(err).Error()
	if _, serr := m.step(ctx, r.ID, Undoing, func(r *run) {
		if given = r.Work.ByHand && r.Step != StepStart; given {
			r.Step, r.Error, r.Work.GaveUp, r.Work.Made = StepStart, asProblem(err, "undo_failed", "It could not be undone"), true, nil
			return
		}
		r.Notes = appendOnce(r.Notes, "It tries again: "+why)
		told, r.Work.Told = r.Work.Told, true
	}); serr != nil || given {
		return serr
	}
	if !told {
		m.Notify(ctx, Notice{ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID, Run: r.ID, By: []string{r.By, r.UndoneBy}, Event: "timetravel.failed", Bad: true, Title: r.IntoName + " is not back yet", Body: why})
	}
	return err
}

// goesOn is what is in the way of a run that goes on by itself after that:
// nobody has to start it again.
func goesOn(err error) *Problem {
	x := *asProblem(err, "undo_failed", "It could not be undone")
	x.Fix = strings.Replace(x.Fix, ", then start again.", ". Kild goes on by itself after that.", 1)
	return &x
}

// revert is apply the other way round.
func (m *Manager) revert(ctx context.Context, r *run) error {
	head, err := m.Store.GetRevision(ctx, r.EnvironmentID, 0)
	if err != nil {
		return err
	}
	doc, kept, err := m.before(ctx, r, head.Document)
	if err != nil {
		return err
	}
	unused := []old{}
	for _, it := range r.Items {
		for _, o := range it.made() { // but for what somebody marked since: it stays in use, and is theirs from now on
			if o.Store != "" && !kept(it.Resource) || o.Volume != "" && !mounted(doc, o.Volume) {
				unused = append(unused, o)
			}
		}
	}
	made := len(unused)
	for i, o := range unused {
		if o.Volume != "" && o.Driver == "" && !o.Named && mounted(head.Document, o.Volume) { // it started empty: where that was is worth a question, but not the way back
			if x, err := m.oldOf(ctx, r, head.Document, o.Volume); err == nil {
				unused[i] = x
			}
		}
	}
	var records []kvs.Record
	again := map[string]bool{} // stores
	for _, id := range slices.Sorted(maps.Keys(r.Work.Stores)) {
		if rec := r.Work.Stores[id]; rec != nil && !kept(id) { // nil: it did not exist before the run, and goes with the settings
			records, again[rec.StoreID()] = append(records, *rec), true
		}
	}
	for _, o := range r.Work.Old { // from before the switch, of what stays as it is now
		if o.Volume != "" && !mounted(doc, o.Volume) || o.Store != "" && !again[o.Store] {
			unused = append(unused, o)
		}
	}
	var loose []old // what people attached since the switch
	for _, id := range sortedIDs(head.Document) {
		if head.Document.Resources[id].VolumeGroup == "" || !mounted(head.Document, id) || mounted(doc, id) || slices.ContainsFunc(unused, func(o old) bool { return o.Volume == id }) {
			continue
		}
		o, err := m.oldOf(ctx, r, head.Document, id)
		if err != nil {
			m.Logger.Warn("a volume may stay in its size group", "run", r.ID, "volume", id, "err", err)
			continue
		}
		loose = append(loose, o)
	}
	was, err := m.Store.GetRevision(ctx, r.EnvironmentID, r.Work.Before)
	if err != nil {
		return err
	}
	runs, err := all[run](ctx, m.Store, KindRun, r.EnvironmentID)
	if err != nil {
		return err
	}
	before, is, err := layouts(ctx, m.Store, r.EnvironmentID, runs, r.Work.Before, head.Number, head.Document)
	if err != nil {
		return err
	}
	before.change(was.Document, r.Work.Before)
	return m.commit(ctx, r, Undoing, doc, head.Number, "Undo: as before going back to "+r.when(), records, func(_ store.Tx, r *run, rev int64, _ map[string]*kvs.Record) error {
		r.Step, r.Work.Back, r.Work.Old, r.Work.Loose, r.Work.Grouped = StepStart, rev, unused, loose, nil
		r.Work.Undone = is.undo(before, was.Document, head.Document, doc, kept, unused[:made], rev)
		for _, s := range r.Services {
			if doc.Resources[s.Resource] == nil {
				s.State = "gone"
			}
		}
		return nil
	})
}
