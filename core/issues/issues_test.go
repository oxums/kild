package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
)

const (
	proj = "prj_a"
	env  = "env_a"
	svc  = "svc_web"
)

type harness struct {
	svc    string // the service that prints and is listed; tables take one per case, in one file
	blind  bool   // deployments can not be looked up
	t      *testing.T
	s      *Service
	cfg    *config.Resolver
	db     *projdb.Manager
	dir    string
	clock  time.Time
	deps   map[string]Deployment
	gone   map[string]bool
	alerts []Alert
	told   []string
	seq    uint64
}

func newHarness(t *testing.T, set map[string]any) *harness {
	t.Helper()
	h := &harness{t: t, svc: svc, dir: t.TempDir(), clock: time.Date(2026, 12, 20, 14, 5, 0, 0, time.UTC), deps: map[string]Deployment{}, gone: map[string]bool{}}
	h.cfg = config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		h.set(config.Ref{Scope: config.ScopeInstance}, k, v)
	}
	h.db = projdb.New(projdb.Options{Dir: h.dir, Config: h.cfg})
	t.Cleanup(func() { _ = h.db.Close() })
	h.start()
	return h
}

func (h *harness) set(ref config.Ref, k string, v any) {
	h.t.Helper()
	if err := h.cfg.Set(ref, k, v, "test"); err != nil {
		h.t.Fatal(err)
	}
}

// start is a (re)start of the server: what was not saved is lost.
func (h *harness) start() {
	h.s = New(Options{DB: h.db, Config: h.cfg, Now: func() time.Time { return h.clock },
		Place: func(_ context.Context, id string) (string, string, error) {
			if h.gone[id] {
				return "", "", ErrGone
			}
			return proj, env, nil
		},
		Deployments: func(_ context.Context, ids []string) (map[string]Deployment, error) {
			out := map[string]Deployment{}
			if h.blind {
				return nil, errors.New("the database is away")
			}
			for _, id := range ids {
				if d, ok := h.deps[id]; ok {
					out[id] = d
				}
			}
			return out, nil
		},
		Redact: func(_, t string) string {
			return strings.ReplaceAll(strings.ReplaceAll(t, "hunter2", "***"), "BEGIN\nEND", "***")
		},
		Changed: func(p string, _ []string) { h.told = append(h.told, p) },
		Alert:   func(_ context.Context, a Alert) { h.alerts = append(h.alerts, a) }})
	h.s.j.lim.settleTo = h.clock.Add(settle)
	h.s.saved = h.clock
}

func (h *harness) line(l Line) {
	h.seq++
	l.Seq = h.seq
	if l.Resource == "" {
		l.Resource = h.svc
	}
	if l.Stream == "" {
		l.Stream = "stderr"
	}
	if l.Level == "" {
		l.Level = "error"
	}
	if l.TimeMs == 0 {
		l.TimeMs = h.clock.UnixMilli()
	}
	h.s.Offer(l)
}

// print is a program writing to stderr, in a deployment.
func (h *harness) print(dep, text string) {
	for _, t := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		h.line(Line{Deployment: dep, Replica: "r1", Text: t})
	}
}

// pass lets time go by, so that everything printed is joined and saved.
func (h *harness) pass(d time.Duration) {
	h.s.step(context.Background())
	h.clock = h.clock.Add(d)
	h.s.step(context.Background())
}

func (h *harness) list(f Filter) []*Issue {
	h.t.Helper()
	if h.seq > 0 {
		h.pass(6 * time.Second)
	}
	if f.Envs == nil {
		f.Envs = []string{env}
	}
	if f.Limit == 0 {
		f.Limit = 500
	}
	p, err := h.s.List(context.Background(), proj, f)
	if err != nil {
		h.t.Fatal(err)
	}
	return p.Items
}

func (h *harness) one() *Issue {
	h.t.Helper()
	l := h.list(Filter{})
	if len(l) != 1 {
		h.t.Fatalf("want one issue, have %d: %s", len(l), dump(l))
	}
	return l[0]
}

func dump(v any) string { b, _ := json.MarshalIndent(v, "", " "); return string(b) }

func (h *harness) events(id string) []Occurrence {
	h.t.Helper()
	ev, err := h.s.Events(context.Background(), proj, id, 0, 1000)
	if err != nil {
		h.t.Fatal(err)
	}
	return ev
}

func (h *harness) change(id string, c Change) *Issue {
	h.t.Helper()
	l, err := h.s.Update(context.Background(), proj, []string{id}, c)
	if err != nil || len(l) != 1 {
		h.t.Fatal(l, err)
	}
	return l[0]
}

// deploy makes a deployment, made at the clock.
func (h *harness) deploy(id string) string {
	h.clock = h.clock.Add(time.Minute)
	h.deps[id] = Deployment{Service: svc, Made: h.clock}
	return id
}

const jsTrace = `TypeError: Cannot read properties of undefined (reading 'name')
    at findUser (/app/dist/index-a1b2c3d4.js:3:20)
    at handle (/app/src/server.js:6:10)
    at Layer.handle [as handle_request] (/app/node_modules/express/lib/router/layer.js:95:5)
    at node:internal/main/run_main_module:33:47`

// ---- recorded logs ----

func TestRecordedLogs(t *testing.T) {
	t.Parallel()
	type want struct {
		lang, typ, msg, fn, file string
		line                     int
		count                    int // issues; 0 is one
	}
	cases := map[string]want{
		"node/uncaught":    {"javascript", "TypeError", "Cannot read properties of undefined (reading 'name')", "findUser", "/app/uncaught.js", 3, 0},
		"node/rejection":   {"javascript", "PaymentError", "charge failed\norder 1234 stays open", "charge", "/app/rejection.js", 10, 0},
		"node/cause":       {"javascript", "TypeError", "host is not set", "connect", "/app/cause.js", 2, 0},
		"bun/uncaught":     {"javascript", "TypeError", `undefined is not an object (evaluating '{ 1: { name: "Ada" } }[id].name')`, "findUser", "/app/uncaught.js", 3, 0},
		"bun/rejection":    {"javascript", "PaymentError", "", "charge", "/app/rejection.js", 10, 0},
		"bun/cause":        {"javascript", "TypeError", "host is not set", "connect", "/app/cause.js", 2, 2}, // Bun prints a cause as an error of its own
		"deno/uncaught":    {"javascript", "TypeError", "Cannot read properties of undefined (reading 'name')", "findUser", "file:///app/uncaught.js", 3, 0},
		"deno/rejection":   {"javascript", "PaymentError", "", "charge", "file:///app/rejection.js", 10, 0},
		"deno/cause":       {"javascript", "TypeError", "host is not set", "connect", "file:///app/cause.js", 2, 0},
		"python/simple":    {"python", "KeyError", "'user'", "parse", "/app/simple.py", 5, 0},
		"python/chained":   {"python", "KeyError", "'DATABASE_URL'", "read", "/app/chained.py", 6, 0},
		"python/recursion": {"python", "RecursionError", "maximum recursion depth exceeded", "walk", "/app/recursion.py", 2, 0},
		"ruby/simple":      {"ruby", "ZeroDivisionError", "divided by 0", "Integer#/", "/app/simple.rb", 2, 0},
		"ruby/nomethod":    {"ruby", "NoMethodError", "", "Object#greet", "/app/nomethod.rb", 2, 0},
		"ruby/cause":       {"ruby", "KeyError", "key not found: :id", "Hash#fetch", "/app/cause.rb", 4, 0},
		"python/group":     {"python", "ValueError", "order 1 has no price", "charge", "/app/group.py", 2, 0},
		"python/syntax":    {"python", "SyntaxError", "'(' was never closed", "", "/app/syntax.py", 1, 0},
		"python/logger":    {"python", "ZeroDivisionError", "", "", "/app/logger.py", 0, 2}, // and a message of two lines apart
		"ruby/logger":      {"ruby", "ArgumentError", "card declined", "Object#charge", "/app/logger.rb", 3, 0},
		"php/uncaught":     {"php", "InvalidArgumentException", "amount must be positive", "", "/app/uncaught.php", 4, 0},
		"php/typeerror":    {"php", "TypeError", "", "", "/app/typeerror.php", 3, 0},
		"php/previous":     {"php", "RuntimeException", "host is not set", "", "/app/previous.php", 3, 0},
		"elixir/simple":    {"elixir", "ArithmeticError", "bad argument in arithmetic expression: div(10, 0)", "", "simple.exs", 2, 0},
		"elixir/match":     {"elixir", "MatchError", "", "Shop.Order.load/1", "match.exs", 3, 0},
		"elixir/custom":    {"elixir", "Shop.PaymentError", "card declined", "Shop.Pay.charge/0", "custom.exs", 6, 0},
		"go/nilmap":        {"go", "panic", "assignment to entry in nil map", "main.(*store).put", "/app/nilmap/main.go", 5, 0},
		"go/custom":        {"go", "panic", "open /data/app.db: permission denied", "main.open", "/app/custom/main.go", 6, 0},
		"go/many":          {"go", "runtime error", "index out of range [3] with length 0", "main.index", "/app/many/main.go", 10, 0},
		"java/Simple":      {"java", "java.lang.ArithmeticException", "/ by zero", "Simple.lambda$total$0", "Simple.java", 5, 0},
		"java/Caused":      {"java", "java.lang.IllegalStateException", "pool is closed", "Caused.connect", "Caused.java", 3, 0},
		"java/Suppressed":  {"java", "java.io.IOException", "Connection reset", "Suppressed.query", "Suppressed.java", 10, 0},
		"dotnet/Simple":    {"dotnet", "System.DivideByZeroException", "Attempted to divide by zero.", "Shop.Total", "/app/Simple/Program.cs", 3, 0},
		"dotnet/Inner":     {"dotnet", "System.InvalidOperationException", "pool is closed", "Shop.Connect", "/app/Inner/Program.cs", 5, 0},
		"dotnet/Async":     {"dotnet", "System.TimeoutException", "the bank did not answer", "Shop.Charge", "/app/Async/Program.cs", 9, 0},
		"rust/index":       {"rust", "panic", "index out of bounds: the len is 3 but the index is 7", "index::pick", "index.rs", 2, 0},
		"rust/unwrap":      {"rust", "panic", "called `Result::unwrap()` on an `Err` value: ParseIntError { kind: InvalidDigit }", "unwrap::port", "unwrap.rs", 2, 0},
		"rust/thread":      {"rust", "panic", "queue is gone", "thread::main::closure$0", "thread.rs", 3, 0},
	}
	h := newHarness(t, nil)
	files, _ := filepath.Glob("testdata/*/*.log")
	for _, f := range files {
		name := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(filepath.ToSlash(f), "testdata/")), ".log")
		if strings.HasPrefix(name, "formats/") { // TestFormats
			continue
		}
		w, ok := cases[name]
		if !ok {
			t.Errorf("%s has no expectation", name)
			continue
		}
		delete(cases, name)
		t.Run(name, func(t *testing.T) {
			text, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			h.svc = "svc_" + name
			h.print("", string(text))
			h.print("", string(text)) // the next crash
			l := h.list(Filter{Service: h.svc})
			if len(l) != max(w.count, 1) {
				t.Fatalf("%d issues: %s", len(l), dump(l))
			}
			var i *Issue
			for _, x := range l {
				if x.Type == w.typ || w.typ == "" {
					i = x
				}
				if x.Count != 2 && (name != "python/logger" || x.Type != "" || x.Count != 4) {
					t.Errorf("count %d, want 2: %s", x.Count, dump(x))
				}
			}
			if i == nil || i.Language != w.lang || w.msg != "" && i.Message != w.msg || w.fn != "" && i.Function != w.fn || w.file != "" && i.File != w.file || w.line != 0 && i.Line != w.line {
				t.Fatalf("have %s\nwant %+v\nin %s", dump(l), w, h.events(l[0].ID)[0].Text)
			}
			if tr := Parse(h.events(i.ID)[0].Text); len(tr.cause().Frames) == 0 || tr.cause().Type != i.Type {
				t.Errorf("the text that is kept reads as something else: %s", dump(tr))
			}
		})
	}
	for name := range cases {
		t.Errorf("%s was not recorded", name)
	}
}

