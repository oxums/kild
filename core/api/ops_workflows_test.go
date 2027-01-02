package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/api"
	"github.com/oxums/kild/core/assistant"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/router"
	"github.com/oxums/kild/core/router/edge"
	"github.com/oxums/kild/core/webhooks/outbound"
	"github.com/oxums/kild/core/workflows"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
)

const flowSecret = "sealed-value-of-the-shop"

// flows is an app with workflows behind every service of a harness. It takes
// only what is signed with the key in a container of one of them, as the SDK does.
type flows struct {
	h       *harness
	owner   *client
	p       created
	base    string // of the REST API
	res     string // the service "api"
	mu      sync.Mutex
	known   []string          // services whose containers it runs in
	keys    map[string]string // key → deployment
	code    map[string][]workflows.Asked
	on      map[string][]workflows.Trigger
	worked  map[string]int    // step → times
	at      map[string]string // run/step → the deployment that did it
	refused int
	during  func(step string)          // while a step runs
	dial    func() (net.Conn, error)   // instead of a connection to the app
	heard   func(r *workflows.Request) // what the app is asked
}

func newFlows(t *testing.T) *flows {
	f := emptyFlows(t)
	f.res = f.service("api")
	return f
}

// emptyFlows is newFlows before anything is deployed.
func emptyFlows(t *testing.T) *flows {
	h := newHarness(t, func(o *api.Options) {
		for k, v := range map[string]any{"deploy.sleep.check_interval": 1000, "deploy.hold.check_interval": 1000, "deploy.hold.idle_timeout": 1000} {
			if err := o.Config.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
				t.Fatal(k, err)
			}
		}
	})
	h.fakes()
	h.set("workflows.live.interval", 50)
	h.set("workflows.unreachable.max_wait", 1000)
	f := &flows{h: h, owner: h.setupOwner(), keys: map[string]string{}, worked: map[string]int{}, at: map[string]string{}, on: map[string][]workflows.Trigger{"signup": {{Event: "user.created"}}},
		code: map[string][]workflows.Asked{"signup": {
			{ID: "load user", Kind: workflows.KindRun, Result: json.RawMessage(`{"mail":"ada@example.com","token":"` + flowSecret + `"}`)},
			{ID: "confirmed", Kind: workflows.KindWait, Event: "user.confirmed", Match: "ada"},
			{ID: "greet", Kind: workflows.KindRun, Result: json.RawMessage(`"sent"`)},
		}}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h.api.DialApps(func(ctx context.Context, network, _ string) (net.Conn, error) {
		f.mu.Lock()
		dial := f.dial
		f.mu.Unlock()
		if dial != nil {
			return dial()
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	})
	f.p = f.owner.project("shop")
	f.base = "/v1/projects/" + f.p.Project.ID + "/workflows"
	return f
}

// service deploys one with Workflows turned on.
func (f *flows) service(name string) string {
	f.h.t.Helper()
	env := "/v1/environments/" + f.p.Environment.ID
	res, _ := f.owner.stageService(f.p.Environment.ID, name)
	f.mu.Lock()
	f.known = append(f.known, res) // before Kild asks it
	f.mu.Unlock()
	f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": res,
		"patch": map[string]any{"config": map[string]any{"workflows": true}, "sealedVariables": map[string]any{"SECRET": flowSecret}}}, nil)
	f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	f.owner.waitStatus(f.p.Environment.ID, res, func(s statusOut) bool { return s.State == "active" })
	return res
}

// vars are the variables in a service's container.
func (f *flows) vars(res string) map[string]string {
	out := map[string]string{}
	var ran struct{ Stdout string }
	f.owner.do("POST", "/v1/resources/"+res+"/exec", map[string]any{"command": "env"}, &ran)
	for _, l := range strings.Split(ran.Stdout, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			out[k] = v
		}
	}
	return out
}

// containers are all that the backend has, of every deployment.
func (h *harness) containers() []*containerv1.Workload {
	insts, err := h.st.ListComponentInstances(context.Background(), "c")
	if err != nil || len(insts) != 1 {
		h.t.Error(insts, err)
		return nil
	}
	conn, err := h.host.Conn(insts[0].ID)
	if err != nil {
		h.t.Error(err)
		return nil
	}
	res, err := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL).List(context.Background(), connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil {
		h.t.Error(err)
		return nil
	}
	return res.Msg.Workloads
}

// signed says which deployment a request is for: the one whose containers have the key it is signed with.
func (f *flows) signed(r *http.Request, body []byte) (deployment string) {
	fits := func() string {
		for k, d := range f.keys {
			if outbound.Verify(k, r.Header, body, time.Minute, time.Now()) == nil {
				return d
			}
		}
		return ""
	}
	f.mu.Lock()
	d := fits()
	f.mu.Unlock()
	if d != "" {
		return d
	}
	all := f.h.containers() // deployed again: another key
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range all {
		if k := c.Spec.Env["KILD_WORKFLOW_KEY"]; k != "" {
			f.keys[k] = c.Spec.Labels[deploy.LabelDeployment]
		}
	}
	return fits()
}

