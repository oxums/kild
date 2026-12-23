package functions

// Compiling functions to WebAssembly (D363) against a builder that behaves as
// the contract says, with Kild's real registry for the components. What is
// pinned:
//
//	Turns
//	  - a newer compile of a function by the same user stops the older one, which has really ended before the newer one builds
//	  - three at once: the one in the middle never builds; another user's compile is left alone
//	Toolchains
//	  - a compile without one gets it and says how far it is; who else needs it waits for the same Get
//	  - a waiter that leaves does not stop it; cancel does, for everybody
//	  - one that is here is used by digest, so nothing is downloaded; without internet the error says what to do
//	Results
//	  - compiler errors are a result with file and line, not a failed build; trouble with the build is one with a message
//	  - over the limit, a core module, an import the runner lacks, nothing exported: refused with the cause and the fix
//	  - nothing changed: the last result, without a build; a deploy right after a compile builds nothing
//	Deployments
//	  - the snapshot has the files and the component's digest; a rollback compiles nothing, however much was compiled since
//	  - each function has a build cache of its own, under a name that says nothing and cannot be guessed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

// comp is a component that imports and exports the given interfaces.
func comp(imports, exports []string, pad int) []byte {
	leb := func(n int) []byte { return []byte{byte(n&0x7f | 0x80), byte(n>>7&0x7f | 0x80), byte(n >> 14)} }
	section := func(id byte, body []byte) []byte { return append(append([]byte{id}, leb(len(body))...), body...) }
	im, ex := []byte{byte(len(imports))}, []byte{byte(len(exports))}
	for _, n := range imports {
		im = append(append(append(im, 0, byte(len(n))), n...), 5, 0)
	}
	for _, n := range exports {
		ex = append(append(append(ex, 0, byte(len(n))), n...), 5, 0, 0)
	}
	out := []byte("\x00asm\x0d\x00\x01\x00")
	out = append(out, section(10, im)...)
	out = append(out, section(11, ex)...)
	return append(out, section(0, append([]byte{3, 'p', 'a', 'd'}, make([]byte, pad)...))...)
}

var (
	httpExport = []string{"wasi:http/incoming-handler@0.2.12"}
	runnerHas  = []string{"wasi:http@0.2", "wasi:clocks@0.2", "wasi:cli@0.2", "wasi:sockets@0.2", "wasi:io@0.2", "wasi:config@0.2.0-rc.1"}
)

// output is what a build leaves in /kild-function.
type output struct {
	wasm []byte
	out  string
	code string
	err  error // the build itself fails
}

// benchBuilder answers Build: toolchain images at once, compiles with next.
type benchBuilder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	mu        sync.Mutex
	images    map[string]output // by digest
	builds    []*builderv1.BuildRequest
	running   map[string]context.CancelFunc
	most      int // compiles at once
	cancelled []string
	toolGate  chan struct{} // nil: toolchains are ready at once
	toolErr   error
	gate      func(id string) <-chan struct{} // nil: compiles end at once
	slot      chan struct{}                   // nil: a compile has its place at once
	next      func(*builderv1.BuildRequest) output
}

func tool(r *builderv1.BuildRequest) bool { return strings.Contains(r.ImageRef, "/toolchains/") }

func (b *benchBuilder) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest], st *connect.ServerStream[builderv1.BuildResponse]) error {
	r := req.Msg
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.mu.Lock()
	if r.ImageRef == "" { // attaching to one that was cancelled
		_, on := b.running[r.BuildId]
		b.mu.Unlock()
		for on {
			time.Sleep(time.Millisecond)
			b.mu.Lock()
			_, on = b.running[r.BuildId]
			b.mu.Unlock()
		}
		return connect.NewError(connect.CodeCanceled, errors.New("cancelled"))
	}
	b.builds = append(b.builds, r)
	b.running[r.BuildId] = cancel
	n := 0
	for _, o := range b.builds {
		if _, on := b.running[o.BuildId]; on && !tool(o) {
			n++
		}
	}
	b.most = max(b.most, n)
	b.mu.Unlock()
	defer func() { b.mu.Lock(); delete(b.running, r.BuildId); b.mu.Unlock() }()

	var gate <-chan struct{}
	if tool(r) {
		if b.toolGate != nil {
			gate = b.toolGate
		}
		_ = st.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Progress{Progress: &builderv1.StepProgress{StepId: "a", CurrentBytes: 7 << 20, TotalBytes: 9 << 30}}})
	} else {
		if b.slot != nil {
			_ = st.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: "waiting for a build slot (2 running, maxParallel 2)"}}})
			<-b.slot
		}
		_ = st.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{StepId: "a"}}})
		if b.gate != nil {
			gate = b.gate(r.BuildId)
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			time.Sleep(20 * time.Millisecond) // stopping takes a moment
			return connect.NewError(connect.CodeCanceled, errors.New("cancelled"))
		}
	}
	out := output{}
	if tool(r) {
		if b.toolErr != nil {
			return connect.NewError(connect.CodeAborted, b.toolErr)
		}
	} else if out = b.next(r); out.err != nil {
		return connect.NewError(connect.CodeAborted, out.err)
	}
	sum := sha256.Sum256([]byte(r.ImageRef))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	b.mu.Lock()
	b.images[digest] = out
	b.mu.Unlock()
	_ = st.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: "\x1b[31mhello\x1b[0m\u202e from the build"}}})
	return st.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: &builderv1.BuildResult{ImageRef: r.ImageRef, Digest: digest}}})
}

