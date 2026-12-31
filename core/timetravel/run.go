package timetravel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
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

// Run states. preparing and ready touch nothing that runs.
const (
	Preparing = "preparing"
	Ready     = "ready"
	Switching = "switching"
	Done      = "done"
	Undoing   = "undoing" // on the way back, asked for or because something did not start
	Undone    = "undone"
	Failed    = "failed"
	Aborted   = "aborted"
)

// Steps of a switch, in this order. An undo has the same ones.
const (
	StepStop  = "stop"
	StepPoint = "point"
	StepApply = "apply"
	StepStart = "start"
)

// Item states.
const (
	ItemWaiting  = "waiting"
	ItemCopying  = "copying"
	ItemChecking = "checking"
	ItemReady    = "ready"
	ItemFailed   = "failed"
)

// Run is one way back: a copy, or in place.
type Run struct {
	ID            string     `json:"id"`
	ProjectID     string     `json:"projectId"`
	EnvironmentID string     `json:"environmentId" doc:"Whose past it brings back."`
	Mode          string     `json:"mode" enum:"copy,back"`
	What          string     `json:"what" enum:"everything,data"`
	At            time.Time  `json:"at" doc:"The moment that was asked for."`
	State         string     `json:"state" enum:"preparing,ready,switching,done,undoing,undone,failed,aborted" doc:"ready: every copy is prepared and checked, and nothing was changed yet. undoing: it goes back to how it was, because somebody asked or because something did not start."`
	Step          string     `json:"step,omitempty" enum:"stop,point,apply,start"`
	Auto          bool       `json:"auto" doc:"It switches by itself when everything is ready."`
	Into          string     `json:"intoEnvironmentId" doc:"The environment that changes: itself, or the copy. A copy exists when its run is done."`
	IntoName      string     `json:"intoName"`
	Items         []*Item    `json:"items" nullable:"false"`
	Services      []*Service `json:"services" nullable:"false" doc:"What it stops and starts, in the order it starts them."`
	Removes       []Removed  `json:"removes,omitempty" nullable:"false" doc:"In place: what goes away, because it did not exist then."`
	Notes         []string   `json:"notes" nullable:"false" doc:"What a copy left out, and what did not go as it should."`
	Error         *Problem   `json:"error" doc:"Why it failed, or went back by itself."`
	NotStarted    *Service   `json:"notStarted,omitempty" doc:"What did not start, so that all of it went back by itself. The logs of this deployment say why."`
	By            string     `json:"by,omitempty"`
	ByName        string     `json:"byName,omitempty" doc:"The name of who started it, as it was then."`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	ReadyAt       *time.Time `json:"readyAt"`
	ReadyUntil    *time.Time `json:"readyUntil" doc:"When it ends by itself if nobody switches."`
	DownFrom      *time.Time `json:"downFrom" doc:"When the environment began to stop."`
	DownTo        *time.Time `json:"downTo" doc:"When everything ran again."`
	DoneAt        *time.Time `json:"doneAt"`
	UndoUntil     *time.Time `json:"undoUntil" doc:"Until when it can be undone. Then the data from before is deleted."`
	UndoneBy      string     `json:"undoneBy,omitempty"`
	KeptUntil     *time.Time `json:"keptUntil" doc:"When it was undone, or went back by itself: until when what was written in between stays, in volumes beside the rest. Then it is deleted."`
}

// Removed is something that goes away with a run in place.
type Removed struct {
	Resource string `json:"resourceId"`
	Name     string `json:"name"`
	Data     bool   `json:"data" doc:"It has data, which goes with it."`
}

// Item is the data of one resource that is brought back.
type Item struct {
	Resource   string              `json:"resourceId"`
	Name       string              `json:"name"`
	Kind       domain.ResourceKind `json:"kind"`
	Engine     string              `json:"engine,omitempty"`
	Source     string              `json:"source" enum:"moment,point,backup,none"`
	At         *time.Time          `json:"at"`
	Point      string              `json:"pointId,omitempty"`
	Deployment string              `json:"deploymentId,omitempty"` // as what it is read
	Login      bool                `json:"login,omitempty" doc:"Its data had another password, and gets the one in its settings."`
	State      string              `json:"state" enum:"waiting,copying,checking,ready,failed"`
	Message    string              `json:"message,omitempty"`
	Copies     []Copy              `json:"copies" nullable:"false"`
}

