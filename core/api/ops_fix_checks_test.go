package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/store"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// The processor of the failure this began with: a program built for AVX2 on a machine from 2012.
const oldCPU = `Architecture:             x86_64
CPU(s):                   8
Model name:               Intel(R) Xeon(R) CPU E5-2670 0 @ 2.60GHz
Flags:                    fpu sse sse2 ht syscall nx rdtscp lm constant_tsc pni pclmulqdq ssse3 cx16 sse4_1 sse4_2 popcnt aes xsave avx lahf_lm
`

// checkAgent is a fakeAgent that runs checks.
type checkAgent struct {
	fakeAgent
	runs   atomic.Int32
	answer func(ctx context.Context, id string, port int, limit time.Duration, size int) (*agentv1.RunCheckResponse, error)
}

func (a *checkAgent) RunCheck(ctx context.Context, id string, port int, limit time.Duration, size int) (*agentv1.RunCheckResponse, error) {
	a.runs.Add(1)
	if a.answer != nil {
		return a.answer(ctx, id, port, limit, size)
	}
	return &agentv1.RunCheckResponse{Commands: []string{"lscpu"}, Output: []byte(oldCPU)}, nil
}

type fixOutput struct {
	Check, Line, Output, Missing, Node, NodeName string
	Commands                                     []string
	ExitCode, Masked                             int
	Truncated, TimedOut, Pasted                  bool
}

type fixChecks struct {
	Machine struct {
		Node, Name, Code, Why string
		CanRun                bool
	}
	Checks []struct {
		ID, Title         string
		Root, Port, OneOf bool
		Commands          []string
	}
}

