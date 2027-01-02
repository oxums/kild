package parity

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// P4b workflows (docs/36, D380) from end to end: an app with @kild/workflows runs in Bun, and Kild asks
// it over HTTP. Nothing runs in a fake container, so for this test the network hands out loopback
// addresses, and the app listens where the container would. What happens when one of them dies at any
// other moment is tested in core/workflows.

const workflowApp = `
import { PATH, serve, start, workflow } from %q;
const [, , hostname] = process.argv;
const signup = workflow("signup", { on: { event: "user.created" } }, async ({ event, step }) => {
  const user = await step.run("create user", () => ({ id: "u1", mail: event.data.mail }));
  const reply = await step.waitForEvent("reply", { event: "mail.replied", match: user.id });
  const sent = await Promise.all(["mail", "sms"].map((by) => step.run(by, () => by + " to " + user.mail)));
  return { sent, text: reply.data.text };
});
Bun.serve({ hostname, port: process.env.PORT, routes: {
  [PATH]: serve([signup]),
  "/signup": async () => Response.json(await start(signup, { mail: "ada@example.com" }, { key: "ada" })),
}, fetch: () => new Response("shop") });
`

// Where in its network the first container of an app is, and one that starts beside it.
const firstHost, secondHost = ".2", ".3"

// bunApp is a deployed service of a new project, and its app, which runs in Bun.
type bunApp struct {
	project
	id, bun, file, net string
	port               int
}

// newBunApp deploys it into net, like 127.89.0. Each test has one of its own: the network of a deleted project is free only later.
func newBunApp(t *testing.T, c *client, net, code string) *bunApp {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil || runtime.GOOS == "darwin" {
		t.Skip("needs bun (mise install) for the app, and a system where all of 127.0.0.0/8 is this machine")
	}
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	useNetwork(t, c, net+".0/16")
	a := &bunApp{project: newProject(t, c), bun: bun, file: filepath.Join(t.TempDir(), "app.ts"), net: net, port: port}
	if err := os.WriteFile(a.file, fmt.Appendf(nil, code, filepath.ToSlash(filepath.Join(root, "sdk/workflows/ts/src/index.ts"))), 0o600); err != nil {
		t.Fatal(err)
	}
	c.ok(t, "PUT", "/v1/config/project/dataapi.public_url?id="+a.ID, map[string]any{"value": c.base}, nil) // where the app finds Kild
	a.id = a.service(t, "shop", map[string]any{"workflows": true}, map[string]string{"PORT": strconv.Itoa(port)})
	a.deployOne(t, a.id)
	return a
}

func (a *bunApp) url(host string) string {
	return "http://" + a.net + host + ":" + strconv.Itoa(a.port)
}

// env are the variables of the deployment that serves.
func (a *bunApp) env(t *testing.T) []string {
	t.Helper()
	var env struct{ Stdout string }
	a.c.ok(t, "POST", "/v1/resources/"+a.id+"/exec", map[string]any{"command": "env"}, &env)
	return strings.Split(strings.ReplaceAll(strings.TrimSpace(env.Stdout), "\r", ""), "\n")
}

// run starts the app where its container would listen.
func (a *bunApp) run(t *testing.T, host string, env []string, args ...string) (stop func()) {
	t.Helper()
	cmd := exec.Command(a.bun, append([]string{a.file, a.net + host}, args...)...)
	cmd.Env = append(append(os.Environ(), env...), "PATH="+os.Getenv("PATH"))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	t.Cleanup(stop)
	eventually(t, func() string { return "the app does not listen on " + a.url(host) }, func() bool {
		res, err := http.Get(a.url(host))
		if err == nil {
			_ = res.Body.Close()
		}
		return err == nil
	})
	return stop
}