// ---- the brief's edge cases ----

func TestStdoutDoesNotCutATrace(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for i, l := range strings.Split(jsTrace, "\n") {
		h.line(Line{Text: l})
		h.line(Line{Text: fmt.Sprintf("GET /orders/%d 200", i), Stream: "stdout", Level: "info"})
	}
	if i := h.one(); i.Function != "findUser" || i.Count != 1 || !strings.Contains(h.events(i.ID)[0].Text, "run_main_module") {
		t.Fatal(dump(i))
	}
}

func TestInterleavedTraces(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	a := []string{"java.lang.IllegalStateException: a", "\tat com.shop.A.one(A.java:1)", "\tat com.shop.A.two(A.java:2)", "\tat com.shop.Main.main(Main.java:9)"}
	b := []string{"java.lang.NullPointerException: b", "\tat com.shop.B.one(B.java:1)", "\tat com.shop.B.two(B.java:2)", "\tat com.shop.Main.main(Main.java:9)"}
	h.print("", strings.Join(a, "\n")+"\n")
	h.pass(3 * time.Second)
	h.print("", strings.Join(b, "\n")+"\n")
	if n := len(h.list(Filter{})); n != 2 {
		t.Fatal(n)
	}
	for i := range a { // now one line of each in turn
		h.print("", a[i]+"\n"+b[i])
	}
	for _, i := range h.list(Filter{}) {
		if i.File != "" && i.Type == "java.lang.IllegalStateException" && i.File != "A.java" || i.File != "" && i.Type == "java.lang.NullPointerException" && i.File != "B.java" {
			t.Errorf("a mixed trace became an issue: %s", dump(i))
		}
	}
}

