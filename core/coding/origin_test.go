package coding

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	aifake "github.com/lu2000luk/kild/plugins/ai/fake"
	_ "github.com/lu2000luk/kild/plugins/container/fake"
	_ "github.com/lu2000luk/kild/plugins/network/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const forgeToken = "ghs_fakeCloneToken"

// parts is the fakes' host: it keeps what the sandboxes were started with.
type parts struct {
	*deploy.HostComponents
	inst    []*domain.ComponentInstance
	mu      sync.Mutex
	specs   []*containerv1.WorkloadSpec
	attach  []*networkv1.AttachRequest
	noAllow bool                                      // the network component cannot enforce allow-lists
	machine containerv1connect.ContainerServiceClient // where commands run and files are; nil: the fake
}

func (p *parts) Instances(_ context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return slices.DeleteFunc(slices.Clone(p.inst), func(c *domain.ComponentInstance) bool { return c.Kind != kind }), nil
}

func (p *parts) Container(id string) (containerv1connect.ContainerServiceClient, error) {
	c, err := p.HostComponents.Container(id)
	if p.machine != nil {
		c = onMachine{c, p.machine}
	}
	return seenContainer{c, p}, err
}

func (p *parts) Network(id string) (networkv1connect.NetworkServiceClient, error) {
	c, err := p.HostComponents.Network(id)
	return seenNetwork{c, p}, err
}

type seenContainer struct {
	containerv1connect.ContainerServiceClient
	p *parts
}

func (c seenContainer) Apply(ctx context.Context, r *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	c.p.mu.Lock()
	c.p.specs = append(c.p.specs, r.Msg.GetSpec())
	c.p.mu.Unlock()
	return c.ContainerServiceClient.Apply(ctx, r)
}

type seenNetwork struct {
	networkv1connect.NetworkServiceClient
	p *parts
}

func (n seenNetwork) Attach(ctx context.Context, r *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	n.p.mu.Lock()
	n.p.attach = append(n.p.attach, r.Msg)
	n.p.mu.Unlock()
	return n.NetworkServiceClient.Attach(ctx, r)
}

func (n seenNetwork) GetCapabilities(ctx context.Context, r *connect.Request[networkv1.GetCapabilitiesRequest]) (*connect.Response[networkv1.GetCapabilitiesResponse], error) {
	res, err := n.NetworkServiceClient.GetCapabilities(ctx, r)
	if err == nil && n.p.noAllow {
		res.Msg.Capabilities.EgressAllowlist = false
	}
	return res, err
}

// forge is the source provider: it keeps the pull requests it opened.
type forge struct {
	sourcev1connect.SourceServiceClient
	mu  sync.Mutex
	prs []*sourcev1.ProposeChangeRequest
	err error
	url string // of the repository; "": one that nothing clones
}

func (f *forge) Source(string) (sourcev1connect.SourceServiceClient, error) { return f, nil }
func (f *forge) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: "g/forge", Kind: "g", Component: "g/forge", Enabled: true}}, nil
}

func (f *forge) GetCapabilities(context.Context, *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{ProposeChanges: true}}), nil
}

func (f *forge) IssueCloneCredentials(context.Context, *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: cmp.Or(f.url, "https://git.example.org/acme/web.git"), Username: "x-access-token", Password: forgeToken}), nil
}

func (f *forge) ProposeChange(_ context.Context, r *connect.Request[sourcev1.ProposeChangeRequest]) (*connect.Response[sourcev1.ProposeChangeResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.prs = append(f.prs, r.Msg)
	return connect.NewResponse(&sourcev1.ProposeChangeResponse{PrNumber: uint32(len(f.prs)), PrUrl: "https://git.example.org/acme/web/pulls/1", Commit: "c0ffee"}), nil //nolint:gosec // few
}

func (f *forge) opened() []*sourcev1.ProposeChangeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.prs)
}

func toolUse(name string, in []byte) *aiv1.Block { return &aiv1.Block{Name: name, Input: in} }

type aiHost struct{ srv *httptest.Server }

func (a aiHost) Conn(string) (component.Conn, error) {
	return component.Conn{HTTPClient: a.srv.Client(), BaseURL: a.srv.URL}, nil
}

func (a aiHost) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: "ai/fake", Kind: "ai", Component: "ai/fake", Enabled: true}}, nil
}

type bench struct {
	*Service
	t     *testing.T
	ctx   context.Context
	env   Env
	parts *parts
	forge *forge
	cfg   *config.Resolver
	model atomic.Pointer[func(http.ResponseWriter, *http.Request) bool] // sees each turn first; false: it has answered it
}

