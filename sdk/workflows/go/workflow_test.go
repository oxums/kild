package workflow_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	workflow "github.com/oxums/kild/sdk/workflows/go"
)

// What Kild relies on: the recorded conversations, no step twice without need, and the same order every time.

// ---- Kild's side ----

type m = map[string]any

type flowFunc = func(ctx context.Context, e workflow.Event) (any, error)

var (
	key    = []byte(rand.Text() + rand.Text())
	number atomic.Int64
)

func newRun() m {
	return m{"id": fmt.Sprint("run_", number.Add(1)), "startedAt": "2026-12-28T10:00:00.123456789Z"}
}

func request(over m) []byte {
	r := m{"protocol": 1, "type": "run", "validMs": 300_000, "workflow": "w", "run": newRun(), "event": m{"name": "start", "at": "2026-12-28T10:00:00Z"}, "steps": []any{},
		"attempt": 1, "retries": 5, "timeoutMs": 10_000, "patienceMs": 500, "beatMs": 5000, "maxBytes": 1 << 20}
	maps.Copy(r, over)
	for i, s := range r["steps"].([]any) {
		if s.(m)["position"] == nil {
			s.(m)["position"] = i + 1
		}
	}
	b, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	return b
}

func sign(h http.Header, body, key []byte, at time.Time) {
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "msg_1.%d.%s", at.Unix(), body)
	h.Set("webhook-id", "msg_1")
	h.Set("webhook-timestamp", fmt.Sprint(at.Unix()))
	h.Set("webhook-signature", "v1,AAAA v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

func serve(flows ...*workflow.Workflow) *workflow.Handler {
	h := workflow.Serve(flows...)
	h.Secret = "whsec_" + base64.StdEncoding.EncodeToString(key)
	return h
}

func app(fn flowFunc) *workflow.Handler { return serve(workflow.New("w", fn)) }

func ask(t *testing.T, h http.Handler, over m) m {
	t.Helper()
	body := request(over)
	r := httptest.NewRequest(http.MethodPost, workflow.Path, bytes.NewReader(body))
	sign(r.Header, body, key, time.Now())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return read(t, w.Code, w.Body.Bytes())
}

// read gives the last line of an answer: what comes before it are signs of life.
func read(t *testing.T, code int, body []byte) m {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(body), []byte("\n"))
	var out m
	if err := json.Unmarshal(lines[len(lines)-1], &out); err != nil {
		t.Errorf("status %d with %q: %v", code, body, err)
		return m{}
	}
	if code != http.StatusAccepted && out["status"] != float64(code) {
		t.Errorf("status %d with %s", code, body)
	}
	return out
}

// step gives the only step of an answer.
func step(t *testing.T, answer m) m {
	t.Helper()
	if s, _ := answer["steps"].([]any); len(s) == 1 {
		return s[0].(m)
	}
	t.Errorf("not one step: %v", answer)
	return m{}
}

func done(id string, seq int, result any) m {
	return m{"id": id, "kind": "run", "state": "done", "seq": seq, "result": result}
}

func open(id string) m { return m{"id": id, "kind": "run", "state": "open"} }

func gives[T any](v T) func(context.Context) (T, error) {
	return func(context.Context) (T, error) { return v, nil }
}

func nothing(context.Context) error { return nil }

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("after 5 seconds: %s", what)
}

// ---- the workflows of the folder conversations ----

func signup(ctx context.Context, e workflow.Event) (any, error) {
	type user struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	var in struct{ Name string }
	if err := e.Decode(&in); err != nil {
		return nil, err
	}
	u, err := workflow.Run(ctx, "create-user", gives(user{7, in.Name}))
	if err != nil {
		return nil, err
	}
	if err := workflow.Sleep(ctx, "wait-a-day", 24*time.Hour); err != nil {
		return nil, err
	}
	reply, err := workflow.WaitForEvent(ctx, "reply", "mail.replied", workflow.Match(u.ID), workflow.Timeout(72*time.Hour))
	if err != nil {
		return nil, err
	}
	out := m{"user": u.ID, "replied": nil}
	if reply != nil {
		out["replied"] = reply.Data
		return out, nil
	}
	_, err = workflow.Run(ctx, "remind", gives("sent"))
	return out, err
}

