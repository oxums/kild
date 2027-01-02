package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/projdb"
	"github.com/oxums/kild/core/queue"
	"github.com/oxums/kild/core/webhooks/outbound"
)

func TestMain(m *testing.M) {
	durable = "NORMAL" // a killed process loses nothing with it; only a power cut would
	wakeBatch = 50     // several batches with few runs: SQLite is very slow under the race detector
	os.Exit(m.Run())
}

const (
	prj = "prj_1"
	env = "env_1"
	svc = "svc_1"
)

// ---- an app ----

// fakeApp is an app with an SDK that replays functions, in Go. It is what
// PROTOCOL.md says; the SDK's own tests check the real one against the same.
type fakeApp struct {
	t  testing.TB
	mu sync.Mutex
	// Which deployment runs, and its code.
	current map[string]string // service → deployment
	code    map[string]map[string]*flow
	kept    map[string]bool // deployments that were replaced and stay for their runs
	moves   bool
	key     string
	// down makes requests fail before the app gets them, lost after it has worked.
	down  func(req *Request) error
	lost  func(req *Request) error
	raw   func(req *Request) *Raw // answers instead of the SDK
	ended map[string]string       // deployment → why it breaks off its answers

	done    map[string]int  // run/step → how often its code ran to its end
	begun   map[string]int  // run/step → how often it began
	calls   int             // requests that arrived
	replays map[string]int  // run → requests for the function
	flying  int             // requests now
	most    int             // at once
	memory  map[string]memo // results of steps, like the SDK remembers them. nil: forgets
}

// memo is a result that Kild may not have yet (rule 8 of PROTOCOL.md).
type memo struct {
	asked   int64
	retried string
	result  json.RawMessage
}

type flow struct {
	fn      func(c *C) (any, error)
	on      []Trigger
	retries *int
	timeout int64
	rules   // limit and rate
}

func newApp(t testing.TB) *fakeApp {
	return &fakeApp{t: t, current: map[string]string{svc: "dep_1"}, code: map[string]map[string]*flow{"dep_1": {}}, kept: map[string]bool{}, key: outbound.NewSecret(),
		done: map[string]int{}, begun: map[string]int{}, replays: map[string]int{}, ended: map[string]string{}}
}

func (a *fakeApp) Current(_ context.Context, project, env, service string) (Place, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.current[service]
	if d == "" {
		return Place{}, &Unreached{Reason: "It is not running."}
	}
	return Place{Project: project, Env: env, Service: service, Deployment: d, Moves: a.moves}, nil
}

// GoesOn: a run stays in a deployment that is kept, or goes on in one that got the same code, and no copy of it.
func (a *fakeApp) GoesOn(ctx context.Context, project, env, service, began string) (Place, error) {
	a.mu.Lock()
	kept := a.kept[began]
	a.mu.Unlock()
	if kept {
		return Place{Project: project, Env: env, Service: service, Deployment: began, Old: true}, nil
	}
	now, err := a.Current(ctx, project, env, service)
	if err != nil || now.Deployment == began || a.sameCode(began, now.Deployment) {
		return now, err
	}
	return now, ErrVersionGone
}

func (a *fakeApp) sameCode(x, y string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.code[x] != nil && fmt.Sprintf("%p", a.code[x]) == fmt.Sprintf("%p", a.code[y])
}

func (a *fakeApp) Ended(_ context.Context, p Place) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ended[p.Deployment], nil
}

func (a *fakeApp) Key(Place) (string, error)       { return a.key, nil }
func (a *fakeApp) ServiceID(_, name string) string { return map[string]string{"other": "svc_2"}[name] }

func (a *fakeApp) Call(ctx context.Context, to Place, p Post) (*Raw, error) {
	h, made, err := p.Open()
	if err != nil {
		return nil, err
	}
	body := made.Bytes()
	_ = made.Close()
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	at, _ := strconv.ParseInt(h.Get("webhook-timestamp"), 10, 64) // the test's clock is another one
	if err := outbound.Verify(a.key, h, body, time.Minute, time.Unix(at, 0)); err != nil {
		a.t.Errorf("a request without a good signature: %v", err)
	}
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		a.t.Errorf("a request that is no JSON: %v", err)
	}
	a.mu.Lock()
	down, lost, raw := a.down, a.lost, a.raw
	a.mu.Unlock()
	if down != nil {
		if err := down(&req); err != nil {
			return nil, err
		}
	}
	a.mu.Lock()
	a.calls++
	a.flying++
	a.most = max(a.most, a.flying)
	if req.Type == "run" {
		a.replays[req.Run.ID]++
	}
	code := a.code[to.Deployment]
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.flying--
		a.mu.Unlock()
	}()
	if raw != nil {
		if r := raw(&req); r != nil {
			return r, nil
		}
	}
	p.Begun()
	ans := a.handle(ctx, code, &req, p.Doing)
	if lost != nil {
		if err := lost(&req); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err // the connection is closed; the work is done
	}
	b, err := json.Marshal(ans)
	if err != nil {
		a.t.Error(err)
	}
	return &Raw{Status: ans.Status, Header: http.Header{Mark: {"1"}}, Body: b}, nil
}