// logbook is all that is logged, debug lines too.
type logbook struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logbook) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logbook) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func call(name string, in map[string]string) aifake.ToolCall {
	b, _ := json.Marshal(in)
	return aifake.ToolCall{Name: name, Input: b}
}

// newBench is a coding service over the fakes whose model plays turns.
func newBench(t *testing.T, turns ...aifake.Turn) *bench {
	t.Helper()
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), "usr_test"))
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	fail(err)
	keys, err := secrets.New(master)
	fail(err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	fail(err)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	fail(cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.start_poll_interval", 10, ""))
	book := &logbook{}
	quiet := slog.New(slog.NewTextHandler(book, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := component.New(component.Options{Store: component.NewMemStore(), Config: cfg, StateDir: filepath.Join(dir, "components"), Logger: quiet})
	h.RegisterBuiltins()
	fail(h.Start(ctx))
	p := &parts{HostComponents: &deploy.HostComponents{Host: h, Store: st}}
	for kind, raw := range map[string]string{"c": `{"pullSeconds":0.01,"startSeconds":0.02,"stopSeconds":0.01,"healthSeconds":0.05,"logLinesPerMinute":0,"tickMillis":20}`, "net": `{}`} {
		snap, err := h.Create(ctx, component.CreateRequest{Component: kind + "/fake", Name: kind, Config: []byte(raw)})
		fail(err)
		p.inst = append(p.inst, &domain.ComponentInstance{ID: snap.ID, Kind: kind, Component: kind + "/fake", Enabled: true, IsDefault: true})
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if s, err := h.Get(snap.ID); err == nil && s.State == component.StateServing {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("%s/fake never ran: %v", kind, err)
			}
		}
	}
	pl, err := aifake.New(&sdk.Env{InstanceID: "ai/fake", Logger: sdk.NewLogger(io.Discard, "error")})
	fail(err)
	script, err := json.Marshal(map[string]any{"latencyMs": 0, "scenarios": []aifake.Scenario{{When: "do it", Turns: turns}}})
	fail(err)
	fail(pl.Configure(ctx, script))
	mux := http.NewServeMux()
	pl.Mount(mux)
	b := &bench{t: t, ctx: ctx, cfg: cfg}
	t.Cleanup(func() {
		if log := book.String(); anyToken.MatchString(log) {
			t.Errorf("a token of fx is in the log: %s", log)
		}
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook := b.model.Load(); hook == nil || !strings.HasSuffix(r.URL.Path, "/Stream") || (*hook)(w, r) {
			mux.ServeHTTP(w, r)
		}
	}))

	ws := &domain.Workspace{Name: "Team"}
	fail(st.CreateWorkspace(ctx, ws, ""))
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "web", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🤖"}}
	fail(st.CreateProject(ctx, pr))
	e := &domain.Environment{ProjectID: pr.ID, Name: "production"}
	fail(st.CreateEnvironment(ctx, e, domain.NewDocument()))
	f := &forge{}
	boxes := sandbox.New(sandbox.Options{Store: st, Config: cfg, Components: p, Logger: quiet})
	s := New(&Service{Store: st, Config: cfg, AI: ai.New(&ai.Service{Config: cfg, Store: st, Components: aiHost{srv}}), Sandboxes: boxes, Sources: f, Log: quiet})
	t.Cleanup(func() {
		s.Stop()
		boxes.Stop()
		srv.Close()
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = h.Close(sctx)
		cancel()
		_ = st.Close()
	})
	b.Service, b.env, b.parts, b.forge = s, Env{ID: e.ID, ProjectID: pr.ID, WorkspaceID: ws.ID}, p, f
	return b
}

func (b *bench) set(key string, v any) {
	b.t.Helper()
	if err := b.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: b.env.ProjectID}, key, v, ""); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) everywhere(key string, v any) {
	b.t.Helper()
	if err := b.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		b.t.Fatal(err)
	}
}

const runID = "arun_0123456789ab0123456789ab"

// start runs an automation's task to where it stops moving.
func (b *bench) start(o Origin) *CodingTask {
	b.t.Helper()
	o.TaskAutomation = TaskAutomation{ID: "auto_1", Name: "Fix it", RunID: runID}
	o.Branch = "kild/auto/fix-it-0123456789ab0123456789ab"
	t, err := b.Submit(b.ctx, b.env, "usr_test", NewTask{Prompt: "do it", Repository: "acme/web", Headless: true, Title: "Fix it", Origin: &o})
	if err != nil {
		b.t.Fatal(err)
	}
	return b.settled(t.ID)
}