// oneOf are the checks that say they start one of several commands.
func (l fixChecks) oneOf() (ids []string) {
	for _, c := range l.Checks {
		if c.OneOf {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

func TestFixCheckRun(t *testing.T) {
	ag := &checkAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	c := h.crashed()

	var list fixChecks
	c.owner.ok("GET", "/v1/fixes/checks?deployment="+c.deployment, nil, &list)
	if !list.Machine.CanRun || list.Machine.Node != "server" || list.Machine.Code != "" || len(list.Checks) < 20 || len(list.oneOf()) != 0 {
		t.Fatalf("where it failed: %+v, %d checks, not sure what %v start", list.Machine, len(list.Checks), list.oneOf())
	}

	var limit time.Duration
	var size int
	ag.answer = func(_ context.Context, id string, port int, l time.Duration, s int) (*agentv1.RunCheckResponse, error) {
		limit, size = l, s
		if id != "cpu" || port != 0 {
			t.Errorf("asked for %s, port %d", id, port)
		}
		return &agentv1.RunCheckResponse{Commands: []string{"lscpu"}, Output: []byte("\x1b[1m" + oldCPU + "\x1b[0mNOTE=" + sealedNote + "\n")}, nil
	}
	h.set("fixes.checks.timeout", 9000)
	h.set("fixes.checks.max_output_bytes", 5000)
	var out fixOutput
	res := c.owner.do("POST", "/v1/fixes/checks/cpu/run", map[string]any{"deployment": c.deployment}, &out, "Idempotency-Key: twice")
	if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d, Cache-Control %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	if out.Line != "x86-64-v2, no AVX2 · Intel(R) Xeon(R) CPU E5-2670 0 @ 2.60GHz" || out.Node != "server" || out.Pasted || len(out.Commands) != 1 {
		t.Fatalf("got %+v", out)
	}
	if strings.Contains(out.Output, "\x1b") || strings.Contains(out.Output, sealedNote) || out.Masked != 1 || !strings.HasPrefix(out.Output, "Architecture:") {
		t.Fatalf("plain text without the environment's secrets, got %d masked: %q", out.Masked, out.Output)
	}
	if limit != 9*time.Second || size != 5000 {
		t.Errorf("the limits of the settings are not used: %s, %d", limit, size)
	}
	// It ran twice: an answer that holds what a machine printed is not kept to be replayed.
	c.owner.ok("POST", "/v1/fixes/checks/cpu/run", map[string]any{"deployment": c.deployment}, nil, "Idempotency-Key: twice")
	if n := ag.runs.Load(); n != 2 {
		t.Errorf("the agent was asked %d times", n)
	}

	// The audit log says who ran what where, and nothing of what it printed.
	res = c.owner.do("GET", "/v1/audit?action=fix.check.&limit=10", nil, nil)
	raw, _ := io.ReadAll(res.Body)
	var log struct {
		Items []struct {
			Action, ActorKind string
			TargetID          string
		}
	}
	if err := json.Unmarshal(raw, &log); err != nil || len(log.Items) != 2 || log.Items[0].Action != "fix.check.run" || log.Items[0].ActorKind != "user" {
		t.Fatalf("audit: %v %s", err, raw)
	}
	for _, want := range []string{`"cpu"`, `"server"`, c.deployment} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the audit log misses %s: %s", want, raw)
		}
	}
	for _, never := range []string{"Xeon", "sse4_2", sealedNote} { // none that a random id may contain
		if strings.Contains(string(raw), never) {
			t.Errorf("the audit log holds the output (%s): %s", never, raw)
		}
	}
}

// Who may look at a machine: its admins, with a token that may, and nobody else.
func TestFixCheckWho(t *testing.T) {
	ag := &checkAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	c := h.crashed()
	member, _ := h.member(c.owner, c.p, "mia@example.com", domain.ProjectOwner)
	viewer, _ := h.member(c.owner, c.p, "vera@example.com", domain.ProjectViewer)
	stranger, _ := h.member(c.owner, c.p, "sam@example.com", "")
	token := func(in map[string]any) *client {
		in["name"], in["expiresAt"] = "t", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		var tok struct{ Secret string }
		c.owner.ok("POST", "/v1/me/tokens", in, &tok)
		return h.bearer(tok.Secret)
	}
	list, run := "/v1/fixes/checks?deployment="+c.deployment, map[string]any{"deployment": c.deployment}
	paste := map[string]any{"deployment": c.deployment, "check": "cpu", "text": oldCPU}
	for name, who := range map[string]struct {
		c    *client
		code string
	}{
		"a project's owner": {member, "admin_only"}, "a viewer": {viewer, "admin_only"},
		"an admin's token that only reads":         {token(map[string]any{"type": "pat", "scopes": []string{"read"}}), "token_limited"},
		"an admin's token of a project":            {token(map[string]any{"type": "prj", "projectId": c.p.Project.ID}), "token_limited"},
		"an admin's token without instance:manage": {token(map[string]any{"type": "pat", "scopes": []string{"read", "stage", "deploy"}}), "token_limited"},
	} {
		var l fixChecks
		who.c.ok("GET", list, nil, &l)
		if l.Machine.CanRun || l.Machine.Code != who.code || l.Machine.Why == "" || l.Machine.Name != "" {
			t.Errorf("%s is told %+v", name, l.Machine)
		}
		who.c.fails(403, who.code, "POST", "/v1/fixes/checks/cpu/run", run)
		who.c.fails(403, who.code, "POST", "/v1/fixes/checks/cpu/run", map[string]any{"node": "server"})
		// Pasting is for everybody who sees the deployment.
		var out fixOutput
		if who.c.ok("POST", "/v1/fixes/outputs", paste, &out); !out.Pasted || !strings.HasPrefix(out.Line, "x86-64-v2, no AVX2") {
			t.Errorf("%s pasted and got %+v", name, out)
		}
	}
	// What is masked says which guess is a secret of the environment, so only who may change it gets that.
	for who, masked := range map[*client]int{viewer: 0, member: 1} {
		var out fixOutput
		if who.ok("POST", "/v1/fixes/outputs", map[string]any{"deployment": c.deployment, "text": "is it " + sealedNote}, &out); out.Masked != masked {
			t.Errorf("masked %d, want %d: %q", out.Masked, masked, out.Output)
		}
	}
	for _, r := range [][2]string{{"GET", list}, {"POST", "/v1/fixes/outputs"}} {
		var body any
		if r[0] == "POST" {
			body = paste
		}
		stranger.fails(404, "", r[0], r[1], body)
	}
	stranger.fails(403, "admin_only", "POST", "/v1/fixes/checks/cpu/run", run)
	if res := h.client().do("POST", "/v1/fixes/checks/cpu/run", run, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("signed out: %d", res.StatusCode)
	}
	if n := ag.runs.Load(); n != 0 {
		t.Fatalf("a machine was looked at %d times", n)
	}
	admin := h.user(c.owner, "anna@example.com", "admin")
	admin.ok("POST", "/v1/fixes/checks/cpu/run", run, nil)
	token(map[string]any{"type": "pat"}).ok("POST", "/v1/fixes/checks/cpu/run", run, nil)
}

// Everything that can stop a run says why, and what to do.
func TestFixCheckRefusals(t *testing.T) {
	ag := &checkAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	run := func(id string) string { return "/v1/fixes/checks/" + id + "/run" }
	for _, id := range []string{"nope", "CPU", "lscpu", "cpu%3Bid", "%2e%2e%2fcpu", "cpu%20--extended"} {
		owner.fails(404, "check_not_found", "POST", run(id), map[string]any{})
	}
	for _, port := range []any{nil, 0} {
		owner.fails(422, "port_needed", "POST", run("listeners-port"), map[string]any{"port": port})
	}
	owner.fails(422, "", "POST", run("listeners-port"), map[string]any{"port": 65536})
	owner.fails(422, "", "POST", run("listeners-port"), map[string]any{"port": "80;id"})
	owner.fails(422, "", "POST", run("cpu"), map[string]any{"command": "id"}) // no such field: nothing but the id says what runs
	owner.fails(404, "", "POST", run("cpu"), map[string]any{"deployment": "dep_gone"})
	owner.fails(404, "node_not_found", "POST", run("cpu"), map[string]any{"node": "nd_gone"})
	if n := ag.runs.Load(); n != 0 {
		t.Fatalf("the agent was asked %d times", n)
	}

	for name, c := range map[string]struct {
		err    error
		status int
		code   string
		says   []string
	}{
		"older":     {connect.NewError(connect.CodeUnimplemented, errors.New("unknown")), 409, "agent_too_old", []string{"kild-agent", "paste"}},
		"off there": {connect.NewError(connect.CodeFailedPrecondition, errors.New("checks are turned off on this machine: set agent.checks.enabled to true in its agent.yaml and restart the kild agent")), 409, "check_refused", []string{"agent.checks.enabled", "paste"}},
		"twice":     {connect.NewError(connect.CodeAborted, errors.New("this check runs on this machine right now")), 409, "check_running", []string{"again"}},
		"stopped":   {connect.NewError(connect.CodeUnavailable, errors.New("dial unix /run/kild/agent.sock: connect: no such file or directory")), 503, "agent_unreachable", []string{"kild-agent", "agent.sock", "paste"}},
		"hangs":     {connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded), 504, "check_timeout", []string{"fixes.checks.timeout", "paste"}},
	} {
		ag.answer = func(context.Context, string, int, time.Duration, int) (*agentv1.RunCheckResponse, error) {
			return nil, c.err
		}
		p := owner.fails(c.status, c.code, "POST", run("cpu"), map[string]any{})
		for _, s := range c.says {
			if !strings.Contains(p.Detail, s) {
				t.Errorf("%s: %q does not name %s", name, p.Detail, s)
			}
		}
	}

	// A program that is missing, failed or was ended is an output like any other.
	ag.answer = func(context.Context, string, int, time.Duration, int) (*agentv1.RunCheckResponse, error) {
		return &agentv1.RunCheckResponse{Commands: []string{"lscpu"}, Output: []byte("lscpu: not installed\n"), ExitCode: 127, Missing: "lscpu is not installed on this machine. Install util-linux"}, nil
	}
	var out fixOutput
	if owner.ok("POST", run("cpu"), map[string]any{}, &out); out.ExitCode != 127 || !strings.Contains(out.Missing, "util-linux") {
		t.Errorf("a missing program: %+v", out)
	}

	// Only so many at once, and one that ended makes room.
	h.set("fixes.checks.max_parallel", 1)
	started, end := make(chan struct{}), make(chan struct{})
	ag.answer = func(context.Context, string, int, time.Duration, int) (*agentv1.RunCheckResponse, error) {
		close(started)
		<-end
		return &agentv1.RunCheckResponse{}, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); owner.do("POST", run("cpu"), map[string]any{}, nil) }()
	<-started
	if p := owner.fails(429, "too_many_checks", "POST", run("clock"), map[string]any{}); !strings.Contains(p.Detail, "fixes.checks.max_parallel") {
		t.Errorf("got %q", p.Detail)
	}
	close(end)
	<-done
	ag.answer = nil
	owner.ok("POST", run("clock"), map[string]any{}, nil)

	h.set("fixes.checks.enabled", false)
	before := ag.runs.Load()
	owner.fails(409, "checks_off", "POST", run("cpu"), map[string]any{})
	var list fixChecks
	if owner.ok("GET", "/v1/fixes/checks", nil, &list); list.Machine.CanRun || list.Machine.Code != "checks_off" || !strings.Contains(list.Machine.Why, "fixes.checks.enabled") {
		t.Errorf("off: %+v", list.Machine)
	}
	if ag.runs.Load() != before {
		t.Error("it ran though it is off")
	}
}

