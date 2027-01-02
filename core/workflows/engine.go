// Package workflows runs durable workflows (D380): functions of an app whose
// steps are stored one by one, so that after a crash, a deploy or a week of
// waiting the run goes on after the last finished step.
//
// The app holds the code, Kild the state. Kild asks the app to run the
// function from its start and gives it the results so far; the SDK hands them
// out and stops at the first step that has none (protocol.go). Every answer is
// one transaction that stores what was done together with what is to do next
// (store.go), so a crash at any point leaves nothing half done and nothing
// forgotten: what was asked and not answered is simply still in `todo`.
//
// Every environment has a file and a loop of its own (loop.go): a preview
// cannot fill, slow down or damage the file of production. Only the places for
// requests are shared (places.go).
//
// Rules the code keeps, each from a failure somebody else had
// (docs/36, section workflows, has the list with sources):
//   - Nothing is marked as running in the file. After a start whatever is in
//     todo is asked again, and no lease has to run out.
//   - A schedule's next time is written in the transaction that starts the run.
//   - A run is bound to its version before anything of it is asked there, and
//     goes on there (versions.go) for as long as that version is kept (D434).
//   - A request is made when it is sent (request.go), so that nothing begins
//     from what was true before it had to wait.
//   - An app that was not reached costs no try. The service waits as a whole,
//     and the one that was refused goes to the back.
//   - A result that cannot be stored is kept and stored later, never dropped.
//   - One run that cannot be read or answered stops alone.
package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/projdb"
	"github.com/oxums/kild/core/queue"
)

var instance = config.Instance

// Events for notifications, webhooks and automations.
const (
	EventFailed = "workflow.failed"
	EventStuck  = "workflow.stuck"
)

