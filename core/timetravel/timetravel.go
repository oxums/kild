// Package timetravel takes points of a whole environment and brings one back
// (D379): its settings and all of its data, as a copy beside it or in place.
//
// Losing data is the one thing that must not happen here, so everything goes in
// the same order:
//
//  1. What comes back is prepared beside what runs, under ids of its own, and
//     read once. Until all of it is, nothing that runs is touched.
//  2. The environment stops, one transaction points it at the new data and the
//     settings of then, and it starts again.
//  3. The data from before stays where it is. Undo is that same transaction the
//     other way round, so it copies nothing.
//
// Every step is written down before it begins and can be done again. After a
// crash the run goes on with the step it was in (run.go, switch.go). What a run
// leaves behind is deleted by clean.go alone, and only what the run made itself
// or took out of use, once nothing needs it any more.
package timetravel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// Record kinds. Points and runs belong to their environment (scope
// "environment"), and there is one note per environment about its points.
const (
	KindPoint = "timetravel.point"
	KindRun   = "timetravel.run"
	KindNote  = "timetravel.note"
	scope     = "environment"
)

// Events on env.<id>.
const (
	EventPoint        = "timetravel.point"
	EventPointDeleted = "timetravel.point.deleted"
	EventRun          = "timetravel.run"
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

// Settings (timetravel.*).
var (
	SetEnabled = config.NewBool("timetravel.enabled", true,
		config.Desc("Time travel", "Allow environments to take points in time and to go back to one, with settings and data. Off: no new points and no new runs. Points stay, and what is under way goes on."), config.ClientVisible())
	SetSchedule = config.NewString("timetravel.schedule", "",
		config.Desc("Points in time", "When Kild takes a point of an environment: hourly, daily, weekly, or five cron fields (minute hour day month weekday). Empty: only by hand."), scoped, config.CheckedBy(func(s string) error { _, err := parseSchedule(s); return err }))
	SetResources = config.NewString("timetravel.resources", "",
		config.Desc("Data in a point", "Ids of the services, databases and key-value stores whose data a point has, separated by commas. With a - before each: all but those, also what is added later. Empty: all that can."), scoped)
	SetKeepLast = config.NewInt("timetravel.keep.last", 10,
		config.Desc("Newest points", "How many of the newest points stay, however close together they were taken, such as those before several deployments in one hour. All four at 0: every point is kept."), config.Range(0, 10_000), scoped)
	SetKeepHourly = config.NewInt("timetravel.keep.hourly", 24,
		config.Desc("Hourly points", "For how many hours the newest point of each hour is kept. Hours without a point don't count."), config.Range(0, 10_000), scoped)
	SetKeepDaily = config.NewInt("timetravel.keep.daily", 7,
		config.Desc("Daily points", "For how many days the newest point of each day is kept."), config.Range(0, 10_000), scoped)
	SetKeepWeekly = config.NewInt("timetravel.keep.weekly", 4,
		config.Desc("Weekly points", "For how many weeks the newest point of each week is kept."), config.Range(0, 10_000), scoped)
	SetBeforeDeploy = config.NewBool("timetravel.before_deploy", false,
		config.Desc("Point before every deployment", "Take a point right before a deployment of a service, database or function starts."), scoped)
	SetUndoKeep = config.NewDuration("timetravel.undo.keep", 7*24*time.Hour,
		config.Desc("Undo window", "How long the data from before stays after an environment went back, and with it the undo. Then Kild deletes it, unless something uses it."), config.UnitOf("ms"), config.Range(60_000, 366*24*3_600_000), scoped)
	setGrace = config.NewDuration("timetravel.undo.grace", time.Hour,
		config.Desc("Second look", "How long after the undo window Kild looks again before it deletes the data from before. A clock that is wrong for a moment then deletes nothing."), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), config.IsAdvanced())
	setMinFree = config.NewInt("timetravel.disk.min_free", 15,
		config.Desc("Free disk for points", "Below this much free disk no point is taken and the oldest that nobody kept are deleted, one at a time."), config.UnitOf("%"), config.Range(0, 90), scoped)
	setMaxSpread = config.NewDuration("timetravel.max_spread", 5*time.Second,
		config.Desc("Largest spread of a point", "How far apart the parts of a point may be before the point is marked. Deployments made this close together share the point from before them."), config.UnitOf("ms"), config.Range(0, 3_600_000), scoped, config.IsAdvanced())
	setParallel = config.NewInt("timetravel.parallel", 2,
		config.Desc("Copies at once", "How many resources a run prepares at the same time."), config.Range(1, 64), config.IsAdvanced())
	setPrepare = config.NewDuration("timetravel.prepare.timeout", 6*time.Hour,
		config.Desc("Prepare timeout", "How long a run may prepare its copies. Then it ends, and nothing was changed."), config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000), scoped, config.IsAdvanced())
	setReady = config.NewDuration("timetravel.ready.timeout", 24*time.Hour,
		config.Desc("Ready timeout", "How long a prepared run waits for somebody to switch. Then it ends, and its copies are deleted."), config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000), scoped, config.IsAdvanced())
	setPoint = config.NewDuration("timetravel.point.timeout", 10*time.Minute,
		config.Desc("Point timeout", "How long taking one point may take."), config.UnitOf("ms"), config.Range(1_000, 24*3_600_000), scoped, config.IsAdvanced())
	setStop = config.NewDuration("timetravel.stop.timeout", 5*time.Minute,
		config.Desc("Stop timeout", "How long one resource may take to stop before a switch. Then the switch goes back."), config.UnitOf("ms"), config.Range(1_000, 24*3_600_000), config.IsAdvanced())
	setWait = config.NewDuration("timetravel.wait.timeout", 10*time.Minute,
		config.Desc("Wait timeout", "How long a switch waits for a deployment that can't start yet, for example because no machine has room. Then it goes back. Also how long the way back waits for a volume that can't leave its size group."), config.UnitOf("ms"), config.Range(1_000, 24*3_600_000), config.IsAdvanced())
	setCheck = config.NewDuration("timetravel.check_interval", 30*time.Second,
		config.Desc("Time travel check", "How often Kild looks which points are due and what can be deleted."), config.UnitOf("ms"), config.Range(1_000, 3_600_000), config.IsAdvanced())
	setJustGone = config.NewDuration("timetravel.plan.deleted_within", time.Hour,
		config.Desc("Deleted shortly before", "A plan names what was deleted this long before its moment or less, with the last moment at which it was there. 0: never."), config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped, config.IsAdvanced())
	setFollow = config.NewDuration("timetravel.follow.max", 50*time.Second,
		config.Desc("Longest wait for a run", "GET /v1/time-travel/{run}?wait= answers after this long at the latest. Keep it under the timeouts of your scripts, agents and proxies."), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setPoll = config.NewDuration("timetravel.poll_interval", time.Second,
		config.Desc("Time travel poll", "How often a run looks how far a restore is."), config.UnitOf("ms"), config.Range(20, 60_000), config.IsAdvanced())
)