func (b *benchBuilder) Cancel(_ context.Context, req *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cancelled = append(b.cancelled, req.Msg.BuildId)
	stop, on := b.running[req.Msg.BuildId]
	if on {
		stop()
	}
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: on}), nil
}

// compiles are the builds that were no toolchains.
func (b *benchBuilder) compiles() (out []*builderv1.BuildRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.builds {
		if !tool(r) {
			out = append(out, r)
		}
	}
	return out
}

// shelf is an ImageStore: repository:tag → digest.
type shelf struct {
	mu    sync.Mutex
	b     *benchBuilder
	gone  map[string]bool   // digests and tags
	moved map[string]string // repository:tag -> what somebody else pushed there
}

func (s *shelf) tags() map[string]string {
	out := map[string]string{}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, r := range s.b.builds {
		sum := sha256.Sum256([]byte(r.ImageRef))
		d := "sha256:" + hex.EncodeToString(sum[:])
		if _, made := s.b.images[d]; made && !s.gone[d] {
			_, name, _ := strings.Cut(r.ImageRef, "/")
			if _, tag, _ := strings.Cut(name, ":"); !s.gone[tag] {
				out[name] = d
			}
		}
	}
	maps.Copy(out, s.moved)
	return out
}

func (s *shelf) Resolve(_ context.Context, repo, ref string) (registry.Descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(ref, "sha256:") {
		s.b.mu.Lock()
		defer s.b.mu.Unlock()
		if _, made := s.b.images[ref]; made && !s.gone[ref] {
			return registry.Descriptor{Digest: ref}, nil
		}
		return registry.Descriptor{}, registry.ErrNotFound
	}
	if d := s.tags()[repo+":"+ref]; d != "" {
		return registry.Descriptor{Digest: d}, nil
	}
	return registry.Descriptor{}, registry.ErrNotFound
}
func (s *shelf) ImageSize(context.Context, string, string) (int64, error) { return 300 << 20, nil }
func (s *shelf) Tags(_ context.Context, repo string) (out []string, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.tags() {
		if tag, ok := strings.CutPrefix(name, repo+":"); ok {
			out = append(out, tag)
		}
	}
	return out, nil
}
func (s *shelf) Delete(_ context.Context, _, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gone[ref] = true
	return nil
}

type buildHost struct {
	*compHost
	b builderv1connect.BuilderServiceClient
}

func (h *buildHost) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	if kind == deploy.KindBuilder {
		return []*domain.ComponentInstance{{ID: "b/other", Component: "b/railpack", Enabled: true, IsDefault: true}, {ID: "b/dockerfile", Component: "b/dockerfile", Enabled: true}}, nil
	}
	return h.compHost.Instances(ctx, kind)
}

func (h *buildHost) Builder(id string) (builderv1connect.BuilderServiceClient, error) {
	if id != "b/dockerfile" {
		return nil, fmt.Errorf("%s was picked, want b/dockerfile", id)
	}
	return h.b, nil
}

type compileWorld struct {
	*world
	b      *benchBuilder
	shelf  *shelf
	evMu   sync.Mutex
	events []domain.Event
}

func newCompileWorld(t *testing.T) *compileWorld {
	t.Helper()
	w := &compileWorld{world: newWorld(t), b: &benchBuilder{images: map[string]output{}, running: map[string]context.CancelFunc{}}}
	w.b.next = func(*builderv1.BuildRequest) output { return output{wasm: comp(nil, httpExport, 1), code: "0\n"} }
	w.shelf = &shelf{b: w.b, gone: map[string]bool{}}
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(w.b))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	w.r.caps.Imports = runnerHas
	w.s.Engine = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Logger: slog.New(slog.DiscardHandler),
		Components: &buildHost{&compHost{}, builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL)}})
	w.s.Images = w.shelf
	w.s.Publish = func(e domain.Event) { w.evMu.Lock(); w.events = append(w.events, e); w.evMu.Unlock() }
	w.s.ImageFiles = func(_ context.Context, ref, dir, _ string, lim registry.FileLimits) ([]registry.ImageFile, string, []string, error) {
		_, d, _ := strings.Cut(ref, "@")
		w.b.mu.Lock()
		o, ok := w.b.images[d]
		w.b.mu.Unlock()
		if !ok || dir != "/kild-function" {
			return nil, dir, nil, registry.ErrNoSuchPath
		}
		out := []registry.ImageFile{{Path: "out", Content: []byte(o.out)}, {Path: "code", Content: []byte(o.code)}}
		if o.wasm != nil {
			out = append(out, registry.ImageFile{Path: "app.wasm", Content: o.wasm})
		}
		if len(o.wasm)+len(o.out)+len(o.code) > lim.MaxBytes {
			return nil, dir, nil, registry.ErrTooLarge
		}
		return out, dir, nil, nil
	}
	return w
}