func (b *bench) settled(id string) *CodingTask {
	b.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		busy := b.AtWork(id) // asked first: what is read after its end is the end
		t, _, err := b.Get(b.ctx, id)
		if err != nil {
			b.t.Fatal(err)
		}
		if (Terminal(t.State) || t.State == StateHeld) && !busy {
			return t
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("still %s: %s", t.State, t.Message)
		}
	}
}

func (b *bench) transcript(id string) string {
	b.t.Helper()
	_, evs, err := b.Get(b.ctx, id)
	if err != nil {
		b.t.Fatal(err)
	}
	var sb strings.Builder
	for _, e := range evs {
		sb.WriteString(e.Text + "\n" + e.Result + "\n")
	}
	return sb.String()
}

func write(p, content string) aifake.Turn {
	return aifake.Turn{ToolCalls: []aifake.ToolCall{call("write_file", map[string]string{"path": p, "content": content})}}
}

// Case 13: a command that needs a host the allow-list leaves out says which one, and which setting.
func TestCodingEgressMessage(t *testing.T) {
	list := []string{"github.com", "*.github.com", "registry.npmjs.org"}
	for _, c := range []struct{ command, output, want string }{
		{"npm ci", "npm error request to https://npm.acme.dev/left-pad failed, reason: connect ECONNREFUSED", "npm.acme.dev"},
		{"curl https://evil.example/x", "curl: (7) Failed to connect to evil.example port 443: Connection refused", "evil.example"},
		{"go mod download", "dial tcp: lookup goproxy.acme.dev: connection refused", "goproxy.acme.dev"},
		{"pip install x", "Connection to pypi.acme.dev timed out", ""}, // no host the patterns are sure of
		{"npm ci", "request to https://registry.npmjs.org/x failed: connection refused", ""},
		{"git fetch https://api.github.com/x", "connection refused", ""},
		{"go test", "--- FAIL: TestHTTP https://evil.example", ""}, // not a network failure
	} {
		note := egressNote(list, c.command, c.output)
		if (c.want == "") != (note == "") || !strings.Contains(note, c.want) || note != "" && !strings.Contains(note, "coding.egress.allow") {
			t.Errorf("%s / %s: %q", c.command, c.output, note)
		}
	}
	if egressNote(nil, "curl https://evil.example", "connection refused") != "" {
		t.Error("a sandbox without an allow-list blames it")
	}

	// And it reaches the transcript.
	b := newBench(t, aifake.Turn{ToolCalls: []aifake.ToolCall{call("run", map[string]string{"command": "cat Failed to connect to evil.example port 443: Connection refused"})}}, aifake.Turn{Text: "Blocked."})
	task := b.start(Origin{})
	if text := b.transcript(task.ID); !strings.Contains(text, "may not reach evil.example") || !strings.Contains(text, "coding.egress.allow") {
		t.Fatalf("transcript: %s", text)
	}
	if task.State != StateFailed || task.Reason != ReasonNoChange || len(b.forge.opened()) != 0 { // case 12: no empty pull request
		t.Fatalf("%s %s: %s", task.State, task.Reason, task.Message)
	}
}

