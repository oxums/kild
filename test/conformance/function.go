package conformance

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
)

// The function every scenario deploys. It answers the same on every isolate
// runner and on f/fake: a JSON echo, a scheduled() that logs, and a queue()
// that retries the messages whose body says so.
const fnSource = `const V = "%V%";
export default {
  async fetch(req: Request): Promise<Response> {
    const u = new URL(req.url);
    console.log("hello " + u.pathname);
    return Response.json({ version: V, method: req.method, path: u.pathname, body: await req.text() });
  },
  scheduled() { console.log("scheduled run"); },
  queue(batch: { messages: { body: any; ack(): void; retry(): void }[] }) {
    for (const m of batch.messages) m.body?.retry ? m.retry() : m.ack();
  },
};
`

const fnToken = "conformance-trigger-token"

func functionClient(t *T) functionv1connect.FunctionServiceClient {
	c := t.Conn()
	return functionv1connect.NewFunctionServiceClient(c.HTTPClient, c.BaseURL)
}

func fnManifest(t *T, id, version string) *functionv1.Manifest {
	m := &functionv1.Manifest{
		FunctionId: id, Name: "conformance", Entry: "index.ts", Preset: "node", Version: version, TriggerToken: fnToken,
		Image: "ghcr.io/kild/conformance-hello:1", // process runners that run images; others warn and ignore it
		Files: []*functionv1.File{{Path: "index.ts", Content: []byte(strings.ReplaceAll(fnSource, "%V%", version))}},
		Env:   map[string]string{"GREETING": "hi"},
	}
	if adapt := t.tg.options.FunctionManifest; adapt != nil {
		adapt(m)
	}
	return m
}

// deployFn deploys m, sending its artifact first when the runner asks for it.
func deployFn(t *T, m *functionv1.Manifest) error {
	c := functionClient(t)
	res, err := c.Deploy(t.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: m}))
	if err != nil || !res.Msg.MissingArtifact {
		return err
	}
	up := c.PutArtifact(t.Context())
	// A failed Send only says that the stream ended; CloseAndReceive has the reason.
	_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Artifact{Artifact: m.Artifact}})
	for chunk := range slices.Chunk(t.tg.options.FunctionArtifact, 64<<10) {
		_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: chunk}})
	}
	if _, err := up.CloseAndReceive(); err != nil {
		return fmt.Errorf("PutArtifact: %w", err)
	}
	res, err = c.Deploy(t.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: m}))
	if err == nil && res.Msg.MissingArtifact {
		return errors.New("the runner still misses the artifact it was just sent")
	}
	return err
}