func init() {
	for _, e := range []notify.EventType{
		{Name: EventFailed, Group: "Workflows", Title: "Workflow failed", Description: "Runs of a workflow failed for good. At most one notice per workflow in workflows.notify.interval.", Severity: notify.Warning},
		{Name: EventStuck, Group: "Workflows", Title: "Workflow is stuck", Description: "Runs of a workflow cannot go on by themselves: their version is gone, their code has changed, their file was damaged, or the app was not reachable for workflows.stuck.after.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(e)
	}
}

// Place is a deployment of a service.
type Place struct {
	Project, Env, Service, Deployment string
	// Moves: a run cannot stay on an older deployment, because the service has a volume.
	Moves bool
	// Old: it was replaced, and is there for the runs that began in it.
	Old bool
}

// Apps is how the engine reaches the apps.
type Apps interface {
	// Current is the deployment that answers requests of a service now.
	Current(ctx context.Context, project, env, service string) (Place, error)
	// GoesOn is where a run goes on that began in a deployment: there, as long as that can be asked, else
	// in the one that runs now, if it is the same program (after a rollback, a changed variable or a move
	// to another machine). ErrVersionGone: nowhere by itself. The place is then the one that runs now.
	GoesOn(ctx context.Context, project, env, service, began string) (Place, error)
	// Ended says why a deployment broke off its answer, if that was not its own doing: it was
	// replaced, paused or restarted by hand. Empty: it should be running, so the app has failed.
	Ended(ctx context.Context, p Place) (why string, err error)
	// Call sends a request to exactly this deployment, and wakes it if it sleeps. An
	// *Unreached means that the app did not get it. An error of p.Open comes back as it is.
	Call(ctx context.Context, to Place, p Post) (*Raw, error)
	// Key signs requests to a deployment.
	Key(p Place) (string, error)
	// ServiceID finds a service of an environment by its name.
	ServiceID(env, name string) string
}

// Post is a request to an app.
type Post struct {
	What string // names it for people: the workflow and the step
	// Key: if an answer was lost, or Kild started anew, the same is asked again with the same
	// key. The replica that got it the first time may still work on it, or know the result.
	Key    string
	Header http.Header // what is known before Open
	// Open makes the request. Call it when the app is awake and not before: that may have
	// taken long, and what is sent is what is true now. Who sends it again calls it again.
	// Tell the body as soon as the app has all of it, and close it once it is not in memory
	// any more. Calling Open again and the end of Call do both.
	Open    func() (http.Header, *Body, error)
	Begun   func()                       // the app has begun to answer
	Timeout time.Duration                // for the answer, from when the app has the request
	Limit   int64                        // of the answer, in bytes
	Doing   func(step string, undo bool) // learns which step the app does, and whether its code can undo it, if the answer takes long
}

// Notice is news for people.
type Notice struct {
	Event                           string
	Project, Env, Service, Workflow string
	Runs                            []string // the newest first, at most 20 of Count
	Count                           int
	Reason                          string
}

// DB is what the engine needs of projdb.Manager.
type DB interface {
	Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error
	Snapshot(ctx context.Context, project, name string, fn func(q projdb.Querier) error) error
	Exists(project, name string) bool
	Damaged(project, name string) (last time.Time, err error)
	Delete(ctx context.Context, project, name string) error
	Files(project, name string) []string
	Projects(name string) []string
}

// Options connect the engine to the server.
type Options struct {
	DB     DB
	Config *config.Resolver
	Log    *slog.Logger
	Apps   Apps
	// Chain is where the settings of an environment come from.
	Chain func(project, env string) config.Chain
	// Changed says which runs of an environment changed, at most every workflows.live.interval. None: something else, or too many.
	Changed func(project, env string, runs []string)
	Tell    func(ctx context.Context, n Notice)
	// Called is told of every request that was answered or failed and has a span (workflows.traces).
	Called func(c Called)
	// Marked is told what happened to runs and steps, for traces and queries. It must not block.
	Marked func(l []*Milestone)
	// Counted is told every workflows.metrics.interval how much is in progress. It must not block.
	Counted func(project, env string, at time.Time, l []Reading)
	// Queue is where the messages come from that start workflows. nil: none do.
	Queue queue.Queue
	Now   func() time.Time
	speed float64 // of Now against the timers, for tests. 0: the same
}

// Called is one request to an app: a span of the run's trace.
type Called struct {
	Place
	Run, Workflow             string
	Step                      string // the one that ran. "": only the code between the steps did
	Attempt                   int
	TraceID, SpanID, ParentID string
	Start, End                time.Time
	Err                       error
}

// Engine runs the workflows of all projects.
type Engine struct {
	o     Options
	calls context.Context // of the requests to apps
	cut   context.CancelFunc
	wg    sync.WaitGroup

	mu       sync.Mutex
	units    map[[2]string]*unit // by project and environment
	homes    map[string]string   // run → environment, of those that were looked at
	stopping chan struct{}

	places       places
	small, large *memory // of the requests that are being sent
}

// New makes an engine. Runs that are due go on as soon as their environment is touched, all of them with Run.
func New(o Options) *Engine {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Chain == nil {
		o.Chain = func(project, env string) config.Chain {
			return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: project}, {Scope: config.ScopeEnvironment, ID: env}}
		}
	}
	if o.Changed == nil {
		o.Changed = func(string, string, []string) {}
	}
	if o.Tell == nil {
		o.Tell = func(context.Context, Notice) {}
	}
	if o.Called == nil {
		o.Called = func(Called) {}
	}
	if o.Marked == nil {
		o.Marked = func([]*Milestone) {}
	}
	if o.Counted == nil {
		o.Counted = func(string, string, time.Time, []Reading) {}
	}
	e := &Engine{o: o, units: map[[2]string]*unit{}, homes: map[string]string{}, stopping: make(chan struct{}),
		places: places{held: map[string]int{}}, small: newMemory(), large: newMemory()}
	e.calls, e.cut = context.WithCancel(context.Background())
	o.Config.OnChange(func(_ config.Ref, key string) {
		if strings.HasPrefix(key, "workflows.") || key == projdb.SetFileMax.Key {
			e.Poke()
		}
	})
	return e
}

// Run goes on with everything there is until ctx ends, and then lets the steps that run finish for a while.
func (e *Engine) Run(ctx context.Context) {
	for _, project := range e.o.DB.Projects(File) {
		e.all(project)
	}
	e.measure(ctx)
	e.mu.Lock()
	close(e.stopping)
	e.mu.Unlock()
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	t := time.NewTimer(SetShutdown.Get(e.o.Config, instance))
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		// The apps go on with these steps, and give their results when they are asked again.
		e.cut()
		<-done
	}
	e.cut()
	e.count(ctx, e.o.Now())
}

func (e *Engine) stops() bool {
	select {
	case <-e.stopping:
		return true
	default:
		return false
	}
}

// Poke makes every environment look again: the settings or the clock changed.
func (e *Engine) Poke() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, u := range e.units {
		u.mu.Lock()
		u.lim = nil
		u.changes++
		u.mu.Unlock()
		u.poke()
	}
}