func race(ctx context.Context, _ workflow.Event) (order []string, err error) {
	branch := func(name string) func(context.Context) error {
		return func(ctx context.Context) error {
			if _, err := workflow.Run(ctx, name, gives(name)); err != nil {
				return err
			}
			order = append(order, name)
			_, err := workflow.Run(ctx, name+"2", gives(name))
			return err
		}
	}
	err = workflow.All(ctx, branch("a"), branch("b"))
	return order, err
}

func pay(ctx context.Context, _ workflow.Event) (any, error) {
	err := workflow.Do(ctx, "charge", func(ctx context.Context) error {
		switch workflow.StepOf(ctx).Attempt {
		case 1:
			return errors.New("The bank does not answer")
		case 2:
			return workflow.RetryAfter(errors.New("The bank does not answer"), time.Minute)
		}
		return workflow.NoRetry(errors.New("The card has expired"))
	})
	if s := new(workflow.StepError); errors.As(err, &s) {
		if _, err := workflow.Run(ctx, "undo", gives("undone: "+s.Message)); err != nil {
			return nil, err
		}
	}
	return nil, err
}

func order(ctx context.Context, _ workflow.Event) (any, error) {
	type reserved struct {
		Hold string `json:"hold"`
	}
	r, err := workflow.Run(ctx, "reserve", gives(reserved{"h7"}), workflow.Undo(func(ctx context.Context, u workflow.Undoing[reserved]) error {
		if workflow.StepOf(ctx).Attempt == 1 {
			return errors.New("The shop does not answer")
		}
		if u.Result.Hold != "h7" || u.Uncertain {
			return workflow.NoRetry(errors.New("That is not what was reserved"))
		}
		return nil
	}))
	if err != nil {
		return nil, err
	}
	if _, err := workflow.Run(ctx, "tell the team", gives("told")); err != nil {
		return nil, err
	}
	return nil, workflow.Do(ctx, "charge", func(context.Context) error { return workflow.NoRetry(errors.New("The card has expired")) },
		workflow.Undo(func(_ context.Context, u workflow.Undoing[any]) error {
			if u.Result != nil || !u.Uncertain || u.Cause.Message != "The card has expired" || r.Hold != "h7" {
				return workflow.NoRetry(errors.New("The undo was not told enough"))
			}
			return nil
		}))
}

func poll(ctx context.Context, _ workflow.Event) (int, error) {
	for i := 1; ; i++ {
		state, err := workflow.Run(ctx, "check", func(context.Context) (string, error) {
			if i < 3 {
				return "busy", nil
			}
			return "ready", nil
		})
		if err != nil || state == "ready" {
			return i, err
		}
		if err := workflow.Sleep(ctx, "pause", 30*time.Second); err != nil {
			return 0, err
		}
	}
}

func lostRace(ctx context.Context, _ workflow.Event) (string, error) {
	first, err := workflow.Race(ctx, func(ctx context.Context) error {
		if err := workflow.Sleep(ctx, "first", 50*time.Minute); err != nil {
			return err
		}
		_, err := workflow.WaitForEvent(ctx, "a", "answer")
		return err
	}, func(ctx context.Context) error { return workflow.Sleep(ctx, "limit", time.Hour) })
	if err != nil || first == 0 {
		return "a", err
	}
	if b, err := workflow.WaitForEvent(ctx, "b", "answer", workflow.Timeout(24*time.Hour)); b != nil || err != nil {
		return "b", err
	}
	return "nothing", nil
}

func parallel(ctx context.Context, _ workflow.Event) (int, error) {
	var stock, price int
	err := workflow.All(ctx,
		func(ctx context.Context) (err error) {
			stock, err = workflow.Run(ctx, "stock", gives(3), workflow.Timeout(time.Minute))
			return err
		},
		func(ctx context.Context) (err error) {
			price, err = workflow.Run(ctx, "price", gives(20), workflow.Retries(0))
			return err
		})
	return stock * price, err
}