// source is a Rust function whose code has mark in it.
func source(mark string) *Spec {
	sp, err := CompiledStarter("fn", "rust")
	if err != nil {
		panic(err)
	}
	for i, f := range sp.Files {
		if f.Path == sp.Entry {
			sp.Files[i].Content += "\n// " + mark + "\n"
		}
	}
	sp.Tier = TierIsolate
	return sp
}

func (w *compileWorld) compile(ctx context.Context, resID, by, mark string, on func(CompileEvent)) *CompileResult {
	if on == nil {
		on = func(CompileEvent) {}
	}
	return w.s.Compile(ctx, CompileRequest{ProjectID: w.proj.ID, EnvID: w.env.ID, ResID: resID, Caps: w.r.caps, Spec: source(mark), By: by}, on)
}

func (w *compileWorld) until(what string, ok func() bool) {
	w.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			w.Fatal("never happened: " + what)
		}
	}
}

func TestCompileSupersedes(t *testing.T) {
	w := newCompileWorld(t)
	if r := w.compile(w.ctx, fnID, "usr_1", "warm", nil); r.Outcome != CompileOK {
		t.Fatalf("%+v", r)
	}
	free := make(chan struct{})
	w.b.gate = func(string) <-chan struct{} { return free }
	type done struct {
		who string
		r   *CompileResult
	}
	ends := make(chan done, 4)
	start := func(who, by, mark string) {
		go func() { ends <- done{who, w.compile(w.ctx, fnID, by, mark, nil)} }()
	}
	start("other", "usr_2", "theirs")
	w.until("the other user's build", func() bool { return len(w.b.compiles()) == 2 })
	start("first", "usr_1", "a")
	w.until("the first build", func() bool { return len(w.b.compiles()) == 3 })
	start("second", "usr_1", "b")
	start("third", "usr_1", "c") // which of the two comes last is not said: one of them builds
	got := map[string]string{}
	for range 2 {
		d := <-ends
		got[d.who] = d.r.Outcome
	}
	if got["first"] != CompileSuperseded || len(got) != 2 || got["other"] != "" {
		t.Fatalf("ended first: %v, want the first and one of the others, superseded", got)
	}
	w.until("the last build", func() bool { return len(w.b.compiles()) >= 4 })
	close(free)
	for range 2 {
		if d := <-ends; d.r.Outcome != CompileOK {
			t.Errorf("%s: %+v", d.who, d.r)
		}
	}
	w.b.mu.Lock()
	defer w.b.mu.Unlock()
	if len(w.b.cancelled) == 0 || w.b.most > 2 {
		t.Errorf("cancelled %v, %d compiles at once: the older one has to be stopped before the newer one builds", w.b.cancelled, w.b.most)
	}
}

func TestCompileCancel(t *testing.T) {
	w := newCompileWorld(t)
	w.b.gate = func(string) <-chan struct{} { return make(chan struct{}) }
	ctx, cancel := context.WithCancel(w.ctx)
	end := make(chan *CompileResult)
	go func() { end <- w.compile(ctx, fnID, "usr_1", "a", nil) }()
	w.until("the build", func() bool { return len(w.b.compiles()) == 1 })
	cancel()
	if r := <-end; r.Outcome != CompileCancelled {
		t.Errorf("%+v", r)
	}
	w.b.mu.Lock()
	defer w.b.mu.Unlock()
	if len(w.b.running) != 0 {
		t.Error("the build goes on after its caller left")
	}
}