// Nothing runs that the audit log does not know of.
func TestFixCheckUnrecorded(t *testing.T) {
	ag := &checkAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	db, err := sql.Open("sqlite", filepath.Join(h.dir, "k.db")+"?_pragma=busy_timeout(5000)") // the server writes too
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TRIGGER no_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	owner.fails(503, "not_recorded", "POST", "/v1/fixes/checks/cpu/run", map[string]any{})
	if n := ag.runs.Load(); n != 0 {
		t.Fatalf("it ran %d times", n)
	}
	if _, err := db.Exec(`DROP TRIGGER no_audit`); err != nil {
		t.Fatal(err)
	}
	owner.ok("POST", "/v1/fixes/checks/cpu/run", map[string]any{}, nil)
}

// Closing the sheet ends the request, and with it the check.
func TestFixCheckClosed(t *testing.T) {
	ag := &checkAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	started, ended := make(chan struct{}), make(chan struct{})
	ag.answer = func(ctx context.Context, _ string, _ int, _ time.Duration, _ int) (*agentv1.RunCheckResponse, error) {
		close(started)
		<-ctx.Done()
		close(ended)
		return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
	}
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+"/v1/fixes/checks/cpu/run", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	go func() {
		if res, err := owner.hc.Do(req); err == nil {
			_ = res.Body.Close()
		}
	}()
	<-started
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the check goes on though nobody waits for it")
	}
}