// Copy is one volume or key-value store with data of then.
type Copy struct {
	New       string `json:"newId" doc:"The volume resource it becomes."`
	Name      string `json:"name,omitempty"`
	Volume    string `json:"volumeId,omitempty"` // the volume resource of then
	MountPath string `json:"mountPath,omitempty"`
	Place     string `json:"place,omitempty"` // only the data: the volume of now whose place it takes
	Driver    string `json:"driver,omitempty"`
	Named     bool   `json:"named,omitempty"` // Docker keeps it itself
	Snapshot  string `json:"snapshotId,omitempty"`
	Of        string `json:"of,omitempty"`    // the volume the snapshot is of
	Store     string `json:"store,omitempty"` // a key-value store: the point's copy it is made from
	Backup    string `json:"backupId,omitempty"`
	Chain     string `json:"chainId,omitempty"`
	Whose     string `json:"whose,omitempty"`     // the resource the backup or the archive is of
	Restore   string `json:"restoreId,omitempty"` // GET /v1/restores/{id}/logs
}

// empty says that a volume had no data yet: it starts without any.
func (c *Copy) empty() bool {
	return c.Snapshot == "" && c.Store == "" && c.Backup == "" && c.Chain == ""
}

// Service is one resource a run stops and starts.
type Service struct {
	Resource   string `json:"resourceId"`
	Name       string `json:"name"`
	State      string `json:"state" enum:"waiting,stopped,starting,running,paused,failed,gone"`
	Deployment string `json:"deploymentId,omitempty"`
	Message    string `json:"message,omitempty"`
}

// run is what is stored: a Run and what only this package needs of it.
type run struct {
	Run
	Work work `json:"work"`
}

type work struct {
	Head     int64                  `json:"head"`     // the settings the plan was made for: they may not have changed at the switch
	Revision int64                  `json:"revision"` // the settings of the moment
	Fresh    map[string]string      `json:"fresh"`    // volume of then → the new one in its place
	IDs      map[string]string      `json:"ids,omitempty"`
	Label    string                 `json:"label"`
	Then     map[string]then        `json:"then"`              // what each resource ran at the moment
	Was      []was                  `json:"was,omitempty"`     // what ran right before the switch, in the order it starts
	Ran      []was                  `json:"ran,omitempty"`     // an undo: what ran right before that
	Went     *went                  `json:"went,omitempty"`    // an undo: what to put back when it is given up
	GaveUp   bool                   `json:"gaveUp,omitempty"`  // an undo that could not be done: what Ran starts again
	Before   int64                  `json:"before,omitempty"`  // the settings right before the switch
	After    int64                  `json:"after,omitempty"`   // the ones it wrote
	Back     int64                  `json:"back,omitempty"`    // the ones its undo wrote
	Stores   map[string]*kvs.Record `json:"stores,omitempty"`  // key-value resource → its record right before the switch
	Made     map[string]string      `json:"made,omitempty"`    // resource → the deployment this switch made
	ByHand   bool                   `json:"byHand,omitempty"`  // somebody asked for the undo
	Late     []string               `json:"late,omitempty"`    // a way back that nobody asked for: what did not stop in time
	Told     bool                   `json:"told,omitempty"`    // people heard that the way back does not get on
	Downs    [][2]time.Time         `json:"downs,omitempty"`   // when it had the environment stopped
	Old      []old                  `json:"old,omitempty"`     // what is out of use since, and is deleted when its time is over
	Loose    []old                  `json:"loose,omitempty"`   // what nothing mounts since and nobody deletes: it only leaves its size group
	Data     layout                 `json:"data"`              // where all data is after the switch. nil: from before Kild wrote that down
	Undone   layout                 `json:"undone,omitempty"`  // the same after its undo
	Grouped  *time.Time             `json:"grouped,omitempty"` // since when some of both may still be in one that they should have left
	Held     bool                   `json:"held,omitempty"`    // its workflows could not be told to go on
	Over     *time.Time             `json:"over,omitempty"`    // the first look that found its time over
	Forgot   bool                   `json:"forgot,omitempty"`  // what services that went left elsewhere is deleted
	Clean    bool                   `json:"clean,omitempty"`   // nothing of it is left to delete
}

// went is what a switch wrote down and an undo of it writes anew.
type went struct {
	From *time.Time        `json:"from,omitempty"`
	To   *time.Time        `json:"to,omitempty"`
	Made map[string]string `json:"made,omitempty"`
}

type was struct {
	Resource   string `json:"resource"`
	Deployment string `json:"deployment"`
	Paused     bool   `json:"paused,omitempty"` // by somebody, before the run
}

// old is data that a switch took out of use.
type old struct {
	Volume string `json:"volume,omitempty"`
	Driver string `json:"driver,omitempty"` // "": no driver has it, because nothing ever ran on it, or Named
	Named  bool   `json:"named,omitempty"`  // Docker's own volume, which Kild can neither look at nor delete
	Store  string `json:"store,omitempty"`
}

func (r *run) open() bool {
	return r.State == Preparing || r.State == Ready || r.State == Switching || r.State == Undoing
}

func (r *run) uses(point string) bool {
	return slices.ContainsFunc(r.Items, func(i *Item) bool { return i.Point == point })
}