func TestCompileWaitsForToolchain(t *testing.T) {
	w := newCompileWorld(t)
	w.b.toolGate = make(chan struct{})
	if tc, _ := w.s.Toolchain(w.ctx, "rust"); tc.State != ToolchainMissing || tc.SizeBytes <= 0 {
		t.Fatalf("before: %+v", tc)
	}
	var mu sync.Mutex
	var seen []CompileEvent
	on := func(e CompileEvent) { mu.Lock(); seen = append(seen, e); mu.Unlock() }
	ends := make(chan *CompileResult, 3)
	go func() { ends <- w.compile(w.ctx, fnID, "usr_1", "a", on) }()
	w.until("the download", func() bool {
		tc, _ := w.s.Toolchain(w.ctx, "rust")
		return tc.State == ToolchainGetting && tc.DoneBytes == 7<<20 && tc.TotalBytes == 9<<30
	})
	left, leave := context.WithCancel(w.ctx)
	go func() { ends <- w.compile(left, "res_01jtwo", "usr_1", "a", nil) }()
	leave()
	if r := <-ends; r.Outcome != CompileCancelled {
		t.Errorf("a waiter that left: %+v", r)
	}
	go func() { ends <- w.compile(w.ctx, "res_01jtri", "usr_2", "a", nil) }()
	w.until("progress in the stream", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range seen {
			if e.Type == "progress" && e.DoneBytes == 7<<20 {
				return true
			}
		}
		return false
	})
	close(w.b.toolGate)
	for range 2 {
		if r := <-ends; r.Outcome != CompileOK {
			t.Errorf("%+v", r)
		}
	}
	w.b.mu.Lock()
	tools := 0
	for _, r := range w.b.builds {
		if tool(r) {
			tools++
		}
	}
	w.b.mu.Unlock()
	if tools != 1 {
		t.Errorf("the toolchain was got %d times", tools)
	}
	if tc, _ := w.s.Toolchain(w.ctx, "rust"); tc.State != ToolchainReady || tc.SizeBytes != 300<<20 {
		t.Errorf("after: %+v", tc)
	}
	w.s.late.Wait()
	w.evMu.Lock()
	defer w.evMu.Unlock()
	if len(w.events) < 2 || w.events[0].Kind != EventToolchain || w.events[0].Topic != domain.TopicInstance || w.events[0].SubjectID != "rust" {
		t.Errorf("events %+v", w.events)
	}
}

func TestToolchainCancelAndRemove(t *testing.T) {
	w := newCompileWorld(t)
	w.b.toolGate = make(chan struct{})
	end := make(chan *CompileResult)
	go func() { end <- w.compile(w.ctx, fnID, "usr_1", "a", nil) }()
	w.until("the download", func() bool { tc, _ := w.s.Toolchain(w.ctx, "rust"); return tc.State == ToolchainGetting })
	if tc, err := w.s.CancelToolchain(w.ctx, "rust"); err != nil || tc.State != ToolchainMissing {
		t.Errorf("cancelled: %+v %v", tc, err)
	}
	if r := <-end; r.Outcome != CompileFailed || !strings.Contains(r.Message, "cancelled") {
		t.Errorf("a compile that waited for it: %+v", r)
	}
	close(w.b.toolGate)
	if _, err := w.s.GetToolchain(w.ctx, "rust"); err != nil {
		t.Fatal(err)
	}
	w.s.late.Wait()
	if tc, err := w.s.RemoveToolchain(w.ctx, "rust"); err != nil || tc.State != ToolchainMissing {
		t.Errorf("removed: %+v %v", tc, err)
	}
	if _, err := w.s.GetToolchain(w.ctx, "cobol"); !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "python") {
		t.Errorf("an unknown language: %v", err)
	}
}

// TestToolchainIsTheOneKildBuilt: what others push under a toolchain's tag never compiles anything.
func TestToolchainIsTheOneKildBuilt(t *testing.T) {
	w := newCompileWorld(t)
	if r := w.compile(w.ctx, fnID, "usr_1", "a", nil); r.Outcome != CompileOK {
		t.Fatalf("%+v", r)
	}
	_, repo, tag := w.s.toolchainImage(presets.Of("rust"))
	evil := "sha256:" + strings.Repeat("e", 64)
	w.shelf.mu.Lock()
	w.shelf.moved = map[string]string{repo + ":" + tag: evil}
	w.shelf.mu.Unlock()
	if r := w.compile(w.ctx, fnID, "usr_1", "b", nil); r.Outcome != CompileOK {
		t.Fatalf("%+v", r)
	}
	builds := w.b.compiles()
	from := func(r *builderv1.BuildRequest) string {
		_, rest, _ := strings.Cut(r.Source.DockerfileInline, "\nFROM ")
		line, _, _ := strings.Cut(rest, "\n")
		return line
	}
	if a, b := from(builds[0]), from(builds[1]); a != b || strings.Contains(b, evil) || !strings.Contains(b, "@sha256:") {
		t.Errorf("compiled on %q, then on %q", a, b)
	}
	// Never built here: a tag alone is no toolchain.
	_, repo, tag = w.s.toolchainImage(presets.Of("go"))
	w.shelf.mu.Lock()
	w.shelf.moved = map[string]string{repo + ":" + tag: evil}
	w.shelf.mu.Unlock()
	if tc, _ := w.s.Toolchain(w.ctx, "go"); tc.State != ToolchainMissing {
		t.Errorf("a pushed image counts as the toolchain: %+v", tc)
	}
}