// at is an environment, for whoever is going to write to it.
func (e *Engine) at(project, env string) *unit {
	e.mu.Lock()
	defer e.mu.Unlock()
	k := [2]string{project, env}
	u := e.units[k]
	if u == nil {
		u = &unit{e: e, project: project, env: env, file: fileOf(env), wake: make(chan struct{}, 1), lanes: map[string]*lane{}, busy: map[item]*flight{}, holds: map[string]int{},
			current: map[string]string{}, asks: map[string]*asking{}, saidAt: map[string]time.Time{}, problems: map[string]problem{}, dirty: map[string]struct{}{}}
		u.meter.since, u.meter.stale = e.o.Now(), true
		e.units[k] = u
		if !e.stops() {
			e.wg.Add(1)
			go u.loop()
		}
	}
	return u
}

// have is an environment if it has workflows, else nil, which has nothing to read.
func (e *Engine) have(project, env string) *unit {
	e.mu.Lock()
	u := e.units[[2]string{project, env}]
	e.mu.Unlock()
	if u == nil && e.o.DB.Exists(project, fileOf(env)) {
		u = e.at(project, env)
	}
	return u
}

// all are the environments of a project that have workflows.
func (e *Engine) all(project string) (out []*unit) {
	for _, file := range e.o.DB.Files(project, File) {
		if env, ok := strings.CutPrefix(file, File+"_"); ok {
			out = append(out, e.at(project, env))
		}
	}
	return out
}

// Drop forgets a project that is deleted, and never blocks. Call it before its files are removed.
func (e *Engine) Drop(project string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, u := range e.units {
		if k[0] == project {
			delete(e.units, k)
			u.quit()
		}
	}
}

// DropEnvironment deletes the workflows of an environment that was deleted, with all their runs.
func (e *Engine) DropEnvironment(project, env string) error {
	k := [2]string{project, env}
	e.mu.Lock()
	u := e.units[k]
	delete(e.units, k)
	e.mu.Unlock()
	if u != nil {
		u.quit()
		u.writing.Lock() // what is being stored now is through, and nothing comes after it to make the file again
		defer u.writing.Unlock()
	}
	return e.o.DB.Delete(context.Background(), project, fileOf(env))
}

// ---- an environment ----

type item struct {
	run string
	pos int
}

// unit is an environment: its file, the loop that does what is due in it, and its requests.
type unit struct {
	e                  *Engine
	project, env, file string
	wake               chan struct{}
	writing            sync.RWMutex // every write holds it for reading, and the end of the file for writing

	// Only the loop uses these. Times are by the clock on the wall.
	last                                 int64     // ms, when it last looked at the clock
	fits                                 bool      // nothing in the file is later than the clock says
	back                                 bool      // it was seen how the clock was set back
	doubt                                time.Time // since when it waits for the clock to become right
	sweepAt, sleepsAt, timesAt, noticeAt time.Time
	linesAt                              time.Time
	readers                              map[string]context.CancelFunc // of queues, by name (trigger.go)

	mu        sync.Mutex
	gone      bool
	opened    bool              // what was on its way when Kild was stopped is noted (tx.unheard)
	current   map[string]string // service → the deployment that runs now
	remembers bool              // which ones ran when Kild was stopped
	lanes     map[string]*lane
	busy      map[item]*flight
	lim       *limits
	holds     map[string]int // runs whose undo is being stored (tx.hold)
	changes   int            // of the settings
	asks      map[string]*asking
	drops     int // how often services were turned off or deleted
	saidAt    map[string]time.Time
	problems  map[string]problem  // by what has it
	dirty     map[string]struct{} // runs that changed and nobody was told
	many      bool                // more than can be named
	flushAt   time.Time
	timer     *time.Timer
	passes    int // the loop made, for tests that wait for one
	meter     meter
}

// limits are the settings of an environment.
type limits struct {
	concurrency, retries, maxResult, maxState, maxSteps          int
	timeout, maxTimeout, backoff, backoffMax, patience, maxSleep time.Duration
	eventKeep, retention, versionAge                             time.Duration
	onGone                                                       string
	keepWaiting, traces, counts                                  bool
	sample, traceSteps, countSteps, maxWaiting                   int
}