func parent(ctx context.Context, _ workflow.Event) (int, error) {
	if _, err := workflow.Start(ctx, "log", "audit", m{"what": "order"}, workflow.Key("order-1")); err != nil {
		return 0, err
	}
	total, err := workflow.Call[int](ctx, "sum", "add", []int{1, 2})
	if err != nil {
		return 0, err
	}
	_, err = workflow.Send(ctx, "tell", "order.done", m{"total": total}, workflow.Match(7), workflow.ID("order-1"))
	return total, err
}

func values(ctx context.Context, _ workflow.Event) (any, error) {
	_, nan := workflow.Run(ctx, "nan", gives(math.NaN()))
	_, big := workflow.Run(ctx, "big", gives(1<<53+1))
	even, err := workflow.Run(ctx, "even", gives(1<<60))
	if err != nil {
		return nil, err
	}
	return []any{nan.Error(), big.Error(), even}, nil
}

func changed(ctx context.Context, _ workflow.Event) (string, error) {
	if _, err := workflow.Run(ctx, "one", gives(1)); err != nil {
		return "", err
	}
	return "done", workflow.Sleep(ctx, "two", time.Hour)
}

var recorded = map[string]*workflow.Workflow{
	"branches": workflow.New("race", race),
	"changed":  workflow.New("changed", changed),
	"children": workflow.New("parent", parent),
	"crash":    workflow.New("import", func(ctx context.Context, _ workflow.Event) (int, error) { return workflow.Run(ctx, "rows", gives(12)) }),
	"describe": workflow.New("nightly", func(context.Context, workflow.Event) (string, error) { return "clean", nil },
		workflow.OnCron("0 3 * * *", "Europe/Berlin"), workflow.OnEvent("clean.up"), workflow.OnQueue("rooms"), workflow.OnWebhook("github"), workflow.Retries(1), workflow.Timeout(10*time.Minute),
		workflow.Limit{AtOnce: 2, Total: 20, Per: "event.data.customer"}, workflow.Rate{Starts: 100, Every: time.Hour, Per: "event.data.plan", WhenFull: "drop"}),
	"failure":         workflow.New("pay", pay, workflow.Retries(5)),
	"loop":            workflow.New("poll", poll),
	"lost-race":       workflow.New("lost-race", lostRace),
	"parallel":        workflow.New("order", parallel),
	"signup":          workflow.New("signup", signup, workflow.OnEvent("user.created")),
	"signup-no-reply": workflow.New("signup", signup, workflow.OnEvent("user.created")),
	"undo":            workflow.New("order", order),
	"values":          workflow.New("values", values),
}

// only is what of an answer is compared: no stacks, no version, and of an error only what the file has.
func only(got, want any) any {
	switch g := got.(type) {
	case []any:
		w, _ := want.([]any)
		for i := range min(len(g), len(w)) {
			g[i] = only(g[i], w[i])
		}
	case m:
		w, _ := want.(m)
		delete(g, "stack")
		delete(g, "sdk")
		for k, v := range g {
			if e, ok := w[k].(m); ok && k == "error" {
				maps.DeleteFunc(v.(m), func(field string, _ any) bool { return e[field] == nil })
				continue
			}
			g[k] = only(v, w[k])
		}
	}
	return got
}