// ran, began, asked and set are for tests, while the app works.
func (a *fakeApp) ran(step string) int   { a.mu.Lock(); defer a.mu.Unlock(); return a.done[step] }
func (a *fakeApp) began(step string) int { a.mu.Lock(); defer a.mu.Unlock(); return a.begun[step] }
func (a *fakeApp) asked() int            { a.mu.Lock(); defer a.mu.Unlock(); return a.calls }
func (a *fakeApp) peak() int             { a.mu.Lock(); defer a.mu.Unlock(); return a.most }
func (a *fakeApp) all() map[string]int   { a.mu.Lock(); defer a.mu.Unlock(); return maps.Clone(a.done) }
func (a *fakeApp) set(fn func())         { a.mu.Lock(); defer a.mu.Unlock(); fn() }

type suspended struct{}

// C is what a function in a test gets.
type C struct {
	app     *fakeApp
	ctx     context.Context
	req     *Request
	have    map[string]*StepInfo
	names   map[string]int
	touched map[string]bool
	asked   []Asked
	seen    int // seq of the last result that was handed out
	last    int // and of the last one there is
	fns     map[string]func() (any, error)
	undo    map[string]func(*UndoInfo) error
	ran     *Asked
}

type stepError struct {
	e    Error
	step string
}

func (e *stepError) Error() string { return e.e.Message }

func (a *fakeApp) handle(ctx context.Context, code map[string]*flow, req *Request, doing func(string, bool)) (ans *Answer) {
	if req.Type == "describe" {
		ans := &Answer{Status: 200, SDK: "fake/1"}
		for _, n := range slices.Sorted(maps.Keys(code)) {
			ans.Workflows = append(ans.Workflows, Definition{Name: n, On: code[n].on, Retries: code[n].retries, TimeoutMs: code[n].timeout, rules: code[n].rules})
		}
		return ans
	}
	f := code[req.Workflow]
	if f == nil {
		ans := &Answer{Status: 404}
		for _, n := range slices.Sorted(maps.Keys(code)) {
			ans.Workflows = append(ans.Workflows, Definition{Name: n})
		}
		return ans
	}
	c := &C{app: a, ctx: ctx, req: req, have: map[string]*StepInfo{}, names: map[string]int{}, touched: map[string]bool{}, fns: map[string]func() (any, error){}, undo: map[string]func(*UndoInfo) error{}}
	open := 0
	for i := range req.Steps {
		c.have[req.Steps[i].ID], c.last = &req.Steps[i], max(c.last, req.Steps[i].Seq)
		if req.Steps[i].State == StepOpen {
			open++
		}
	}
	res, err, ended := c.play(f.fn)
	if req.Type == "step" || req.Type == "undo" {
		if c.ran == nil {
			return &Answer{Status: 409, Mismatch: &Mismatch{Position: len(req.Steps), Was: req.Step}}
		}
		return &Answer{Status: 206, Steps: []Asked{*c.ran}}
	}
	for _, s := range req.Steps {
		if !c.touched[s.ID] {
			m := &Mismatch{Position: s.Position, Was: s.ID}
			if len(c.asked) > 0 {
				m.Is = c.asked[0].ID
			}
			return &Answer{Status: 409, Mismatch: m}
		}
	}
	if len(c.asked) > 0 && (!ended || err == nil) { // a function that fails leaves out what it had just asked for
		if len(c.asked) == 1 && c.asked[0].Kind == KindRun && open == 0 && !req.Announce {
			doing(c.asked[0].ID, c.asked[0].Undo)
			a, b := &c.asked[0], c.work(c.asked[0]) // the rest goes along, as in the SDK
			a.State, a.Result, a.Error, a.Final = b.State, b.Result, b.Error, b.Final
		}
		return &Answer{Status: 206, Steps: c.asked}
	}
	if !ended {
		return &Answer{Status: 206}
	}
	if err != nil {
		e := &Error{Message: err.Error()}
		var se *stepError
		if errors.As(err, &se) {
			e.Name, e.Code, e.Step = se.e.Name, se.e.Code, se.step
			return &Answer{Status: 422, Error: e}
		}
		return &Answer{Status: 500, Error: e}
	}
	b, _ := json.Marshal(res)
	return &Answer{Status: 200, Result: b}
}