func (f *flows) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req workflows.Request
	_ = json.Unmarshal(body, &req)
	w.Header().Set(workflows.Mark, "1")
	w.Header().Set("Content-Type", "application/json")
	a, begun := workflows.Answer{Status: 401, Error: &workflows.Error{Code: "signature", Message: "The signature does not fit."}}, false
	deployment := ""
	if r.URL.Path == workflows.Path && r.Method == http.MethodPost {
		deployment = f.signed(r, body)
	}
	if deployment != "" {
		a = f.answer(&req, deployment, func(step string) {
			begun = true
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, "{\"doing\":%q}\n", step)
			_ = http.NewResponseController(w).Flush()
		})
	} else {
		f.mu.Lock()
		f.refused++
		f.mu.Unlock()
	}
	if !begun {
		w.WriteHeader(a.Status)
	}
	_ = json.NewEncoder(w).Encode(a)
}

func (f *flows) answer(r *workflows.Request, deployment string, doing func(step string)) workflows.Answer {
	f.mu.Lock()
	during, heard := f.during, f.heard
	f.mu.Unlock()
	if heard != nil {
		heard(r)
	}
	work := func(s workflows.Asked) workflows.Answer {
		if during != nil {
			doing(s.ID)
			during(s.ID)
		}
		f.mu.Lock()
		f.worked[s.ID]++
		f.at[r.Run.ID+"/"+s.ID] = deployment
		f.mu.Unlock()
		s.State = workflows.StepDone
		return workflows.Answer{Status: 206, Steps: []workflows.Asked{s}}
	}
	if r.Type == "describe" {
		a := workflows.Answer{Status: 200, SDK: "test/1"}
		for name := range f.code {
			a.Workflows = append(a.Workflows, workflows.Definition{Name: name, On: f.on[name]})
		}
		return a
	}
	code, n := f.code[r.Workflow], len(r.Steps)
	if r.Type == "step" {
		return work(code[slices.IndexFunc(code, func(s workflows.Asked) bool { return s.ID == r.Step })])
	}
	switch {
	case n > 0 && r.Steps[n-1].State == workflows.StepOpen:
		return workflows.Answer{Status: 206}
	case n == len(code):
		return workflows.Answer{Status: 200, Result: json.RawMessage(`{"ok":true}`)}
	case code[n].Kind == workflows.KindRun && !r.Announce:
		return work(code[n])
	}
	s := code[n]
	s.State = "new"
	return workflows.Answer{Status: 206, Steps: []workflows.Asked{s}}
}

func (f *flows) did(step string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.worked[step] }

type flowRun struct {
	ID, ServiceID, ServiceName, Workflow, Status, Reason, Key, DeploymentID, OriginID, Held string
	Attempt                                                                                 int
	CanAct                                                                                  bool
	Input, Result                                                                           json.RawMessage
	Version, Current                                                                        *struct{ ID, Kept string }
	Timeline                                                                                []struct {
		Name, State     string
		Attempt         int
		Result          json.RawMessage
		Busy, TakenOver bool
	}
}

type oldVersion struct {
	ServiceID, ServiceName, DeploymentID, State, Unreachable, EndsAt string
	Runs, Undecided                                                  int
}

type flowList struct {
	Workflows []struct {
		ServiceID, ServiceName, Name string
		Events                       []string
		Old                          bool
	}
	Apps []struct {
		ServiceID, SDK, Problem, Unreachable string
	}
	Versions []oldVersion
	Paused   []struct {
		Reason string
		ByKild bool
	}
	Problems  []struct{ EnvironmentID, Problem string }
	Enabled   bool
	CanAct    []string
	CanManage []string
	HasRuns   bool
}

// list waits until the app was asked for its workflows.
func (f *flows) list(what string, ok func(flowList) bool) (l flowList) {
	f.h.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		l = flowList{}
		if f.owner.ok("GET", f.base, nil, &l); ok(l) {
			return l
		}
	}
	f.h.t.Fatalf("%s: %+v", what, l)
	return l
}

func (f *flows) ready() {
	f.h.t.Helper()
	f.list("its workflows are not known", func(l flowList) bool { return len(l.Workflows) == len(f.known) })
}

func (f *flows) start(body map[string]any) (id string) {
	f.h.t.Helper()
	var out struct{ ID string }
	if body["workflow"] == nil {
		body["workflow"] = "signup"
	}
	f.owner.ok("POST", "/v1/environments/"+f.p.Environment.ID+"/workflows/runs", body, &out)
	return out.ID
}

func (f *flows) wait(id, what string, ok func(flowRun) bool) (r flowRun) {
	f.h.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		r = flowRun{}
		if f.owner.ok("GET", f.base+"/runs/"+id, nil, &r); ok(r) {
			return r
		}
	}
	f.h.t.Fatalf("%s: %+v", what, r)
	return r
}

func (f *flows) until(id, status string) flowRun {
	f.h.t.Helper()
	return f.wait(id, "not "+status, func(r flowRun) bool { return r.Status == status })
}