func TestConversations(t *testing.T) {
	if _, err := os.Stat("../conversations"); os.IsNotExist(err) {
		t.Skip("the conversations are in Kild's repository, and not in the module")
	}
	files, err := filepath.Glob("../conversations/*.json")
	if err != nil || len(files) < 10 {
		t.Fatalf("%d conversations: %v", len(files), err)
	}
	type turn struct{ Ask, Answer m }
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var c struct {
				Definition, Event m
				Kild              *bool
				Turns             []turn
			}
			if err := json.Unmarshal(b, &c); err != nil {
				t.Fatal(err)
			}
			if recorded[name] == nil {
				t.Fatal("write its workflow above")
			}
			h, run := serve(recorded[name]), newRun()
			event := m{"at": "2026-12-28T10:00:00Z"}
			maps.Copy(event, c.Event)
			for i, x := range append(c.Turns, turn{m{"type": "describe"}, m{"status": 200.0, "workflows": []any{c.Definition}}}) {
				if x.Ask == nil || x.Answer == nil {
					continue
				}
				if c.Kild != nil {
					run = newRun() // the turns of these do not follow each other
				}
				over := m{"workflow": c.Definition["name"], "event": event, "run": run}
				if n, ok := c.Definition["retries"]; ok {
					over["retries"] = n
				}
				if x.Ask["step"] != nil {
					over["asked"] = 1000
				}
				maps.Copy(over, x.Ask)
				if got := only(ask(t, h, over), x.Answer); !reflect.DeepEqual(got, any(x.Answer)) {
					g, _ := json.Marshal(got)
					w, _ := json.Marshal(x.Answer)
					t.Errorf("turn %d\n got %s\nwant %s", i+1, g, w)
				}
			}
		})
	}
}

// ---- no step twice without need, and none lost ----

// The server's WriteTimeout is shorter than the step, and whoever asked is gone in the middle of it.
func TestRunningStepNotStartedTwice(t *testing.T) {
	var began atomic.Int64
	h := app(func(ctx context.Context, _ workflow.Event) (any, error) {
		return workflow.Run(ctx, "slow", func(context.Context) (int64, error) {
			n := began.Add(1)
			time.Sleep(400 * time.Millisecond)
			return n, nil
		})
	})
	s := httptest.NewUnstartedServer(h)
	s.Config.WriteTimeout = 100 * time.Millisecond
	s.Start()
	defer s.Close()
	post := func(ctx context.Context, over m) (*http.Response, error) {
		body := request(over)
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+workflow.Path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		sign(r.Header, body, key, time.Now())
		return s.Client().Do(r)
	}
	run := newRun()
	ctx, leave := context.WithCancel(t.Context())
	res, err := post(ctx, m{"run": run, "nameMs": 20, "beatMs": 50})
	if err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 16)
	if _, err := io.ReadFull(res.Body, line); err != nil || string(line) != `{"doing":"slow"}` {
		t.Fatalf("it says %q: %v", line, err)
	}
	leave()
	_ = res.Body.Close()
	again := m{"run": run, "type": "step", "step": "slow", "asked": 1000, "steps": []any{open("slow")}, "nameMs": 20, "beatMs": 50}
	for range 2 { // while it runs, and once more because that answer got lost too
		res, err := post(t.Context(), again)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			t.Fatalf("after %q: %v", b, err)
		}
		if x := step(t, read(t, res.StatusCode, b)); x["result"] != 1.0 {
			t.Errorf("it gave %v", x)
		}
	}
	if n := began.Load(); n != 1 {
		t.Errorf("the step began %d times", n)
	}
	ask(t, h, m{"run": run, "steps": []any{done("slow", 1, 1)}}) // Kild has the result, so nothing has to be kept any longer
	if x := step(t, ask(t, h, again)); x["result"] != 2.0 {
		t.Errorf("the result is still kept: %v", x)
	}
}

func TestTakenBackStepRunsAgain(t *testing.T) {
	began := 0
	h := app(func(ctx context.Context, _ workflow.Event) (any, error) {
		return workflow.Run(ctx, "x", func(context.Context) (int, error) { began++; return began, nil })
	})
	run := newRun()
	retried := func(at string) m { r := maps.Clone(run); r["retriedAt"] = at; return r }
	for i, x := range []struct {
		over m
		want float64
	}{
		{m{"run": run}, 1}, // done right away
		{m{"run": run, "asked": 1000}, 1},
		{m{"run": retried("2026-12-28T11:00:00Z"), "asked": 2000}, 2},               // Retry took it back
		{m{"run": retried("2026-12-28T11:00:00Z"), "asked": 2000, "attempt": 2}, 2}, // its answer got lost
		{m{"run": retried("2026-12-28T11:00:00Z"), "asked": 3000}, 3},               // taken back once more
		{m{"run": retried("2026-12-28T12:00:00Z")}, 4},                              // and done right away
	} {
		if x.over["asked"] != nil {
			maps.Copy(x.over, m{"type": "step", "step": "x", "steps": []any{open("x")}})
		}
		if got := step(t, ask(t, h, x.over)); got["result"] != x.want {
			t.Errorf("%d: %v, want %v", i, got, x.want)
		}
	}
}