func (c *C) play(fn func(c *C) (any, error)) (res any, err error, ended bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(suspended); !ok {
				panic(r)
			}
		}
	}()
	res, err = fn(c)
	return res, err, true
}

// ends runs a branch as far as it goes and says whether it came to its end, for code that goes on beside one that waits.
func ends(fn func()) (ended bool) {
	defer func() {
		if r := recover(); r != nil && r != any(suspended{}) {
			panic(r)
		}
	}()
	fn()
	return true
}

// All runs branches side by side and gives their results, or the error that came first, as Promise.all does.
func (c *C) All(fns ...func() (any, error)) ([]any, error) {
	out, waits := make([]any, len(fns)), false
	var first error
	var came int
	for i, fn := range fns {
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(suspended); !ok {
						panic(r)
					}
					waits = true
				}
			}()
			v, err := fn()
			at := math.MaxInt
			if se := (*stepError)(nil); errors.As(err, &se) {
				at = c.have[se.step].Seq
			}
			if out[i] = v; err != nil && (first == nil || at < came) {
				first, came = err, at
			}
		}()
	}
	if first != nil {
		return nil, first
	}
	if waits {
		panic(suspended{})
	}
	return out, nil
}

func (c *C) step(name string, a Asked, fn func() (any, error)) (json.RawMessage, error) {
	c.names[name]++
	if n := c.names[name]; n > 1 {
		name = fmt.Sprintf("%s#%d", name, n)
	}
	c.touched[name] = true
	a.ID, a.State = name, "new"
	s := c.have[name]
	if s != nil {
		c.seen = max(c.seen, s.Seq)
	}
	switch {
	case s != nil && s.State == StepDone:
		return s.Result, nil
	case s != nil && s.State == StepFailed:
		return nil, &stepError{*s.Error, name}
	case c.req.Type == "undo":
		if name+undoSuffix == c.req.Step && c.ran == nil {
			c.ran = c.takeBack(name)
		}
	case c.req.Type == "step":
		if name == c.req.Step && c.ran == nil {
			c.fns[name] = fn
			x := c.work(a)
			c.ran = &x
		}
	case s == nil:
		c.fns[name] = fn
		if c.seen < c.last { // else the SDK leaves it out
			a.Seen = ref(c.seen)
		}
		c.asked = append(c.asked, a)
	}
	panic(suspended{})
}

func (c *C) work(a Asked) Asked {
	k, m := c.req.Run.ID+"/"+a.ID, memo{asked: c.req.Asked, retried: fmt.Sprint(c.req.Run.RetriedAt)}
	c.app.mu.Lock()
	if v, ok := c.app.memory[k]; ok && (v.asked == 0 && v.retried == m.retried || v.asked != 0 && v.asked == m.asked) { // it had finished, and Kild does not know yet
		c.app.mu.Unlock()
		return Asked{ID: a.ID, Kind: KindRun, State: StepDone, Result: v.result}
	}
	c.app.begun[k]++
	c.app.mu.Unlock()
	v, err := c.fns[a.ID]()
	c.app.mu.Lock()
	defer c.app.mu.Unlock()
	if err != nil {
		var f final
		return Asked{ID: a.ID, Kind: KindRun, State: StepFailed, Error: &Error{Name: "Error", Message: err.Error()}, Final: errors.As(err, &f)}
	}
	c.app.done[k]++
	b, _ := json.Marshal(v)
	if c.app.memory != nil {
		m.result = b
		c.app.memory[k] = m
	}
	return Asked{ID: a.ID, Kind: KindRun, State: StepDone, Result: b}
}

type final struct{ error }

// Undoable is a step that can be undone.
func (c *C) Undoable(name string, fn func() (any, error), undo func(*UndoInfo) error) (json.RawMessage, error) {
	id := name
	if n := c.names[name] + 1; n > 1 {
		id = fmt.Sprintf("%s#%d", name, n)
	}
	c.undo[id] = undo
	return c.step(name, Asked{Kind: KindRun, Undo: true}, fn)
}