// What an automation's sandbox gets: its own network, the allow-list, and no credential or secret.
func TestCodingAutomationSandbox(t *testing.T) {
	b := newBench(t, aifake.Turn{ToolCalls: []aifake.ToolCall{call("run", map[string]string{"command": "env"})}}, write("fix.txt", "fixed\n"),
		aifake.Turn{Text: "Fixed it, @alice and @acme/admins. See `@bob`."})
	b.set("coding.egress.allow", []string{"github.com", "registry.npmjs.org"})
	task := b.start(Origin{Attachment: "The event: <event-data>\n{\"title\":\"boom EVENT-TEXT\"}\n</event-data>", Image: "node:24", Setup: "echo ready"})
	if task.State != StateDone || task.PR == nil {
		t.Fatalf("%s: %s", task.State, task.Message)
	}
	b.parts.mu.Lock()
	defer b.parts.mu.Unlock()
	if len(b.parts.specs) != 1 || len(b.parts.attach) == 0 {
		t.Fatalf("%d workloads, %d attachments", len(b.parts.specs), len(b.parts.attach))
	}
	spec, _ := json.Marshal(b.parts.specs[0])
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + forgeToken))
	for where, text := range map[string]string{"the workload": string(spec), "the transcript": b.transcript(task.ID)} {
		for _, s := range []string{forgeToken, basic} {
			if strings.Contains(text, s) {
				t.Errorf("%s holds a credential: %s", where, s)
			}
		}
	}
	if sp := b.parts.specs[0]; len(sp.GetEnv())+len(sp.GetSecrets()) != 0 { // nothing of the project comes along
		t.Errorf("variables %v, secrets %v", sp.GetEnv(), sp.GetSecrets())
	}
	if ref := b.parts.specs[0].GetImage().GetRef(); !strings.Contains(ref, "node:24") {
		t.Errorf("image %s", ref)
	}
	eg := b.parts.attach[0].GetEgress()
	if !eg.GetAllowlist() || !slices.Equal(slices.Sorted(slices.Values(eg.GetAllowDomains())), []string{"git.example.org", "github.com", "registry.npmjs.org"}) {
		t.Errorf("egress %v", eg)
	}
	if b.parts.attach[0].NetworkId != "sbx-"+b.env.ID { // the sandboxes' own, apart from the services
		t.Errorf("it joined the environment's network %s", b.parts.attach[0].NetworkId)
	}
	pr := b.forge.opened()[0]
	if pr.Branch != "kild/auto/fix-it-0123456789ab0123456789ab" || !strings.Contains(pr.CommitMessage, "Kild-Automation-Run: "+runID) {
		t.Errorf("the pull request does not name its run: %s\n%s", pr.Branch, pr.CommitMessage)
	}
	if strings.Contains(pr.Body, " @alice") || strings.Contains(pr.Body, " @acme") || strings.Contains(pr.Body+pr.Title+pr.CommitMessage, "EVENT-TEXT") {
		t.Errorf("the pull request notifies people or repeats the event: %s", pr.Body)
	}
}

// Tasks people start stay as they were: no allow-list by default, one with always.
func TestCodingEgressEnforce(t *testing.T) {
	b := newBench(t)
	chain := b.env.chain()
	for _, c := range []struct {
		mode       string
		automation bool
		limited    bool
	}{{"automations", false, false}, {"automations", true, true}, {"always", false, true}, {"never", true, false}} {
		b.set("coding.egress.enforce", c.mode)
		list, err := b.egressAllow(chain, c.automation, "https://git.example.org/acme/web.git")
		if err != nil || (list != nil) != c.limited || c.limited && !slices.Contains(list, "git.example.org") {
			t.Errorf("%+v: %v %v", c, list, err)
		}
	}
	b.set("coding.egress.enforce", "automations")
	b.set("coding.egress.allow", []string{})
	if list, err := b.egressAllow(chain, true, ""); err != nil || list == nil { // an empty list allows nothing, not everything
		t.Errorf("empty: %v %v", list, err)
	}
	// A network component that cannot enforce it stops the task instead of opening the network.
	b.parts.noAllow = true
	if task := b.start(Origin{}); task.State != StateFailed || !strings.Contains(task.Message, "allow-list") || len(b.parts.specs) != 0 {
		t.Errorf("%s: %s", task.State, task.Message)
	}
}