// The first try does not look at its ctx and ends when the second one is on its way.
func TestLateEndIsNotTheNextResult(t *testing.T) {
	var began atomic.Int64
	second := make(chan struct{})
	h := app(func(ctx context.Context, _ workflow.Event) (any, error) {
		limit := workflow.Timeout(50 * time.Millisecond)
		if began.Load() > 0 {
			limit = workflow.Timeout(5 * time.Second)
		}
		return workflow.Run(ctx, "x", func(ctx context.Context) (string, error) {
			if began.Add(1); workflow.StepOf(ctx).Attempt == 1 {
				<-second
				return "late", nil
			}
			close(second)
			time.Sleep(50 * time.Millisecond)
			return "right", nil
		}, limit)
	})
	run := newRun()
	if x := step(t, ask(t, h, m{"run": run})); x["state"] != "failed" || x["final"] != nil {
		t.Errorf("the first try: %v", x)
	}
	for range 2 {
		if x := step(t, ask(t, h, m{"run": run, "type": "step", "step": "x", "asked": 1000, "attempt": 2, "steps": []any{open("x")}})); x["result"] != "right" {
			t.Errorf("the second try: %v", x)
		}
	}
	if n := began.Load(); n != 2 {
		t.Errorf("it began %d times", n)
	}
}

func TestUndoWaitsForRunningStep(t *testing.T) {
	began, charged := make(chan struct{}), false // no lock: -race says when the undo did not wait
	var u workflow.Undoing[string]
	h := app(func(ctx context.Context, _ workflow.Event) (any, error) {
		return workflow.Run(ctx, "charge", func(context.Context) (string, error) {
			close(began)
			time.Sleep(200 * time.Millisecond)
			charged = true
			return "c1", nil
		}, workflow.Undo(func(_ context.Context, got workflow.Undoing[string]) error {
			if u = got; !charged {
				return errors.New("it was undone before it was done")
			}
			return nil
		}))
	})
	run := newRun()
	var lost sync.WaitGroup
	lost.Go(func() { ask(t, h, m{"run": run}) })
	<-began
	x := step(t, ask(t, h, m{"run": run, "type": "undo", "step": "charge#undo", "asked": 2000, "undo": m{"uncertain": true}, "steps": []any{open("charge")}}))
	if x["state"] != "done" || x["id"] != "charge#undo" || u.Result != "c1" || u.Uncertain {
		t.Errorf("undone as %v, told %+v", x, u)
	}
	lost.Wait()
}

// ---- the same order every time ----

func permutations(s []string) (all [][]string) {
	if len(s) < 2 {
		return [][]string{slices.Clone(s)}
	}
	for i := range s {
		for _, p := range permutations(slices.Concat(s[:i], s[i+1:])) {
			all = append(all, append([]string{s[i]}, p...))
		}
	}
	return all
}