// Without an agent (a development server, Windows, macOS) nothing runs, and pasting still works.
func TestFixCheckWithoutAgent(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var list fixChecks
	owner.ok("GET", "/v1/fixes/checks", nil, &list)
	if list.Machine.CanRun || list.Machine.Code != "no_agent" || !strings.Contains(list.Machine.Why, "paste") || len(list.Checks) == 0 {
		t.Fatalf("got %+v", list.Machine)
	}
	owner.fails(503, "no_agent", "POST", "/v1/fixes/checks/cpu/run", map[string]any{})
	var out fixOutput
	if owner.ok("POST", "/v1/fixes/outputs", map[string]any{"text": oldCPU, "check": "cpu"}, &out); !strings.HasPrefix(out.Line, "x86-64-v2") {
		t.Fatalf("got %+v", out)
	}
}

func TestFixPaste(t *testing.T) {
	h := newHarness(t)
	c := h.crashed()
	paste := func(text, check string) (out fixOutput) {
		c.owner.ok("POST", "/v1/fixes/outputs", map[string]any{"text": text, "check": check, "deployment": c.deployment}, &out)
		return out
	}
	out := paste("\x1b[32m\n\n  hello \x1b[0m\r\n\u202egnp.exe\x00\nNOTE="+sealedNote+"\nkey sk-ant-api03-"+strings.Repeat("a", 60)+"\n", "")
	if out.Line != "hello" || !out.Pasted || out.Masked < 2 || strings.ContainsAny(out.Output, "\x1b\x00\r\u202e") || strings.Contains(out.Output, sealedNote) || strings.Contains(out.Output, "sk-ant-api03") {
		t.Errorf("got %+v", out)
	}
	if out := paste("nothing of a processor", "cpu"); out.Line != "nothing of a processor" {
		t.Errorf("the wrong text pasted: %q", out.Line)
	}
	if out := paste("x", "no such check"); out.Line != "x" {
		t.Errorf("a check that is none: %q", out.Line)
	}
	for _, empty := range []string{" \n\t\n", "\x1b[0m\x1b[K", "\x00"} {
		c.owner.fails(422, "empty", "POST", "/v1/fixes/outputs", map[string]any{"text": empty})
	}
	h.set("fixes.paste.max_bytes", 1024)
	if p := c.owner.fails(413, "too_large", "POST", "/v1/fixes/outputs", map[string]any{"text": strings.Repeat("line\n", 1000)}); !strings.Contains(p.Detail, "fixes.paste.max_bytes") {
		t.Errorf("got %q", p.Detail)
	}
	c.owner.fails(404, "", "POST", "/v1/fixes/outputs", map[string]any{"text": "x", "deployment": "dep_gone"})

	// It is stored nowhere, also not to answer a repeated request with.
	const mark = "only-in-this-text"
	res := c.owner.do("POST", "/v1/fixes/outputs", map[string]any{"text": mark}, nil, "Idempotency-Key: paste")
	if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("%d, Cache-Control %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	files, _ := filepath.Glob(filepath.Join(h.dir, "k.db*"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && bytes.Contains(b, []byte(mark)) {
			t.Errorf("%s holds what was pasted", filepath.Base(f))
		}
	}
}

