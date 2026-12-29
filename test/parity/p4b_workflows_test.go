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
const signup = workflow("signup", { on: { event: "user.created" } }, async ({ event, step }) => {
  const user = await step.run("create user", () => ({ id: "u1", mail: event.data.mail }));
  const reply = await step.waitForEvent("reply", { event: "mail.replied", match: user.id });
  const sent = await Promise.all(["mail", "sms"].map((by) => step.run(by, () => by + " to " + user.mail)));
  return { sent, text: reply.data.text };
});
Bun.serve({ hostname: %q, port: %d, routes: {
  [PATH]: serve([signup]),
  "/signup": async () => Response.json(await start(signup, { mail: "ada@example.com" }, { key: "ada" })),
}, fetch: () => new Response("shop") });
`

func TestWorkflowInBun(t *testing.T) {
	c := item(t, "workflows.run")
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
	const host = "127.89.0.2" // the first container of the first network
	useNetwork(t, c, "127.89.0.0/16")

	p := newProject(t, c)
	c.ok(t, "PUT", "/v1/config/project/dataapi.public_url?id="+p.ID, map[string]any{"value": c.base}, nil) // where the app finds Kild
	id := p.service(t, "shop", map[string]any{"workflows": true}, map[string]string{"PORT": strconv.Itoa(port)})
	p.deployOne(t, id)
	var env struct{ Stdout string }
	c.ok(t, "POST", "/v1/resources/"+id+"/exec", map[string]any{"command": "env"}, &env)
	file := filepath.Join(t.TempDir(), "app.ts")
	if err := os.WriteFile(file, fmt.Appendf(nil, workflowApp, filepath.ToSlash(filepath.Join(root, "sdk/workflows/ts/src/index.ts")), host, port), 0o600); err != nil {
		t.Fatal(err)
	}
	app := "http://" + host + ":" + strconv.Itoa(port)
	up := func() (stop func()) {
		t.Helper()
		cmd := exec.Command(bun, file)
		cmd.Env = append(os.Environ(), strings.Split(strings.ReplaceAll(strings.TrimSpace(env.Stdout), "\r", ""), "\n")...)
		cmd.Env = append(cmd.Env, "PATH="+os.Getenv("PATH"))
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop = func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
		t.Cleanup(stop)
		eventually(t, func() string { return "the app does not listen on " + app }, func() bool {
			res, err := http.Get(app)
			if err == nil {
				_ = res.Body.Close()
			}
			return err == nil
		})
		return stop
	}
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