// TestCompileAgainIsNewWork: BuildKit remembers a build step by its text, one whose downloads failed too.
func TestCompileAgainIsNewWork(t *testing.T) {
	w := newCompileWorld(t)
	w.b.next = func(*builderv1.BuildRequest) output { return output{out: "could not download", code: "1"} }
	for range 2 {
		if r := w.compile(w.ctx, fnID, "usr_1", "same", nil); r.Outcome != CompileErrors {
			t.Fatalf("%+v", r)
		}
	}
	if b := w.b.compiles(); len(b) != 2 || b[0].Source.DockerfileInline == b[1].Source.DockerfileInline {
		t.Errorf("%d builds, the second would answer what the first did", len(b))
	}
}

// TestShutdownStopsBuilds: Kild ends while a toolchain is on its way.
func TestShutdownStopsBuilds(t *testing.T) {
	w := newCompileWorld(t)
	w.b.toolGate = make(chan struct{}) // never ready
	end := make(chan *CompileResult, 1)
	go func() { end <- w.compile(w.ctx, fnID, "usr_1", "a", nil) }()
	w.until("the download", func() bool { tc, _ := w.s.Toolchain(w.ctx, "rust"); return tc.State == ToolchainGetting })
	w.s.stopBuilds()
	w.s.late.Wait() // hangs when it is not stopped
	if r := <-end; r.Outcome != CompileFailed || !strings.Contains(r.Message, "shutting down") {
		t.Errorf("%+v", r)
	}
	if tc, _ := w.s.GetToolchain(w.ctx, "rust"); tc.State != ToolchainMissing {
		t.Errorf("a new Get while Kild ends: %+v", tc)
	}
}

func TestCompileSaysThatItWaits(t *testing.T) {
	w := newCompileWorld(t)
	w.b.slot = make(chan struct{})
	var states []string
	var once sync.Once
	r := w.compile(w.ctx, fnID, "usr_1", "a", func(e CompileEvent) {
		if e.Type == "state" {
			states = append(states, e.State)
		}
		if e.State == "waiting" {
			if !strings.Contains(e.Text, "maxParallel") {
				t.Errorf("it says %q", e.Text)
			}
			once.Do(func() { close(w.b.slot) })
		}
	})
	if got := strings.Join(states, " "); r.Outcome != CompileOK || got != "toolchain building waiting building reading" {
		t.Errorf("%+v, states %s", r, got)
	}
}

func TestCompileOffline(t *testing.T) {
	w := newCompileWorld(t)
	w.b.toolErr = errors.New("failed to resolve source metadata for docker.io/library/rust: dial tcp: lookup registry-1.docker.io: no such host")
	r := w.compile(w.ctx, fnID, "usr_1", "a", nil)
	if r.Outcome != CompileFailed {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{"no such host", "could not reach the internet", "functions.wasm.build.images.rust"} {
		if !strings.Contains(r.Message, want) {
			t.Errorf("%q does not say %q", r.Message, want)
		}
	}
	if tc, _ := w.s.Toolchain(w.ctx, "rust"); tc.State != ToolchainFailed || tc.Error == "" {
		t.Errorf("%+v", tc)
	}
	w.b.toolErr = nil
	if r := w.compile(w.ctx, fnID, "usr_1", "a", nil); r.Outcome != CompileOK {
		t.Fatalf("%+v", r)
	}
	w.b.toolErr = errors.New("still no internet")
	if r := w.compile(w.ctx, fnID, "usr_1", "b", nil); r.Outcome != CompileOK {
		t.Fatalf("with its toolchain here: %+v", r)
	}
	for _, b := range w.b.compiles() {
		if d := b.Source.DockerfileInline; !strings.Contains(d, "FROM "+registry.RefHost(w.cfg)+"/kild/toolchains/wasm-rust@sha256:") || strings.Contains(d, "docker.io") {
			t.Errorf("a compile that needs the internet:\n%s", d)
		}
	}
}

// refused compiles to o and wants outcome, no component, and wants in the text.
func (w *compileWorld) refused(what string, o output, outcome string, wants ...string) {
	w.Helper()
	w.b.next = func(*builderv1.BuildRequest) output { return o }
	r := w.compile(w.ctx, fnID, "usr_1", what, nil)
	if r.Outcome != outcome || r.Artifact != nil {
		w.Errorf("%s: %+v, want %s and no artifact", what, r, outcome)
	}
	for _, s := range wants {
		if text := r.failure(); !strings.Contains(text, s) {
			w.Errorf("%s: %q does not say %q", what, text, s)
		}
	}
}

func TestCompileResults(t *testing.T) {
	w := newCompileWorld(t)
	w.refused("a compiler that crashed", output{out: "boom", code: "101"}, CompileErrors, "does not compile")
	w.refused("no component and no error", output{code: "0"}, CompileErrors, "does not compile")
	w.refused("a broken builder", output{err: errors.New("no space left on device")}, CompileFailed, "no space left on device. The disk is full: free space")
	w.refused("nothing exported", output{wasm: comp(nil, nil, 0), code: "0"}, CompileErrors, "exports no HTTP handler", "starter")
	w.refused("not a component", output{wasm: []byte("\x7fELF1234567"), code: "0"}, CompileErrors, "WebAssembly component")
}

// TestWasmTooLarge: as the registry sees it, and as the bytes say.
func TestWasmTooLarge(t *testing.T) {
	w := newCompileWorld(t)
	mustSet(t, w.cfg, SetArtifactMax.Key, 4096)
	w.refused("far too large", output{wasm: comp(nil, httpExport, 1<<21), code: "0"}, CompileErrors, "functions.artifact.max_bytes", "maxArtifactBytes")
	w.refused("a little too large", output{wasm: comp(nil, httpExport, 5000), code: "0"}, CompileErrors, "functions.artifact.max_bytes")
}

func TestCoreModuleRefused(t *testing.T) {
	w := newCompileWorld(t)
	w.b.next = func(*builderv1.BuildRequest) output {
		return output{wasm: []byte("\x00asm\x01\x00\x00\x00"), code: "0"}
	}
	if r := w.compile(w.ctx, fnID, "usr_1", "a", nil); r.Outcome != CompileErrors || !strings.Contains(r.failure(), "wasm32-wasip2") || !strings.Contains(r.failure(), "wasm-tools component new") {
		t.Errorf("compiled: %+v", r)
	}
	if _, err := w.s.Upload(w.ctx, w.r.caps, fnID, strings.NewReader("\x00asm\x01\x00\x00\x00"), "x.wasm"); !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "wasm32-wasip2") {
		t.Errorf("uploaded: %v", err)
	}
}