// TestWorkflowRoutes: from a deployment to a run that is done, over the REST
// API, with what a page shows on the way.
func TestWorkflowRoutes(t *testing.T) {
	f := newFlows(t)
	f.ready()
	l := f.list("the workflow is not listed", func(l flowList) bool { return len(l.Workflows) == 1 })
	if w := l.Workflows[0]; w.ServiceName != "api" || w.Name != "signup" || !slices.Equal(w.Events, []string{"user.created"}) || !l.Enabled || !slices.Equal(l.CanAct, []string{f.p.Environment.ID}) || !slices.Equal(l.CanManage, l.CanAct) || l.HasRuns {
		t.Fatalf("listed: %+v", l)
	}
	if len(l.Apps) != 1 || l.Apps[0].SDK != "test/1" || l.Apps[0].Problem != "" {
		t.Fatalf("the app: %+v", l.Apps)
	}

	sock := f.owner.dial()
	if ack := sock.subscribe("project." + f.p.Project.ID + ".workflows"); len(ack.Denied) != 0 {
		t.Fatalf("live updates: %+v", ack)
	}
	env := "/v1/environments/" + f.p.Environment.ID + "/workflows"
	var first, again struct {
		ID      string
		Created bool
	}
	in := map[string]any{"workflow": "signup", "data": map[string]any{"mail": "ada@example.com", "pass": flowSecret}, "key": "ada"}
	if res := f.owner.do("POST", env+"/runs", in, &first); res.StatusCode != http.StatusCreated || !first.Created {
		t.Fatalf("started: %d %+v", res.StatusCode, first)
	}
	if res := f.owner.do("POST", env+"/runs", in, &again); res.StatusCode != http.StatusOK || again.Created || again.ID != first.ID {
		t.Fatalf("started twice with one key: %d %+v", res.StatusCode, again)
	}
	for told := false; !told; {
		for _, e := range sock.read().GetBatch().GetEvents() {
			told = told || e.Kind == "workflows.changed" && strings.Contains(string(e.GetJson()), first.ID)
		}
	}

	r := f.until(first.ID, "waiting")
	if r.ServiceName != "api" || r.Key != "ada" || !r.CanAct || r.Version == nil || r.Current == nil || r.Version.ID != r.Current.ID || len(r.Timeline) != 2 || r.Timeline[0].State != "done" || r.Timeline[1].State != "open" {
		t.Fatalf("the run: %+v", r)
	}
	// What the app wrote is shown, its environment's secrets are not.
	for _, u := range []string{"/runs", "/runs/" + r.ID, "/runs/" + r.ID + "/steps/0", "/runs/" + r.ID + "/steps/1"} {
		if _, b := f.owner.raw("GET", f.base+u, nil); strings.Contains(string(b), flowSecret) {
			t.Errorf("%s shows a sealed value: %s", u, b)
		} else if strings.HasSuffix(u, "/steps/0") && !strings.Contains(string(b), `"mask":"`) {
			t.Errorf("%s does not say that it hides one: %s", u, b)
		}
	}
	if string(r.Timeline[0].Result) == "" || !strings.Contains(string(r.Timeline[0].Result), "ada@example.com") {
		t.Errorf("a result is not shown: %s", r.Timeline[0].Result)
	}
	var pg struct {
		Items []flowRun
		Next  string
	}
	gate := make(chan struct{})
	f.mu.Lock()
	f.during = func(string) { <-gate }
	f.mu.Unlock()
	second := f.start(map[string]any{})
	f.wait(second, "the step that runs is not shown", func(r flowRun) bool {
		return r.Status == "running" && len(r.Timeline) == 1 && r.Timeline[0].Name == "load user" && r.Timeline[0].Busy
	})
	f.mu.Lock()
	f.during = nil
	f.mu.Unlock()
	close(gate)
	f.until(second, "waiting")
	if f.owner.ok("GET", f.base+"/runs?limit=1&status=waiting", nil, &pg); len(pg.Items) != 1 || pg.Items[0].ID != second || pg.Next != second {
		t.Fatalf("the first page: %+v", pg)
	}
	next := pg.Next
	pg.Next = ""
	if f.owner.ok("GET", f.base+"/runs?limit=1&status=waiting,done&before="+next, nil, &pg); len(pg.Items) != 1 || pg.Items[0].ID != first.ID || pg.Next != "" {
		t.Fatalf("the second page: %+v", pg)
	}

	var sent struct {
		Started []string
		Woken   int
	}
	if f.owner.ok("POST", env+"/events", map[string]any{"name": "user.confirmed", "match": "ada", "data": 1}, &sent); sent.Woken != 2 || len(sent.Started) != 0 {
		t.Fatalf("sent: %+v", sent)
	}
	if r = f.until(first.ID, "done"); string(r.Result) != `{"ok":true}` {
		t.Fatalf("done with %s", r.Result)
	}
	f.until(second, "done")
	if n := f.did("load user"); n != 2 {
		t.Fatalf("a step of two runs ran %d times", n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refused != 0 {
		t.Errorf("%d requests were not signed with the key in the container", f.refused)
	}
}

// TestWorkflowActions: what a person can do with runs, one and many, and with
// a whole environment, and what they are told when it does not fit.
func TestWorkflowActions(t *testing.T) {
	f := newFlows(t)
	f.ready()
	a, b := f.start(map[string]any{}), f.start(map[string]any{})
	f.until(a, "waiting")
	f.until(b, "waiting")
	var r flowRun
	if f.owner.ok("POST", f.base+"/runs/"+a+"/pause", nil, &r); r.Status != "paused" || r.Reason != "by Ada" {
		t.Fatalf("paused: %+v", r)
	}
	if p := f.owner.fails(409, "workflow_conflict", "POST", f.base+"/runs/"+a+"/retry", nil); p.Detail == "" {
		t.Fatalf("a paused run cannot be retried: %+v", p)
	}
	if f.owner.ok("POST", f.base+"/runs/"+a+"/resume", nil, &r); r.Status != "waiting" {
		t.Fatalf("resumed: %+v", r)
	}
	f.owner.fails(404, "run_not_found", "POST", f.base+"/runs/run_none/cancel", nil)
	f.owner.fails(404, "workflow_not_found", "POST", "/v1/environments/"+f.p.Environment.ID+"/workflows/runs", map[string]any{"workflow": "sign-up"})
	f.owner.fails(422, "invalid_workflow_request", "POST", "/v1/environments/"+f.p.Environment.ID+"/workflows/events", map[string]any{"name": "with space"})

	var many struct{ Count, Changed int }
	if f.owner.ok("POST", f.base+"/runs/bulk", map[string]any{"action": "cancel", "workflow": "signup", "dryRun": true}, &many); many.Count != 2 || many.Changed != 0 {
		t.Fatalf("counted: %+v", many)
	}
	f.until(a, "waiting")
	if f.owner.ok("POST", f.base+"/runs/bulk", map[string]any{"action": "cancel", "ids": []string{b}}, &many); many.Count != 1 || many.Changed != 1 {
		t.Fatalf("one of them: %+v", many)
	}
	if r = f.until(b, "cancelled"); r.Reason != "by Ada" {
		t.Fatalf("cancelled: %+v", r)
	}
	f.until(a, "waiting")
	if f.owner.ok("POST", f.base+"/runs/"+b+"/rerun?step=2", nil, &r); r.ID == b || r.OriginID != b || len(r.Timeline) != 1 || !r.Timeline[0].TakenOver {
		t.Fatalf("again from its second step: %+v", r)
	}
	f.until(r.ID, "waiting")
	if n := f.did("load user"); n != 2 {
		t.Fatalf("a result that was taken over was made again: %d", n)
	}

	env := "/v1/environments/" + f.p.Environment.ID + "/workflows"
	f.owner.ok("POST", env+"/pause", map[string]any{"reason": "mail is down"}, nil)
	f.owner.ok("POST", env+"/events", map[string]any{"name": "user.confirmed", "match": "ada"}, nil)
	f.wait(a, "it does not say why it waits", func(r flowRun) bool { return strings.Contains(r.Held, "mail is down") })
	f.list("the pause is not listed", func(l flowList) bool { return len(l.Paused) == 1 && l.Paused[0].Reason == "mail is down" })
	if f.did("greet") != 0 {
		t.Fatal("a step ran while the environment is paused")
	}
	f.owner.ok("POST", env+"/resume", nil, nil)
	f.until(a, "done")

	// Kild itself holds them, for a restore say. A person does not end that by mistake.
	if err := f.h.api.Workflows().PauseEnvironment(f.p.Project.ID, f.p.Environment.ID, "a restore"); err != nil {
		t.Fatal(err)
	}
	if l := f.list("Kild's own pause is not listed", func(l flowList) bool { return len(l.Paused) == 1 }); !l.Paused[0].ByKild || l.Paused[0].Reason != "a restore" {
		t.Errorf("Kild's own pause: %+v", l.Paused)
	}
	if p := f.owner.fails(409, "workflow_conflict", "POST", env+"/resume", nil); !strings.Contains(p.Detail, "(a restore)") || !strings.Contains(p.Detail, "force") {
		t.Errorf("it does not say who holds them and what to do: %s", p.Detail)
	}
	f.owner.ok("POST", env+"/resume", map[string]any{"force": true}, nil)
	f.list("force does not end it", func(l flowList) bool { return len(l.Paused) == 0 })

	var log struct{ Items []struct{ Action string } }
	f.owner.ok("GET", "/v1/audit?limit=100", nil, &log)
	for _, want := range []string{"workflow.run_paused", "workflow.run_resumed", "workflow.runs_cancel", "workflow.run_rerun", "workflow.environment_paused", "workflow.environment_resumed"} {
		if !slices.ContainsFunc(log.Items, func(e struct{ Action string }) bool { return e.Action == want }) {
			t.Errorf("%s is not in the audit log: %+v", want, log.Items)
		}
	}
}

// TestWorkflowRights: seeing is reading the environment, changing is deploying
// in it, and nobody else learns that there is something.
func TestWorkflowRights(t *testing.T) {
	f := newFlows(t)
	f.ready()
	id := f.start(map[string]any{})
	f.until(id, "waiting")
	env := "/v1/environments/" + f.p.Environment.ID + "/workflows"
	acts := [][2]string{{"POST", f.base + "/runs/" + id + "/cancel"}, {"POST", f.base + "/runs/" + id + "/rerun"}, {"POST", f.base + "/runs/bulk"}, {"POST", env + "/runs"}, {"POST", env + "/events"},
		{"POST", env + "/pause"}, {"POST", env + "/resume"}, {"POST", "/v1/services/" + f.res + "/workflows/refresh"}, {"POST", "/v1/services/" + f.res + "/workflows/rotate-token"}}
	bodies := map[string]any{f.base + "/runs/bulk": map[string]any{"action": "cancel"}, env + "/runs": map[string]any{"workflow": "signup"}, env + "/events": map[string]any{"name": "user.created"},
		"/v1/services/" + f.res + "/workflows/rotate-token": map[string]any{"confirm": "api"}}

	stranger, samID := f.h.member(f.owner, f.p, "sam@example.com", "")
	for _, u := range []string{f.base, f.base + "/runs", f.base + "/runs/" + id, f.base + "/runs/" + id + "/steps/1"} {
		stranger.fails(404, "", "GET", u, nil)
	}
	for _, a := range acts {
		stranger.fails(404, "", a[0], a[1], bodies[a[1]])
	}
	if ack := stranger.dial().subscribe("project." + f.p.Project.ID + ".workflows"); len(ack.Denied) != 1 {
		t.Fatalf("a stranger's live updates: %+v", ack)
	}

	viewer, veraID := f.h.member(f.owner, f.p, "vera@example.com", domain.ProjectViewer)
	var r flowRun
	if viewer.ok("GET", f.base+"/runs/"+id, nil, &r); r.ID != id || r.CanAct {
		t.Fatalf("a viewer's page: %+v", r)
	}
	var l flowList
	if viewer.ok("GET", f.base, nil, &l); len(l.Workflows) != 1 || len(l.CanAct)+len(l.CanManage) != 0 || !l.HasRuns {
		t.Fatalf("a viewer's list: %+v", l)
	}
	for _, a := range acts {
		viewer.fails(403, "", a[0], a[1], bodies[a[1]])
	}

	// The assistant hears of a mentioned run or workflow what the person may see.
	var found struct{ Items []assistant.Mention }
	mentions := "/v1/assistant/mentions?kinds=workflow&q=sign&environmentId=" + f.p.Environment.ID
	if viewer.ok("GET", mentions, nil, &found); len(found.Items) != 1 || found.Items[0].ID != "signup" || found.Items[0].ResourceID != f.res || found.Items[0].Resource != "api" {
		t.Fatalf("workflows to mention: %+v", found.Items)
	}
	for _, m := range []assistant.Mention{found.Items[0], {Kind: assistant.MentionWorkflow, ID: id, ProjectID: f.p.Project.ID}} {
		v, err := f.h.api.MentionAs(t.Context(), veraID, m)
		if err != nil || v.Gone || !strings.HasPrefix(v.Name, "signup") || v.Summary == "" || v.EnvironmentID != f.p.Environment.ID || strings.Contains(v.Summary, flowSecret) {
			t.Errorf("a viewer's mention of %s: %+v %v", m.ID, v, err)
		}
		if v, err := f.h.api.MentionAs(t.Context(), samID, m); err != nil || !v.Gone || v.Summary != "" {
			t.Errorf("a stranger's mention of %s: %+v %v", m.ID, v, err)
		}
	}
	if v, err := f.h.api.MentionAs(t.Context(), veraID, assistant.Mention{Kind: assistant.MentionWorkflow, ID: "run_nobody_has", ProjectID: f.p.Project.ID}); err != nil || !v.Gone {
		t.Errorf("a run that is not there: %+v %v", v, err)
	}

	// A run of another project is not found under this one.
	other := f.owner.project("other")
	f.owner.fails(404, "", "GET", "/v1/projects/"+other.Project.ID+"/workflows/runs/"+id, nil)
	f.owner.fails(404, "", "POST", "/v1/projects/"+other.Project.ID+"/workflows/runs/"+id+"/cancel", nil)
	if f.until(id, "waiting").Status != "waiting" {
		t.Fatal("somebody without the right changed it")
	}
}

// TestWorkflowToken: an app starts workflows and sends events with the token in
// its container. It is good for nothing else, and gone once it is rotated.
func TestWorkflowToken(t *testing.T) {
	f := newFlows(t)
	f.ready()
	v := f.vars(f.res)
	path := "/v1/data/workflows/" + f.res
	if !strings.HasSuffix(v["KILD_WORKFLOW_URL"], path) {
		t.Fatalf("KILD_WORKFLOW_URL is %q", v["KILD_WORKFLOW_URL"])
	}
	app := f.h.client()
	auth := "Authorization: Bearer " + v["KILD_WORKFLOW_TOKEN"]
	var out struct {
		ID      string
		Created bool
	}
	if res := app.do("POST", path+"/runs", map[string]any{"workflow": "signup", "key": "k"}, &out, auth); res.StatusCode != http.StatusCreated || !out.Created {
		t.Fatalf("started: %d %+v", res.StatusCode, out)
	}
	if res := app.do("POST", path+"/runs", map[string]any{"workflow": "signup", "key": "k"}, &out, auth); res.StatusCode != http.StatusOK || out.Created {
		t.Fatalf("again: %d %+v", res.StatusCode, out)
	}
	f.until(out.ID, "waiting")
	var sent struct {
		Started []string
		Woken   int
	}
	if app.ok("POST", path+"/events", map[string]any{"name": "user.confirmed", "match": "ada", "from": out.ID}, &sent, auth); sent.Woken != 1 {
		t.Fatalf("sent: %+v", sent)
	}
	f.until(out.ID, "done")

	app.fails(401, "token_missing", "POST", path+"/runs", map[string]any{"workflow": "signup"})
	app.fails(400, "invalid_body", "POST", path+"/runs", []int{1}, auth)
	app.fails(404, "workflow_not_found", "POST", path+"/runs", map[string]any{"workflow": "none"}, auth)
	app.fails(404, "", "POST", "/v1/data/queues/"+f.res+"/messages", map[string]any{}, auth)
	app.fails(401, "", "GET", f.base, nil, auth)
	other := f.service("other")
	app.fails(403, "token_other_resource", "POST", "/v1/data/workflows/"+other+"/runs", map[string]any{"workflow": "signup"}, auth)
	f.h.set("workflows.step.max_result", 1024)
	app.fails(413, "too_large", "POST", path+"/runs", map[string]any{"workflow": "signup", "data": strings.Repeat("x", 80<<10)}, auth)
	app.fails(422, "invalid_workflow_request", "POST", path+"/runs", map[string]any{"workflow": "signup", "data": strings.Repeat("x", 2<<10)}, auth)

	// Rotated: this one is invalid at once, and a new container has the next.
	rotate := "/v1/services/" + f.res + "/workflows/rotate-token"
	f.owner.fails(400, "confirm_required", "POST", rotate, map[string]any{"confirm": "app"})
	before := f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	f.owner.ok("POST", rotate, map[string]any{"confirm": "api", "redeploy": true}, nil)
	app.fails(401, "token_revoked", "POST", path+"/events", map[string]any{"name": "x"}, auth)
	f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != before })
	n := f.vars(f.res)
	if n["KILD_WORKFLOW_TOKEN"] == v["KILD_WORKFLOW_TOKEN"] || n["KILD_WORKFLOW_KEY"] == v["KILD_WORKFLOW_KEY"] {
		t.Fatal("the new deployment has the old token or the old key")
	}
	app.ok("POST", path+"/events", map[string]any{"name": "x"}, nil, "Authorization: Bearer "+n["KILD_WORKFLOW_TOKEN"])

	// Turned off, the token opens nothing, and the next container has none.
	f.owner.ok("POST", "/v1/environments/"+f.p.Environment.ID+"/changeset/changes", map[string]any{"op": "update", "resourceId": f.res, "patch": map[string]any{"config": map[string]any{"workflows": false}}}, nil)
	f.owner.ok("POST", "/v1/environments/"+f.p.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	app.fails(409, "workflows_off", "POST", path+"/events", map[string]any{"name": "x"}, "Authorization: Bearer "+n["KILD_WORKFLOW_TOKEN"])
	f.owner.fails(409, "workflows_off", "POST", "/v1/services/"+f.res+"/workflows/refresh", nil)
	before = f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	f.owner.ok("POST", "/v1/resources/"+f.res+"/redeploy", nil, nil)
	f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != before })
	if v := f.vars(f.res); v["KILD_WORKFLOW_KEY"] != "" || v["KILD_WORKFLOW_TOKEN"] != "" {
		t.Fatal("a service without workflows has their key")
	}
	f.list("a service that turned them off is still listed", func(l flowList) bool { return len(l.Workflows) == 1 && l.Workflows[0].ServiceID == other })
}