func TestWorkflowInBun(t *testing.T) {
	c := item(t, "workflows.run")
	p := newBunApp(t, c, "127.89.0", workflowApp)
	id, port, app, env := p.id, p.port, p.url(firstHost), p.env(t)
	up := func() func() { t.Helper(); return p.run(t, firstHost, env) }
	down := up()

	var l struct {
		Workflows []struct {
			ServiceName, Name string
			Events            []string
		}
		Apps []struct{ SDK, Problem, Unreachable string }
	}
	eventually(t, func() string { return "Kild does not know the app's workflow: " + toJSON(l) }, func() bool {
		c.ok(t, "POST", "/v1/services/"+id+"/workflows/refresh", nil, &l)
		return len(l.Workflows) == 1
	})
	if w := l.Workflows[0]; w.Name != "signup" || w.ServiceName != "shop" || len(w.Events) != 1 || !strings.HasPrefix(l.Apps[0].SDK, "ts/") {
		t.Fatalf("listed as %s", toJSON(l))
	}
	if res, err := http.Post(app+"/.kild/workflows", "application/json", strings.NewReader("{}")); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("somebody else asks the app: %v, %v", res, err)
	}

	// The app starts its own workflow with the token it was given, twice with one key.
	began := func() (id string, created bool) {
		t.Helper()
		res, err := http.Get(app + "/signup")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		var out struct {
			ID      string
			Created bool
		}
		if err := json.Unmarshal(b, &out); err != nil || out.ID == "" {
			t.Fatalf("the app could not start its workflow: %d %s", res.StatusCode, b)
		}
		return out.ID, out.Created
	}
	run, created := began()
	if again, twice := began(); !created || twice || again != run {
		t.Fatalf("started %s (new: %v), and with the same key %s (new: %v)", run, created, again, twice)
	}
	type runView struct {
		Status, Held string
		Result       json.RawMessage
		Timeline     []struct {
			Name, State string
			Attempt     int
		}
	}
	var r runView
	is := func(what string, ok func() bool) {
		t.Helper()
		eventually(t, func() string { return "the run is not " + what + ": " + toJSON(r) }, func() bool {
			r = runView{}
			c.ok(t, "GET", "/v1/projects/"+p.ID+"/workflows/runs/"+run, nil, &r)
			return ok()
		})
	}
	is("waiting", func() bool { return r.Status == "waiting" })

	// The event comes while the app is gone. The run keeps it, and uses up no try.
	down()
	k := newOpsCLI(t, c)
	if out := k.must(t, 0, "workflows", "send", "mail.replied", "--match", "u1", "--data", `{"text":"hi"}`, "--project", p.ID); !strings.Contains(out, "1 waiting run") {
		t.Fatalf("sent: %s", out)
	}
	is("held", func() bool { return strings.Contains(r.Held, "port "+strconv.Itoa(port)) })
	time.Sleep(time.Second)
	up()
	if out := k.must(t, 0, "workflows", "show", run, "--follow", "--project", p.ID); !strings.Contains(out, "sms to ada@example.com") {
		t.Errorf("the CLI ends with:\n%s", out)
	}
	is("done", func() bool { return r.Status == "done" })
	if want := `{"sent":["mail to ada@example.com","sms to ada@example.com"],"text":"hi"}`; string(r.Result) != want {
		t.Errorf("result %s, want %s", r.Result, want)
	}
	for _, s := range r.Timeline {
		if s.State != "done" || s.Attempt != 0 {
			t.Errorf("step %s is %s with %d failed tries", s.Name, s.State, s.Attempt)
		}
	}
	if len(r.Timeline) != 4 {
		t.Errorf("%d steps: %s", len(r.Timeline), toJSON(r.Timeline))
	}
}