func TestOrderFollowsTheResults(t *testing.T) {
	branch := func(name string) func(context.Context) error {
		return func(ctx context.Context) error {
			if err := workflow.Do(ctx, name, nothing); err != nil {
				return err
			}
			time.Sleep(mrand.N(3 * time.Millisecond))
			_, err := workflow.Send(ctx, "next", "done", name) // all have one name, so their order decides which is next#2
			return err
		}
	}
	h := app(func(ctx context.Context, _ workflow.Event) (any, error) {
		return nil, workflow.All(ctx, branch("a"), func(ctx context.Context) error { return workflow.All(ctx, branch("b"), branch("c")) }, branch("d"))
	})
	var wg sync.WaitGroup
	for _, order := range permutations([]string{"a", "b", "c", "d"}) {
		wg.Go(func() {
			var steps, got, want []any
			for _, name := range []string{"a", "b", "c", "d"} {
				steps = append(steps, done(name, slices.Index(order, name)+1, nil))
			}
			a := ask(t, h, m{"steps": steps})
			named, _ := a["steps"].([]any)
			for _, s := range named {
				got = append(got, s.(m)["id"], s.(m)["data"], s.(m)["seen"])
			}
			for i, id := range []string{"next", "next#2", "next#3", "next#4"} {
				var seen any // missing at the last one
				if i < 3 {
					seen = float64(i + 1)
				}
				want = append(want, id, order[i], seen)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %v\nwant %v", got, want)
			}
		})
	}
	wg.Wait()
}

// Who loses ends where it waits, one after the other: their defers share a variable without a lock, which -race looks
// at, and their steps are not asked for any more.
func TestLosersEnd(t *testing.T) {
	h := app(func(ctx context.Context, _ workflow.Event) (any, error) {
		var ended []string
		waits := func(name string) func(context.Context) error {
			return func(ctx context.Context) error {
				defer func() {
					ended = append(ended, name)
					if workflow.Do(ctx, "late", nothing) == nil {
						ended = append(ended, "a step in a defer of it")
					}
				}()
				return workflow.Sleep(ctx, name, time.Hour)
			}
		}
		first, err := workflow.Race(ctx,
			func(ctx context.Context) error { return workflow.All(ctx, waits("a"), waits("b")) },
			func(ctx context.Context) error { return workflow.Do(ctx, "quick", nothing) })
		if first != 1 || err != nil {
			return nil, fmt.Errorf("the first is %d: %w", first, err)
		}
		failed := errors.New("no")
		err = workflow.All(ctx, waits("c"), func(context.Context) error { return failed }, waits("never begun"))
		if !errors.Is(err, failed) {
			return nil, fmt.Errorf("All gave %w", err)
		}
		return ended, workflow.All(ctx)
	})
	asleep := func(id string) m { return m{"id": id, "kind": "sleep", "state": "open"} }
	before := runtime.NumGoroutine()
	for range 20 {
		a := ask(t, h, m{"steps": []any{asleep("a"), asleep("b"), done("quick", 1, nil)}})
		if want := []any{"b", "a", "c"}; a["status"] != 200.0 || !reflect.DeepEqual(a["result"], want) {
			t.Fatalf("got %v, want %v", a, want)
		}
		if a := ask(t, h, nil); len(a["steps"].([]any)) != 3 { // here all of them wait when the answer is there
			t.Fatalf("got %v", a)
		}
	}
	within(t, "goroutines are left", func() bool { return runtime.NumGoroutine() <= before })
}

func TestStepFromAnotherGoroutineRefused(t *testing.T) {
	a := ask(t, app(func(ctx context.Context, _ workflow.Event) (any, error) {
		err := make(chan error)
		go func() { err <- workflow.Do(ctx, "x", nothing) }()
		<-err // the code does not even look at it
		return "fine", nil
	}), nil)
	if a["status"] != 422.0 {
		t.Errorf("got %v", a)
	}
}

// ---- the app lives on ----

type nilError struct{ text string }

func (e *nilError) Error() string { return e.text }

// sameCode compares itself only with its own kind, and is asked about others too.
type sameCode struct{ code int }

func (e *sameCode) Error() string        { return fmt.Sprint("code ", e.code) }
func (e *sameCode) Is(target error) bool { return target.(*sameCode).code == e.code } //nolint:errorlint // this is the mistake

type badJSON struct{ list []int }

func (b badJSON) MarshalJSON() ([]byte, error) { return json.Marshal(b.list[3]) }