func TestUnknownImport(t *testing.T) {
	w := newCompileWorld(t)
	body := comp([]string{"wasi:clocks/monotonic-clock@0.2.12", "wasi:logging/logging@0.1.0-draft", "wasi:sockets/tcp@0.2.3", "acme:db/sql@1.0.0", "wasi:http/types@0.3.2", "componentize-py:init/types"}, httpExport, 0)
	w.b.next = func(*builderv1.BuildRequest) output { return output{wasm: body, code: "0"} }
	r := w.compile(w.ctx, fnID, "usr_1", "a", nil)
	if r.Outcome != CompileErrors || r.Component == nil || r.Component.Missing != 3 || len(r.Diagnostics) != 3 {
		t.Fatalf("compiled: %+v %+v", r, r.Component)
	}
	states := map[string]WitImport{}
	for _, im := range r.Component.Imports {
		states[im.Name] = im
	}
	if im := states["wasi:clocks/monotonic-clock@0.2.12"]; im.State != WitOK || im.Label != "Clock" {
		t.Errorf("clock: %+v", im)
	}
	if im := states["wasi:sockets/tcp@0.2.3"]; im.State != WitDenied {
		t.Errorf("sockets: %+v", im)
	}
	if im := states["wasi:http/types@0.3.2"]; im.State != WitMissing || !strings.Contains(im.Fix, "wasi03") {
		t.Errorf("WASI 0.3: %+v", im)
	}
	a, err := w.s.Upload(w.ctx, w.r.caps, fnID, bytes.NewReader(body), "x.wasm")
	if err != nil {
		t.Fatal(err)
	}
	err = w.s.CheckCode(w.ctx, w.r.caps, w.proj.ID, fnID, &Spec{Artifact: a})
	for _, want := range []string{"wasi:logging/logging@0.1.0-draft", "Go's wasilog", "print with the language's own log", "acme:db/sql@1.0.0", "wac plug"} {
		if err == nil || !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("uploaded: %v does not say %q", err, want)
		}
	}
	if err := w.s.CheckCode(w.ctx, &functionv1.Capabilities{Artifacts: true}, w.proj.ID, fnID, &Spec{Artifact: a}); err != nil {
		t.Errorf("a runner that does not say what it has decides itself: %v", err)
	}
}

func TestProvided(t *testing.T) {
	list := []string{"wasi:http@0.2", "wasi:config@0.2.0-rc.1", "acme:x@1", "plain", "fermyon:spin/variables@2.0.0"}
	for name, want := range map[string]bool{"wasi:http/types@0.2.0": true, "wasi:http/types@0.2.99": true, "wasi:http/types@0.3.0": false, "wasi:http/types@0.2.0-rc.1": false,
		"wasi:config/store@0.2.0-rc.1": true, "wasi:config/store@0.2.0": false, "acme:x/y@1.7.2": true, "acme:x/y@2.0.0": false, "plain": true, "wasi:http/types": false,
		"fermyon:spin/variables@2.0.0": true, "fermyon:spin/variables@3.0.0": false, "fermyon:spin/llm@2.0.0": false} {
		if got := provided(list, name); got != want {
			t.Errorf("provided(%s) = %v", name, got)
		}
	}
}