func (r *run) undoable(now time.Time) bool {
	return r.State == Done && r.Mode == ModeBack && !r.Work.Clean && r.UndoUntil != nil && now.Before(*r.UndoUntil)
}

// keeps says that what a run that ended took out of use still has to stay.
func (r *run) keeps(now time.Time) bool {
	until := r.KeptUntil
	if r.State == Done {
		until = r.UndoUntil
	}
	return until != nil && now.Before(*until)
}

// over says that what a run that ended took out of use may go: two looks some
// time apart found its time over. A clock that is wrong for a moment deletes nothing.
func (m *Manager) over(r *run) bool {
	now := m.now()
	return !r.keeps(now) && r.Work.Over != nil && !now.Before(r.Work.Over.Add(setGrace.Get(m.Config, config.Instance)))
}

// held says that what the undo of a run needs has to stay: a little longer than somebody can ask for it.
func (m *Manager) held(r *run) bool {
	return r.Mode == ModeBack && r.State == Done && !r.Work.Clean && !m.over(r)
}

// downAt says whether a run had the environment stopped at a moment, and since when.
func (r *run) downAt(at time.Time) (from time.Time, down bool) {
	if r.Mode == ModeBack && r.open() && r.DownFrom != nil && !at.Before(*r.DownFrom) {
		return *r.DownFrom, true
	}
	for _, d := range r.Work.Downs {
		if !at.Before(d[0]) && at.Before(d[1]) {
			return d[0], true
		}
	}
	return time.Time{}, false
}

// swaps are the volumes a run in place brings, each by the one whose place it takes.
func (r *run) swaps() map[string]string {
	if r.What != OnlyData {
		return r.Work.Fresh
	}
	out := map[string]string{}
	for _, it := range r.Items {
		for _, c := range it.Copies {
			if c.Place != "" {
				out[c.Place] = c.New
			}
		}
	}
	return out
}

// copies is all the data a run made.
func (r *run) copies() (out []old) {
	for _, it := range r.Items {
		out = append(out, it.made()...)
	}
	return out
}

func (it *Item) made() (out []old) {
	for _, c := range it.Copies {
		if it.Kind == domain.KindKV {
			out = append(out, old{Store: c.New})
		} else {
			out = append(out, old{Volume: c.New, Driver: c.Driver, Named: c.Named})
		}
	}
	return out
}

func (r *run) item(res string) *Item {
	for _, i := range r.Items {
		if i.Resource == res {
			return i
		}
	}
	return nil
}

func (r *run) service(res string) *Service {
	for _, s := range r.Services {
		if s.Resource == res {
			return s
		}
	}
	s := &Service{Resource: res}
	r.Services = append(r.Services, s)
	return s
}

// ---- asking ----

// Request starts a run.
type Request struct {
	Ask
	Mode   string
	Token  string // the plan's
	Auto   bool   // back: switch as soon as everything is ready
	Name   string // copy: the new environment's
	By     string // who starts it, and their name
	ByName string
	OnTx   func(tx store.Tx, r *Run) error // in the transaction it starts in
}