func TestInnermostErrorWins(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", `Exception in thread "main" java.lang.RuntimeException: could not start
	at com.shop.Main.start(Main.java:20)
	at com.shop.Main.main(Main.java:9)
	Suppressed: java.io.IOException: close failed
		at com.shop.Db.close(Db.java:44)
		... 2 more
Caused by: java.sql.SQLException: no route to host
	at org.postgresql.Driver.connect(Driver.java:300)
	at com.shop.Db.open(Db.java:17)
	... 2 more`)
	if i := h.one(); i.Type != "java.sql.SQLException" || i.File != "Db.java" || i.Line != 17 {
		t.Fatal(dump(i))
	}
}

func goPanic(goroutines int) string {
	b := &strings.Builder{}
	b.WriteString("panic: assignment to entry in nil map\n\ngoroutine 7 [running]:\nmain.(*Cart).Add(...)\n\t/app/cart.go:12\nmain.main()\n\t/app/main.go:9 +0x1d\n")
	for i := range goroutines {
		fmt.Fprintf(b, "\ngoroutine %d [chan receive]:\nmain.worker%d(0xc00001)\n\t/app/worker.go:%d +0x2a\ncreated by main.main in goroutine 1\n\t/app/main.go:5 +0x5\n", i+20, i, i)
	}
	return b.String() + "exit status 2"
}

func TestGoPanicFirstGoroutine(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", goPanic(200))
	h.print("", goPanic(3))
	i := h.one()
	if i.Function != "main.(*Cart).Add" || i.Line != 12 || i.Count != 2 || strings.Contains(h.events(i.ID)[0].Text, "worker") {
		t.Fatal(dump(i), h.events(i.ID)[0].Text)
	}
}

func TestFirstLines(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]string{
		"panic: runtime error: invalid memory address or nil pointer dereference":                                    "go",
		"2026/12/20 14:05:00 http: panic serving 10.0.0.7:5000: runtime error: index out of range [3] with length 0": "go",
		"app: panic: boom": "go",
		"thread 'main' panicked at 'called `Result::unwrap()` on an `Err` value: Error: x', src/main.rs:4:5": "rust", // before Rust 1.73
		"java.lang.IllegalStateException: kernel panic: x":                                                   "",
	} {
		if lang, _, ok := header(line); !ok || lang != want {
			t.Errorf("%s: %q, %v", line, lang, ok)
		}
	}
}

func TestRecursionCollapses(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	deep := func(n int) string {
		b := &strings.Builder{}
		b.WriteString("java.lang.StackOverflowError\n")
		for range n {
			b.WriteString("\tat com.shop.Tree.walk(Tree.java:8)\n\tat com.shop.Tree.visit(Tree.java:14)\n")
		}
		return b.String() + "\tat com.shop.Main.main(Main.java:3)"
	}
	h.print("", deep(2500))
	h.print("", deep(40))
	h.print("", deep(3))
	i := h.one()
	if i.Count != 3 {
		t.Fatal(dump(i))
	}
	for _, e := range h.events(i.ID) {
		if len(e.Text) > SetEventBytes.Get(h.cfg, instance)+200 {
			t.Errorf("%d bytes kept", len(e.Text))
		}
	}
}

func TestHashedFileNames(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", jsTrace)
	h.print("", strings.Replace(strings.Replace(jsTrace, "a1b2c3d4", "9f8e7d6c", 1), ":3:20", ":4:22", 1))
	if i := h.one(); i.Count != 2 {
		t.Fatal(dump(i))
	}
	for a, b := range map[string]string{"/a/index-a1b2c3.js": "/a/index-d4e5f6.js", "/a/index-DiwrgTda.js": "/a/index-BkP0xZq1.js", "/a/chunk.8f3a2b1c.js": "/a/chunk.0a1b2c3d.js", "/_next/3f2a9c1/p.js": "/_next/ab12cd3/p.js"} {
		if steadyFile(a) != steadyFile(b) {
			t.Errorf("%s and %s are %s and %s", a, b, steadyFile(a), steadyFile(b))
		}
	}
	for _, f := range []string{"/app/order-service.js", "/app/user_repository.py", "/app/index-settings.js", "Main.java"} {
		if steadyFile(f) != f {
			t.Errorf("%s became %s", f, steadyFile(f))
		}
	}
}

func TestMessageParameters(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for i := range 20 {
		h.print("", fmt.Sprintf("2026-12-20 14:05:%02d ERROR could not load order %d of user_01hx%08d for 'c%d@example.com' after %dms (6ba7b810-9dad-11d1-80b4-00c04fd4%04d)", i, 1000+i, i, i, i*7, i))
	}
	i := h.one()
	if i.Count != 20 || !strings.HasPrefix(i.Message, "could not load order ") {
		t.Fatal(dump(i))
	}
}

func TestWordErrorIsNoIssue(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for _, l := range []string{"Error: 0", "Errors: none", "0 errors, 2 warnings", "error rate 0.1%", "GET /error 200", "no error found", "Error handling is on", "don't panic: all is well", "    at the end of the day", "#1 in the list"} {
		h.line(Line{Text: l, Stream: "stdout", Level: "info"})
		h.line(Line{Text: l, Stream: "stderr", Level: "error"}) // the level is only guessed from the stream
		h.pass(3 * time.Second)
	}
	if l := h.list(Filter{}); len(l) != 0 {
		t.Fatal(dump(l))
	}
}

func TestSplitLine(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	b, _ := json.Marshal(map[string]any{"level": "error", "msg": "request failed", "body": strings.Repeat("x", 300<<10), "err": map[string]any{"type": "TypeError", "message": "x is not a function", "stack": strings.Replace(jsTrace, "Cannot read properties of undefined (reading 'name')", "x is not a function", 1)}})
	h.line(Line{Text: string(b[:256<<10])})
	h.line(Line{Text: string(b[256<<10:])})
	if i := h.one(); i.Type != "TypeError" || i.Message != "x is not a function" || i.Count != 1 {
		t.Fatal(dump(i))
	}
}

func TestIssueTextIsRedacted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", "ValueError: a key over two lines BEGIN\nEND\n    at load (/app/a.js:1:1)")
	h.line(Line{Text: `{"level":"error","msg":"login failed","err":{"type":"AuthError","message":"wrong password hunt\u0065r2","stack":"AuthError: wrong password hunt\u0065r2\n    at login (/app/hunt\u0065r2.js:2:2)"}}`})
	h.s.Exception(Line{Resource: svc, Stream: "otlp"}, "IOError", "hunter2 refused", "IOError: hunter2 refused\n    at read (/app/b.js:1:1)")
	h.s.Exception(Line{Resource: svc, Stream: "otlp"}, "NoTrace", "hunter2 again", "")
	h.print("", "WideError: h\x00u\x00n\x00t\x00e\x00r\x002\x00 as UTF-16 has it\n    at wide (/app/c.js:1:1)") // no secret until the zeros are taken out
	l := h.list(Filter{})
	if len(l) != 5 {
		t.Fatal(dump(l))
	}
	all := dump(l)
	for _, i := range l {
		all += dump(h.events(i.ID))
	}
	if strings.Contains(all, "hunter2") || strings.Contains(all, `BEGIN\nEND`) || strings.Count(all, "***") < 7 {
		t.Fatal(all)
	}
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(h.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if strings.Contains(string(b), "hunter2") {
			t.Errorf("%s holds the secret", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHalfTraceAfterRestart(t *testing.T) {
	t.Parallel()
	half := map[string]string{
		"js":     "    at handle (/app/src/server.js:6:10)\n    at node:internal/main/run_main_module:33:47",
		"java":   "\tat com.shop.Main.main(Main.java:9)\nCaused by: java.io.IOException: x\n\tat com.shop.B.b(B.java:1)",
		"python": "  File \"/app/a.py\", line 3, in b\n    c()\nKeyError: 'user'",
		"last":   "KeyError: 'user'",
		"go":     "\t/app/cart.go:12 +0x1d\nmain.main()\n\t/app/main.go:9 +0x1d",
		"php":    "#1 /app/a.php(10): checkout()\n#2 {main}\n  thrown in /app/a.php on line 4",
	}
	for name, text := range half {
		h := newHarness(t, nil)
		h.print("", text)
		if l := h.list(Filter{}); len(l) != 0 {
			t.Errorf("%s: %s", name, dump(l))
		}
	}
	// The half before the stop is not counted either.
	h := newHarness(t, nil)
	h.print("", "Traceback (most recent call last):\n  File \"/app/a.py\", line 3, in b\n    c()")
	h.s.drain()
	h.start()
	h.print("", "KeyError: 'user'\nnext line")
	if l := h.list(Filter{}); len(l) != 0 {
		t.Error(dump(l))
	}
}

func TestOldReplicaDoesNotReopen(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	d1 := h.deploy("dep_1")
	h.print(d1, jsTrace)
	i := h.one()
	if i.FirstDep != d1 {
		t.Fatal("the deployment that introduced it is not named:", dump(i))
	}
	h.change(i.ID, Change{Status: Resolved, Deployment: d1, Made: h.deps[d1].Made})
	d2 := h.deploy("dep_2")
	h.print(d1, jsTrace) // the old replica, while the new one starts
	if i = h.one(); i.Status != Resolved || i.Count != 2 {
		t.Fatal(dump(i))
	}
	h.blind = true // the database is away: nobody knows how old dep_2 is, so nothing opens
	h.print(d2, jsTrace)
	if i = h.one(); i.Status != Resolved || i.Count != 3 || i.LastDep != d2 {
		t.Fatal(dump(i))
	}
	h.blind = false
	h.alerts = nil
	h.print(d2, jsTrace)
	if i = h.one(); i.Status != Open || i.BackDep != d2 || i.ReturnedAt.IsZero() || len(h.alerts) != 1 || h.alerts[0].Event != EventBack || h.alerts[0].Deployment != d2 {
		t.Fatal(dump(i), dump(h.alerts))
	}
	news, known, err := h.s.ForDeployment(context.Background(), proj, d2, 10)
	if err != nil || len(news) != 1 || known != 0 {
		t.Fatal(dump(news), known, err)
	}
}

func TestRollbackDoesNotReopen(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	d1 := h.deploy("dep_1")
	h.print(d1, jsTrace)
	i := h.one()
	d2 := h.deploy("dep_2")
	h.change(i.ID, Change{Status: Resolved, Deployment: d2, Made: h.deps[d2].Made})
	h.deploy("dep_3")
	h.deps["dep_3"] = Deployment{Service: svc, Made: h.deps[d1].Made} // a rollback runs what dep_1 did
	h.print("dep_3", jsTrace)
	if i = h.one(); i.Status != Resolved || i.LastDep != "dep_3" || i.Count != 2 {
		t.Fatal(dump(i))
	}
}

// Rolled back and resolved there: the deployment that was replaced prints the
// error until it stops, and its code is newer. Deployed again, it is news.
func TestReplacedDeploymentDoesNotReopen(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	d1, d2 := h.deploy("dep_1"), h.deploy("dep_2")
	h.print(d2, jsTrace)
	i := h.one()
	back := h.deploy("dep_3")
	h.deps[back] = Deployment{Service: svc, Made: h.deps[d1].Made}
	h.change(i.ID, Change{Status: Resolved, Deployment: back, Made: h.deps[back].Made})
	h.print(d2, jsTrace)
	if i = h.one(); i.Status != Resolved || i.Count != 2 {
		t.Fatal(dump(i))
	}
	again := h.deploy("dep_4")
	h.deps[again] = Deployment{Service: svc, Made: h.deps[d2].Made}
	h.print(again, jsTrace)
	if i = h.one(); i.Status != Open || i.BackDep != again {
		t.Fatal(dump(i))
	}
}

func TestFloodGoesToOther(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.new.max_per_hour": 100})
	flood := func(from int) {
		for i := range batchMax * 3 / 2 { // more than one save takes
			h.print("", fmt.Sprintf("ERROR Kind%s went wrong", letters(from+i)))
		}
		h.pass(6 * time.Second)
	}
	flood(0)
	h.start() // the limit holds over a restart
	flood(batchMax * 3 / 2)
	l := h.list(Filter{})
	var other *Issue
	n := int64(0)
	for _, i := range l {
		n += i.Count
		if i.Other {
			other = i
		}
	}
	if len(l) != 101 || other == nil || other.Message != OtherTitle || n != 3*batchMax {
		t.Fatal(len(l), n, dump(other))
	}
	if ev := h.events(other.ID); len(ev) != 50 {
		t.Errorf("%d occurrences kept", len(ev))
	}
	if n := len(h.alerts); n > 2*20 {
		t.Errorf("%d notifications", n)
	}
}

func letters(n int) string {
	s := ""
	for range 5 {
		s += string(rune('a' + n%26))
		n /= 26
	}
	return s
}

func TestFullFileKeepsLogsFlowing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"projdb.file.max_bytes": 1 << 20, "issues.new.max_per_hour": 1000})
	for i := range 150 { // twice what fits
		h.print("", fmt.Sprintf("K%sError: x\n    at f%s (/app/a.js:1:1)\n    %s", letters(i), letters(i), "at "+strings.Repeat("g", 8000)+" (/app/b.js:1:1)"))
		if i%50 == 49 {
			h.pass(6 * time.Second)
		}
	}
	h.pass(6 * time.Second)
	p := h.s.ProblemOf(proj)
	if p == nil || !strings.Contains(p.Reason, "projdb.file.max_bytes") || !strings.Contains(p.Reason, "issues.retention") {
		t.Fatal(p)
	}
	h.print("", "one more line") // Offer goes on
	if h.s.q.n != 1 {
		t.Fatal("the queue took nothing")
	}
	// More room, and it counts again.
	h.set(config.Ref{Scope: config.ScopeInstance}, "projdb.file.max_bytes", 64<<20)
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	h.db = projdb.New(projdb.Options{Dir: h.dir, Config: h.cfg})
	t.Cleanup(func() { _ = h.db.Close() })
	h.s.o.DB = h.db
	h.print("", jsTrace)
	h.pass(6 * time.Second)
	if p := h.s.ProblemOf(proj); p != nil {
		t.Fatal(p)
	}
}

func TestIgnoreUntilCountSurvives(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", jsTrace)
	i := h.change(h.one().ID, Change{Status: Ignored, IgnoreMore: 100})
	if i.Status != Ignored || i.IgnoreLeft != 100 {
		t.Fatal(dump(i))
	}
	many := func(n int) {
		for range n {
			h.print("", jsTrace)
		}
	}
	many(60)
	if i = h.one(); i.Status != Ignored || i.IgnoreLeft != 40 {
		t.Fatal(dump(i))
	}
	h.start()
	h.alerts = nil
	many(39)
	if i = h.one(); i.Status != Ignored || i.IgnoreLeft != 1 || len(h.alerts) != 0 {
		t.Fatal(dump(i), dump(h.alerts))
	}
	many(1)
	if i = h.one(); i.Status != Open || i.Count != 101 || len(h.alerts) == 0 || h.alerts[0].Event != EventBack {
		t.Fatal(dump(i), dump(h.alerts))
	}
	// For a time: open again without anybody writing it.
	h.change(i.ID, Change{Status: Ignored, IgnoreUntil: h.clock.Add(time.Hour)})
	if i = h.one(); i.Status != Ignored {
		t.Fatal(dump(i))
	}
	h.clock = h.clock.Add(2 * time.Hour)
	if l := h.list(Filter{Status: Open}); len(l) != 1 || l[0].Status != Open || !l[0].IgnoreUntil.IsZero() {
		t.Fatal(dump(l))
	}
}

func TestFunctionBatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	tr := []string{"Traceback (most recent call last):"}
	for i := range 49 {
		tr = append(tr, fmt.Sprintf("  File \"/app/f.py\", line %d, in step", i))
	}
	h.print("", strings.Join(tr, "\n")) // the first 50 lines are kept, the last ones cut
	h.print("", `HTTP GET /x → 500 in 5 ms: KeyError: 'user'`)
	i := h.one()
	if i.Type != "KeyError" || i.Message != "'user'" || i.Count != 1 {
		t.Fatal(dump(i))
	}
	// A whole trace and the summary that repeats it are one.
	h.print("", jsTrace+"\nHTTP GET /x → 500 in 5 ms: TypeError: Cannot read properties of undefined (reading 'name')")
	l := h.list(Filter{})
	if len(l) != 2 || l[0].Count != 1 || l[1].Count != 1 {
		t.Fatal(dump(l))
	}
	// Kild states the summary's level (core/functions/invoke.go). It counts when the function itself printed nothing.
	h.print("", jsTrace)
	h.line(Line{Replica: "r1", Text: `HTTP GET /x → 500 in 5 ms: TypeError: Cannot read properties of undefined (reading 'name')`, Stated: true})
	h.line(Line{Replica: "r1", Text: `cron nightly → 500 in 12 ms: RangeError: too many`, Stated: true})
	counts := map[string]int64{}
	for _, i := range h.list(Filter{}) {
		counts[i.Type] = i.Count
	}
	if len(counts) != 3 || counts["TypeError"] != 2 || counts["RangeError"] != 1 {
		t.Fatal(counts)
	}
}

func TestIssuesFollowTheService(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", jsTrace)
	h.line(Line{Resource: "svc_api", Text: "ERROR boom"})
	if n := len(h.list(Filter{})); n != 2 {
		t.Fatal(n)
	}
	ctx := context.Background()
	h.print("", jsTrace) // still in memory when the service goes
	h.gone[svc] = true
	if err := h.s.DeleteService(ctx, proj, svc); err != nil {
		t.Fatal(err)
	}
	if l := h.list(Filter{}); len(l) != 1 || l[0].Service != "svc_api" {
		t.Fatal(dump(l))
	}
	// One whose deletion was missed goes with the next sweep.
	h.gone["svc_api"] = true
	h.clock = h.clock.Add(time.Hour)
	h.s.sweepNext(ctx) // finds the projects
	h.s.sweepNext(ctx)
	if l := h.list(Filter{}); len(l) != 0 {
		t.Fatal(dump(l))
	}
	for _, tab := range []string{"prints", "hours", "events", "deployments"} {
		n := -1
		if err := h.db.Read(ctx, proj, File, func(q projdb.Querier) error {
			return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+tab).Scan(&n)
		}); err != nil || n != 0 {
			t.Errorf("%s: %d rows left (%v)", tab, n, err)
		}
	}
	if err := h.s.DeleteProject(ctx, proj); err != nil || h.db.Exists(proj, File) {
		t.Fatal(err)
	}
	h.print("", jsTrace) // a line that was still on its way does not bring the file back
	h.pass(6 * time.Second)
	if h.db.Exists(proj, File) {
		t.Fatal("the file of a deleted project came back")
	}
}

// ---- the exit checks ----

func TestCrashLoopIsOneIssue(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	d := h.deploy("dep_1")
	for i := range 12 {
		h.line(Line{Deployment: d, Replica: fmt.Sprint("r", i), Text: "2026-12-20T14:05:00Z ERROR uncaught exception"})
		for _, l := range strings.Split(jsTrace, "\n") {
			h.line(Line{Deployment: d, Replica: fmt.Sprint("r", i), Text: l})
		}
		// What core/deploy/lastwords.go copies is not counted twice.
		h.line(Line{Deployment: d, Stream: "system", Text: "TypeError: Cannot read properties of undefined (reading 'name')"})
		h.pass(10 * time.Second)
	}
	if i := h.one(); i.Count != 12 || i.Type != "TypeError" || len(h.alerts) != 1 || h.alerts[0].Event != EventNew {
		t.Fatal(dump(i), dump(h.alerts))
	}
}

// What a replica printed before the deploy deletes it is handed over; when the
// log collector was fast enough it comes twice, and is counted once.
func TestLastWordsCountOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	d := h.deploy("dep_1")
	lines := strings.Split(jsTrace, "\n")
	at := h.clock.Add(time.Hour).UnixMilli() // the node's clock is ahead: only its own times count
	run := func(replica string, handed bool, lines []string) {
		since := int64(0)
		if handed {
			since = at
		}
		for i, l := range lines {
			h.line(Line{Deployment: d, Replica: replica, Text: l, TimeMs: at + int64(i/2), Since: since})
		}
	}
	const deploy, collector = true, false
	run("0", deploy, lines) // the deploy alone
	run("1", collector, lines)
	run("1", deploy, lines) // the collector first
	run("2", deploy, lines)
	run("2", collector, lines)     // the deploy first
	run("3", collector, lines[:3]) // the deploy while the collector reads
	run("3", deploy, lines)
	run("3", collector, lines[3:])
	if i := h.one(); i.Count != 4 || i.FirstDep != d {
		t.Fatal(dump(i))
	}
	at += 10_000 // the same schedule fires again: every run is replica 0
	run("0", deploy, lines)
	run("1", deploy, lines)
	run("2", collector, lines)
	if i := h.one(); i.Count != 7 {
		t.Fatal(dump(i))
	}
}

// Two runs of a function that end at once print into one stream, each in one go.
func TestLinesOfferedTogetherStayTogether(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 25 {
				var run []Line
				for _, l := range strings.Split(jsTrace, "\n") {
					run = append(run, Line{Resource: svc, Stream: "function", Text: l, Level: "error", TimeMs: h.clock.UnixMilli()})
				}
				h.s.Offer(run...)
			}
		})
	}
	wg.Wait()
	h.seq++
	if i := h.one(); i.Count != 200 || i.Function != "findUser" {
		t.Fatal(dump(i))
	}
}

func TestOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.enabled": false})
	h.print("", jsTrace)
	if h.s.q.n != 0 {
		t.Fatal("a line was taken")
	}
	h.set(config.Ref{Scope: config.ScopeInstance}, "issues.enabled", true)
	h.set(config.Ref{Scope: config.ScopeProject, ID: proj}, "issues.project", false)
	h.print("", jsTrace)
	if l := h.list(Filter{}); len(l) != 0 || h.db.Exists(proj, File) {
		t.Fatal(dump(l))
	}
	h.set(config.Ref{Scope: config.ScopeProject, ID: proj}, "issues.project", true)
	h.print("", jsTrace)
	h.one()
}

func TestSpike(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", jsTrace)
	for range 5 { // five hours with one each
		h.pass(time.Hour)
		h.print("", jsTrace)
	}
	h.pass(6 * time.Second)
	h.alerts = nil
	burst := func(n int) {
		for range n {
			h.print("", jsTrace)
		}
		h.pass(6 * time.Second)
	}
	burst(30)
	if len(h.alerts) != 0 {
		t.Fatal("under issues.spike.min:", dump(h.alerts))
	}
	burst(40)
	if len(h.alerts) != 1 || h.alerts[0].Event != EventSpike || h.alerts[0].Recent < 70 {
		t.Fatal(dump(h.alerts))
	}
	burst(100)
	if len(h.alerts) != 1 {
		t.Fatal("said again:", dump(h.alerts))
	}
}

// ---- people's changes ----

func TestSplitAndMerge(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.frames": 1})
	ctx := context.Background()
	tr := func(caller string) string {
		return "TypeError: x\n    at get (/app/db.js:1:1)\n    at " + caller + " (/app/" + caller + ".js:1:1)"
	}
	h.print("", tr("orders"))
	h.print("", tr("users"))
	i := h.one()
	if err := h.s.Split(ctx, proj, i.ID); err != nil {
		t.Fatal(err)
	}
	h.print("", tr("orders"))
	h.print("", tr("users"))
	l := h.list(Filter{})
	if len(l) != 2 {
		t.Fatal(dump(l))
	}
	var into, from *Issue
	for _, x := range l {
		if x.ID == i.ID {
			into = x
		} else {
			from = x
		}
	}
	if into.Count != 3 || from.Count != 1 {
		t.Fatal(dump(l))
	}
	if err := h.s.Merge(ctx, proj, into.ID, []string{from.ID}); err != nil {
		t.Fatal(err)
	}
	h.print("", tr("orders"))
	h.print("", tr("users"))
	if x := h.one(); x.ID != into.ID || x.Count != 6 || len(h.events(x.ID)) != 6 {
		t.Fatal(dump(x))
	}
	// Down to the message, then there is nothing left.
	var err error
	for range 5 {
		if err = h.s.Split(ctx, proj, into.ID); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrSplit) {
		t.Fatal(err)
	}
	h.line(Line{Resource: "svc_api", Text: "ERROR boom"})
	for _, x := range h.list(Filter{Service: "svc_api"}) {
		if err := h.s.Merge(ctx, proj, into.ID, []string{x.ID}); !errors.Is(err, ErrOtherService) {
			t.Fatal(err)
		}
	}
	if err := h.s.Merge(ctx, proj, into.ID, []string{"iss_nope"}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := h.s.Delete(ctx, proj, []string{into.ID}); err != nil {
		t.Fatal(err)
	}
	h.print("", tr("orders"))
	for _, x := range h.list(Filter{Service: svc}) {
		if x.ID == into.ID || x.Count != 1 {
			t.Fatal("a deleted issue that comes again is a new one:", dump(x))
		}
	}
}

func TestListPagesAndFilters(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for i := range 7 {
		for range i + 1 {
			h.print("", "ERROR kind "+letters(i)+" 100%_sure")
		}
		h.pass(6 * time.Second)
	}
	ctx := context.Background()
	for _, sort := range []string{"last", "count"} {
		seen, after := []string{}, ""
		for range 10 {
			p, err := h.s.List(ctx, proj, Filter{Envs: []string{env}, Limit: 3, Sort: sort, After: after})
			if err != nil {
				t.Fatal(err)
			}
			if p.Counts[Open] != 7 {
				t.Fatal(p.Counts)
			}
			for _, i := range p.Items {
				seen = append(seen, i.Message)
			}
			if after = p.Next; after == "" {
				break
			}
		}
		if len(seen) != 7 || seen[0] != "kind "+letters(6)+" 100%_sure" || seen[6] != "kind "+letters(0)+" 100%_sure" {
			t.Fatal(sort, seen)
		}
	}
	for q, n := range map[string]int{letters(3): 1, "100%_": 7, "%%": 0, "nothing": 0} {
		if l := h.list(Filter{Search: q}); len(l) != n {
			t.Errorf("%q: %d", q, len(l))
		}
	}
	if l := h.list(Filter{Envs: []string{"env_b"}}); len(l) != 0 {
		t.Error("another environment's errors")
	}
	if _, err := h.s.List(ctx, proj, Filter{Envs: []string{env}, After: "x", Limit: 3}); !errors.Is(err, ErrCursor) {
		t.Error(err)
	}
}

// ---- strangers' text ----

func TestTextOfStrangersIsBounded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.queue.max": 1000, "issues.queue.max_bytes": 1 << 20})
	// The queue.
	for range 5000 {
		h.line(Line{Text: strings.Repeat("a", 2000)})
	}
	if n := h.s.q.n; n > 1000 || h.s.q.bytes > 1<<20 {
		t.Fatal(n, h.s.q.bytes)
	}
	h.s.drain()
	if n := h.s.Dropped([]string{svc}); n < 4000 {
		t.Fatal(n)
	}
	// Unfinished traces: many streams, each with a long beginning.
	for i := range 120 { // several times what fits
		h.line(Line{Replica: fmt.Sprint(i), Text: "TypeError: " + strings.Repeat("x", 60_000)})
		h.line(Line{Replica: fmt.Sprint(i), Text: strings.Repeat("y", 60_000)})
		if i%8 == 0 {
			h.s.drain()
		}
		if h.s.j.bytes > 2<<20 || h.s.j.bytes < 0 {
			t.Fatal(h.s.j.bytes)
		}
	}
	h.pass(6 * time.Second)
	if h.s.j.bytes != 0 || len(h.s.j.open) != 0 {
		t.Fatal("bytes of errors that are done are still counted:", h.s.j.bytes)
	}
	// Many short beginnings that all grow.
	for range 3 { // one of them is more than fits
		for i := range 500 {
			h.line(Line{Replica: fmt.Sprint(i), Text: "TypeError: x"})
			h.line(Line{Replica: fmt.Sprint(i), Text: strings.Repeat("y", 1000)})
		}
		h.s.drain()
		for i := range 500 {
			h.line(Line{Replica: fmt.Sprint(i), Text: strings.Repeat("z", 2000)})
			if h.s.drain(); h.s.j.bytes > 1<<20+4000 {
				t.Fatal(h.s.j.bytes)
			}
		}
	}
	h.pass(6 * time.Second)
	// One trace that never ends.
	h.line(Line{Text: "TypeError: endless"})
	for i := range 20_000 {
		h.line(Line{Text: fmt.Sprintf("    at f%d (/app/a.js:1:1)", i)})
		if i%500 == 0 {
			h.s.drain()
		}
	}
	h.s.drain()
	if h.s.j.bytes > SetJoinBytes.Get(h.cfg, instance)+1000 {
		t.Fatal(h.s.j.bytes)
	}
	// What waits for the next save.
	for i := range batchMax*3/2 + 1 { // read for the last time when more than one save takes would wait
		h.print("", "ERROR "+letters(i)+strings.Repeat(" word", 200))
		if i%500 == 0 {
			h.s.drain()
		}
		if h.s.groups > batchMax || h.s.bytes > batchBytesMax+1<<20 {
			t.Fatal(h.s.groups, h.s.bytes)
		}
	}
}

func TestTextOfStrangersIsClean(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", "\x1b[31mTypeError\x1b[0m: <img src=x onerror=alert(1)> \u202egnp.exe\x00\x07 \U000e0041\U000e01ef \x1b]8;;http://evil\x07link\x1b]8;;\x07\n    at \x1b[36mload\x1b[0m (/app/a\u200e.js:1:1)\n    at b\xff (/app/b.js:1:1)")
	i := h.one()
	if i.Type != "TypeError" || i.Function != "load" || i.File != "/app/a.js" {
		t.Fatal(dump(i))
	}
	for _, s := range []string{i.Message, i.File, h.events(i.ID)[0].Text} {
		for _, r := range s {
			if r != '\n' && (bad(r) || r > 0xe0000) { // the last ones are text that only a model reads
				t.Errorf("%q holds %U", s, r)
			}
		}
	}
	// Lines that look like the start of something, cut everywhere: nothing panics.
	h.set(config.Ref{Scope: config.ScopeInstance}, "issues.new.max_per_hour", 10_000)
	files, _ := filepath.Glob("testdata/*/*.log")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		lines := strings.Split(string(b), "\n")
		lines = lines[:min(len(lines), 100)] // go/many goes on with 1500 lines of the same goroutine
		for n := range lines {
			Parse(strings.Join(lines[n:], "\n"))
			Parse(strings.Join(lines[:n], "\n"))
			for _, l := range lines[n:] {
				h.line(Line{Text: l, Replica: fmt.Sprint(n)})
			}
			h.line(Line{Text: "", Replica: fmt.Sprint(n)})
			h.s.drain()
		}
	}
	h.pass(6 * time.Second)
}

func FuzzJoin(f *testing.F) {
	files, _ := filepath.Glob("testdata/*/*.log")
	for _, p := range files {
		b, _ := os.ReadFile(p)
		f.Add(string(b))
	}
	f.Add(goPanic(2))
	f.Fuzz(func(t *testing.T, text string) {
		now := time.Now()
		j := newJoiner(func() time.Time { return now }, func(x found) {
			tr := x.tr
			if tr == nil {
				tr = Parse(clean(x.text))
			}
			marker{}.mark(tr)
			fingerprint(tr, 5)
			culprit(tr.cause())
		})
		j.lim = limits{wait: time.Second, lines: 50, bytes: 4096, message: 10, levels: map[string]bool{"error": true}, open: 1 << 20}
		for _, l := range strings.Split(text, "\n") {
			j.add(Line{Resource: svc, Text: l, Level: "error", Stated: true})
		}
		for range 3 { // lines that waited for a frame are read again when none came
			now = now.Add(time.Minute)
			j.expire()
		}
		if j.bytes != 0 || len(j.open) != 0 {
			t.Fatalf("%d bytes, %d errors left", j.bytes, len(j.open))
		}
	})
}

// What loggers and frameworks print around an error. want: "count type|message|function".
func TestLoggersAndFrameworks(t *testing.T) {
	t.Parallel()
	js := strings.Split(jsTrace, "\n")
	h := newHarness(t, nil)
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"the same line again, with a level", "ERROR db: connection lost\nERROR db: connection lost\nERROR db: connection lost", []string{"3 |db: connection lost|"}},
		{"retries, then the error", "WARN payment failed: TimeoutError: no answer\nWARN payment failed: TimeoutError: no answer\nERROR payment failed: TimeoutError: no answer", []string{"1 |payment failed: TimeoutError: no answer|"}},
		{"two errors after one another", "ERROR could not reach the bank\nERROR could not save order 7", []string{"1 |could not reach the bank|", "1 |could not save order 7|"}},
		{"a logger's line, then the trace", "2026-12-20 14:05:00 ERROR request failed\n" + jsTrace, []string{"1 TypeError|Cannot read properties of undefined (reading 'name')|findUser"}},
		{"JSON after plain text", "ERROR TypeError: x\n{\"level\":\"error\",\"msg\":\"boom\"}", []string{"1 |boom|", "1 TypeError|x|"}},
		{"two records of two threads", "2026-12-20 14:05:00 ERROR a java.lang.IllegalStateException: a\n2026-12-20 14:05:00 ERROR b java.lang.NullPointerException: b\n\tat com.shop.B.one(B.java:1)\n\tat com.shop.Main.main(Main.java:9)",
			[]string{"1 |a java.lang.IllegalStateException: a|", "1 java.lang.NullPointerException|b|com.shop.B.one"}},
		{"Spring Boot", `2026-12-20T14:05:00.123Z ERROR 1 --- [           main] o.s.boot.SpringApplication               : Application run failed

org.springframework.beans.factory.BeanCreationException: Error creating bean with name 'orders'
	at org.springframework.beans.factory.support.AbstractBeanFactory.getBean(AbstractBeanFactory.java:202) ~[spring-beans-6.1.1.jar!/:6.1.1]
	at com.shop.Main.main(Main.java:9) ~[!/:na]
Caused by: java.lang.IllegalStateException: no url
	at com.shop.Orders.<init>(Orders.java:17) ~[!/:na]
	... 21 common frames omitted
`, []string{"1 java.lang.IllegalStateException|no url|com.shop.Orders.<init>"}},
		{"Phoenix", `14:05:00.123 [error] #PID<0.512.0> running ShopWeb.Endpoint (connection #PID<0.511.0>, stream id 1) terminated
Server: localhost:4000 (http)
Request: GET /orders/7
** (exit) an exception was raised:
    ** (KeyError) key :total not found in: %{}
        (shop 0.1.0) lib/shop/orders.ex:12: Shop.Orders.total/1
        (phoenix 1.7.10) lib/phoenix/router.ex:432: Phoenix.Router.__call__/5`, []string{"1 KeyError|key :total not found in: %{}|Shop.Orders.total/1"}},
		{"Prisma", "PrismaClientInitializationError: \nInvalid `prisma.user.findMany()` invocation:\n\n\nerror: Environment variable not found: DATABASE_URL.\n  -->  schema.prisma:10\n   | \n 9 |   provider = \"postgresql\"\n10 |   url      = env(\"DATABASE_URL\")\n   | \n\nValidation Error Count: 1\n    at load (/app/src/users.js:4:9)\n    at main (/app/src/index.js:9:3)",
			[]string{"1 PrismaClientInitializationError|~Environment variable not found|load"}},
		{"Python, one after the other without an empty line", "Traceback (most recent call last):\n  File \"/app/a.py\", line 3, in read\n    x()\nKeyError: 'a'\nDuring handling of the above exception, another exception occurred:\nTraceback (most recent call last):\n  File \"/app/a.py\", line 9, in main\n    read()\nRuntimeError: no settings",
			[]string{"1 KeyError|'a'|read"}},
		{"loguru", "2026-12-20 14:05:00.123 | ERROR    | __main__:<module>:12 - it failed\nTraceback (most recent call last):\n\n  File \"/app/a.py\", line 14, in <module>\n    main()\n    \u2514 <function main at 0x7f>\n\n> File \"/app/a.py\", line 9, in main\n    1 / 0\n\nZeroDivisionError: division by zero",
			[]string{"1 ZeroDivisionError|division by zero|main"}},
		{"Rails", "F, [2026-12-20T14:05:00.123456 #1] FATAL -- : [3f2a] ActiveRecord::RecordNotFound (Couldn't find Order with 'id'=7):\napp/controllers/orders_controller.rb:12:in 'OrdersController#show'\napp/middleware/tenant.rb:7:in 'Tenant#call'",
			[]string{"1 ActiveRecord::RecordNotFound|~Couldn't find Order|OrdersController#show"}},
		{"Rails, with the id of the request", "F, [2026-12-20T14:05:00.123456 #1] FATAL -- : [3f2a]   \n[3f2a] KeyError (key not found: :total):\n[3f2a]   \n[3f2a] app/models/order.rb:12:in 'Order#total'\n" +
			"F, [2026-12-20T14:05:01.123456 #1] FATAL -- : [9b11]   \n[9b11] KeyError (key not found: :total):\n[9b11]   \n[9b11] app/models/order.rb:12:in 'Order#total'",
			[]string{"2 KeyError|key not found: :total|Order#total"}},
		{"Laravel", "[2026-12-20 14:05:00] production.ERROR: no such order {\"exception\":\"[object] (App\\\\Exceptions\\\\OrderException(code: 0): no such order at /app/app/Orders.php:12)\n[stacktrace]\n#0 /app/app/Http/Controller.php(30): App\\\\Orders->find(7)\n#1 {main}\n\"} ",
			[]string{`1 App\Exceptions\OrderException|no such order|`}},
		{"structlog", "2026-12-20 14:05:00 [error    ] order failed                   order=7", []string{"1 |~order failed|"}},
		{"zap", `{"level":"error","ts":1766239500.1,"caller":"shop/main.go:12","msg":"could not charge","error":"card declined","stacktrace":"main.charge\n\t/app/main.go:12\nmain.main\n\t/app/main.go:20\nruntime.main\n\t/usr/local/go/src/runtime/proc.go:271"}`,
			[]string{"1 |could not charge: card declined|main.charge"}},
		{"debug.Stack in a field", `{"level":"error","msg":"recovered","stack":"goroutine 7 [running]:\nmain.handle(0xc0001)\n\t/app/main.go:12 +0x2a\nmain.main()\n\t/app/main.go:20 +0x1d"}`, []string{"1 |recovered|main.handle"}},
		{".NET, console JSON", `{"EventId":0,"LogLevel":"Error","Category":"Shop","Message":"charge failed","Exception":"System.InvalidOperationException: pool is closed\n   at Shop.Pay.Charge(Int32 id) in /app/Pay.cs:line 12\n   at Shop.Program.Main() in /app/Program.cs:line 4"}`,
			[]string{"1 System.InvalidOperationException|pool is closed|Shop.Pay.Charge"}},
		{"Serilog", `{"@t":"2026-12-20T14:05:00Z","@mt":"charge failed","@l":"Error","@x":"System.InvalidOperationException: pool is closed\n   at Shop.Pay.Charge(Int32 id) in /app/Pay.cs:line 12"}`, []string{"1 System.InvalidOperationException|pool is closed|Shop.Pay.Charge"}},
		{"npm about the exit of the app", js[0] + "\n" + js[1] + "\nnpm ERR! code ELIFECYCLE\nnpm ERR! errno 1", []string{"1 TypeError|Cannot read properties of undefined (reading 'name')|findUser"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h.svc = "svc_" + c.name
			for _, l := range strings.Split(c.text, "\n") {
				level := "error"
				if strings.HasPrefix(l, "WARN") {
					level = "warn"
				}
				h.line(Line{Replica: "r1", Text: l, Level: level})
			}
			l := h.list(Filter{Service: h.svc})
			if len(l) != len(c.want) {
				t.Fatalf("%d issues: %s", len(l), dump(l))
			}
			for _, w := range c.want {
				n, rest, _ := strings.Cut(w, " ")
				p := strings.Split(rest, "|")
				ok := false
				for _, i := range l {
					msg, part := strings.CutPrefix(p[1], "~")
					ok = ok || fmt.Sprint(i.Count) == n && i.Type == p[0] && (i.Message == msg || part && strings.Contains(i.Message, msg)) && (p[2] == "" || i.Function == p[2])
				}
				if !ok {
					t.Errorf("no %q in %s", w, dump(l))
				}
			}
			for _, i := range l { // the page reads the kept text again
				if tr := Parse(h.events(i.ID)[0].Text); i.Function != "" && (len(tr.cause().Frames) == 0 || tr.cause().Type != i.Type) {
					t.Errorf("the text that is kept reads as something else: %s", dump(tr))
				}
			}
		})
	}
}

// Errors as frameworks, drivers and loggers print them: partly real output, partly written after their sources.
func TestFormats(t *testing.T) {
	t.Parallel()
	want := map[string][]string{
		"aggregate":           {"1 AggregateError||internalConnectMultiple"},
		"aggregate2":          {"1 AggregateError||internalConnectMultiple"},
		"anyhow":              {"1 Error|could not load the configuration: No such file or directory …|"},
		"anyhow2":             {"1 Error|could not load the configuration: could not read /etc/shop.t…|"},
		"celery":              {"1 ValueError|no price|charge"},
		"django":              {"1 psycopg.errors.UndefinedTable|relation \"shop_order\" does not exist|order"},
		"dotnet_ef":           {"1 Npgsql.PostgresException|23505: duplicate key value violates unique constraint \"PK_Or…|Shop.Orders.SaveAsync"},
		"dotnet_fail":         {"1 Microsoft.Data.SqlClient.SqlException|Invalid object name 'Orders'.|Shop.Orders.Load"},
		"dotnet_inner":        {"1 System.Net.Sockets.SocketException|Connection refused|Shop.Bank.Charge"},
		"dotnet_pg":           {"1 Npgsql.PostgresException|42P01: relation \"orders\" does not exist|Shop.Orders.Load"},
		"dotnet_socket":       {"1 System.Net.Sockets.SocketException|Connection refused|Shop.Cache.Open"},
		"excgroup":            {"1 ValueError|order 1 has no price|charge"},
		"java_caused_other":   {"1 |com.shop.PaymentDeclined: card declined|com.shop.Bank.pay"},
		"java_jackson_a":      {"1 com.fasterxml.jackson.databind.exc.UnrecognizedPropertyException|Unrecognized field \"colour\" (class com.shop.Order), not mark…|com.shop.OrderListener.read"},
		"java_jackson_b":      {"1 com.fasterxml.jackson.databind.exc.UnrecognizedPropertyException|Unrecognized field \"colour\" (class com.shop.Order), not mark…|com.shop.OrderListener.read"},
		"java_jackson_c":      {"1 com.fasterxml.jackson.core.JsonParseException|Unexpected character ('x' (code 120)): was expecting double-…|com.shop.OrderListener.read"},
		"java_jackson_d":      {"1 com.fasterxml.jackson.core.JsonParseException|Unexpected character ('x' (code 120)): was expecting double-…|com.shop.OrderListener.read"},
		"java_mybatis":        {"1 org.postgresql.util.PSQLException|ERROR: relation \"orders\" does not exist|com.shop.Orders.find"},
		"java_println":        {"1 java.lang.ArithmeticException|/ by zero|com.shop.Cart.total"},
		"java_sql_a":          {"1 org.postgresql.util.PSQLException|ERROR: relation \"orders\" does not exist|com.shop.Orders.list"},
		"java_sql_a1":         {"1 org.postgresql.util.PSQLException|ERROR: relation \"orders\" does not exist|com.shop.Orders.list"},
		"java_sql_b":          {"1 org.postgresql.util.PSQLException|ERROR: value too long for type character varying(20)|com.shop.Customers.rename"},
		"java_sql_b1":         {"1 org.postgresql.util.PSQLException|ERROR: value too long for type character varying(20)|com.shop.Customers.rename"},
		"laravel_json":        {"1 |could not charge order 7|"},
		"loguru_json":         {"1 ZeroDivisionError|division by zero|main"},
		"multiline":           {"1 psycopg2.OperationalError|connection to server at \"db\" (10.0.0.2), port 5432 failed: C…|connect"},
		"multiline2":          {"1 psycopg2.errors.UndefinedTable|relation \"orders\" does not exist|run"},
		"nest":                {"1 TypeError|Cannot read properties of undefined (reading 'total')|OrdersService.find"},
		"nextjs":              {"1 TypeError|Cannot read properties of undefined (reading 'total')|loadOrder"},
		"pg_server":           {"1 |duplicate key value violates unique constraint \"orders_pkey\"|"},
		"phoenix_request":     {"1 |the bank did not answer|"},
		"php_fpm":             {"1 Error|Call to a member function total() on null|"},
		"pino_pretty":         {"1 TypeError|Cannot read properties of undefined (reading 'total')|loadOrder"},
		"py_sql_a":            {"1 sqlite3.OperationalError|no such table: orders|list_orders"},
		"py_sql_b":            {"1 sqlite3.OperationalError|database is locked|save_customer"},
		"rails_errno_f":       {"1 Errno::ECONNREFUSED|Connection refused - connect(2) for \"10.0.0.2\" port 443|Bank#charge"},
		"rails_errno_plain":   {"1 Errno::ECONNREFUSED|Connection refused - connect(2) for \"10.0.0.2\" port 443|Bank#charge"},
		"rails_template_72":   {"1 ActionView::Template::Error|undefined method 'name' for nil|OrdersController#show"},
		"rails_template_main": {"1 NoMethodError|undefined method 'name' for nil|_app_views_orders_show_html_erb"},
		"rails_unique_f":      {"1 ActiveRecord::RecordNotUnique|PG::UniqueViolation: ERROR:  duplicate key value violates un…|UsersController#create"},
		"rejection":           {"2 TypeError|x is not a function|loadOrder"},
		"rust_first":          {"1 panic|index out of bounds: the len is 3 but the index is 7|"},
		"rust_second":         {"1 panic|called `Option::unwrap()` on a `None` value|"},
		"rust_third":          {"1 panic|the queue is gone|"},
		"rust_tracing_a":      {"1 |could not charge order 7: card declined|"},
		"rust_tracing_b":      {"1 |the queue is gone: broken pipe|"},
		"sequelize":           {"1 DatabaseError|relation \"users\" does not exist|findAll"},
		"spring_fail_start":   {"1 |1 --- [shop] [           main] o.s.b.d.LoggingFailureAnalysi…|"},
		"spring_servlet":      {"1 org.postgresql.util.PSQLException|ERROR: duplicate key value violates unique constraint \"custo…|com.shop.Customers.register"},
		"symfony_json":        {"1 |Uncaught PHP Exception RuntimeException: \"no price\" at Order…|"},
		"then":                {"1 Error|connect ECONNREFUSED 127.0.0.1:1|TCPConnectWrap.afterConnect [as oncomplete]", "1 Error|could not start the shop|start"},
		"twolines":            {"1 TypeError|Cannot read properties of undefined (reading 'total')|loadOrder"},
		"twolines2":           {"1 TypeError|Cannot read properties of undefined (reading 'total')|loadOrder"},
		"typeorm":             {"1 QueryFailedError|relation \"orders\" does not exist|find"},
		"uncaught":            {"1 TypeError|Cannot read properties of undefined (reading 'total')|loadOrder"},
		"uvicorn":             {"1 KeyError|'7'|order"},
	}
	h := newHarness(t, nil)
	files, _ := filepath.Glob("testdata/formats/*.log")
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".log")
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		h.svc = "svc_" + name
		for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			x := Line{Replica: "r1", Text: l}
			if strings.HasPrefix(name, "ordinary") {
				x.Level, x.Stream = "info", "stdout"
			}
			h.line(x)
		}
		var got []string
		for _, i := range h.list(Filter{Service: h.svc}) {
			msg, _, _ := strings.Cut(i.Message, "\n")
			got = append(got, fmt.Sprintf("%d %s|%s|%s", i.Count, i.Type, cut(msg, 60), i.Function))
			if tr := Parse(h.events(i.ID)[0].Text); i.Function != "" && len(tr.cause().Frames) == 0 && len(tr.origin().Frames) == 0 {
				t.Errorf("%s: the text that is kept reads as something else: %s", name, dump(tr))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want[name]) {
			t.Errorf("%q: %#v,", name, got)
		}
	}
}

// Errors that differ stay apart, and the same one with other data does not.
func TestFormatsAreToldApart(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	for _, c := range []struct {
		issues int
		names  []string
	}{
		{2, []string{"java_sql_a", "java_sql_b"}}, {2, []string{"py_sql_a", "py_sql_b"}}, {3, []string{"rust_first", "rust_second", "rust_third"}},
		{2, []string{"rust_tracing_a", "rust_tracing_b"}}, {2, []string{"rails_errno_f", "rails_unique_f"}}, {1, []string{"java_jackson_a", "java_jackson_b"}}, {2, []string{"anyhow", "anyhow2"}},
		{1, []string{"rails_errno_f", "rails_errno_plain"}},
	} {
		h.svc = "svc_" + c.names[0] + c.names[1]
		for _, n := range c.names {
			b, err := os.ReadFile("testdata/formats/" + n + ".log")
			if err != nil {
				t.Fatal(err)
			}
			h.print("", string(b))
			h.pass(6 * time.Second)
		}
		if l := h.list(Filter{Service: h.svc}); len(l) != c.issues {
			t.Errorf("%v: %d issues, want %d: %s", c.names, len(l), c.issues, dump(l))
		}
	}
}

// A message of very many lines is cheap, whoever wrote it.
func TestEndlessMessageIsCheap(t *testing.T) {
	t.Parallel()
	many := strings.Repeat("a\n", 60_000)
	for name, text := range map[string]string{
		"header": "Error: x\n" + many, "python": "Traceback (most recent call last):\n  File \"a.py\", line 1, in f\nValueError: x\n" + many,
		"python, source": "Traceback (most recent call last):\n  File \"a.py\", line 1, in f\n" + strings.ReplaceAll(many, "a", "  a"),
		"go":             many + "goroutine 1 [running]:\nmain.main()\n\t/app/main.go:1 +0x1", "go panic": "panic: x\n" + many + "goroutine 1 [running]:\nmain.main()\n\t/app/main.go:1 +0x1",
		"rust": "thread 'a' panicked at a.rs:1:1:\n" + many, "rails": "KeyError (x):\n" + many, "rails, open": "KeyError (x\n" + many,
	} {
		n := 0
		for _, e := range Parse(text).Exceptions {
			n += len(e.Message)
			for _, f := range e.Frames {
				n += len(f.Text)
			}
		}
		if n > 3*headMax { // what grows line by line is copied line by line
			t.Errorf("%s: %d bytes", name, n)
		}
	}
}

// One goroutine reads for every project: a stack that comes whole is no larger
// than one that comes line by line, and a name in it is cut.
func TestHugeRecordIsCheap(t *testing.T) { // not parallel: it counts what is allocated
	h := newHarness(t, nil)
	stack := "Error: x\n    at f (/app/" + strings.Repeat("a1b2c3d4-", 28<<10) + ".js:1:1)" // each part looks like the hash of a build
	b, _ := json.Marshal(map[string]any{"level": "error", "msg": strings.Repeat("x", 100<<10), "stack": stack})
	var was, is runtime.MemStats
	runtime.ReadMemStats(&was)
	h.line(Line{Text: string(b)})
	h.s.Exception(Line{Resource: svc, Stream: "otlp"}, "E", "x", stack)
	h.pass(6 * time.Second)
	runtime.ReadMemStats(&is)
	if n := (is.TotalAlloc - was.TotalAlloc) >> 20; n > 100 {
		t.Fatalf("two records of 256 KiB took %d MiB to read", n)
	}
	if l := h.list(Filter{}); len(l) != 2 {
		t.Fatal(dump(l))
	}
}

// Read before it is redacted, a secret over several lines would lose its line ends and be no match any more.
func TestSecretOverSeveralLines(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.s.o.Redact = func(_, s string) string { return strings.ReplaceAll(s, "{\n  \"key\": \"hunter2\"\n}", "***") }
	stack := "ConfigError: bad account {\n  \"key\": \"hunter2\"\n}\n    at load (/app/a.js:1:1)"
	h.s.Exception(Line{Resource: svc, Stream: "otlp"}, "ConfigError", "bad account {\n  \"key\": \"hunter2\"\n}", stack)
	b, _ := json.Marshal(map[string]any{"level": "error", "msg": "start failed", "stack": strings.Replace(stack, "ConfigError", "StartError", 1)})
	h.line(Line{Text: string(b)})
	h.print("", strings.Replace(stack, "ConfigError", "OtherError", 1))
	h.s.Exception(Line{Resource: svc, Stream: "otlp"}, "LongError", strings.Repeat("x", 9<<10), "")
	l := h.list(Filter{})
	all := dump(l)
	for _, i := range l {
		all += dump(h.events(i.ID))
	}
	if len(l) != 4 || strings.Contains(all, "hunter2") || !strings.Contains(all, "xxxx") {
		t.Fatal(len(l), all)
	}
}

// Without a log store the collector reads a container's whole output again after a restart.
func TestRestartCountsNothingTwice(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	d := h.deploy("dep_1")
	at := h.clock
	printAll := func(errors int) {
		for i := range errors {
			for _, l := range strings.Split(jsTrace, "\n") {
				h.line(Line{Deployment: d, Replica: "r1", Text: l, TimeMs: at.Add(time.Duration(i) * time.Second).UnixMilli()})
			}
		}
	}
	printAll(3)
	h.clock = at.Add(5 * time.Second)
	h.pass(6 * time.Second)
	h.clock = at.Add(time.Minute)
	h.start()
	printAll(5) // the three, and two from while the server was away
	h.line(Line{Deployment: d, Replica: "r2", Text: "ERROR of a replica nobody read", TimeMs: at.UnixMilli()})
	l := h.list(Filter{})
	if len(l) != 2 || l[0].Count+l[1].Count != 6 {
		t.Fatal(dump(l))
	}
}

// JSON is read as JSON, also when a first line still waits for its frames.
func TestLongJSONAfterAFirstLine(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	b, _ := json.Marshal(map[string]any{"level": "error", "msg": "order failed", "body": strings.Repeat("x", 20<<10), "stack": "TypeError: big\n    at f (/app/a.js:1:1)"})
	h.print("", "ValueError: something small\n"+string(b))
	for _, i := range h.list(Filter{}) {
		if i.Type == "TypeError" && i.Function == "f" {
			return
		}
	}
	t.Fatal("not found")
}

// Two Python processes on one stream: nothing is better than a trace that never was.
func TestInterleavedPython(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", "Traceback (most recent call last):\nTraceback (most recent call last):\n  File \"/app/a.py\", line 3, in a\n  File \"/app/b.py\", line 4, in b\n    a()\n    b()\nKeyError: 'a'\nValueError: b")
	for _, i := range h.list(Filter{}) {
		if i.File != "" {
			t.Errorf("a mixed trace became an issue: %s", dump(i))
		}
	}
}

func TestQueueDropsTheOldest(t *testing.T) {
	t.Parallel()
	q := &queue{maxLines: 1000, maxBytes: 1 << 20, wake: make(chan struct{}, 1)}
	next := 0
	push := func(n int) {
		for range n {
			q.push(Line{Resource: svc, Text: "x", Seq: uint64(next)})
			next++
		}
	}
	read := func(used [][]Line, want int, lost uint64) [][]Line {
		t.Helper()
		chunks, dropped := q.take(used)
		n, seq := 0, next-want
		for _, c := range chunks {
			for _, l := range c {
				if l.Seq != uint64(seq) {
					t.Fatalf("line %d, want %d", l.Seq, seq)
				}
				seq++
				n++
			}
		}
		if n != want || dropped[svc] != lost || q.n != 0 || q.bytes != 0 {
			t.Fatal(n, dropped, q.n, q.bytes)
		}
		out := [][]Line{}
		for _, c := range chunks {
			if clear(c); cap(c) == chunk {
				out = append(out, c[:0])
			}
		}
		return out
	}
	push(700)
	used := read(nil, 700, 0)
	push(1700)
	used = read(used, 1000, 700)
	push(900)
	q.limit(100, 1<<20) // lowered while lines wait
	push(1)
	used = read(used, 100, 801)
	push(1)
	read(used, 1, 0)
	// One line larger than all of the room is still read.
	q.push(Line{Resource: svc, Text: strings.Repeat("x", 2<<20)})
	if q.n != 1 {
		t.Fatal(q.n)
	}
}

// Text that finds a mistake in the reader costs its line, not the server.
func TestReaderSurvivesAPanic(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.s.j.emit = func(found) { panic("a mistake") }
	h.print("", jsTrace+"\nnext")
	h.s.step(context.Background())
	h.print("", jsTrace)
	if i := h.one(); i.Count != 1 {
		t.Fatal(dump(i))
	}
}

func TestDamagedFileStartsAnew(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", jsTrace)
	h.one()
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	n := 0
	if err := filepath.WalkDir(h.dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".db") {
			n++
			return os.WriteFile(p, []byte(strings.Repeat("no database ", 1000)), 0o600)
		}
		return err
	}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	h.db = projdb.New(projdb.Options{Dir: h.dir, Config: h.cfg})
	t.Cleanup(func() { _ = h.db.Close() })
	h.start()
	for range 3 { // the first one may meet the damage
		h.print("", jsTrace)
		h.pass(6 * time.Second)
	}
	if i := h.one(); i.Count < 1 || h.s.ProblemOf(proj) != nil {
		t.Fatal(dump(i), h.s.ProblemOf(proj))
	}
}

func TestDeletedEnvironment(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.print("", jsTrace)
	i := h.one()
	ctx := context.Background()
	if err := h.s.Split(ctx, proj, i.ID); err != nil {
		t.Fatal(err)
	}
	h.print("", jsTrace) // still in memory
	h.gone[svc] = true
	if err := h.s.DeleteEnvironment(ctx, proj, env); err != nil {
		t.Fatal(err)
	}
	if l := h.list(Filter{}); len(l) != 0 {
		t.Fatal(dump(l))
	}
	n := -1
	if err := h.db.Read(ctx, proj, File, func(q projdb.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM prints`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

// Traces of different depth merged, then told apart again: the short one has no deeper frame.
// A driver's error that a library wrapped: its own frames are all of libraries, and the
// app's are those of the error around it. "These are different" looks at the latter.
func TestSplitErrorWithALibraryCause(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	ctx := context.Background()
	failed := func(cause string) string {
		return "Error: the query failed\n    at query (/app/src/db.js:3:5) {\n  [cause]: Error: " + cause + `
      at Socket.connect (node:net:1:1)
      at Pool.open (/app/node_modules/pg/pool.js:5:1)
      at Pool.get (/app/node_modules/pg/pool.js:9:1)
      at Client.run (/app/node_modules/pg/client.js:2:1)
}`
	}
	refused, unknown := failed("connect refused by db"), failed("no such host")
	h.print("", refused)
	h.print("", unknown)
	i := h.one()
	if err := h.s.Split(ctx, proj, i.ID); err != nil {
		t.Fatal(err)
	}
	h.print("", refused)
	h.print("", unknown)
	if l := h.list(Filter{}); len(l) != 2 || l[0].Count+l[1].Count != 4 {
		t.Fatal(dump(l))
	}
	if err := h.s.Split(ctx, proj, i.ID); !errors.Is(err, ErrSplit) {
		t.Fatal("nothing is left to tell them apart by:", err)
	}
}

func TestSplitTracesOfDifferentDepth(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	ctx := context.Background()
	deep := "TypeError: x"
	for i := range 9 {
		deep += fmt.Sprintf("\n    at f%c (/app/a.js:1:1)", 'a'+i)
	}
	short := "TypeError: x\n    at other (/app/b.js:1:1)"
	h.print("", short)
	a := h.one()
	h.print("", deep)
	var b *Issue
	for _, i := range h.list(Filter{}) {
		if i.ID != a.ID {
			b = i
		}
	}
	if b == nil {
		t.Fatal("one issue")
	}
	h.change(b.ID, Change{Status: Resolved})
	if err := h.s.Merge(ctx, proj, b.ID, []string{a.ID, a.ID}); err != nil {
		t.Fatal(err)
	}
	if i := h.one(); i.Count != 2 || i.Status != Open {
		t.Fatal("open and resolved are open together:", dump(i))
	}
	if err := h.s.Split(ctx, proj, b.ID); err != nil {
		t.Fatal(err)
	}
	h.print("", short)
	h.print("", deep)
	h.print("", short)
	if l := h.list(Filter{}); len(l) != 2 || l[0].Count+l[1].Count != 5 || l[0].Count != 2 && l[0].Count != 3 {
		t.Fatal(dump(l))
	}
	if p := h.s.ProblemOf(proj); p != nil {
		t.Fatal(p)
	}
}

// ---- cost ----

var usual = []string{
	`GET /api/orders/8123 200 12ms`,
	`{"level":"info","time":1766239500123,"pid":7,"hostname":"web-1","msg":"request completed","req":{"method":"GET","url":"/api/orders"},"responseTime":12}`,
	`2026-12-20 14:05:00.123  INFO 1 --- [nio-8080-exec-1] c.shop.OrderController : loaded 14 orders`,
	`10.0.0.7 - - [20/Dec/2026:14:05:00 +0000] "GET /orders HTTP/1.1" 200 512 "-" "Mozilla/5.0 (X11; Linux x86_64)"`,
}

// BenchmarkOffer is what the log path itself pays for a line.
func BenchmarkOffer(b *testing.B) {
	s := New(Options{Config: config.NewResolver(config.NewMemStore(), nil)})
	l := Line{Resource: svc, Deployment: "dep_1", Replica: "r1", Stream: "stdout", Level: "info", Text: usual[0]}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		s.Offer(l)
		if i%10_000 == 0 {
			s.used, _ = s.q.take(s.used)
			for k := range s.used { // as drain leaves them
				clear(s.used[k])
				s.used[k] = s.used[k][:0]
			}
		}
	}
}