// Place is where the volumes of a resource are, or will be.
type Place struct {
	Driver string // the volume driver's instance, without its machine
	ID     string // what really has the data: the driver, or a container backend that keeps volumes itself
	Name   string // in words: "v/btrfs"
	Node   string // the machine, in words; "" when there is only one
	Lost   string // why its data cannot be read now: a machine that does not answer
	Named  bool   // the container backend keeps them itself, and no driver sees what is in them
	Claims bool   // Kubernetes volume claims: a copy can't leave its environment
}

// Image says whether what a deployment ran is still there.
type Image int

// Images.
const (
	ImageThere Image = iota
	ImageGone        // and it can't be built again
	ImageBuild       // gone, and its commit is known
)

// Deploy is one deployment of a run. What it runs is, in this order: a whole
// earlier deployment again, the image of one with the settings of now, a commit,
// or what the settings say.
type Deploy struct {
	EnvironmentID, ResourceID string
	Again                     *domain.Deployment // with its variables and volumes
	Reuse                     *domain.Deployment // its image and commit
	Build                     *domain.Deployment // its commit only
	Hold                      bool               // it is made and doesn't start until somebody resumes it
	Let                       bool               // approvals, windows and dependencies were asked before the run, and don't hold it up now
	By, Title                 string
}

// Commit is one revision of an environment.
type Commit struct {
	EnvironmentID, By, Message string
	Edit                       func(now *domain.Revision) (*domain.Document, error)
	After                      func(tx store.Tx, rev int64) error // in the same transaction
}