// Start begins a run. A plan that is not today's any more is refused: what a
// person agreed to is what is done.
func (m *Manager) Start(ctx context.Context, q Request) (*Run, error) {
	if !SetEnabled.Get(m.Config, config.Instance) {
		return nil, errOff
	}
	if q.Mode != ModeCopy && q.Mode != ModeBack {
		return nil, fmt.Errorf("%w: a run is %q or %q, not %q", store.ErrInvalid, ModeCopy, ModeBack, q.Mode)
	}
	d, err := m.draft(ctx, q.Ask)
	if err != nil {
		return nil, err
	}
	n, err := m.back(ctx, d, nil)
	if err != nil {
		return nil, err
	}
	name := first(q.Name, "copy")
	c, err := m.copied(ctx, d, name)
	if err != nil {
		return nil, err
	}
	d.seal()
	if d.Token != q.Token {
		return nil, problem("plan_stale", "The plan changed since you looked at it", "The environment, its points or its backups are not what they were.", "Look at the plan again, then start.", store.ErrConflict)
	}
	verdict := d.Back
	r := &run{Run: Run{ID: domain.NewID("trv"), ProjectID: d.p.proj.ID, EnvironmentID: d.p.env.ID, Mode: q.Mode, What: d.What, At: d.At, State: Preparing, Auto: q.Auto || q.Mode == ModeCopy,
		Into: d.p.env.ID, IntoName: d.p.env.Name, Services: []*Service{}, Notes: []string{}, By: q.By, ByName: q.ByName, CreatedAt: m.now(), UpdatedAt: m.now()},
		Work: work{Head: d.Head, Revision: d.Revision, Then: map[string]then{}, Label: "before " + m.now().In(backup.Timezone(m.Config, d.p.chain)).Format("2 Jan 15:04")}}
	if q.Mode == ModeCopy {
		verdict, n = d.Copy, c
		r.Into, r.IntoName = domain.NewID(domain.PrefixEnvironment), name
	}
	if len(verdict.Problems) > 0 { // n may be nil then
		x := verdict.Problems[0]
		return nil, problem(first(x.Code, "can_not_go_back"), "It can't go back to that moment", x.Why, x.Fix, store.ErrConflict)
	}
	r.Items, r.Work.Fresh, r.Work.IDs = n.items, n.fresh, n.ids
	for _, x := range d.Rows {
		if q.Mode == ModeBack && x.Does == DoesRemove {
			r.Removes = append(r.Removes, Removed{Resource: x.Resource, Name: x.Name, Data: len(x.Volumes) > 0 || x.Kind == domain.KindKV || x.Kind == domain.KindVM})
		}
	}
	for _, x := range n.notes {
		r.Notes = append(r.Notes, x.Detail)
	}
	for id, x := range d.ran {
		x.Image = d.image[id]
		r.Work.Then[id] = x
	}
	for _, id := range envs.StartOrder(n.doc) {
		if q.Mode == ModeCopy || !Keeps(d.now.Document, id) {
			r.Services = append(r.Services, &Service{Resource: id, Name: n.doc.Resources[id].Name, State: "waiting"})
		}
	}
	err = m.Store.Tx(ctx, func(tx store.Tx) error {
		if x, err := m.Open(ctx, tx, r.EnvironmentID); err != nil {
			return err
		} else if x != nil {
			return running(d.p.env.Name, x)
		}
		head, err := tx.GetRevision(ctx, r.EnvironmentID, 0)
		if err != nil {
			return err
		}
		if head.Number != r.Work.Head {
			return problem("plan_stale", "The plan changed since you looked at it", "Somebody changed the environment's settings.", "Look at the plan again, then start.", store.ErrConflict)
		}
		for _, it := range r.Items { // a point that retention took since
			if it.Point == "" {
				continue
			}
			if p, err := m.Point(ctx, tx, r.EnvironmentID, it.Point); err != nil {
				return err
			} else if p.State != PointDone {
				return problem("point_gone", "That point is being deleted", "It is not one Kild can copy from any more.", "Look at the plan again.", store.ErrConflict)
			}
		}
		if r.Mode == ModeBack {
			if err := m.Host.Busy(ctx, tx, r.EnvironmentID); err != nil {
				return err
			}
		}
		if q.OnTx != nil {
			if err := q.OnTx(tx, &r.Run); err != nil {
				return err
			}
		}
		return m.saveRun(ctx, tx, r)
	})
	if err != nil {
		return nil, err
	}
	m.Wake()
	return &r.Run, nil
}

// Open is the run an environment has under way, or nil.
func (m *Manager) Open(ctx context.Context, st store.Ops, envID string) (*Run, error) {
	runs, err := all[run](ctx, st, KindRun, envID)
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		if r.open() {
			return &r.Run, nil
		}
	}
	return nil, nil
}

func running(env string, r *Run) *Problem {
	what, fix := "It is going back to "+r.At.UTC().Format(time.RFC3339)+".", "Wait until it is done, or end it: kild environment travel stop "+r.ID
	if r.Mode == ModeCopy {
		what = "A copy of it as it was at " + r.At.UTC().Format(time.RFC3339) + " is being made."
	}
	if r.State == Switching || r.State == Undoing {
		fix = "It takes a moment. See how far it is: kild environment travel show " + r.ID
	}
	return problem("time_travel_running", env+" is travelling in time", what, fix, store.ErrConflict)
}

// Refuse says why nothing else may change a resource of an environment now: a
// run brings the environment back in place. resID "" is its settings. What keeps
// its data is not touched by a run and may go on: a high-availability group has
// to heal meanwhile. A copy changes nothing, so it keeps nobody away.
func (m *Manager) Refuse(ctx context.Context, st store.Ops, envID, resID string) error {
	r, err := m.Open(ctx, st, envID)
	if err != nil || r == nil || r.Mode != ModeBack {
		return err
	}
	if resID != "" {
		if head, err := st.GetRevision(ctx, envID, 0); err != nil {
			return err
		} else if Keeps(head.Document, resID) {
			return nil
		}
	}
	e, err := st.GetEnvironment(ctx, envID)
	if err != nil {
		return err
	}
	return running(e.Name, r)
}

// Get is one run.
func (m *Manager) Get(ctx context.Context, id string) (*Run, error) {
	r, err := m.load(ctx, m.Store, id)
	if err != nil {
		return nil, err
	}
	return &r.Run, nil
}