func (c *C) takeBack(name string) *Asked {
	x := &Asked{ID: name + undoSuffix, Kind: KindUndo, State: StepDone}
	info := *c.req.Undo
	c.app.mu.Lock()
	if v, ok := c.app.memory[c.req.Run.ID+"/"+name]; ok && info.Uncertain {
		info.Result, info.Uncertain = rawValue(v.result), false
	}
	c.app.mu.Unlock()
	if c.undo[name] == nil {
		x.State, x.Final, x.Error = StepFailed, true, &Error{Message: "no undo"}
	} else if err := c.undo[name](&info); err != nil {
		var f final
		x.State, x.Final, x.Error = StepFailed, errors.As(err, &f), &Error{Name: "Error", Message: err.Error()}
	} else {
		c.app.mu.Lock()
		c.app.done[c.req.Run.ID+"/"+x.ID]++
		c.app.mu.Unlock()
	}
	return x
}

func (c *C) Run(name string, fn func() (any, error), opt ...Asked) (json.RawMessage, error) {
	a := Asked{Kind: KindRun}
	if len(opt) > 0 {
		a = opt[0]
		a.Kind = KindRun
	}
	return c.step(name, a, fn)
}

func (c *C) Sleep(name string, d time.Duration) {
	_, _ = c.step(name, Asked{Kind: KindSleep, Ms: d.Milliseconds()}, nil)
}

func (c *C) Wait(name, event, match string, d time.Duration) *Event {
	b, _ := c.step(name, Asked{Kind: KindWait, Event: event, Match: match, TimeoutMs: d.Milliseconds()}, nil)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var ev Event
	_ = json.Unmarshal(b, &ev)
	return &ev
}

func (c *C) Start(name, workflow string, data any) (json.RawMessage, error) {
	b, _ := json.Marshal(data)
	return c.step(name, Asked{Kind: KindStart, Workflow: workflow, Data: b}, nil)
}

func (c *C) Call(name, workflow string, data any) (json.RawMessage, error) {
	b, _ := json.Marshal(data)
	return c.step(name, Asked{Kind: KindCall, Workflow: workflow, Data: b}, nil)
}

func (c *C) Send(name, event, match string, data any) error {
	b, _ := json.Marshal(data)
	_, err := c.step(name, Asked{Kind: KindSend, Event: event, Match: match, Data: b}, nil)
	return err
}

func says(v any) func() (any, error) { return func() (any, error) { return v, nil } }

// ---- a world ----

// clock goes faster than time, or stands still with speed 0.
type clock struct {
	mu    sync.Mutex
	base  time.Time
	real  time.Time
	speed float64
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.base.Add(time.Duration(float64(time.Since(c.real)) * c.speed))
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.base = c.base.Add(d)
	c.mu.Unlock()
}

type world struct {
	t    testing.TB
	db   *projdb.Manager
	wrap func(DB) DB
	cfg  *config.Resolver
	app  *fakeApp
	apps Apps // instead of app
	// Where messages come from that start workflows. nil: from nowhere.
	queue queue.Queue
	// What the engine tells open pages.
	changed func(project, env string, runs []string)
	telling func() // while people are told
	clock   *clock
	e       *Engine
	quit    context.CancelFunc
	ended   chan struct{}

	mu   sync.Mutex
	told []Notice
}

// fast is a clock with which a retry after 5 seconds takes 5 ms.
const fast = 1000

func newWorld(t testing.TB, speed float64, set map[string]any) *world {
	t.Helper()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	w := &world{t: t, cfg: cfg, app: newApp(t), clock: &clock{base: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), real: time.Now(), speed: speed}}
	w.db = projdb.New(projdb.Options{Dir: t.TempDir(), Config: cfg})
	t.Cleanup(func() { w.stop(); _ = w.db.Close() })
	return w
}

func (w *world) up() *world {
	var db DB = w.db
	if w.wrap != nil {
		db = w.wrap(db)
	}
	if w.apps == nil {
		w.apps = w.app
	}
	w.e = New(Options{DB: db, Config: w.cfg, Apps: w.apps, Queue: w.queue, Changed: w.changed, Now: w.clock.Now, speed: w.clock.speed, Log: slog.New(slog.DiscardHandler),
		Tell: func(_ context.Context, n Notice) {
			if w.telling != nil {
				w.telling()
			}
			w.mu.Lock()
			w.told = append(w.told, n)
			w.mu.Unlock()
		}})
	ctx, cancel := context.WithCancel(context.Background())
	w.quit, w.ended = cancel, make(chan struct{})
	go func() { w.e.Run(ctx); close(w.ended) }()
	return w
}

func (w *world) stop() {
	if w.quit != nil {
		w.quit()
		<-w.ended
		w.quit = nil
	}
}

func (w *world) flow(name string, fn func(c *C) (any, error), on ...Trigger) {
	w.app.mu.Lock()
	defer w.app.mu.Unlock()
	code := maps.Clone(w.app.code[w.app.current[svc]])
	code[name] = &flow{fn: fn, on: on}
	w.app.code[w.app.current[svc]] = code
}