// Host is what the server does for this package: the project, its deployments,
// and where data is.
type Host interface {
	// Where says where the volumes of a resource are as doc has it.
	Where(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string) (Place, error)
	// Ran says where a deployment had its volumes.
	Ran(ctx context.Context, d *domain.Deployment) (Place, error)
	// Volumes is the client of a volume driver.
	Volumes(driver string) (volumev1connect.VolumeServiceClient, error)
	// AsRan is resource id of now with all that only a deployment brings into
	// effect as it is in ran, the settings its deployment was made from. What
	// takes effect at once (addresses, who may open it) is as in now. behind: a
	// newer deployment did not serve. nil: there is no difference.
	AsRan(now, ran *domain.Document, id string, behind bool) *domain.Resource
	// Primary is the resource that has a database's data: itself, or in a
	// high-availability group the member that leads now.
	Primary(ctx context.Context, doc *domain.Document, resID string) string
	// Fits says why doc can't be deployed in env now: a port or an address
	// something else has by now, or a closed window.
	Fits(ctx context.Context, st store.Ops, env *domain.Environment, now, doc *domain.Document) error
	// Busy says what works with the environment and has to end first: a
	// deployment on its way, a restore, an upgrade, a volume that moves.
	Busy(ctx context.Context, st store.Ops, envID string) error
	// Image says whether what a deployment ran is still there.
	Image(ctx context.Context, d *domain.Deployment) (Image, error)
	// Vars are the variables a deployment ran with, secrets opened.
	Vars(ctx context.Context, d *domain.Deployment) (map[string]string, error)
	// Commit writes the next revision and stops for good what it has no more.
	Commit(ctx context.Context, c Commit) error
	// Open makes the environment of a copy with its first settings.
	Open(ctx context.Context, e *domain.Environment, doc *domain.Document, ids map[string]string, by, message string, after func(tx store.Tx) error) error
	// Deploy makes one deployment, in one transaction with after.
	Deploy(ctx context.Context, d Deploy, after func(tx store.Tx, id string) error) error
	// Stop ends what is on its way for a resource and pauses what runs, and
	// returns when none of it runs any more. forGood: it can't be started again,
	// and a machine that does not answer ends it when it is back. Nothing to stop
	// is fine. ErrSilent: all but what is on a machine that does not answer.
	Stop(ctx context.Context, envID, resID string, forGood bool) error
	// Start resumes a deployment and waits until it serves, or with hold until it
	// is made and paused. An error is ErrNotStarted when it ended without that,
	// and ErrWaiting when it can't go on yet.
	Start(ctx context.Context, envID, resID, depID string, hold bool) error
	// PauseRuns has an environment's workflow runs wait until ResumeRuns (D380).
	// An error says why one may still begin a step. Both may be called again.
	PauseRuns(ctx context.Context, envID string) error
	ResumeRuns(ctx context.Context, envID string) error
	// HoldRuns has those of a copy wait until a person lets them go on.
	HoldRuns(ctx context.Context, envID string) error
	// ActiveRuns counts the workflow runs that are not over, by service.
	ActiveRuns(ctx context.Context, envID string) (map[string]int, error)
	// Forget deletes what services left outside of their volumes, once nothing
	// brings them back: analytics, collected errors, workflow runs.
	Forget(ctx context.Context, envID string, services []string) error
}

// Errors of a Host's Start and Stop, with the reason.
var (
	ErrNotStarted = errors.New("it did not start")
	ErrWaiting    = errors.New("it waits") // for an approval, a machine with room: it starts by itself after that
	ErrSilent     = errors.New("it may still run")
)