func (u *unit) limits() *limits {
	u.mu.Lock()
	l, n := u.lim, u.changes
	u.mu.Unlock()
	if l != nil {
		return l
	}
	cfg, c := u.e.o.Config, u.e.o.Chain(u.project, u.env)
	l = &limits{concurrency: SetConcurrency.Get(cfg, c), retries: SetRetries.Get(cfg, c), maxResult: SetMaxResult.Get(cfg, c), maxState: SetMaxState.Get(cfg, c), maxSteps: SetMaxSteps.Get(cfg, c),
		timeout: SetTimeout.Get(cfg, c), maxTimeout: SetMaxTimeout.Get(cfg, c), backoff: SetBackoff.Get(cfg, c), backoffMax: SetBackoffMax.Get(cfg, c), patience: SetPatience.Get(cfg, c),
		maxSleep: SetMaxSleep.Get(cfg, c), eventKeep: SetEventKeep.Get(cfg, c), retention: SetRetention.Get(cfg, c), traces: SetTraces.Get(cfg, c), sample: SetTraceSample.Get(cfg, c), traceSteps: SetTraceSteps.Get(cfg, c), counts: SetCounts.Get(cfg, c), countSteps: SetCountSteps.Get(cfg, c),
		onGone: SetOnGone.Get(cfg, c), versionAge: SetVersionAge.Get(cfg, c), keepWaiting: SetKeepWaiting.Get(cfg, c), maxWaiting: SetMaxWaiting.Get(cfg, c)}
	u.mu.Lock()
	if u.changes == n { // else they may be the ones from before the change
		u.lim = l
	}
	u.mu.Unlock()
	return l
}

// tries is how often and how long (ms) a step may try: what its code says, else
// its workflow in the version it is in, else the settings. Without a step it is about the function itself.
func (u *unit) tries(ctx context.Context, q projdb.Querier, r *run, a *Asked) (retries int, timeout int64) {
	lim := u.limits()
	retries, timeout = lim.retries, lim.timeout.Milliseconds()
	var n sql.NullInt64
	var ms int64
	if err := q.QueryRowContext(ctx, `SELECT retries, timeout FROM versions WHERE deployment = ?1 AND name = ?2
	    UNION ALL SELECT retries, timeout FROM definitions WHERE service = ?3 AND name = ?2 LIMIT 1`, r.Deployment, r.Name, r.Service).Scan(&n, &ms); err == nil {
		if n.Valid {
			retries = int(n.Int64)
		}
		if ms > 0 {
			timeout = ms
		}
	}
	if a != nil {
		if a.Retries != nil {
			retries = *a.Retries
		}
		if a.TimeoutMs > 0 {
			timeout = a.TimeoutMs
		}
	}
	return min(max(retries, 0), 100), min(max(timeout, 1000), lim.maxTimeout.Milliseconds())
}

// crowd: so many are due at once that they are spread.
func (u *unit) crowd(n int) bool {
	return n > SetWorkers.Get(u.e.o.Config, instance) && SetSpread.Get(u.e.o.Config, instance) > 0
}

// spread gives n runs that are due at once their share of the catch-up time each.
func (u *unit) spread(n int) func() int64 {
	if !u.crowd(n) {
		return func() int64 { return 0 }
	}
	over := SetSpread.Get(u.e.o.Config, instance).Milliseconds()
	return func() int64 { return rand.Int64N(over) }
}

func (u *unit) serviceID(name string) string {
	if name == "" {
		return ""
	}
	if id := u.e.o.Apps.ServiceID(u.env, name); id != "" {
		return id
	}
	return name
}

func (u *unit) poke() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *unit) quit() {
	u.mu.Lock()
	u.gone = true
	u.mu.Unlock()
	u.poke()
}

func (u *unit) isGone() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gone
}

// ErrGone: the project or the environment was deleted.
var ErrGone = errors.New("the environment is gone")

// passing: errors of the disk, which go away when somebody repairs it, and a full file.
func passing(err error) bool { return projdb.IsPassing(err) || errors.Is(err, ErrNearlyFull) }

// write runs fn in one transaction, and makes room for it if the file has none. On a full disk deleting does not
// help. fn may run several times, so it changes nothing but the transaction.
func (u *unit) write(fn func(t *tx) error) error {
	for tight, again := false, false; ; again = true {
		err := u.once(tight, fn)
		if tight || errors.Is(err, projdb.ErrDiskFull) || !projdb.IsFull(err) && !errors.Is(err, ErrNearlyFull) {
			return err
		}
		n, roomErr := u.makeRoom(err, again)
		if roomErr != nil {
			u.trouble("making room in the file", roomErr)
			return err
		}
		tight = n == 0
	}
}