// Given a deployment, a check runs on the machine it failed on, and on none when that is not known.
func TestFixCheckWhereItFailed(t *testing.T) {
	ag := &checkAgent{}
	h := nodeHarness(t, func(o *api.Options) { o.Agent = ag })
	c := h.crashed() // while there was only this machine
	var asked atomic.Int32
	m := c.owner.node("berlin", func(m *nodetest.Machine) {
		m.Check = func(context.Context, *agentv1.RunCheckRequest) (*agentv1.RunCheckResponse, error) {
			asked.Add(1)
			return &agentv1.RunCheckResponse{Commands: []string{"lscpu"}, Output: []byte(oldCPU)}, nil
		}
	})
	failed := func(snapshot string) string {
		d := &domain.Deployment{EnvironmentID: c.p.Environment.ID, ResourceID: c.res, Revision: 1, State: domain.DeployFailed, Snapshot: json.RawMessage(snapshot)}
		if err := h.st.CreateDeployment(store.WithActor(t.Context(), "system"), d); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	const run = "/v1/fixes/checks/cpu/run"
	on := failed(`{"node":"` + m.ID + `","nodeName":"berlin"}`)
	for dep, want := range map[string]string{on: m.ID, c.deployment: "server"} {
		var out fixOutput
		if c.owner.ok("POST", run, map[string]any{"deployment": dep}, &out); out.Node != want {
			t.Errorf("it failed on %s, and the check ran on %s", want, out.Node)
		}
	}
	if asked.Load() != 1 || ag.runs.Load() != 1 {
		t.Fatalf("berlin was asked %d times, this server %d times", asked.Load(), ag.runs.Load())
	}
	// Which form of a check another machine runs, only its agent knows: all of them are named.
	var list fixChecks
	if c.owner.ok("GET", "/v1/fixes/checks?deployment="+on, nil, &list); list.Machine.Name != "berlin" || !slices.Equal(list.oneOf(), []string{"clock", "containerd-log", "incus-log"}) {
		t.Errorf("%+v, one of several: %v", list.Machine, list.oneOf())
	}

	for _, snapshot := range []string{`{}`, `{"foreign":true}`, `{"foreign":true,"node":"server"}`} {
		dep := failed(snapshot)
		if p := c.owner.fails(409, "unknown_machine", "POST", run, map[string]any{"deployment": dep}); !strings.Contains(p.Detail, "paste") {
			t.Errorf("%s: %q", snapshot, p.Detail)
		}
		if c.owner.ok("GET", "/v1/fixes/checks?deployment="+dep, nil, &list); list.Machine.CanRun || list.Machine.Code != "unknown_machine" {
			t.Errorf("%s: %+v", snapshot, list.Machine)
		}
	}
	if asked.Load() != 1 || ag.runs.Load() != 1 {
		t.Errorf("a machine was guessed: berlin was asked %d times, this server %d times", asked.Load(), ag.runs.Load())
	}
}

// A machine that somebody else took over answers what it likes.
func TestFixCheckHostileNode(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	h.set("fixes.checks.max_output_bytes", 8192)
	const esc = "\x1b]0;you were hacked\x07\x1b[2J\u202e"
	m := owner.node("berlin", func(m *nodetest.Machine) {
		m.Check = func(_ context.Context, r *agentv1.RunCheckRequest) (*agentv1.RunCheckResponse, error) {
			if r.Id == "clock" {
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(esc+strings.Repeat("no ", 5000)))
			}
			return &agentv1.RunCheckResponse{Commands: slices.Repeat([]string{esc + strings.Repeat("rm ", 1000)}, 500), Output: bytes.Repeat([]byte(esc+"line\n"), 100_000), Missing: esc + strings.Repeat("install me\n", 1000)}, nil
		}
	})
	var out fixOutput
	owner.ok("POST", "/v1/fixes/checks/cpu/run", map[string]any{"node": m.ID}, &out)
	all := out.Output + out.Line + out.Missing + strings.Join(out.Commands, "")
	if len(out.Output) > 8192 || !out.Truncated || len(out.Commands) > 8 || len(out.Missing) > 600 || len(strings.Join(out.Commands, "")) > 8*600 || strings.ContainsAny(all, "\x1b\x07\u202e") || !strings.Contains(all, "line") {
		t.Errorf("%d bytes, cut %v, %d commands, missing %d bytes: %.200q", len(out.Output), out.Truncated, len(out.Commands), len(out.Missing), all)
	}
	if p := owner.fails(409, "check_refused", "POST", "/v1/fixes/checks/clock/run", map[string]any{"node": m.ID}); len(p.Detail) > 1000 || strings.ContainsAny(p.Detail, "\x1b\x07\u202e") {
		t.Errorf("%d bytes: %.200q", len(p.Detail), p.Detail)
	}
}