// TestSleepingService: a step wakes a service that sleeps. Where a schedule
// does not allow that, the run waits, says so, and loses no try.
func TestSleepingService(t *testing.T) {
	f := newFlows(t)
	f.ready()
	id := f.start(map[string]any{})
	f.until(id, "waiting")
	asleep := func() {
		t.Helper()
		f.owner.ok("POST", "/v1/resources/"+f.res+"/sleep", nil, nil)
		f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "sleeping" })
	}
	asleep()
	env := "/v1/environments/" + f.p.Environment.ID
	f.owner.ok("POST", env+"/workflows/events", map[string]any{"name": "user.confirmed", "match": "ada"}, nil)
	f.until(id, "done")
	f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "active" })

	in3days := strings.ToLower(time.Now().UTC().Add(72 * time.Hour).Weekday().String()[:3])
	f.owner.ok("PUT", env+"/sleep-schedule", map[string]any{"enabled": true, "timeZone": "UTC", "windows": []any{map[string]any{"days": []string{in3days}, "wake": "08:00", "sleep": "20:00"}}}, nil)
	f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "sleeping" })
	var plan struct{ Schedule struct{ Asleep bool } }
	for end := time.Now().Add(15 * time.Second); !plan.Schedule.Asleep; time.Sleep(20 * time.Millisecond) { // the schedule notes it last
		if f.owner.ok("GET", env+"/sleep-schedule", nil, &plan); time.Now().After(end) {
			t.Fatal("the schedule does not say that it sleeps")
		}
	}
	id = f.start(map[string]any{})
	r := f.wait(id, "it does not say why it waits", func(r flowRun) bool { return strings.Contains(r.Held, "sleep schedule") })
	if r.Status != "running" || len(r.Timeline) != 0 {
		t.Fatalf("held: %+v", r)
	}
	f.list("the service is not named", func(l flowList) bool {
		return len(l.Apps) == 1 && strings.Contains(l.Apps[0].Unreachable, "sleep schedule")
	})
	f.owner.ok("POST", "/v1/resources/"+f.res+"/wake", nil, nil) // by hand, against the schedule
	if r = f.until(id, "waiting"); r.Timeline[0].Attempt != 0 {
		t.Fatalf("waiting for the service cost a try: %+v", r.Timeline)
	}
}