// Follow is a run once it is over or waits for somebody, and as it is after wait at the latest.
func (m *Manager) Follow(ctx context.Context, id string, wait time.Duration) (*Run, error) {
	m.mu.Lock()
	ended := m.ended
	m.mu.Unlock()
	late := time.After(min(wait, setFollow.Get(m.Config, config.Instance)))
	every := setPoll.Get(m.Config, config.Instance)
	for last, age := false, time.Duration(0); ; age = every { // the first look is always a new one
		r, err := m.peek(ctx, id, age)
		if err != nil {
			return nil, err
		}
		if !r.open() || r.State == Ready && !r.Auto || last {
			x := r.Run // others have the same one
			return &x, nil
		}
		select {
		case <-time.After(every):
		case <-late:
			last = true
		case <-ended: // a server that stops waits for its requests
			last = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// peek is a run as it was at most age ago: all who wait for it read it once.
func (m *Manager) peek(ctx context.Context, id string, age time.Duration) (*run, error) {
	m.looks.Lock()
	defer m.looks.Unlock()
	if x, ok := m.looked[id]; ok && time.Since(x.at) < age {
		return x.run, nil
	}
	r, err := m.load(ctx, m.Store, id)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(m.looked, func(_ string, x seen) bool { return time.Since(x.at) > time.Minute }) // nobody waits for those any more
	m.looked[id] = seen{r, time.Now()}
	return r, nil
}

func (m *Manager) load(ctx context.Context, st store.Ops, id string) (*run, error) {
	r, err := get[run](ctx, st, KindRun, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem("run_gone", "That run does not exist", "Its id is wrong, or its project was deleted.", "Look at the runs there are: kild environment travel list", store.ErrNotFound)
	}
	return r, err
}

// Runs are an environment's runs, newest first.
func (m *Manager) Runs(ctx context.Context, envID string) ([]*Run, error) {
	list, err := all[run](ctx, m.Store, KindRun, envID)
	if err != nil {
		return nil, err
	}
	out := make([]*Run, len(list))
	for i, r := range list {
		out[i] = &r.Run
	}
	slices.SortFunc(out, func(a, b *Run) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

// Abort ends a run that has not switched yet. Its copies are deleted; nothing else was made.
func (m *Manager) Abort(ctx context.Context, id string, onTx func(tx store.Tx, r *Run) error) (*Run, error) {
	r, err := m.change(ctx, id, func(tx store.Tx, r *run) error {
		if r.State != Preparing && r.State != Ready {
			return problem("too_late", "It can't be stopped any more", "It is "+r.State+".", "When it is done, undo it: kild environment travel undo", store.ErrConflict)
		}
		now := m.now()
		r.State, r.DoneAt = Aborted, &now
		if onTx != nil {
			return onTx(tx, &r.Run)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if stop := m.runs[id]; stop != nil {
		stop()
	}
	m.mu.Unlock()
	m.Wake()
	return &r.Run, nil
}

// ---- records ----

// errGivenUp says that a run is not in the state any more that the caller works in.
var errGivenUp = errors.New("the run went on without this step")

// change reads a run, lets edit change it, and writes it, in one transaction.
func (m *Manager) change(ctx context.Context, id string, edit func(tx store.Tx, r *run) error) (*run, error) {
	var out *run
	err := m.Store.Tx(ctx, func(tx store.Tx) error {
		r, err := m.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := edit(tx, r); err != nil {
			return err
		}
		out = r
		return m.saveRun(ctx, tx, r)
	})
	return out, err
}

// step is change for the one that drives the run: only while it is in state.
func (m *Manager) step(ctx context.Context, id, state string, edit func(r *run)) (*run, error) {
	return m.change(ctx, id, func(_ store.Tx, r *run) error {
		if r.State != state {
			return errGivenUp
		}
		edit(r)
		return nil
	})
}

func (m *Manager) saveRun(ctx context.Context, tx store.Tx, r *run) error {
	r.UpdatedAt = m.now()
	if err := put(ctx, tx, KindRun, r.ID, r.EnvironmentID, r); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(r.EnvironmentID), EventRun, r.ID, r.Run))
}

// ---- driving ----

// drive goes on with a run in the background, unless this process does already.
func (m *Manager) drive(parent context.Context, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runs[id] != nil {
		return
	}
	ctx, stop := context.WithCancel(store.WithActor(parent, "system"))
	m.runs[id] = stop
	m.wg.Go(func() {
		defer stop()
		again, err := m.advance(ctx, id)
		again = again || ctx.Err() != nil && parent.Err() == nil // somebody ended it: what it made has to go
		m.mu.Lock()
		delete(m.runs, id)
		m.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			m.Logger.Warn("a run stopped for now", "run", id, "err", err)
		}
		if again {
			m.Wake()
		}
	})
}

// advance does what is next for a run until there is nothing to do. again: its
// state changed under it, so look at it once more.
func (m *Manager) advance(ctx context.Context, id string) (again bool, err error) {
	alone := func() {}
	defer func() { alone() }()
	claimed := false
	for {
		r, err := m.load(ctx, m.Store, id)
		if err != nil {
			return false, err
		}
		if r.open() && (r.Mode != ModeCopy || r.Step != StepStart) { // an opened copy goes on without it
			if _, err := m.Store.GetEnvironment(ctx, r.EnvironmentID); errors.Is(err, store.ErrNotFound) {
				if err := m.fail(ctx, r, problem("environment_gone", "The environment was deleted", "It is not there to go back.", "There is nothing to do.", nil)); err != nil {
					return false, err
				}
				continue
			} else if err != nil {
				return false, err
			}
		}
		if (r.State == Switching || r.State == Undoing) && r.Mode == ModeBack && !claimed { // no point is taken while half of it is stopped
			done, err := m.claim(ctx, r.EnvironmentID)
			if err != nil {
				return false, err
			}
			alone, claimed = done, true
		}
		switch r.State {
		case Preparing:
			err = m.prepare(ctx, r)
		case Ready:
			switch late := r.ReadyUntil != nil && !m.now().Before(*r.ReadyUntil); {
			case late:
				_, err = m.step(ctx, id, Ready, func(r *run) {
					now := m.now()
					r.State, r.DoneAt = Aborted, &now
					r.Notes = append(r.Notes, "Nobody switched in time, so it ended and its copies were deleted.")
				})
			case r.Auto:
				err = m.auto(ctx, r)
			default:
				return false, nil
			}
		case Switching:
			err = m.switching(ctx, r)
		case Undoing:
			err = m.undoing(ctx, r)
		default:
			if r.Work.Clean {
				return false, nil
			}
			alone() // letGo takes it for itself
			alone = func() {}
			if err = errors.Join(m.loosen(ctx, r), m.letGo(ctx, r), m.clean(ctx, r)); err == nil {
				return false, nil
			}
		}
		if errors.Is(err, errGivenUp) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// auto switches a run that nobody has to ask any more. What is in the way for
// now is written down, and it tries again; what stays in the way ends it.
func (m *Manager) auto(ctx context.Context, r *run) error {
	_, err := m.begin(ctx, r.ID, nil)
	var x *Problem
	switch {
	case !errors.As(err, &x):
		return err
	case x.Code == "plan_stale" || x.Code == "copy_gone" || x.Code == "other_driver":
		return m.fail(ctx, r, x)
	}
	if _, serr := m.step(ctx, r.ID, Ready, func(r *run) { r.Notes = appendOnce(r.Notes, "It waits: "+x.Error()) }); serr != nil {
		return serr
	}
	return err
}

// fail ends a run that has not switched, or whose environment is gone. Nothing that runs was touched.
func (m *Manager) fail(ctx context.Context, r *run, p *Problem) error {
	r, err := m.step(ctx, r.ID, r.State, func(r *run) {
		now := m.now()
		if r.Work.After != 0 { // the environment was deleted in the middle of it
			until := now.Add(SetUndoKeep.Get(m.Config, config.Instance))
			r.KeptUntil = &until
			if r.State == Switching || r.Step != StepStart || r.Work.GaveUp { // with settings that had the copies
				r.Work.Old = append(r.Work.Old, r.copies()...)
			}
		}
		r.State, r.Error, r.DoneAt = Failed, p, &now
	})
	if err == nil {
		m.tell(ctx, r)
	}
	return err
}

func (m *Manager) day(t time.Time) string {
	return t.In(backup.Timezone(m.Config, config.Instance)).Format("2 Jan 15:04")
}

// tell notifies people of how a run ended.
func (m *Manager) tell(ctx context.Context, r *run) {
	n := Notice{ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID, Run: r.ID, By: []string{r.By, r.UndoneBy}, Event: "timetravel.done"}
	at := m.day(r.At)
	switch {
	case r.State == Failed:
		n.Event, n.Bad, n.Title = "timetravel.failed", true, r.IntoName+" did not go back to "+at
		if r.Mode == ModeCopy {
			n.Title = "The copy of " + at + " was not made"
		}
		n.Body = "Nothing was changed."
		if r.Mode == ModeBack && r.Step != "" { // the environment was deleted in the middle of it
			n.Body = ""
		} else if r.Work.After != 0 {
			n.Body = "It has the settings and the data from before again."
		}
	case r.State == Undone:
		n.Title, n.Body = r.IntoName+" is as it was before it went back", "The undo is done."
	case r.Error != nil: // the undo was given up
		n.Event, n.Bad, n.Title, n.Body = "timetravel.failed", true, "Going back to "+at+" was not undone in "+r.IntoName, "It is as it was before the undo."
	case r.Mode == ModeCopy:
		n.Title, n.Body, n.Copy = r.IntoName+" is ready", "It is a copy as of "+at+".", r.Into
	default:
		n.Title = r.IntoName + " went back to " + at
	}
	if r.Error != nil {
		n.Body += " " + r.Error.Error()
	}
	var down []string
	for _, s := range r.Services {
		if s.State == "failed" {
			down = append(down, s.Name)
		}
	}
	if len(down) > 0 {
		n.Bad, n.Body = true, n.Body+" "+names(down)+" did not start, and the logs of the deployment say why."
	}
	if r.UndoUntil != nil {
		n.Body += " It can be undone until " + m.day(*r.UndoUntil) + "."
	} else if r.KeptUntil != nil && r.Step == "" {
		n.Body += " What was written in between stays in volumes beside the rest until " + m.day(*r.KeptUntil) + "."
	}
	n.Body = strings.TrimSpace(n.Body)
	m.Notify(ctx, n)
}

// ---- preparing ----

// prepare makes and checks every copy beside what runs. One that fails ends the
// run, and all of them are deleted.
func (m *Manager) prepare(ctx context.Context, r *run) error {
	p, err := m.placeOf(ctx, m.Store, r.EnvironmentID)
	if err != nil {
		return err
	}
	limit := setPrepare.Get(m.Config, p.chain)
	work, cancel := context.WithDeadlineCause(ctx, r.CreatedAt.Add(limit), errTooLong)
	defer cancel()
	slots := make(chan struct{}, setParallel.Get(m.Config, config.Instance))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed error
	var which *Item
	for _, it := range r.Items {
		if it.State == ItemReady {
			continue
		}
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-work.Done():
				return
			}
			if err := m.bring(work, r, it); err != nil {
				mu.Lock()
				defer mu.Unlock()
				if failed == nil {
					failed, which = err, it
				}
				cancel() // the others are not needed any more
			}
		})
	}
	wg.Wait()
	switch {
	case ctx.Err() != nil:
		return ctx.Err() // the server stops, or somebody ended the run
	case errors.Is(failed, errCrash), errors.Is(failed, errGivenUp):
		return failed
	case errors.Is(context.Cause(work), errTooLong):
		return m.fail(ctx, r, problem("prepare_timeout", "Preparing the copies took too long", "It was not done after "+Length(limit)+" (timetravel.prepare.timeout). Nothing was changed.", "Raise the limit, or go back to a point: its copies are made in seconds.", nil))
	case failed != nil:
		x := asProblem(failed, "copy_failed", "The copy of "+which.Name+" could not be made")
		if _, err := m.step(ctx, r.ID, Preparing, func(r *run) {
			it := r.item(which.Resource)
			it.State, it.Message = ItemFailed, x.Why
		}); err != nil {
			return err
		}
		return m.fail(ctx, r, x)
	}
	if err := m.at("prepared"); err != nil {
		return err
	}
	r, err = m.step(ctx, r.ID, Preparing, func(r *run) {
		now := m.now()
		until := now.Add(setReady.Get(m.Config, p.chain))
		r.State, r.ReadyAt, r.ReadyUntil = Ready, &now, &until
	})
	if err == nil && !r.Auto {
		m.Notify(ctx, Notice{ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID, Run: r.ID, By: []string{r.By}, Event: "timetravel.ready", Title: r.IntoName + " is ready to go back to " + m.day(r.At),
			Body: "Every copy is made and checked, and nothing was changed yet. Switch before " + m.day(*r.ReadyUntil) + ", or it ends by itself."})
	}
	return err
}

var (
	errTooLong = errors.New("it took too long")
	errCrash   = errors.New("the server died here") // tests
)

// bring makes and checks the copies of one resource. What an earlier try left
// is deleted first: nothing but this run knows these ids.
func (m *Manager) bring(ctx context.Context, r *run, it *Item) error {
	say := func(state, msg string) error {
		it.State, it.Message = state, msg
		_, err := m.step(ctx, r.ID, Preparing, func(r *run) {
			for i, x := range r.Items {
				if x.Resource == it.Resource {
					r.Items[i] = it
				}
			}
		})
		return err
	}
	if it.Source == FromNone {
		return say(ItemReady, "It starts empty.")
	}
	for i := range it.Copies {
		if c := &it.Copies[i]; (c.Backup != "" || c.Chain != "") && c.Restore == "" {
			c.Restore = domain.NewID("rst")
		}
	}
	if err := say(ItemCopying, ""); err != nil {
		return err
	}
	if err := m.at("copy " + it.Name); err != nil {
		return err
	}
	for i := range it.Copies {
		if err := m.copy(ctx, r, it, &it.Copies[i]); err != nil {
			return err
		}
		if err := m.at("copied " + it.Name); err != nil {
			return err
		}
	}
	if err := say(ItemChecking, ""); err != nil {
		return err
	}
	msg, err := m.check(ctx, r, it)
	if err != nil {
		return err
	}
	if err := m.at("checked " + it.Name); err != nil {
		return err
	}
	return say(ItemReady, msg)
}

func (r *run) key(c *Copy) string { return deploy.VolumeKey(r.Into, c.New) }

func (m *Manager) copy(ctx context.Context, r *run, it *Item, c *Copy) error {
	switch {
	case c.Store != "":
		if err := m.Stores.DropStore(ctx, r.ProjectID, c.New); err != nil {
			return err
		}
		_, err := m.Stores.CopyStore(ctx, r.ProjectID, c.Store, c.New)
		return err
	case c.Snapshot != "":
		v, err := m.Host.Volumes(c.Driver)
		if err != nil {
			return err
		}
		if err := m.deleteVolume(ctx, c.Driver, r.key(c)); err != nil {
			return err
		}
		// Not Restore: on ZFS that moves the snapshot and all older ones to the copy, and they would go with it.
		if _, err := v.Clone(ctx, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: c.Snapshot, Spec: &volumev1.VolumeSpec{VolumeId: r.key(c),
			Labels: map[string]string{deploy.LabelProject: r.ProjectID, deploy.LabelEnvironment: r.Into, deploy.LabelResource: c.New, labelSnapshot: c.Snapshot, LabelRun: r.ID}}})); err != nil {
			return plain(err)
		}
		return nil
	case c.Restore != "":
		q := backup.Travel{ID: c.Restore, BackupID: c.Backup, ChainID: c.Chain, EnvironmentID: r.EnvironmentID, ResourceID: c.Whose, DeploymentID: it.Deployment,
			IntoEnvironmentID: r.Into, IntoResourceID: r.into(it.Resource), IntoVolumeID: c.New}
		if c.Chain != "" {
			q.At = it.At
		}
		rs, err := m.Backups.StartTravel(ctx, q)
		for err == nil {
			switch rs.State {
			case store.RestoreReady, store.RestoreDone:
				return m.Backups.EndTravel(ctx, rs.ID, true) // from here on the volume is this run's
			case store.RestoreFailed, store.RestoreAborted:
				return backup.TravelFailed(rs)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(setPoll.Get(m.Config, config.Instance)):
			}
			rs, err = m.Store.GetRestore(ctx, c.Restore)
		}
		return err
	}
	return nil // a volume without data of its own: it starts empty
}

// LabelRun marks the volumes a run made, by its id.
const LabelRun = "kild.travel"

// labelSnapshot is what core/api gives a volume it makes from a snapshot too.
const labelSnapshot = "kild/from-snapshot"

func (r *run) into(resID string) string { return first(r.Work.IDs[resID], resID) }

// check reads a copy once. A restore was checked by the one who made it.
func (m *Manager) check(ctx context.Context, r *run, it *Item) (string, error) {
	switch {
	case it.Kind == domain.KindKV:
		for _, c := range it.Copies {
			if err := m.Stores.CheckStore(ctx, r.ProjectID, c.New); err != nil {
				return "", err
			}
		}
		return "", nil
	case it.Engine != "" && it.Source == FromPoint:
		vols := map[string]string{}
		for i := range it.Copies {
			if c := &it.Copies[i]; !c.empty() {
				vols[first(c.Place, c.Of, c.Volume)] = r.key(c)
			}
		}
		return m.Backups.CheckCopy(ctx, backup.CopyCheck{Owner: r.ID, ID: "kbt-" + short(r.ID+it.Resource), EnvironmentID: r.EnvironmentID, ResourceID: m.reads(ctx, it), DeploymentID: it.Deployment,
			Volumes: vols, Login: it.Login})
	}
	for i := range it.Copies {
		c := &it.Copies[i]
		if c.Driver == "" {
			continue
		}
		v, err := m.Host.Volumes(c.Driver)
		if err != nil {
			return "", err
		}
		if _, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: r.key(c)})); err != nil {
			return "", problem("copy_gone", "The copy of "+it.Name+" is not there", plain(err).Error()+".", "Start again.", err)
		}
	}
	return "", nil
}

// reads is the resource of the deployment a database is read as: itself, or the
// member of its group that led.
func (m *Manager) reads(ctx context.Context, it *Item) string {
	if d, err := m.Store.GetDeployment(ctx, it.Deployment); err == nil {
		return d.ResourceID
	}
	return it.Resource
}

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:10])
}

func first(list ...string) string {
	for _, s := range list {
		if s != "" {
			return s
		}
	}
	return ""
}