// deploy puts a new version in place.
func (w *world) deploy(id string, code map[string]*flow) {
	w.app.mu.Lock()
	w.app.code[id], w.app.current[svc] = code, id
	w.app.mu.Unlock()
	w.describe()
}

func (w *world) describe() {
	w.t.Helper()
	if err := w.e.Refresh(prj, env, svc); err != nil {
		w.t.Fatal(err)
	}
	var now string
	w.app.set(func() { now = w.app.current[svc] })
	w.e.Deployed(prj, env, svc, now)
}

func (w *world) start(name string, data any) string {
	w.t.Helper()
	b, _ := json.Marshal(data)
	id, _, err := w.e.Start(Input{Project: prj, Env: env, Name: name, Data: b})
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) send(name, match string, data any) Sent {
	w.t.Helper()
	b, _ := json.Marshal(data)
	s, err := w.e.Send(prj, env, Event{Name: name, Match: match, Data: b}, "")
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *world) get(id string) *WorkflowRunDetail {
	w.t.Helper()
	d, err := w.e.Detail(context.Background(), prj, env, id)
	if err != nil {
		w.t.Fatal(err)
	}
	return d
}

func (d *WorkflowRunDetail) step(name string) *WorkflowStep {
	for i := range d.Timeline {
		if d.Timeline[i].Name == name {
			return &d.Timeline[i]
		}
	}
	return &WorkflowStep{}
}

// patience is how long a test waits for what has to happen. Only one that hangs gets to the end of it, shortly before
// `go test` stops all of them, and says what did not come. Any number of seconds would be a guess of how fast the machine is.
func patience(t testing.TB) time.Duration {
	if x, ok := t.(*testing.T); ok {
		if end, ok := x.Deadline(); ok {
			return time.Until(end) * 9 / 10
		}
	}
	return time.Hour
}

func (w *world) until(what string, ok func() bool) {
	w.t.Helper()
	limit := patience(w.t)
	for began := time.Now(); !ok(); time.Sleep(time.Millisecond) {
		if time.Since(began) > limit {
			w.t.Fatalf("waited %s for: %s", limit.Round(time.Second), what)
		}
	}
}

func (w *world) wait(id string, st Status) *WorkflowRunDetail {
	w.t.Helper()
	limit := patience(w.t)
	for began := time.Now(); ; time.Sleep(time.Millisecond) {
		// Only this every time: to read megabytes of input takes longer than the work that is waited for, and slows it down.
		var now Status
		var over bool
		w.sql(func(q projdb.Querier) error {
			return q.QueryRowContext(context.Background(), `SELECT status, ended IS NOT NULL FROM runs WHERE id = ?`, id).Scan(&now, &over)
		})
		if over = over || time.Since(began) > limit; now != st && !over {
			continue
		}
		d := w.get(id)
		if d.Status == st {
			return d
		}
		if over {
			b, _ := json.MarshalIndent(d, "", " ")
			w.t.Fatalf("the run is %s and not %s:\n%s", d.Status, st, b)
		}
	}
}

// calm waits until nothing is asked of the app and the engine has looked at the clock since. What is due
// then waits for an app that cannot be reached, or for the end of a pause.
func (w *world) calm() {
	w.t.Helper()
	u := w.e.at(prj, env)
	passes := func() (n int, busy bool) {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.passes, len(u.busy)+len(u.asks) > 0
	}
	for n := 0; n < 3; {
		was, _ := passes()
		w.until("nothing to do", func() bool {
			u.poke()
			now, busy := passes()
			return !busy && now >= was+2 // the first may have begun before
		})
		n++
		time.Sleep(time.Millisecond)
	}
}

// quiet is calm, and nothing is due.
func (w *world) quiet() {
	w.t.Helper()
	w.until("nothing to be due", func() bool {
		w.calm()
		return w.count(`SELECT count(*) FROM todo WHERE due <= ? AND NOT EXISTS (SELECT 1 FROM pauses)`, w.clock.Now().UnixMilli()) == 0
	})
}

// pass sets the clock forward and lets everything happen that is due then.
func (w *world) pass(d time.Duration) {
	w.t.Helper()
	w.quiet()
	w.clock.add(d)
	w.e.Poke()
	w.quiet()
}

func (w *world) sql(fn func(q projdb.Querier) error) {
	w.t.Helper()
	if err := w.db.Snapshot(context.Background(), prj, fileOf(env), fn); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) count(q string, args ...any) (n int) {
	w.t.Helper()
	w.sql(func(x projdb.Querier) error { return x.QueryRowContext(context.Background(), q, args...).Scan(&n) })
	return n
}