// tunnel is a connection into a cluster: it opens at once, and says only then that nobody listens at its other end.
type tunnel struct{ net.Conn }

func (tunnel) Write(b []byte) (int, error) { return len(b), nil }
func (tunnel) Read([]byte) (int, error)    { return 0, deploy.ErrRefused }

// TestAppNotReached: what goes wrong before an app has the whole request costs a step no try,
// and neither does an answer that breaks off because Kild stopped the app. The page says what it is.
func TestAppNotReached(t *testing.T) {
	f := newFlows(t)
	f.ready()
	f.h.set("workflows.send.timeout", 1000)
	pipe := func(open bool) net.Conn {
		a, b := net.Pipe()
		if !open {
			_ = b.Close()
		}
		t.Cleanup(func() { _ = b.Close() })
		return a
	}
	for _, c := range []struct {
		what, says string
		dial       func() (net.Conn, error)
	}{
		{"nothing listens", "Nothing answers on port 8080", func() (net.Conn, error) { return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED} }},
		{"nothing listens in the cluster", "Nothing answers on port 8080", func() (net.Conn, error) { return tunnel{pipe(true)}, nil }},
		{"it takes nothing", "did not take the whole request within 1s", func() (net.Conn, error) { return pipe(true), nil }},
		{"it hangs up", "ended the connection before it had the whole request", func() (net.Conn, error) { return pipe(false), nil }},
	} {
		f.mu.Lock()
		f.dial = c.dial
		f.mu.Unlock()
		id := f.start(map[string]any{})
		f.wait(id, c.what+", and the run does not say so", func(r flowRun) bool { return strings.Contains(r.Held, c.says) })
		f.mu.Lock()
		f.dial = nil
		f.mu.Unlock()
		if r := f.until(id, "waiting"); r.Timeline[0].Attempt != 0 {
			t.Errorf("%s: that used up a try: %+v", c.what, r.Timeline)
		}
	}

	began, stopped := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.during = func(string) {
		began <- struct{}{}
		<-stopped
		panic(http.ErrAbortHandler) // the connection breaks
	}
	f.mu.Unlock()
	id := f.start(map[string]any{})
	<-began
	f.owner.ok("POST", "/v1/resources/"+f.res+"/pause", nil, nil)
	f.mu.Lock()
	f.during = nil
	f.mu.Unlock()
	close(stopped)
	f.wait(id, "the service is paused, and the run does not say so", func(r flowRun) bool { return strings.Contains(r.Held, "paused") })
	f.owner.ok("POST", "/v1/resources/"+f.res+"/resume", nil, nil)
	if r := f.until(id, "waiting"); r.Attempt != 0 || r.Timeline[0].Attempt != 0 {
		t.Errorf("a step that Kild cut off used up a try: %+v", r)
	}
}