// One workflow written three times. A step with an undo, two branches, an event, and a failure at the end.
var sameWorkflow = []struct{ language, file, code string }{
	{"ts", "app.ts", `
import { NoRetryError, PATH, serve, start, workflow } from %q;
const [, , hostname] = process.argv;
const order = workflow("order", async ({ event, step }) => {
  const { hold } = await step.run("reserve", () => ({ hold: "h" + event.data.n }), { undo: () => {} });
  await Promise.all(["mail", "sms"].map(async (by) => {
    await step.run(by, () => by + " about " + hold);
    await step.sleep("rest", "1s");
  }));
  const paid = await step.waitForEvent("paid", { event: "order.paid", match: hold });
  await step.run("charge", () => { throw new NoRetryError(paid.data.card + " has expired"); });
});
Bun.serve({ hostname, port: process.env.PORT, routes: {
  [PATH]: serve([order]),
  "/order": async () => Response.json(await start(order, { n: 7 }, { key: "ts" })),
}, fetch: () => new Response("shop") });
`},
	{"python", "app.py", `
import asyncio, json, os, socketserver, sys
from wsgiref.simple_server import WSGIServer, make_server
sys.path.insert(0, %q)
from kild_workflows import NoRetryError, serve, start, workflow

@workflow("order")
async def order(ctx):
    step = ctx.step
    hold = (await step.run("reserve", lambda: {"hold": f"h{ctx.event.data['n']}"}, undo=lambda: None))["hold"]

    async def tell(by):
        await step.run(by, lambda: f"{by} about {hold}")
        await step.sleep("rest", "1s")

    await asyncio.gather(tell("mail"), tell("sms"))
    paid = await step.wait_for_event("paid", "order.paid", match=hold)

    def charge():
        raise NoRetryError(paid.data["card"] + " has expired")

    await step.run("charge", charge)

def shop(environ, start_response):
    start_response("200 OK", [("content-type", "application/json")])
    return [json.dumps(start(order, {"n": 7}, key="python") if environ["PATH_INFO"] == "/order" else "shop").encode()]

class Server(socketserver.ThreadingMixIn, WSGIServer):
    daemon_threads = True

make_server(sys.argv[1], int(os.environ["PORT"]), serve([order]).wsgi(shop), Server).serve_forever()
`},
	{"go", "main.go", `package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	workflow "github.com/oxums/kild/sdk/workflows/go"
)

type reserved struct {
	Hold string ` + "`json:\"hold\"`" + `
}

var order = workflow.New("order", func(ctx context.Context, e workflow.Event) (any, error) {
	var in struct{ N json.Number }
	if err := e.Decode(&in); err != nil {
		return nil, err
	}
	r, err := workflow.Run(ctx, "reserve", func(context.Context) (reserved, error) { return reserved{"h" + in.N.String()}, nil },
		workflow.Undo(func(context.Context, workflow.Undoing[reserved]) error { return nil }))
	if err != nil {
		return nil, err
	}
	tell := func(by string) func(context.Context) error {
		return func(ctx context.Context) error {
			if _, err := workflow.Run(ctx, by, func(context.Context) (string, error) { return by + " about " + r.Hold, nil }); err != nil {
				return err
			}
			return workflow.Sleep(ctx, "rest", time.Second)
		}
	}
	if err := workflow.All(ctx, tell("mail"), tell("sms")); err != nil {
		return nil, err
	}
	paid, err := workflow.WaitForEvent(ctx, "paid", "order.paid", workflow.Match(r.Hold))
	if err != nil {
		return nil, err
	}
	var by struct{ Card string }
	if err := paid.Decode(&by); err != nil {
		return nil, err
	}
	return nil, workflow.Do(ctx, "charge", func(context.Context) error { return workflow.NoRetry(errors.New(by.Card + " has expired")) })
})

func main() {
	http.Handle(workflow.Path, workflow.Serve(order))
	http.HandleFunc("/order", func(w http.ResponseWriter, r *http.Request) {
		run, err := workflow.StartRun(r.Context(), "order", map[string]int{"n": 7}, workflow.Key("go"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(run)
	})
	http.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	log.Fatal(http.ListenAndServe(os.Args[2]+":"+os.Getenv("PORT"), nil))
}

const _ = %q
`},
}