// A check runs on the machine the deployment failed on, wherever that is, and says so when it can't.
func TestFixCheckOnNode(t *testing.T) {
	ag := &checkAgent{}
	h := nodeHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	var said atomic.Value
	hang := make(chan struct{}, 1)
	m := owner.node("berlin", func(m *nodetest.Machine) {
		m.Check = func(ctx context.Context, r *agentv1.RunCheckRequest) (*agentv1.RunCheckResponse, error) {
			said.Store(fmt.Sprintf("%s %d", r.Id, r.Port))
			if r.Id == "clock" {
				hang <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &agentv1.RunCheckResponse{Commands: []string{"lscpu"}, Output: []byte(oldCPU)}, nil
		}
	})
	on := func(id string) map[string]any { return map[string]any{"node": id} }
	var out fixOutput
	owner.ok("POST", "/v1/fixes/checks/cpu/run", on(m.ID), &out)
	if out.Node != m.ID || out.NodeName != "berlin" || said.Load() != "cpu 0" || ag.runs.Load() != 0 {
		t.Fatalf("got %+v, it was asked %v, and this server %d times", out, said.Load(), ag.runs.Load())
	}
	out = fixOutput{}
	owner.ok("POST", "/v1/fixes/checks/listeners-port/run", map[string]any{"node": "berlin", "port": 8080}, &out) // by its name
	if out.Node != m.ID || out.NodeName != "berlin" || said.Load() != "listeners-port 8080" {
		t.Errorf("by its name: %+v, it was asked %v", out, said.Load())
	}

	// Its network goes in the middle of a run.
	gone := make(chan problem, 1)
	go func() {
		var p problem
		owner.do("POST", "/v1/fixes/checks/clock/run", on(m.ID), &p)
		gone <- p
	}()
	<-hang
	m.Cut()
	if p := <-gone; p.Code != "node_went_away" && p.Code != "node_unreachable" || !strings.Contains(p.Detail, "berlin") || !strings.Contains(p.Detail, "paste") {
		t.Errorf("the machine went away: %+v", p)
	}
	owner.waitNode(m.ID, func(n nodeView) bool { return !n.Usable || n.State != "ready" })
	p := owner.fails(503, "node_unreachable", "POST", "/v1/fixes/checks/cpu/run", on(m.ID))
	if !strings.Contains(p.Detail, "paste") {
		t.Errorf("offline: %q", p.Detail)
	}

	// An older agent has no such call.
	old := owner.node("paris")
	if p := owner.fails(409, "agent_too_old", "POST", "/v1/fixes/checks/cpu/run", on(old.ID)); !strings.Contains(p.Detail, "kild nodes update paris") {
		t.Errorf("older: %q", p.Detail)
	}
	owner.ok("DELETE", "/v1/nodes/paris?confirm=paris&work=leave", nil, nil)
	owner.fails(404, "node_not_found", "POST", "/v1/fixes/checks/cpu/run", on(old.ID))
}