// TestDamagedWorkflows: a file that SQLite finds damaged is replaced. Its owner is told what is lost and
// how to get it back, and the workflows are known again without a deployment. Old versions wait for it.
func TestDamagedWorkflows(t *testing.T) {
	f := emptyFlows(t)
	project, env := f.p.Project.ID, f.p.Environment.ID
	file := filepath.Join(f.h.dir, "appdata", project, "workflows_"+env+".db")
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(strings.Repeat("not a database ", 400)), 0o600)); err != nil {
		t.Fatal(err)
	}
	told := func(n int) {
		t.Helper()
		var in struct {
			Items []struct{ Title, Body, Severity, Event string }
		}
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
			f.owner.ok("GET", "/v1/me/notifications", nil, &in)
			in.Items = slices.DeleteFunc(in.Items, func(i struct{ Title, Body, Severity, Event string }) bool { return i.Event != workflows.EventStuck })
			if len(in.Items) == n {
				break
			}
		}
		if len(in.Items) != n {
			t.Fatalf("told %d times, want %d: %+v", len(in.Items), n, in.Items)
		}
		if i := in.Items[0]; i.Title != "The workflow runs of production are gone" || i.Severity != "critical" || !strings.Contains(i.Body, "Kild moved it to ") ||
			!strings.Contains(i.Body, "stay for 3 days more (workflows.versions.max_age)") || !strings.Contains(i.Body, "from your own backup") || !strings.Contains(i.Body, "' .recover | sqlite3 '") {
			t.Errorf("told %+v", i)
		}
	}
	f.res = f.service("api")
	f.ready()
	told(1)
	id := f.start(map[string]any{})
	old := f.until(id, "waiting").DeploymentID
	f.update(map[string]any{"startCommand": "node new.js"})
	f.asleep()

	if err := f.h.api.DamageWorkflows(context.Background(), project, env); err != nil {
		t.Fatal(err)
	}
	f.ready()
	told(2)
	f.owner.fails(404, "run_not_found", "GET", f.base+"/runs/"+id, nil)
	f.until(f.start(map[string]any{}), "waiting")
	time.Sleep(2500 * time.Millisecond) // two looks at who is still needed
	var out struct{ Deployment struct{ State, Step string } }
	if f.owner.ok("GET", "/v1/deployments/"+old, nil, &out); out.Deployment.State != "draining" || out.Deployment.Step != "held" {
		t.Errorf("the version whose run may come back is %+v", out.Deployment)
	}
}