func (u *unit) once(tight bool, fn func(t *tx) error) error {
	u.writing.RLock()
	defer u.writing.RUnlock()
	if u.isGone() {
		return ErrGone
	}
	u.mu.Lock()
	opened := u.opened
	u.mu.Unlock()
	var held []string
	defer func() { u.letGo(held) }()
	var t *tx
	// Not the caller's context: a commit that went through and is reported as failed would be done twice.
	ctx := context.Background()
	err := u.e.o.DB.Write(ctx, u.project, u.file, func(x *sql.Tx) (err error) {
		defer func() { // this is the goroutine of the file, for everybody
			if r := recover(); r != nil {
				err = fmt.Errorf("a mistake in Kild, please report it: %v\n%s", r, debug.Stack())
			}
		}()
		t = &tx{Tx: x, ctx: ctx, u: u, now: u.e.o.Now().UnixMilli(), changed: map[string]struct{}{}, tight: tight, held: &held}
		if !opened {
			if err := t.unheard(); err != nil {
				return err
			}
		}
		if err := fn(t); err != nil {
			return err
		}
		return t.serveAll() // places that were given back are taken in the same moment
	})
	if err == nil && !opened {
		u.mu.Lock()
		u.opened = true
		u.mu.Unlock()
	}
	if err == nil && len(t.changed) > 0 {
		u.meter.changed()
		u.tell(t.changed)
		u.poke()
	}
	if err == nil && len(t.marks) > 0 {
		u.e.o.Marked(t.marks)
	}
	return err
}

func (u *unit) read(ctx context.Context, fn func(q projdb.Querier) error) error {
	if u == nil || !u.e.o.DB.Exists(u.project, u.file) {
		return sql.ErrNoRows // and make no file for a look
	}
	return u.e.o.DB.Snapshot(ctx, u.project, u.file, fn)
}

// maxTold is how many changed runs are named to open pages. With more they load again.
const maxTold = 100

// tell gives open pages the runs that changed: at once, then at most every workflows.live.interval.
func (u *unit) tell(ids map[string]struct{}) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for id := range ids {
		if len(u.dirty) >= maxTold {
			u.many = true
			break
		}
		u.dirty[id] = struct{}{}
	}
	if u.timer == nil {
		u.timer = time.AfterFunc(time.Until(u.flushAt), u.flush)
	}
}

func (u *unit) flush() {
	u.mu.Lock()
	ids := make([]string, 0, len(u.dirty))
	for id := range u.dirty {
		if ids = append(ids, id); id == "" {
			u.many = true // more than runs changed
		}
	}
	if u.many {
		ids = nil
	}
	clear(u.dirty)
	u.many, u.timer, u.flushAt = false, nil, time.Now().Add(SetLive.Get(u.e.o.Config, instance))
	gone := u.gone
	u.mu.Unlock()
	if !gone {
		u.e.o.Changed(u.project, u.env, ids)
	}
}

// ---- what is wrong ----

// problem is what people see while something cannot be stored.
type problem struct {
	text  string
	until time.Time // zero: until it works again
}

// fails says that something cannot be stored now, and logs it at most once a minute.
func (u *unit) fails(source, doing string, err error) {
	if errors.Is(err, ErrGone) || errors.Is(err, projdb.ErrClosed) {
		return
	}
	u.says(source, err)
	u.trouble(doing, err)
}

// says shows a problem on the page, and puts it into no log.
func (u *unit) says(source string, err error) {
	u.mu.Lock()
	u.problems[source] = problem{text: upper(err.Error())}
	u.mu.Unlock()
}

func (u *unit) works(source string) {
	u.mu.Lock()
	delete(u.problems, source)
	u.mu.Unlock()
}

// wrong is what cannot be stored now, each thing once. all: and what was wrong lately.
func (u *unit) wrong(all bool) (out []string) {
	now := u.e.o.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, p := range u.problems {
		if (p.until.IsZero() || all && now.Before(p.until)) && !slices.Contains(out, p.text) {
			out = append(out, p.text)
		}
	}
	slices.Sort(out)
	return out
}

func (u *unit) trouble(doing string, err error) {
	if errors.Is(err, ErrGone) || errors.Is(err, projdb.ErrClosed) {
		return
	}
	now := time.Now()
	u.mu.Lock()
	again := now.Sub(u.saidAt["log "+doing]) < time.Minute
	if !again {
		u.saidAt["log "+doing] = now
	}
	u.mu.Unlock()
	if !again {
		u.e.o.Log.Error("workflows: "+doing+" failed; it is tried again", "project", u.project, "environment", u.env, "err", err)
	}
}