// The handler works in goroutines of its own, where net/http recovers nothing: a panic there ends the whole app, and
// Kild asks again, so it ends again and again. An error that is a nil pointer is the best known trap of Go.
func TestBrokenCodeFailsTheRunAndNotTheApp(t *testing.T) {
	var none *nilError
	for name, fn := range map[string]flowFunc{
		"panic":              func(context.Context, workflow.Event) (any, error) { panic("oh") },
		"Goexit":             func(context.Context, workflow.Event) (any, error) { runtime.Goexit(); return nil, nil },
		"nil error":          func(context.Context, workflow.Event) (any, error) { return nil, none },
		"result that panics": func(context.Context, workflow.Event) (any, error) { return badJSON{}, nil },
		"step: panic": func(ctx context.Context, _ workflow.Event) (any, error) {
			return nil, workflow.Do(ctx, "x", func(context.Context) error { panic(none) })
		},
		"step: Goexit": func(ctx context.Context, _ workflow.Event) (any, error) {
			return nil, workflow.Do(ctx, "x", func(context.Context) error { runtime.Goexit(); return nil })
		},
		"step: nil error": func(ctx context.Context, _ workflow.Event) (any, error) {
			return nil, workflow.Do(ctx, "x", func(context.Context) error { return none })
		},
		"step: error that panics when it is compared": func(ctx context.Context, _ workflow.Event) (any, error) {
			return nil, workflow.Do(ctx, "x", func(context.Context) error { return &sameCode{7} })
		},
		"step: result that panics": func(ctx context.Context, _ workflow.Event) (any, error) {
			return workflow.Run(ctx, "x", gives(badJSON{}))
		},
		"data of a step that panics": func(ctx context.Context, _ workflow.Event) (any, error) {
			return workflow.Start(ctx, "x", "other", badJSON{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, run := app(fn), newRun()
			for range 2 { // the second one must not wait for a step that never told its end
				answer := make(chan m, 1)
				go func() { answer <- ask(t, h, m{"run": run}) }()
				select {
				case a := <-answer:
					if s, ok := a["steps"].([]any); ok {
						a = s[0].(m)
					}
					if e, _ := a["error"].(m); e["message"] == nil || e["message"] == "" {
						t.Errorf("got %v", a)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no answer")
				}
			}
		})
	}
}

// ---- who may ask ----

func TestOnlyKildMayAsk(t *testing.T) {
	ran := 0
	flow := workflow.New("w", func(context.Context, workflow.Event) (any, error) { ran++; return nil, nil })
	h, body := serve(flow), request(nil)
	try := func(h http.Handler, change func(http.Header)) int {
		r := httptest.NewRequest(http.MethodPost, workflow.Path, bytes.NewReader(body))
		sign(r.Header, body, key, time.Now())
		change(r.Header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for name, change := range map[string]func(http.Header){
		"nothing":      func(h http.Header) { clear(h) },
		"another key":  func(h http.Header) { sign(h, body, []byte("another"), time.Now()) },
		"another body": func(h http.Header) { sign(h, append([]byte(" "), body...), key, time.Now()) },
		"another time": func(h http.Header) { h.Set("webhook-timestamp", fmt.Sprint(time.Now().Unix()-1)) },
		"no signature": func(h http.Header) { h.Set("webhook-signature", "v1 v1, v2,abc %%%") },
		"too old":      func(h http.Header) { sign(h, body, key, time.Now().Add(-400*time.Second)) },
		"too new":      func(h http.Header) { sign(h, body, key, time.Now().Add(400*time.Second)) },
	} {
		if code := try(h, change); code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, code)
		}
	}
	empty := workflow.Serve(flow)
	empty.Secret = "whsec_"
	if code := try(empty, func(h http.Header) { sign(h, body, nil, time.Now()) }); code != http.StatusUnauthorized {
		t.Errorf("a key without a key: %d", code)
	}
	if ran != 0 {
		t.Errorf("the workflow ran %d times", ran)
	}
	if code := try(h, func(http.Header) {}); code != http.StatusOK || ran != 1 {
		t.Errorf("Kild got %d, and the workflow ran %d times", code, ran)
	}
}