// Whoever looks at a run cannot tell in which language it was written, and an app can change its language. The apps take
// turns in one place. What each SDK answers to what Kild may ask is tested with sdk/workflows/conversations.
func TestWorkflowInThreeLanguages(t *testing.T) {
	c := item(t, "workflows.languages")
	p, k := newBunApp(t, c, "127.91.0", sameWorkflow[0].code), newOpsCLI(t, c)
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	env, bun, first := p.env(t), p.bun, ""
	for _, l := range sameWorkflow {
		dir := t.TempDir()
		sdk := filepath.ToSlash(filepath.Join(root, "sdk/workflows", l.language))
		p.file = filepath.Join(dir, l.file)
		write := func(file, text string) {
			t.Helper()
			if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		switch l.language {
		case "ts":
			p.bun = bun
			write(p.file, fmt.Sprintf(l.code, sdk+"/src/index.ts"))
		case "python":
			if p.bun, err = exec.LookPath("python3"); err != nil {
				t.Fatal("needs Python 3.10 or newer as python3: ", err)
			}
			write(p.file, fmt.Sprintf(l.code, sdk))
		case "go":
			p.bun = filepath.Join(dir, "shop")
			write(p.file, fmt.Sprintf(l.code, sdk))
			write(filepath.Join(dir, "go.mod"), "module shop\n\ngo 1.25\n\nrequire github.com/oxums/kild/sdk/workflows/go v0.0.0\n\nreplace github.com/oxums/kild/sdk/workflows/go => "+sdk+"\n")
			build := exec.Command("go", "build", "-o", p.bun, ".")
			build.Dir = dir
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("go build: %v\n%s", err, out)
			}
		}
		stop := p.run(t, firstHost, append(env, "PYTHONDONTWRITEBYTECODE=1"))

		var known struct {
			Workflows []any
			Apps      []struct{ SDK, Problem, Unreachable string }
		}
		eventually(t, func() string { return "Kild does not know the app in " + l.language + ": " + toJSON(known) }, func() bool {
			c.ok(t, "POST", "/v1/services/"+p.id+"/workflows/refresh", nil, &known)
			return len(known.Workflows) == 1 && len(known.Apps) == 1 && strings.HasPrefix(known.Apps[0].SDK, l.language+"/")
		})
		var began struct {
			ID      string
			Created bool
		}
		for _, created := range []bool{true, false} { // twice with one key
			res, err := http.Get(p.url(firstHost) + "/order")
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err := json.Unmarshal(b, &began); err != nil || began.ID == "" || began.Created != created {
				t.Fatalf("the app in %s started its workflow: %d %s", l.language, res.StatusCode, b)
			}
		}
		type failure struct{ Message, Step string }
		var r struct { // what is the same each time: no times, no ids, no stacks
			Status   string
			Error    *failure
			Timeline []struct {
				Position, Attempt, Retries, Undoes int
				Name, Kind, State, Event, Match    string
				Undo                               bool
				Result                             json.RawMessage
				Error                              *failure
			}
		}
		is := func(what string, ok func() bool) {
			t.Helper()
			eventually(t, func() string { return "the run in " + l.language + " is not " + what + ": " + toJSON(r) }, func() bool {
				r.Timeline, r.Error = nil, nil
				c.ok(t, "GET", "/v1/projects/"+p.ID+"/workflows/runs/"+began.ID, nil, &r)
				return ok()
			})
		}
		is("waiting for its event", func() bool { return len(r.Timeline) == 6 })
		k.must(t, 0, "workflows", "send", "order.paid", "--match", "h7", "--data", `{"card":"The card"}`, "--project", p.ID)
		is("undone", func() bool {
			n := len(r.Timeline)
			return r.Status == "failed" && n == 8 && r.Timeline[n-1].State == "done"
		})
		stop()
		var paid map[string]any // the event, which was sent again for this language
		if err := json.Unmarshal(r.Timeline[5].Result, &paid); err != nil || paid["id"] == nil || paid["at"] == nil {
			t.Fatalf("the event in %s: %v %s", l.language, err, r.Timeline[5].Result)
		}
		delete(paid, "id")
		delete(paid, "at")
		r.Timeline[5].Result = json.RawMessage(toJSON(paid))
		if r.Error == nil || *r.Error != (failure{"The card has expired", "charge"}) {
			t.Errorf("in %s it failed with %s", l.language, toJSON(r.Error))
		}
		if first == "" {
			first = toJSON(r)
		} else if got := toJSON(r); got != first {
			t.Errorf("in %s\n got %s\nwant %s", l.language, got, first)
		}
	}
}