// Backups is what core/backup does for a run.
type Backups interface {
	StartTravel(ctx context.Context, q backup.Travel) (*store.Restore, error)
	EndTravel(ctx context.Context, id string, keep bool) error
	CheckCopy(ctx context.Context, q backup.CopyCheck) (string, error)
}

// Archive says what continuous archives hold (core/pitr).
type Archive interface {
	Timelines(ctx context.Context, envID string) (map[string]*pitr.Timeline, error)
}

// Stores is what core/kvs does with key-value stores.
type Stores interface {
	BuiltInFor(projectID, envID string, doc *domain.Document, r *domain.Resource) (instance string, ok bool)
	Record(ctx context.Context, resID string) (*kvs.Record, error)
	Lock(envID string) (unlock func())
	CopyStore(ctx context.Context, projectID, from, to string) (bytes int64, err error)
	CheckStore(ctx context.Context, projectID, id string) error
	DropStore(ctx context.Context, projectID, id string) error
	Exchange(ctx context.Context, tx store.Ops, next kvs.Record) (before *kvs.Record, err error)
	Exchanged(before *kvs.Record, now kvs.Record)
}

// Notice is something people should know.
type Notice struct {
	Event, Title, Body       string // Event is timetravel.done, .failed, .ready or .points_paused
	Bad                      bool
	ProjectID, EnvironmentID string
	Run                      string   // "" when it is about points
	Copy                     string   // the environment to look at, once it is ready
	By                       []string // who asked: they hear of it also when all went well
}

// Options wire a Manager.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Host    Host
	Backups Backups
	Archive Archive // nil: there is none
	Stores  Stores
	Logger  *slog.Logger
	Notify  func(ctx context.Context, n Notice)
	Now     func() time.Time // tests
}

// Manager takes points and drives runs.
type Manager struct {
	Options
	mu     sync.Mutex
	runs   map[string]context.CancelFunc // what this process drives, by run
	taking map[string]bool               // environments whose points somebody works with now, or that switch
	later  map[string]time.Time          // environment → when its next point may be tried, after one failed
	wake   chan struct{}
	ended  <-chan struct{} // closed once the server stops; nil until Run
	wg     sync.WaitGroup
	crash  func(at string) error // tests: stop here as if the server had died

	looks  sync.Mutex
	looked map[string]seen // the runs that somebody waits for, by id
}

// seen is a run as somebody read it.
type seen struct {
	run *run
	at  time.Time
}

// New builds the manager. Run starts it.
func New(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	o.Logger = o.Logger.With("area", "timetravel")
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Notify == nil {
		o.Notify = func(context.Context, Notice) {}
	}
	return &Manager{Options: o, runs: map[string]context.CancelFunc{}, taking: map[string]bool{}, later: map[string]time.Time{}, looked: map[string]seen{}, wake: make(chan struct{}, 1)}
}

func (m *Manager) now() time.Time { return m.Now().UTC().Truncate(time.Millisecond) }

// at is where a test may stop the server.
func (m *Manager) at(step string) error {
	if m.crash == nil {
		return nil
	}
	return m.crash(step)
}

// Wake looks at once at what there is to do, and not at the next look
// (timetravel.check_interval).
func (m *Manager) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run takes the points that are due and drives every open run until ctx ends.
// What the last run of the server did not finish goes on.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.ended = ctx.Done()
	m.mu.Unlock()
	defer m.wg.Wait()
	for {
		if err := m.pass(ctx); err != nil && ctx.Err() == nil {
			m.Logger.Error("points in time could not be looked at", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-time.After(setCheck.Get(m.Config, config.Instance)):
		}
	}
}

// pass looks once at everything there is to do.
func (m *Manager) pass(ctx context.Context) error {
	runs, err := all[run](ctx, m.Store, KindRun)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.open() || !r.Work.Clean {
			m.drive(ctx, r.ID)
		}
	}
	return m.points(ctx, runs)
}

// place is an environment with what a call about it needs.
type place struct {
	env   *domain.Environment
	proj  *domain.Project
	chain config.Chain
}