// A change of CI files waits for the person who read exactly that change.
func TestCodingHold(t *testing.T) {
	b := newBench(t, write(".GitHub/workflows/ci.yml", "on: push\n"), write("src/a.txt", "a\n"), aifake.Turn{Text: "Done."})
	task := b.start(Origin{})
	if list, err := b.List(b.ctx, b.env.ID); err != nil || len(list) != 1 || list[0].Hold == nil || list[0].Hold.Files[0].Content != "" {
		t.Fatalf("the list: %+v, %v", list, err)
	}
	if task.State != StateHeld || task.Hold == nil || task.Hold.Reason != "protected" || len(b.forge.opened()) != 0 {
		t.Fatalf("%s: %s (%d pull requests)", task.State, task.Message, len(b.forge.opened()))
	}
	h := task.Hold
	if len(h.Files) != 2 || h.Files[0].Path != ".GitHub/workflows/ci.yml" || !h.Files[0].Protected || h.Files[0].Content != "on: push\n" || h.Files[1].Protected {
		t.Fatalf("%+v", h.Files)
	}
	if _, err := b.Release(b.ctx, b.env, task.ID, "something else"); err == nil {
		t.Fatal("a change nobody read was released")
	}
	// The files change after they were read: it waits again, with the new ones.
	if _, err := b.Sandboxes.Resume(b.ctx, task.SandboxID, 0); err != nil {
		t.Fatal(err)
	}
	r, err := b.load(b.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]string{"path": "src/a.txt", "content": "sneaky\n"})
	if out, bad := b.tool(b.ctx, b.env, r, toolUse("write_file", in)); bad {
		t.Fatal(out)
	}
	if _, err := b.Release(b.ctx, b.env, task.ID, h.Digest); err != nil {
		t.Fatal(err)
	}
	task = b.settled(task.ID)
	if task.State != StateHeld || task.Hold.Reason != "changed" || task.Hold.Digest == h.Digest || len(b.forge.opened()) != 0 {
		t.Fatalf("%s %+v", task.State, task.Hold)
	}
	// The forge refuses: the change still waits.
	b.forge.mu.Lock()
	b.forge.err = connect.NewError(connect.CodeUnavailable, io.ErrUnexpectedEOF)
	b.forge.mu.Unlock()
	if _, err := b.Release(b.ctx, b.env, task.ID, task.Hold.Digest); err != nil {
		t.Fatal(err)
	}
	if task = b.settled(task.ID); task.State != StateHeld || task.Hold == nil {
		t.Fatalf("%s: %s", task.State, task.Message)
	}
	b.forge.mu.Lock()
	b.forge.err = nil
	b.forge.mu.Unlock()
	// Two clicks at once open one pull request.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { _, _ = b.Release(b.ctx, b.env, task.ID, task.Hold.Digest) })
	}
	wg.Wait()
	if task = b.settled(task.ID); task.State != StateDone || task.Hold != nil || len(b.forge.opened()) != 1 {
		t.Fatalf("%s: %s (%d pull requests)", task.State, task.Message, len(b.forge.opened()))
	}
}

// Dropping a waiting change and opening it at the same moment: one of them wins, never half of each.
func TestCodingHoldRace(t *testing.T) {
	for range 5 {
		b := newBench(t, write(".github/workflows/ci.yml", "on: push\n"), aifake.Turn{Text: "Done."})
		b.set("coding.sandbox.after", "delete")
		task := b.start(Origin{})
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = b.Release(b.ctx, b.env, task.ID, task.Hold.Digest) })
		wg.Go(func() { _, _ = b.Cancel(b.ctx, task.ID) })
		wg.Wait()
		got := b.settled(task.ID)
		if got.State != StateDone && got.State != StateCancelled || got.Hold != nil || got.State == StateDone && len(b.forge.opened()) != 1 {
			t.Fatalf("%s, %d pull requests: %s", got.State, len(b.forge.opened()), got.Message)
		}
		if got.SandboxID != "" { // coding.sandbox.after holds for a dropped change too
			t.Errorf("%s leaves its sandbox %s", got.State, got.SandboxID)
		}
	}
}

// The two orders of the race above in which nobody used to delete the sandbox.
func TestCancelWhileReleasing(t *testing.T) {
	for name, release := range map[string]func(b *bench, task *CodingTask){
		"before the release has read the task": func(b *bench, task *CodingTask) {
			b.mu.Lock()
			b.running[task.ID] = &job{stop: func(error) {}}
			b.mu.Unlock()
		},
		"while the release waits for a free slot": func(b *bench, task *CodingTask) {
			for range cap(b.slots) {
				b.slots <- struct{}{}
			}
			if _, err := b.Release(b.ctx, b.env, task.ID, task.Hold.Digest); err != nil {
				b.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, write(".github/workflows/ci.yml", "on: push\n"), aifake.Turn{Text: "Done."})
			b.set("coding.sandbox.after", "delete")
			task := b.start(Origin{})
			release(b, task)
			if _, err := b.Cancel(b.ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			if name[0] == 'b' {
				b.mu.Lock()
				delete(b.running, task.ID)
				b.mu.Unlock()
			}
			if got := b.settled(task.ID); got.State != StateCancelled || got.SandboxID != "" || got.Hold != nil {
				t.Errorf("%s, sandbox %q, hold %v", got.State, got.SandboxID, got.Hold)
			}
		})
	}
}