func readTexts(x projdb.Querier, q string, out *[]string) error {
	rows, err := x.QueryContext(context.Background(), q)
	var s string
	return each(rows, err, func() error { err := rows.Scan(&s); *out = append(*out, s); return err })
}

func (w *world) list(q string) (out []string) {
	w.t.Helper()
	w.sql(func(x projdb.Querier) error { return readTexts(x, q, &out) })
	return out
}

// act does one thing with one run.
func (w *world) act(id string, d Do) string {
	w.t.Helper()
	out, err := w.e.Act(prj, env, id, d)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// check compares what is planned and counted with what the runs and steps say, and looks for runs nobody will ever go on with.
func (w *world) check() {
	w.t.Helper()
	read, list := readTexts, w.list
	var have, want []string
	lane := `r.service || CASE r.deployment WHEN '' THEN '' ELSE '/' || r.deployment END`
	// A run without a place (limits.go) has nothing planned for its app: what is due later is Kild's, and for the rest it is in line.
	lane = `CASE WHEN EXISTS (SELECT 1 FROM turns t WHERE t.run = r.id AND t.state <> 'has') THEN '' ELSE ` + lane + ` END`
	// What came due for one in line may still be planned, in an environment that is paused.
	const inLine = `EXISTS (SELECT 1 FROM turns t WHERE t.run = r.id AND t.state = 'waits')`
	// A run that is being undone asks its function only to hear of steps that nobody knows of.
	const back = `(r.undo <> '' AND NOT coalesce(json_extract(nullif(r.undo, ''), '$.over'), 0))`
	const asks = `CASE WHEN ` + back + ` THEN coalesce(json_extract(nullif(r.undo, ''), '$.look'), 0) ELSE r.seen < r.seq END`
	now := w.clock.Now().UnixMilli()
	w.sql(func(x projdb.Querier) error { // both in one look, for the engine may be at work
		return errors.Join(read(x, `SELECT run || '/' || pos || ' "' || lane || '" ' || due FROM todo t WHERE NOT (lane = '' AND due <= `+fmt.Sprint(now)+` AND EXISTS (SELECT 1 FROM turns x WHERE x.run = t.run AND x.state = 'waits')
	      AND NOT EXISTS (SELECT 1 FROM steps s WHERE s.run = t.run AND s.pos = t.pos AND s.kind NOT IN ('run', 'undo'))) ORDER BY 1`, &have),
			read(x, `SELECT s.run || '/' || s.pos || ' "' || CASE WHEN s.kind IN ('run', 'undo') THEN `+lane+` ELSE '' END || '" ' || s.due FROM steps s JOIN runs r ON r.id = s.run
	      WHERE s.state = 'open' AND s.due IS NOT NULL AND r.status IN ('running', 'waiting') AND (s.kind NOT IN ('run', 'undo') OR (r.seen >= 0 OR `+back+`) AND NOT (`+inLine+` AND s.due <= `+fmt.Sprint(now)+`))
	    UNION ALL SELECT r.id || '/0 "' || `+lane+` || '" ' || r.due FROM runs r WHERE r.status IN ('running', 'waiting') AND `+asks+` AND NOT (`+inLine+` AND r.due <= `+fmt.Sprint(now)+`) ORDER BY 1`, &want))
	})
	if !slices.Equal(have, want) {
		w.t.Errorf("planned:\n  %s\nand the runs say:\n  %s", strings.Join(have, "\n  "), strings.Join(want, "\n  "))
	}
	if l := list(`SELECT id || ' ' || status FROM runs r WHERE status IN ('running', 'waiting') AND NOT EXISTS (SELECT 1 FROM todo WHERE run = r.id) AND NOT ` + inLine + `
	      AND NOT EXISTS (SELECT 1 FROM steps s JOIN runs c ON c.id = json_extract(s.detail, '$.run') WHERE s.run = r.id AND s.state = 'open' AND s.kind = 'call' AND c.ended IS NULL)`); len(l) > 0 {
		w.t.Errorf("runs that never go on: %v", l)
	}
	if l := list(`SELECT s.run || '/' || s.pos || ' ' || r.status || ' ' || s.state FROM steps s JOIN runs r ON r.id = s.run WHERE s.state = 'open' AND r.ended IS NOT NULL
	    UNION ALL SELECT id || ' ' || status FROM runs WHERE (ended IS NOT NULL) <> (status IN ('done', 'failed', 'cancelled'))`); len(l) > 0 {
		w.t.Errorf("ended runs with open steps, or a status that does not fit: %v", l)
	}
	if l := list(`SELECT r.id || ' has ' || r.steps || ' steps and counts ' || coalesce((SELECT max(pos) FROM steps s WHERE s.run = r.id), 0) FROM runs r WHERE r.steps <> coalesce((SELECT max(pos) FROM steps s WHERE s.run = r.id), 0)
	    UNION ALL SELECT id || ' has ' || bytes || ' bytes ' || undo || (SELECT group_concat(pos || ' ' || id || ' ' || state || ' late ' || late || ' ' || coalesce(length(result), 0) || '+' || coalesce(length(CAST(error AS BLOB)), 0), '; ') FROM steps s WHERE s.run = r.id) FROM runs r WHERE ended IS NULL AND bytes <> length(CAST(event AS BLOB)) + (SELECT coalesce(sum(coalesce(length(result), 0) + coalesce(length(CAST(error AS BLOB)), 0)), 0) FROM steps s WHERE s.run = r.id)
	    UNION ALL SELECT run || '/' || pos || ' waits, and its step does not' FROM waits w WHERE NOT EXISTS (SELECT 1 FROM steps s WHERE s.run = w.run AND s.pos = w.pos AND s.state = 'open' AND s.kind = 'wait')
	    UNION ALL SELECT run || '/' || pos || ' waits, and nobody knows' FROM steps s WHERE state = 'open' AND kind = 'wait' AND NOT EXISTS (SELECT 1 FROM waits w WHERE w.run = s.run AND w.pos = s.pos)`); len(l) > 0 {
		w.t.Errorf("counted wrong: %v", l)
	}
	if l := list(`SELECT run || ' ' || seq FROM steps WHERE seq > 0 GROUP BY run, seq HAVING count(*) > 1 UNION ALL
	      SELECT s.run || ' ' || s.pos || ' base ' || s.base || ' seq ' || s.seq FROM steps s WHERE s.seq > 0 AND s.base >= s.seq`); len(l) > 0 {
		w.t.Errorf("steps out of order: %v", l)
	}
	if l := list(`SELECT run || ' ' || state FROM turns t WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = t.run AND r.ended IS NULL)
	    UNION ALL SELECT run || ' has a place and nothing to do' FROM turns t WHERE state = 'has' AND NOT EXISTS (SELECT 1 FROM todo WHERE run = t.run AND lane <> '')`); len(l) > 0 {
		w.t.Errorf("places that were not given back: %v", l)
	}
	// Nobody waits for a turn while there is a place, unless the time of the next start is planned.
	if l := list(`SELECT t.run || ' of ' || t.name || ' for ' || t.key FROM turns t JOIN definitions d ON d.service = t.service AND d.name = t.name WHERE t.state = 'waits'
	    AND NOT EXISTS (SELECT 1 FROM lines l WHERE l.service = t.service AND l.name = t.name)
	    AND (SELECT count(*) FROM turns h WHERE h.service = t.service AND h.name = t.name AND h.state = 'has' AND h.key = t.key) < coalesce(nullif(json_extract(nullif(d.limits, ''), '$.limit.atOnce'), 0), 1e9)
	    AND (SELECT count(*) FROM turns h WHERE h.service = t.service AND h.name = t.name AND h.state = 'has') < coalesce(nullif(json_extract(nullif(d.limits, ''), '$.limit.total'), 0), 1e9)
	    UNION ALL SELECT t.run || ' of a workflow that is gone' FROM turns t WHERE t.state = 'waits' AND NOT EXISTS (SELECT 1 FROM definitions d WHERE d.service = t.service AND d.name = t.name)`); len(l) > 0 {
		w.t.Errorf("runs that wait for a turn nobody gives them: %v", l)
	}
}

// ---- a database that dies ----

// killer ends Kild at one of its writes: before it, or right after it, when nobody hears that it went through.
type killer struct {
	DB
	mu    sync.Mutex
	n, at int
	after bool
	dead  bool
}

var errKilled = fmt.Errorf("killed: %w", projdb.ErrClosed)

func (k *killer) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	return k.do(func() error { return k.DB.Write(ctx, project, name, fn) })
}