// TestDeleteWithRuns: the question before a service, an environment or a
// project is deleted names the runs that go with it, and then they are gone.
func TestDeleteWithRuns(t *testing.T) {
	f := newFlows(t)
	other := f.service("other")
	f.ready()
	id := f.start(map[string]any{"service": "api"})
	kept := f.start(map[string]any{"service": other})
	f.until(id, "waiting")
	f.until(kept, "waiting")
	env := "/v1/environments/" + f.p.Environment.ID
	f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "delete", "resourceId": f.res}, nil)
	if p := f.owner.fails(428, "confirmation_required", "POST", env+"/changeset/apply", map[string]any{"deploy": true}); !strings.Contains(p.Detail, "1 workflow run in progress") {
		t.Fatalf("the question: %s", p.Detail)
	}
	if p := f.owner.fails(428, "confirmation_required", "DELETE", "/v1/projects/"+f.p.Project.ID, nil); !strings.Contains(p.Detail, "2 workflow runs in progress") {
		t.Fatalf("the question about the project: %s", p.Detail)
	}
	f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	f.list("a deleted service is still listed", func(l flowList) bool { return len(l.Workflows) == 1 && len(l.Apps) == 1 })
	f.owner.fails(404, "run_not_found", "GET", f.base+"/runs/"+id, nil)
	f.until(kept, "waiting")
	if p := f.owner.fails(428, "confirmation_required", "DELETE", env, nil); !strings.Contains(p.Detail, "1 workflow run in progress") {
		t.Fatalf("the question about the environment: %s", p.Detail)
	}
}