func (m *Manager) placeOf(ctx context.Context, st store.Ops, envID string) (*place, error) {
	e, err := st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, err
	}
	p, err := st.GetProject(ctx, e.ProjectID)
	if err != nil {
		return nil, err
	}
	return placed(e, p), nil
}

func placed(e *domain.Environment, p *domain.Project) *place {
	return &place{e, p, config.Chain{{Scope: config.ScopeEnvironment, ID: e.ID}, {Scope: config.ScopeProject, ID: p.ID}, {Scope: config.ScopeWorkspace, ID: p.WorkspaceID}, {Scope: config.ScopeInstance}}}
}

// ---- records ----

// all reads every record of a kind, or those of some environments.
func all[T any](ctx context.Context, st store.Ops, kind string, envIDs ...string) ([]*T, error) {
	f := store.RecordFilter{Kind: kind}
	if len(envIDs) > 0 {
		f.Scope, f.ScopeIDs = scope, envIDs
	}
	var out []*T
	p := store.Page{Limit: 1000}
	for {
		l, err := st.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			v := new(T)
			if err := json.Unmarshal(rec.Data, v); err != nil {
				return nil, fmt.Errorf("the record %s of %s can't be read: %w", rec.ID, kind, err)
			}
			out = append(out, v)
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

func get[T any](ctx context.Context, st store.Ops, kind, id string) (*T, error) {
	rec, err := st.GetRecord(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	v := new(T)
	return v, json.Unmarshal(rec.Data, v)
}

func put(ctx context.Context, tx store.Ops, kind, id, envID string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: kind, ID: id, Scope: scope, ScopeID: envID, Data: raw})
}

// ---- words ----

// Problem is an error with what, why and how to fix it.
type Problem = backup.Problem

func problem(code, what, why, fix string, err error) *Problem {
	return backup.NewProblem(code, what, why, fix, err)
}

// asProblem keeps a Problem and explains anything else.
func asProblem(err error, code, what string) *Problem {
	var p *Problem
	if errors.As(err, &p) {
		return p
	}
	why := strings.TrimSpace(err.Error())
	if why != "" && !strings.ContainsAny(why[len(why)-1:], ".!?") {
		why += "."
	}
	if diskFull(why) {
		return problem("disk_full", what, "The disk is full: "+why, "Free space on the machine (old points, old backups, unused images and volumes), then start again.", err)
	}
	return problem(code, what, why, "Try again. If it goes on, kild doctor says what is wrong with the machine.", err)
}

func diskFull(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "no space left") || strings.Contains(s, "disk quota exceeded") || strings.Contains(s, "out of space") || strings.Contains(s, "disk is full")
}

// inWords is what is wrong with settings, with names in the places of ids, in one line.
func inWords(err error, doc *domain.Document) string {
	s := strings.ReplaceAll(err.Error(), "\n", "; ")
	for id, r := range doc.Resources {
		if r != nil {
			s = strings.ReplaceAll(s, id, r.Name)
		}
	}
	return s
}

// Length is a length of time in words: 7 days, 36 hours, 90 minutes.
func Length(d time.Duration) string {
	for _, u := range []struct {
		of   time.Duration
		name string
	}{{24 * time.Hour, "day"}, {time.Hour, "hour"}, {time.Minute, "minute"}, {time.Second, "second"}} {
		switch n := d / u.of; {
		case n == 0 || d%u.of != 0:
		case n == 1:
			return "1 " + u.name
		default:
			return fmt.Sprintf("%d %ss", n, u.name)
		}
	}
	return d.String()
}

func names(list []string) string {
	switch len(list) {
	case 0:
		return ""
	case 1:
		return list[0]
	}
	return strings.Join(list[:len(list)-1], ", ") + " and " + list[len(list)-1]
}

func sortedIDs(doc *domain.Document) []string {
	ids := make([]string, 0, len(doc.Resources))
	for id, r := range doc.Resources {
		if r != nil {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		if c := strings.Compare(doc.Resources[a].Name, doc.Resources[b].Name); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return ids
}