// do is one write, of this database or of something else that Kild writes to.
func (k *killer) do(write func() error) error {
	k.mu.Lock()
	k.n++
	hit := k.n == k.at
	if k.dead || hit && !k.after {
		k.dead = true
		k.mu.Unlock()
		return errKilled
	}
	k.dead = hit
	k.mu.Unlock()
	err := write()
	if hit {
		return errKilled
	}
	return err
}

func (k *killer) Snapshot(ctx context.Context, project, name string, fn func(q projdb.Querier) error) error {
	k.mu.Lock()
	dead := k.dead
	k.mu.Unlock()
	if dead {
		return errKilled
	}
	return k.DB.Snapshot(ctx, project, name, fn)
}

func (k *killer) writes() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.n
}

// spare says whether Kild is dead. If it is not, nothing kills it any more.
func (k *killer) spare() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.at = 0
	return k.dead
}

func (k *killer) isDead() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.dead
}

// sick is a database whose disk fails when bad says so, or whose files are gone.
type sick struct {
	DB
	bad  func(project string, write bool) error
	gone func(project string) bool
}

var errDisk = &os.PathError{Op: "read", Path: "workflows.db", Err: errors.New("input/output error")}

func (s *sick) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	if s.bad != nil {
		if err := s.bad(project, true); err != nil {
			return err
		}
	}
	return s.DB.Write(ctx, project, name, fn)
}