func BenchmarkOfferOff(b *testing.B) {
	c := config.NewResolver(config.NewMemStore(), nil)
	_ = c.Set(config.Ref{Scope: config.ScopeInstance}, "issues.enabled", false, "test")
	s := New(Options{Config: c})
	l := Line{Resource: svc, Stream: "stdout", Level: "info", Text: usual[0]}
	b.ReportAllocs()
	for b.Loop() {
		s.Offer(l)
	}
}

// BenchmarkLine is what the reading goroutine needs for a line without an error: under a microsecond.
func BenchmarkLine(b *testing.B) {
	j := newJoiner(time.Now, func(found) { b.Fatal("found an error") })
	j.lim = limits{wait: time.Second, lines: 500, bytes: 64 << 10, message: 10, levels: map[string]bool{"error": true, "fatal": true}, open: 1 << 20}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		j.add(Line{Resource: svc, Stream: "stdout", Level: "info", Text: usual[i%len(usual)]})
	}
}

// BenchmarkTrace is a whole trace of ten lines, from the first line to its fingerprint.
func BenchmarkTrace(b *testing.B) {
	lines := strings.Split(jsTrace+"\nnext", "\n")
	j := newJoiner(time.Now, func(f found) {
		tr := Parse(f.text)
		marker{}.mark(tr)
		fingerprint(tr, 5)
	})
	j.lim = limits{wait: time.Second, lines: 500, bytes: 64 << 10, message: 10, open: 1 << 20}
	b.ReportAllocs()
	for b.Loop() {
		for _, l := range lines {
			j.add(Line{Resource: svc, Stream: "stderr", Level: "error", Text: l})
		}
	}
}