const keptApp = `
import { PATH, serve, workflow } from %q;
const [, , hostname, version] = process.argv;
const order = workflow("order", async ({ step }) => {
  const first = await step.run("reserve", () => version);
  await step.waitForEvent("paid", { event: "order.paid" });
  return first + " " + await step.run("ship", () => version);
});
Bun.serve({ hostname, port: process.env.PORT, routes: { [PATH]: serve([order]) }, fetch: () => new Response("shop") });
`

// A new version comes while a run waits. With real containers and real crashes it is test/workflows/crash.ts.
func TestWorkflowKeepsItsVersion(t *testing.T) {
	c := item(t, "workflows.versions")
	p, k := newBunApp(t, c, "127.90.0", keptApp), newOpsCLI(t, c)
	order := func() string { // it waits for its event
		t.Helper()
		var run struct{ ID, Status, Now string }
		c.ok(t, "POST", p.envPath()+"/workflows/runs", map[string]any{"workflow": "order"}, &run)
		eventually(t, func() string { return "the run does not wait: " + toJSON(run) }, func() bool {
			c.ok(t, "GET", "/v1/projects/"+p.ID+"/workflows/runs/"+run.ID, nil, &run)
			return run.Status == "waiting"
		})
		return run.ID
	}
	known := func() {
		t.Helper()
		var l struct{ Workflows []any }
		eventually(t, func() string { return "Kild does not know the app's workflow" }, func() bool {
			c.ok(t, "POST", "/v1/services/"+p.id+"/workflows/refresh", nil, &l)
			return len(l.Workflows) == 1
		})
	}
	p.run(t, firstHost, p.env(t), "one")
	known()
	first := order()

	p.update(t, p.id, map[string]any{"source": map[string]string{"image": "nginx:2"}})
	p.deployOne(t, p.id)
	p.run(t, secondHost, p.env(t), "two")
	known()
	var out string
	eventually(t, func() string { return "the old version is not kept:\n" + out }, func() bool {
		out = k.must(t, 0, "workflows", "--project", p.ID)
		return strings.Contains(out, "OLDER VERSION") && strings.Contains(out, "asleep")
	})
	second := order()
	k.must(t, 0, "workflows", "send", "order.paid", "--project", p.ID)
	for id, want := range map[string]string{first: "one one", second: "two two"} {
		if out := k.must(t, 0, "workflows", "show", id, "--follow", "--project", p.ID); !strings.Contains(out, want) {
			t.Errorf("it should have run in %q:\n%s", want, out)
		}
	}
}

// useNetwork makes the fake network give out addresses of pool until the test ends.
func useNetwork(t *testing.T, c *client, pool string) {
	t.Helper()
	var comps []struct{ ID, Component string }
	c.ok(t, "GET", "/v1/components", nil, &comps)
	for _, x := range comps {
		if x.Component != "net/fake" {
			continue
		}
		path := "/v1/components/" + x.ID
		var d struct {
			Instance struct{ Config map[string]any }
		}
		c.ok(t, "GET", path, nil, &d)
		was := toJSON(d.Instance.Config)
		if d.Instance.Config == nil {
			d.Instance.Config = map[string]any{}
		}
		d.Instance.Config["ipv4Pool"] = pool
		c.ok(t, "PUT", path+"/config", map[string]any{"config": d.Instance.Config}, nil)
		t.Cleanup(func() { _ = c.call("PUT", path+"/config", map[string]any{"config": json.RawMessage(was)}, nil) })
		return
	}
	t.Fatalf("kild dev runs no fake network: %s", toJSON(comps))
}