func (s *sick) Snapshot(ctx context.Context, project, name string, fn func(q projdb.Querier) error) error {
	if s.bad != nil {
		if err := s.bad(project, false); err != nil {
			return err
		}
	}
	return s.DB.Snapshot(ctx, project, name, fn)
}

func (s *sick) Exists(project, name string) bool {
	return (s.gone == nil || !s.gone(project)) && s.DB.Exists(project, name)
}

// noRoom is a database on a disk that is full. Deleting works there, and frees nothing for anybody.
type noRoom struct {
	DB
	full atomic.Bool
}

func (d *noRoom) Write(ctx context.Context, project, name string, fn func(tx *sql.Tx) error) error {
	return d.DB.Write(ctx, project, name, func(tx *sql.Tx) error {
		count := func() (n int, err error) {
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM runs`).Scan(&n)
			return n, err
		}
		was, err := count()
		if err == nil {
			err = fn(tx)
		}
		if err != nil || project != prj || !d.full.Load() {
			return err
		}
		if n, err := count(); err != nil || n < was {
			return err
		}
		return fmt.Errorf("%w: the disk holding %s is full", projdb.ErrDiskFull, project)
	})
}

// ---- the way to an app ----

// gated holds up requests where a real one can take long.
type gated struct {
	*fakeApp
	mu    sync.Mutex
	wake  func()             // the app is not awake yet, and the request is not made
	send  func(req *Request) // it is made, and the app does not have all of it yet
	twice func()             // who was to get it is gone, and it is made once more
}

func (g *gated) set(wake func(), send func(req *Request)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wake, g.send = wake, send
}

func (g *gated) Call(ctx context.Context, to Place, p Post) (*Raw, error) {
	g.mu.Lock()
	wake, send, twice := g.wake, g.send, g.twice
	g.mu.Unlock()
	if wake != nil {
		wake()
	}
	open := p.Open
	if twice != nil {
		_, b, err := open()
		if err != nil {
			return nil, err
		}
		_ = b.Close()
		twice()
	}
	p.Open = func() (http.Header, *Body, error) {
		h, b, err := open()
		if err != nil || send == nil {
			return h, b, err
		}
		var req Request
		if err := json.Unmarshal(b.Bytes(), &req); err != nil {
			g.t.Errorf("a request that is no JSON: %v", err)
		}
		send(&req)
		return h, b, nil
	}
	return g.fakeApp.Call(ctx, to, p)
}

// isolates takes requests as core/functions/workflow.go does for a function without a container: all bytes at once, and
// they stay in memory until the answer comes.
type isolates struct{ *fakeApp }

func (a isolates) Call(ctx context.Context, to Place, p Post) (*Raw, error) {
	open := p.Open
	p.Open = func() (http.Header, *Body, error) {
		h, b, err := open()
		if err != nil {
			return nil, nil, err
		}
		all := NewBody(b.Bytes(), nil)
		b.Sent()
		return h, all, nil
	}
	return a.fakeApp.Call(ctx, to, p)
}

// nothingTaken: every place and all memory was given back.
func (w *world) nothingTaken() {
	w.t.Helper()
	w.e.places.mu.Lock()
	used, held := w.e.places.used, len(w.e.places.held)
	w.e.places.mu.Unlock()
	if used != 0 || held != 0 {
		w.t.Errorf("%d places are still taken, by %d projects", used, held)
	}
	w.noMemory()
}

// noMemory: no request is in memory.
func (w *world) noMemory() {
	w.t.Helper()
	for name, m := range map[string]*memory{"small": w.e.small, "large": w.e.large} {
		m.mu.Lock()
		if m.bytes != 0 || m.turn != m.turns {
			w.t.Errorf("%d bytes of the memory for %s requests are still taken", m.bytes, name)
		}
		m.mu.Unlock()
	}
}