// TestWorkflowSurvey: what was deployed or deleted while Kild did not run is
// taken in when it starts, and nothing else is deleted.
func TestWorkflowSurvey(t *testing.T) {
	f := newFlows(t)
	f.ready()
	id := f.start(map[string]any{})
	f.until(id, "waiting")
	eng, project := f.h.api.Workflows(), f.p.Project.ID
	eng.Deployed(project, f.p.Environment.ID, "res_gone", "dep_gone")
	if err := eng.PauseEnvironment(project, "env_gone", "by nobody"); err != nil {
		t.Fatal(err)
	}
	has := func() map[string][]string {
		t.Helper()
		m := map[string][]string{}
		for _, env := range eng.Environments(project) {
			l, err := eng.Services(context.Background(), project, env)
			if err != nil {
				t.Fatal(err)
			}
			m[env] = l
		}
		return m
	}
	for end := time.Now().Add(10 * time.Second); !slices.Contains(has()[f.p.Environment.ID], "res_gone"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not there to begin with: %v", has())
		}
	}
	if err := f.h.api.SurveyWorkflows(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := has(); len(m) != 1 || !slices.Equal(m[f.p.Environment.ID], []string{f.res}) {
		t.Fatalf("after the survey: %v", m)
	}
	f.until(id, "waiting")
}

// TestPathNotPublic: a router answers 404 where only Kild asks, however the
// path is written, also in front of the service's own rules.
func TestPathNotPublic(t *testing.T) {
	newHarness(t) // sets the rules
	service := func(config string) *domain.Resource {
		return &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":` + config + `}`)}
	}
	res := service(`{"workflows":true}`)
	own := []router.Rule{{ID: "own", When: &router.Cond{Field: "path", Op: "prefix", Value: "/"}, Then: router.Action{Type: "respond", Status: 200, Body: "hi"}}}
	ask := func(r *domain.Resource, path string) int {
		t.Helper()
		out, err := router.Evaluate(append(edge.ManagedRules(r), own...), router.Request{Method: "POST", URL: "https://shop.example.com" + path})
		if err != nil {
			t.Fatal(path, err)
		}
		return out.Status
	}
	for _, p := range []string{workflows.Path, workflows.Path + "/", workflows.Path + "?x=1", "//.kild/workflows", "/.kild//workflows", "/.KILD/Workflows", workflows.Path + "/run"} {
		if got := ask(res, p); got != 404 {
			t.Errorf("%s from outside: %d", p, got)
		}
	}
	for _, p := range []string{"/", "/.kild", "/.kild/workflowsx", "/docs/.kild/workflows"} {
		if got := ask(res, p); got != 200 {
			t.Errorf("%s belongs to the app: %d", p, got)
		}
	}
	if got := ask(service(`{}`), workflows.Path); got != 200 {
		t.Errorf("a service without workflows lost a path: %d", got)
	}
	// A rule can lead to a service that has them.
	if got := ask(service(`{"routerRules":[{"then":{"type":"route","service":"res_x"}}]}`), workflows.Path); got != 404 {
		t.Errorf("through another service: %d", got)
	}
}