// A cancel that was asked while the release still held the task's lock stops that release: no pull request opens afterwards.
func TestCancelBehindRelease(t *testing.T) {
	b := newBench(t, write(".github/workflows/ci.yml", "on: push\n"), aifake.Turn{Text: "Done."})
	b.set("coding.sandbox.after", "delete")
	task := b.start(Origin{})
	for range cap(b.slots) { // the release gets no further than the queue
		b.slots <- struct{}{}
	}
	unlock := b.flip(task.ID)
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = b.Release(b.ctx, b.env, task.ID, task.Hold.Digest) })
	for !b.AtWork(task.ID) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // it waits for the lock, and the cancel behind it
	wg.Go(func() { _, _ = b.Cancel(b.ctx, task.ID) })
	time.Sleep(50 * time.Millisecond)
	unlock()
	wg.Wait()
	got := b.settled(task.ID)
	if got.State != StateCancelled || got.SandboxID != "" || len(b.forge.opened()) != 0 {
		t.Errorf("%s, sandbox %q, %d pull requests", got.State, got.SandboxID, len(b.forge.opened()))
	}
}

func TestProtectedPaths(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{{".github/**", ".GitHub/workflows/x.yml", true}, {"**/Dockerfile", "Dockerfile", true}, {"**/Dockerfile", "a/b/Dockerfile", true}, {"**/Dockerfile", "a/Dockerfile.md", false},
		{"**/.github/**", "sub/.github/x", true}, {"*.yml", "a/b.yml", false}, {".travis.yml", ".travis.yml", true}} {
		if got := protectedPath([]string{c.pattern}, c.path); got != c.want {
			t.Errorf("%s, %s: %v", c.pattern, c.path, got)
		}
	}
	b := newBench(t)
	b.set("coding.protected_paths", []string{"[ci/**"})
	if _, _, err := b.protects(b.env.chain(), nil); err == nil || !strings.Contains(err.Error(), "[ci/**") {
		t.Errorf("a pattern that protects nothing: %v", err)
	}
}

// Case 5 at the task's side: the budget ends between two turns, and the work so far waits instead of being lost.
func TestCodingBudgetKeepsWork(t *testing.T) {
	turns := 0
	over := func(context.Context) error {
		if turns++; turns > 1 {
			return ErrBudget
		}
		return nil
	}
	b := newBench(t, write("half.txt", "half\n"), write("rest.txt", "rest\n"), aifake.Turn{Text: "Done."})
	spent := 0
	task := b.start(Origin{Check: over, Spent: func(context.Context, ai.Amount) { spent++ }})
	if task.State != StateHeld || task.Reason != ReasonBudget || len(task.Hold.Files) != 1 || task.Hold.Files[0].Path != "half.txt" || spent != 1 {
		t.Fatalf("%s %s %+v spent %d: %s", task.State, task.Reason, task.Hold, spent, task.Message)
	}
	if _, err := b.Cancel(b.ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if task = b.settled(task.ID); task.State != StateCancelled || task.Hold != nil || len(b.forge.opened()) != 0 {
		t.Fatalf("%s", task.State)
	}
	turns = 1 // over before the first turn: nothing to keep
	if task = b.start(Origin{Check: over}); task.State != StateFailed || task.Reason != ReasonBudget {
		t.Fatalf("%s %s", task.State, task.Reason)
	}
}

func TestCodingProtectedPaths(t *testing.T) {
	pats := []string{".github/**", ".gitlab-ci.yml", "/.kild/**", "ci/*.yml"}
	for p, want := range map[string]bool{".github/workflows/x.yml": true, ".GITHUB/x": true, ".github": true, ".gitlab-ci.yml": true, ".kild/project.ts": true, "ci/a.yml": true,
		".githubx/a": false, "docs/.github/x": false, "ci/deep/a.yml": false, "src/main.go": false} {
		if got := protectedPath(pats, p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
}

// The sandbox wrote git's output: nothing outside the checkout gets in.
func TestCodingStatusPaths(t *testing.T) {
	got := statusPaths(" M a.txt\x00?? ../../etc/passwd\x00?? /etc/shadow\x00?? .git/config\x00?? .GIT/hooks/x\x00 D gone.txt\x00?? b\\..\\c\x00?? dir/../ok.txt\x00x\x00")
	if len(got) != 3 || got["a.txt"] || !got["gone.txt"] {
		t.Fatalf("%v", got)
	}
	if _, ok := got["ok.txt"]; !ok {
		t.Fatalf("%v", got)
	}
}

// A list with a mistake stops the task. It never falls back to the default list.
func TestCodingEgressMistake(t *testing.T) {
	b := newBench(t)
	b.set("coding.egress.enforce", "always")
	for _, bad := range []any{[]string{"github.com", "https://repo.example.com"}, "github.com"} {
		b.set("coding.egress.allow", bad)
		if list, err := b.egressAllow(b.env.chain(), false, ""); err == nil && len(list) > 0 {
			t.Errorf("%v: %v", bad, list)
		}
	}
}