// fetch runs a deployment's Building step for sp.
func (w *compileWorld) fetch(sp *Spec, dep string) *domain.Resource {
	w.Helper()
	r := function(sp)
	p := w.s.plan(r)
	if p == nil || !p.Compile {
		w.Fatalf("plan %+v, want a compile", p)
	}
	p.ResourceID, p.EnvironmentID, p.DeploymentID = fnID, w.env.ID, dep
	out, _, fail := w.s.fetched(w.ctx, &deploy.Snapshot{Resource: r, ProjectID: w.proj.ID}, p, "")
	if fail != "" {
		w.Fatal(fail)
	}
	return out
}

func TestWasmRollbackByDigest(t *testing.T) {
	w := newCompileWorld(t)
	n := 0
	w.b.next = func(*builderv1.BuildRequest) output { n++; return output{wasm: comp(nil, httpExport, n), code: "0"} }
	first := w.fetch(source("one"), "dep_1")
	sp := Of(first)
	if sp.Artifact == nil || len(sp.Files) == 0 || sp.Preset != "rust" {
		t.Fatalf("the snapshot has %+v, want the files and the component", sp)
	}
	if w.s.plan(first) != nil {
		t.Error("a deployment that was compiled would be compiled again")
	}
	w.put(w.deployment(first, domain.DeployActive))
	if m := w.r.has(fnID); m.Artifact.GetDigest() != sp.Artifact.Digest || len(m.Files) != 0 || m.Entry != "" {
		t.Errorf("the runner got %v", m)
	}
	second := w.fetch(source("two"), "dep_2")
	w.put(w.deployment(second, domain.DeployActive))
	for i := range 15 { // more than registry.retention.keep, in the editor
		if r := w.compile(w.ctx, fnID, "usr_1", fmt.Sprint("edit ", i), nil); r.Outcome != CompileOK {
			t.Fatalf("%+v", r)
		}
	}
	if _, err := w.reg.Retain(w.ctx, artifactRepo(fnID), 10, nil); err != nil {
		t.Fatal(err)
	}
	builds := len(w.b.compiles())
	w.r.mu.Lock()
	clear(w.r.arts) // the runner lost everything
	w.r.mu.Unlock()
	w.put(w.deployment(first, domain.DeployActive))
	if got := w.r.has(fnID).Artifact.Digest; got != sp.Artifact.Digest || len(w.b.compiles()) != builds {
		t.Errorf("a rollback runs %s after %d builds, want %s and none", got, len(w.b.compiles())-builds, sp.Artifact.Digest)
	}
}

// TestGitSourceCompiles: a repository with source files and no component is compiled at the deploy.
func TestGitSourceCompiles(t *testing.T) {
	w := newCompileWorld(t)
	repo := []registry.ImageFile{{Path: "Cargo.toml", Content: []byte("[package]\nname = \"f\"\n")}, {Path: "Cargo.lock"}, {Path: "src/main.rs", Content: []byte("fn main() {}\n")}}
	built := w.s.ImageFiles
	w.s.ImageFiles = func(ctx context.Context, image, dir, arch string, l registry.FileLimits) ([]registry.ImageFile, string, []string, error) {
		if image == "the-repository" {
			return repo, dir, nil, nil
		}
		return built(ctx, image, dir, arch, l)
	}
	fetch := func() (*Spec, string) {
		r := function(&Spec{Source: &Source{Kind: SourceGit, Repo: "github.com/acme/f", Path: "f"}})
		p := w.s.plan(r)
		if p == nil || p.Compile {
			t.Fatalf("plan %+v, want the repository fetched first", p)
		}
		p.ResourceID, p.EnvironmentID, p.DeploymentID = fnID, w.env.ID, "dep_1"
		out, _, fail := w.s.fetched(w.ctx, &deploy.Snapshot{Resource: r, ProjectID: w.proj.ID}, p, "the-repository")
		if fail != "" {
			return nil, fail
		}
		if w.s.plan(out) != nil {
			t.Error("a rollback would fetch it again")
		}
		return Of(out), ""
	}
	sp, fail := fetch()
	if fail != "" || sp.Artifact == nil || len(sp.Files) != 0 || sp.Origin == nil || sp.Origin.Repo != "github.com/acme/f" || len(w.b.compiles()) != 1 {
		t.Fatalf("%q, %+v after %d builds", fail, sp, len(w.b.compiles()))
	}
	repo = []registry.ImageFile{{Path: "README.md", Content: []byte("hi")}}
	if _, fail = fetch(); !strings.Contains(fail, "there is no .wasm file") {
		t.Errorf("a repository with nothing to run: %q", fail)
	}
}

