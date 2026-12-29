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