func fnCaps(t *T) *functionv1.Capabilities {
	res, err := functionClient(t).GetCapabilities(t.Context(), connect.NewRequest(&functionv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

// isolateFn deploys the function on an isolate runner and removes it after
// the scenario; it skips process runners and runners missing their runtime.
func isolateFn(t *T, name string) string {
	caps := fnCaps(t)
	if caps.Tier != functionv1.Tier_TIER_ISOLATE {
		t.Skipf("a process-tier runner: the core runs its plan on a container backend, so it invokes nothing itself")
	}
	if !caps.Available {
		t.Skipf("the runner's runtime is not installed here: %s", caps.UnavailableReason)
	}
	id := "conf-" + name + "-" + randID()
	t.Must(deployFn(t, fnManifest(t, id, "1")), "Deploy")
	// The current client, not c: a scenario may have restarted the runner meanwhile.
	t.Cleanup(func() {
		_, _ = functionClient(t).Remove(t.Context(), connect.NewRequest(&functionv1.RemoveRequest{FunctionId: id}))
	})
	return id
}

func invoke(t *T, id string, trig functionv1.Trigger, headers map[string]string, body string) *functionv1.InvokeResponse {
	hr := &functionv1.HttpRequest{Method: "POST", Path: "/hello", Query: "a=1", Body: []byte(body)}
	for k, v := range headers {
		hr.Headers = append(hr.Headers, &functionv1.Header{Name: k, Value: v})
	}
	res, err := functionClient(t).Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{
		FunctionId: id, InvocationId: "inv-" + randID(), Trigger: trig, Request: hr, TimeoutMs: 30_000}))
	t.Must(err, "Invoke")
	return res.Msg
}

type echo struct {
	Version string `json:"version"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Body    string `json:"body"`
}

func wantEcho(t *T, res *functionv1.InvokeResponse, version, body string) {
	if res.Status != 200 {
		t.Fatalf("status %d (%s, error %q), want 200", res.Status, res.Body, res.Error)
	}
	var e echo
	if err := json.Unmarshal(res.Body, &e); err != nil {
		t.Fatalf("body %q is not the function's JSON: %v", res.Body, err)
	}
	if e.Version != version || e.Method != "POST" || e.Path != "/hello" || e.Body != body {
		t.Errorf("echo %+v, want version %s, POST /hello, body %q", e, version, body)
	}
}

func init() {
	Register("function",
		Scenario{Name: "capabilities", Description: "capabilities name the tier, the triggers and, when the runtime is missing, why", Run: func(t *T) {
			caps := fnCaps(t)
			if caps.Tier == functionv1.Tier_TIER_UNSPECIFIED {
				t.Errorf("capabilities have no tier: %v", caps)
			}
			for _, want := range []functionv1.Trigger{functionv1.Trigger_TRIGGER_HTTP, functionv1.Trigger_TRIGGER_SCHEDULE, functionv1.Trigger_TRIGGER_QUEUE} {
				found := false
				for _, tr := range caps.Triggers {
					found = found || tr == want
				}
				if !found {
					t.Errorf("trigger %s missing from %v", want, caps.Triggers)
				}
			}
			if !caps.Available && caps.UnavailableReason == "" {
				t.Errorf("unavailable without a reason: the reason must say how to install the runtime")
			}
		}},
		Scenario{Name: "validate", Description: "Validate rejects an escaping path and a missing id by JSON pointer; Deploy refuses them", Run: func(t *T) {
			c := functionClient(t)
			bad := fnManifest(t, "conf-validate", "1")
			bad.Files = append(bad.Files, &functionv1.File{Path: "../escape.ts", Content: []byte("x")})
			res, err := c.Validate(t.Context(), connect.NewRequest(&functionv1.ValidateRequest{Manifest: bad}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || !strings.HasPrefix(errs[0].Path, fmt.Sprintf("/files/%d/path", len(bad.Files)-1)) {
				t.Errorf("../escape.ts accepted (errors %v)", errs)
			}
			noID := fnManifest(t, "", "1")
			res, err = c.Validate(t.Context(), connect.NewRequest(&functionv1.ValidateRequest{Manifest: noID}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || errs[0].Path != "/functionId" {
				t.Errorf("a manifest with no id accepted (errors %v)", errs)
			}
			good, err := c.Validate(t.Context(), connect.NewRequest(&functionv1.ValidateRequest{Manifest: fnManifest(t, "conf-validate", "1")}))
			t.Must(err, "Validate")
			if errs := good.Msg.Diagnostics.GetErrors(); len(errs) > 0 {
				t.Errorf("the conformance function is refused: %v", errs)
			}
			_, err = c.Deploy(t.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: bad}))
			wantCode(t, err, connect.CodeInvalidArgument, "Deploy ../escape.ts")
		}},
		Scenario{Name: "process-plan", Description: "a process-tier runner answers Deploy with a plan to run, and refuses Invoke", Run: func(t *T) {
			if fnCaps(t).Tier != functionv1.Tier_TIER_PROCESS {
				t.Skipf("an isolate runner: it runs the function itself")
			}
			c := functionClient(t)
			res, err := c.Deploy(t.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: fnManifest(t, "conf-plan", "1")}))
			t.Must(err, "Deploy")
			p := res.Msg.Plan
			if p == nil || (p.Image == "") == (p.DockerfileInline == "") || p.Port == 0 {
				t.Errorf("plan %v: want exactly one of an image and an inline Dockerfile, and a port", p)
			}
			_, err = c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "conf-plan", Request: &functionv1.HttpRequest{Method: "GET", Path: "/"}}))
			wantCode(t, err, connect.CodeFailedPrecondition, "Invoke on a process runner")
		}},
		Scenario{Name: "http", Description: "Deploy → Invoke over HTTP runs fetch() with the method, path and body", Run: func(t *T) {
			id := isolateFn(t, "http")
			wantEcho(t, invoke(t, id, functionv1.Trigger_TRIGGER_HTTP, map[string]string{"content-type": "text/plain"}, "ping"), "1", "ping")
		}},
		Scenario{Name: "schedule", Description: "a schedule trigger with the token runs scheduled() and answers 204", Run: func(t *T) {
			id := isolateFn(t, "schedule")
			res := invoke(t, id, functionv1.Trigger_TRIGGER_SCHEDULE, map[string]string{"x-kild-trigger": "schedule", "x-kild-trigger-token": fnToken},
				`{"cron":"*/5 * * * *","scheduledTime":0}`)
			if res.Status != 204 {
				t.Errorf("scheduled run: status %d (%s), want 204", res.Status, res.Body)
			}
		}},
		Scenario{Name: "queue", Description: "a queue batch runs queue(); the answer lists the messages to retry", Run: func(t *T) {
			id := isolateFn(t, "queue")
			res := invoke(t, id, functionv1.Trigger_TRIGGER_QUEUE, map[string]string{"x-kild-trigger": "queue", "x-kild-trigger-token": fnToken},
				`{"queue":"jobs","messages":[{"id":"m1","body":{"n":1},"attempts":1},{"id":"m2","body":{"retry":true},"attempts":1}]}`)
			var out struct {
				Retry []string `json:"retry"`
			}
			if res.Status != 200 || json.Unmarshal(res.Body, &out) != nil {
				t.Fatalf("queue batch: status %d, body %s", res.Status, res.Body)
			}
			if len(out.Retry) != 1 || out.Retry[0] != "m2" {
				t.Errorf("retry %v, want [m2]", out.Retry)
			}
		}},
		Scenario{Name: "forged-trigger", Description: "a trigger header without the token is plain HTTP: fetch() answers, not scheduled()", Run: func(t *T) {
			id := isolateFn(t, "forged")
			wantEcho(t, invoke(t, id, functionv1.Trigger_TRIGGER_HTTP, map[string]string{"x-kild-trigger": "schedule", "x-kild-trigger-token": "wrong"}, "x"), "1", "x")
			wantEcho(t, invoke(t, id, functionv1.Trigger_TRIGGER_HTTP, map[string]string{"x-kild-trigger": "queue"}, "y"), "1", "y")
		}},
		Scenario{Name: "redeploy", Description: "Deploy of a new version replaces the code; the same version again changes nothing", Run: func(t *T) {
			id := isolateFn(t, "redeploy")
			c := functionClient(t)
			for range 2 {
				t.Must(deployFn(t, fnManifest(t, id, "2")), "Deploy version 2")
			}
			wantEcho(t, invoke(t, id, functionv1.Trigger_TRIGGER_HTTP, nil, "v"), "2", "v")
			l, err := c.List(t.Context(), connect.NewRequest(&functionv1.ListRequest{}))
			t.Must(err, "List")
			n := 0
			for _, d := range l.Msg.Deployments {
				if d.FunctionId == id {
					n++
					if d.Version != "2" {
						t.Errorf("List shows version %s, want 2", d.Version)
					}
				}
			}
			if n != 1 {
				t.Errorf("List shows the function %d times, want once", n)
			}
		}},
		Scenario{Name: "logs", Description: "an invocation's output reaches Logs, which pages by sequence", Run: func(t *T) {
			id := isolateFn(t, "logs")
			invoke(t, id, functionv1.Trigger_TRIGGER_HTTP, nil, "")
			c := functionClient(t)
			var next uint64
			t.Eventually(10*time.Second, "the invocation's log line", func() bool {
				res, err := c.Logs(t.Context(), connect.NewRequest(&functionv1.LogsRequest{FunctionId: id}))
				if err != nil {
					return false
				}
				next = res.Msg.NextSeq
				for _, l := range res.Msg.Lines {
					if strings.Contains(l.Text, "/hello") {
						return true
					}
				}
				return false
			})
			res, err := c.Logs(t.Context(), connect.NewRequest(&functionv1.LogsRequest{FunctionId: id, AfterSeq: next}))
			t.Must(err, "Logs after the last line")
			if len(res.Msg.Lines) != 0 {
				t.Errorf("Logs after seq %d returned %d old line(s)", next, len(res.Msg.Lines))
			}
		}},
		Scenario{Name: "remove", Description: "Remove → Invoke is NOT_FOUND and List no longer shows it; Remove again succeeds", Run: func(t *T) {
			id := isolateFn(t, "remove")
			c := functionClient(t)
			for range 2 {
				_, err := c.Remove(t.Context(), connect.NewRequest(&functionv1.RemoveRequest{FunctionId: id}))
				t.Must(err, "Remove")
			}
			_, err := c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: id, Request: &functionv1.HttpRequest{Method: "GET", Path: "/"}}))
			wantCode(t, err, connect.CodeNotFound, "Invoke after Remove")
			l, err := c.List(t.Context(), connect.NewRequest(&functionv1.ListRequest{}))
			t.Must(err, "List")
			for _, d := range l.Msg.Deployments {
				if d.FunctionId == id {
					t.Errorf("List still shows %s after Remove", id)
				}
			}
		}},
		Scenario{Name: "restart", Description: "a deployed function still answers after the runner restarts", Run: func(t *T) {
			id := isolateFn(t, "restart")
			t.Restart()
			t.Eventually(30*time.Second, "the function answers after a restart", func() bool {
				res, err := functionClient(t).Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: id,
					Request: &functionv1.HttpRequest{Method: "POST", Path: "/hello", Body: []byte("r")}, TimeoutMs: 30_000}))
				return err == nil && res.Msg.Status == 200
			})
		}},
	)
}