func TestDeployAfterCompileBuildsNothing(t *testing.T) {
	w := newCompileWorld(t)
	a := w.compile(w.ctx, fnID, "usr_1", "same", nil)
	if a.Outcome != CompileOK || a.Cached {
		t.Fatalf("%+v", a)
	}
	if b := w.compile(w.ctx, fnID, "usr_1", "same", nil); !b.Cached || b.Artifact.Digest != a.Artifact.Digest {
		t.Errorf("again: %+v", b)
	}
	out := w.fetch(source("same"), "dep_1")
	if n := len(w.b.compiles()); n != 1 || Of(out).Artifact.Digest != a.Artifact.Digest {
		t.Errorf("%d builds, deployed %+v", n, Of(out).Artifact)
	}
	if _, f, err := w.reg.OpenWasm(w.ctx, artifactRepo(fnID), Of(out).Artifact.Manifest); err != nil {
		t.Errorf("the deployment's component is not with the others: %v", err)
	} else {
		_ = f.Close()
	}
	if b := w.compile(w.ctx, fnID, "usr_1", "other", nil); b.Cached {
		t.Error("changed code got the old result")
	}
}

func TestCompileCachesAreApart(t *testing.T) {
	w := newCompileWorld(t)
	for _, id := range []string{fnID, "res_01jtwo"} {
		if r := w.compile(w.ctx, id, "usr_1", "a", nil); r.Outcome != CompileOK {
			t.Fatalf("%+v", r)
		}
	}
	ids := func(d string) map[string]bool {
		out := map[string]bool{}
		for _, part := range strings.Split(d, "--mount=")[1:] {
			if _, id, ok := strings.Cut(part, "id="); ok && strings.Contains(part, "type=cache") {
				out[strings.FieldsFunc(id, func(r rune) bool { return r == ',' || r == ' ' })[0]] = true
			}
		}
		return out
	}
	b := w.b.compiles()
	one, two := ids(b[0].Source.DockerfileInline), ids(b[1].Source.DockerfileInline)
	if len(one) == 0 || len(two) == 0 {
		t.Fatalf("no caches: %v %v", one, two)
	}
	for id := range one {
		if two[id] {
			t.Errorf("two functions share the cache %s", id)
		}
		if strings.Contains(id, fnID) || strings.Contains(id, w.s.Token(w.env.ID, fnID)) {
			t.Errorf("the cache's name %s says whose it is, or the function's token", id)
		}
	}
}

func TestPlanLeavesOtherRunnersAlone(t *testing.T) {
	w := newCompileWorld(t)
	w.r.caps = &functionv1.Capabilities{Tier: functionv1.Tier_TIER_ISOLATE, Available: true}
	if p := w.s.plan(function(source("a"))); p != nil {
		t.Errorf("a runner of files, with the preset of an earlier one: %+v", p)
	}
	if got := CompileLanguage(&Spec{Preset: "bun"}) + CompileLanguage(&Spec{Entry: "main.py"}) + CompileLanguage(&Spec{Entry: "x.php"}); got != "javascriptpython" {
		t.Errorf("languages %q", got)
	}
}

func TestDevInvokeCompilesFirst(t *testing.T) {
	w := newCompileWorld(t)
	r := function(source("draft"))
	w.b.toolGate = make(chan struct{})
	if _, err := w.s.DevInvoke(w.ctx, w.proj.ID, w.env.ID, fnID, "f/test", r, Request{}); !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "getting it now") {
		t.Fatalf("without the toolchain: %v, want it said at once", err)
	}
	close(w.b.toolGate)
	w.s.late.Wait()
	res, err := w.s.DevInvoke(w.ctx, w.proj.ID, w.env.ID, fnID, "f/test", r, Request{Method: "GET", Path: "/", Trigger: "http"})
	if err != nil || res.Error != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if m := w.r.has(DevID(fnID)); m.GetArtifact() == nil || len(m.Files) != 0 {
		t.Errorf("the development copy is %v", m)
	}
	w.b.next = func(*builderv1.BuildRequest) output { return output{out: "boom", code: "1"} }
	if _, err := w.s.DevInvoke(w.ctx, w.proj.ID, w.env.ID, fnID, "f/test", function(source("broken")), Request{}); !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "does not compile") {
		t.Errorf("code that does not compile: %v", err)
	}
}

func TestCompiledStarters(t *testing.T) {
	for _, l := range presets.IDs() {
		sp, err := CompiledStarter("My \"quoted\" fn", l)
		if err != nil {
			t.Fatal(err)
		}
		if err := sp.Check(1 << 20); err != nil {
			t.Errorf("%s: %v", l, err)
		}
		if errs, _, err := CheckSource(sp); err != nil || len(errs) > 0 {
			t.Errorf("%s: its own starter has errors: %v %v", l, errs, err)
		}
	}
}
