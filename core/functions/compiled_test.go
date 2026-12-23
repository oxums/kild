package functions

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/domain"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/wasm"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func (r *compRunner) CompileArtifact(_ context.Context, req *connect.Request[functionv1.CompileArtifactRequest], st *connect.ServerStream[functionv1.CompileArtifactResponse]) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.compiles = append(r.compiles, req.Msg.Target)
	if r.compiling != nil {
		return r.compiling
	}
	if r.arts[req.Msg.Artifact.Digest] == nil {
		return connect.NewError(connect.CodeNotFound, errors.New("send it first"))
	}
	size := uint64(len("native  " + req.Msg.Target + req.Msg.Artifact.Digest))
	for i, part := range []string{"native ", req.Msg.Target, " ", req.Msg.Artifact.Digest} {
		if r.short && i == 3 {
			return nil
		}
		if err := st.Send(&functionv1.CompileArtifactResponse{Chunk: []byte(part), Size: size}); err != nil {
			return err
		}
	}
	return nil
}

func (r *compRunner) asked1() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.compiles)
}

// connect adds a runner under id, on the server or on a node.
func (w *world) connect(id, node string, h functionv1connect.FunctionServiceHandler) {
	w.Helper()
	mux := http.NewServeMux()
	mux.Handle(functionv1connect.NewFunctionServiceHandler(h))
	srv := httptest.NewServer(mux)
	w.Cleanup(srv.Close)
	w.s.conns[id] = functionv1connect.NewFunctionServiceClient(srv.Client(), srv.URL)
	w.host.runners = append(w.host.runners, &domain.ComponentInstance{ID: id, Component: wasmRunner, NodeID: node, Enabled: true})
}

// sharer is a runner that takes code compiled for target.
func (w *world) sharer(id, node, target string) *compRunner {
	w.Helper()
	r := &compRunner{arts: map[string][]byte{}, fns: map[string]*functionv1.Manifest{}, order: new([]string),
		caps: &functionv1.Capabilities{Tier: functionv1.Tier_TIER_ISOLATE, Available: true, Artifacts: true, Fuel: true, CompiledTarget: target, CompiledFuelTarget: "fuel." + target}}
	w.connect(id, node, r)
	return r
}

func newSharing(t *testing.T) *world {
	w := newWorld(t)
	w.s.CompiledDir = filepath.Join(t.TempDir(), "wasm-compiled")
	return w
}

// runs deploys component a on runner id and returns what that runner got.
func (w *world) runs(id string, r *compRunner, a *Artifact, fuel int64) *functionv1.Artifact {
	w.Helper()
	sp := &Spec{Artifact: a}
	sp.Limits.Fuel = fuel
	res := function(sp)
	res.Bindings[Aspect] = id
	w.put(w.deployment(res, domain.DeployActive))
	got := r.has(fnID).Artifact
	if c := got.Compiled; c != nil {
		code := r.arts[c.Digest]
		if !ed25519.Verify(c.PublicKey, signedText(got.Digest, c.Target, code), c.Signature) || int(c.Size) != len(code) { //nolint:gosec // small
			w.Errorf("%s got code that is not signed for it: %v", id, c)
		}
		if want := "native " + c.Target + " " + got.Digest; string(code) != want {
			w.Errorf("%s got %q, want %q", id, code, want)
		}
	}
	return got
}

func (w *world) kept() []string {
	files, _ := filepath.Glob(filepath.Join(w.s.CompiledDir, "*"))
	return files
}

// Code goes only to runners of the very target it was compiled for, and only
// the server's own runners are ever asked for any.
func TestSharedCacheCpuFeatures(t *testing.T) {
	w := newSharing(t)
	a := w.upload(fnID, "one")
	first := w.sharer("f/1", "", "aa")
	if c := w.runs("f/1", first, a, 0).Compiled; c != nil || first.asked1() != 0 {
		t.Errorf("one runner alone shares with nobody, got %v", c)
	}
	second, old := w.sharer("f/2", "", "aa"), w.sharer("f/old", "", "bb")
	far, far2, farOld := w.sharer("f/far", "node_2", "cc"), w.sharer("f/far2", "node_3", "cc"), w.sharer("f/farold", "node_4", "bb")
	all := []*compRunner{first, second, old, far, far2, farOld}

	one := w.runs("f/1", first, a, 0).Compiled
	two := w.runs("f/2", second, a, 0).Compiled
	if one == nil || two == nil || one.Digest != two.Digest || one.Target != "aa" || first.asked1()+second.asked1() > 2 {
		t.Errorf("the same target: %v and %v after %v and %v, want one compile for both", one, two, first.compiles, second.compiles)
	}
	three, four := w.runs("f/old", old, a, 0).Compiled, w.runs("f/farold", farOld, a, 0).Compiled
	if three == nil || four == nil || three.Digest == one.Digest || three.Digest != four.Digest || three.Target != "bb" {
		t.Errorf("another processor: %v and %v, want code of its own", three, four)
	}
	if five := w.runs("f/1", first, a, 1000).Compiled; five == nil || five.Target != "fuel.aa" || five.Digest == one.Digest {
		t.Errorf("with fuel: %v, want code that counts it", five)
	}
	for _, r := range []*compRunner{far, far2} {
		if c := w.runs(map[*compRunner]string{far: "f/far", far2: "f/far2"}[r], r, a, 0).Compiled; c != nil {
			t.Errorf("no runner of the server has this processor, but a node got %v", c)
		}
	}
	if n := far.asked1() + far2.asked1() + farOld.asked1(); n != 0 {
		t.Errorf("nodes were asked to compile %d times", n)
	}
	b, before := w.upload(fnID, "two"), first.asked1()+second.asked1()
	art := func(a *Artifact) *functionv1.Manifest {
		return &functionv1.Manifest{FunctionId: fnID, Artifact: &functionv1.Artifact{Digest: a.Digest}}
	}
	if w.s.offerCompiled(context.Background(), "f/1", art(a), a, false) == nil || w.s.offerCompiled(context.Background(), "f/1", art(b), b, false) != nil || first.asked1()+second.asked1() != before {
		t.Error("a refresh of the egress offers kept code and waits for no compiler")
	}
	mustSet(t, w.cfg, SetCacheShared.Key, false)
	for _, r := range all {
		r.fns = map[string]*functionv1.Manifest{}
	}
	if c := w.runs("f/2", second, a, 0).Compiled; c != nil {
		t.Errorf("sharing is off, got %v", c)
	}
}

// A runner of somebody else's is no source of native code.
func TestSharedCacheTrustsOwnRunnerOnly(t *testing.T) {
	w := newSharing(t)
	a := w.upload(fnID, "one")
	w.sharer("f/x", "", "aa")
	w.host.runners[0].Component = "f/acme"
	first := w.sharer("f/1", "node_2", "aa")
	w.sharer("f/2", "node_3", "aa")
	if c := w.runs("f/1", first, a, 0).Compiled; c != nil {
		t.Errorf("code from a component that is not Kild's: %v", c)
	}
}

func TestSharedCacheTampered(t *testing.T) {
	w := newSharing(t)
	a, b := w.upload(fnID, "one"), w.upload(fnID, "two")
	first, second := w.sharer("f/1", "", "aa"), w.sharer("f/2", "", "aa")
	w.runs("f/1", first, b, 0)
	other, _ := os.ReadFile(w.kept()[0])
	w.runs("f/1", first, a, 0)
	file := w.s.compiledFile(a.Digest, "aa")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	evil := []byte("native code of somebody else")
	_, key, _ := ed25519.GenerateKey(nil)
	flip := bytes.Clone(good)
	flip[len(flip)-1] ^= 1
	for name, bad := range map[string][]byte{
		"a bit": flip, "cut off": good[:len(good)-1], "empty": nil, "only a signature": good[:64], "another component's": other,
		"signed by another key": append(ed25519.Sign(key, signedText(a.Digest, "aa", evil)), evil...),
	} {
		if err := os.WriteFile(file, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		before := first.asked1() + second.asked1()
		second.mu.Lock()
		clear(second.arts)
		second.mu.Unlock()
		if c := w.runs("f/2", second, a, 0).Compiled; c == nil { // runs checks what it got
			t.Errorf("%s: no code, want it compiled again", name)
		}
		if n := first.asked1() + second.asked1() - before; n == 0 {
			t.Errorf("%s: it was not compiled again", name)
		}
		if now, _ := os.ReadFile(file); !bytes.Equal(now, good) {
			t.Errorf("%s: the file was not replaced", name)
		}
	}
}

// Whatever fails about sharing, the function runs.
func TestSharedCacheFails(t *testing.T) {
	w := newSharing(t)
	a := w.upload(fnID, "one")
	first, second := w.sharer("f/1", "", "aa"), w.sharer("f/2", "", "aa")
	first.compiling = connect.NewError(connect.CodeFailedPrecondition, errors.New("out of memory"))
	if c := w.runs("f/2", second, a, 0).Compiled; c == nil || second.asked1() == 0 {
		t.Errorf("one runner cannot compile: got %v, want the other to", c)
	}
	second.compiling = connect.NewError(connect.CodeUnavailable, errors.New("gone"))
	b := w.upload(fnID, "two")
	if c := w.runs("f/2", second, b, 0).Compiled; c != nil {
		t.Errorf("nobody can compile: got %v", c)
	}
	second.compiling, second.short = nil, true
	if c := w.runs("f/2", second, b, 0).Compiled; c != nil || len(w.kept()) != 1 {
		t.Errorf("code that breaks off: got %v, kept %v", c, w.kept())
	}
	second.short, second.noCode = false, true
	clear(second.arts)
	if c := w.runs("f/2", second, a, 0).Compiled; c != nil {
		t.Errorf("a runner that takes no code: got %v", c)
	}
	second.noCode, first.compiling = false, nil
	if err := os.WriteFile(w.s.CompiledDir+"-file", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.s.CompiledDir += "-file" // no directory can be made there
	if c := w.runs("f/2", second, b, 0).Compiled; c == nil {
		t.Error("the disk does not keep it: no code, want it used once")
	}
}

func TestSharedCacheLimit(t *testing.T) {
	w := newSharing(t)
	key := w.s.compiledKey()
	mustSet(t, w.cfg, SetCacheBytes.Key, 1<<20)
	for i, name := range []string{"a", "b", "c"} {
		code := bytes.Repeat([]byte(name), 400<<10)
		w.s.keepCompiled(name, "aa", ed25519.Sign(key, signedText(name, "aa", code)), code)
		at := time.Now().Add(time.Duration(i-10) * time.Minute)
		_ = os.Chtimes(w.s.compiledFile(name, "aa"), at, at)
		if i == 1 {
			if code, _ := w.s.keptCompiled("a", "aa", key); code == nil { // used last now
				t.Fatal("a is not there")
			}
		}
	}
	var left []string
	for _, name := range []string{"a", "b", "c"} {
		if code, _ := w.s.keptCompiled(name, "aa", key); code != nil {
			left = append(left, name)
		}
	}
	if !slices.Equal(left, []string{"a", "c"}) || len(w.kept()) != 2 {
		t.Errorf("kept %v (%d files), want a, which was used last, and c", left, len(w.kept()))
	}
}

// Two real runners: one compiles behind its walls, both load it, and one whose
// file was changed compiles for itself.
func TestSharedCacheRealRunners(t *testing.T) {
	bin := os.Getenv("KILD_F_WASM")
	if bin == "" {
		t.Skip("set KILD_F_WASM to an f-wasm to run this")
	}
	w := newSharing(t)
	starter, err := os.ReadFile("../../tools/f-wasm/tests/guests/starter.wasm")
	if err != nil {
		t.Fatal(err)
	}
	a, err := w.s.Upload(w.ctx, w.r.caps, fnID, bytes.NewReader(starter), "starter.wasm")
	if err != nil {
		t.Fatal(err)
	}
	logs, dirs := map[string]*locked{}, map[string]string{}
	for _, id := range []string{"f/1", "f/2"} {
		logs[id], dirs[id] = &locked{}, t.TempDir()
		p, err := wasm.New(&sdk.Env{InstanceID: id, StateDir: dirs[id], Logger: slog.New(slog.NewTextHandler(logs[id], nil))})
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := json.Marshal(map[string]any{"binary": bin, "sandbox": map[bool]string{true: "strict", false: "best-effort"}[runtime.GOOS == "linux"]})
		if err := p.Configure(w.ctx, cfg); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		mux := http.NewServeMux()
		p.Mount(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		w.s.conns[id] = functionv1connect.NewFunctionServiceClient(srv.Client(), srv.URL)
		w.host.runners = append(w.host.runners, &domain.ComponentInstance{ID: id, Component: wasmRunner, Enabled: true})
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if caps, err := w.s.Capabilities(w.ctx, id); err == nil && caps.CompiledTarget != "" {
				break
			} else if time.Now().After(end) {
				t.Fatalf("%s does not get ready: %v %v\n%s", id, caps, err, logs[id])
			}
		}
	}
	deployed := func(id string) {
		t.Helper()
		res := function(&Spec{Artifact: a})
		res.Bindings[Aspect] = id
		w.put(w.deployment(res, domain.DeployActive))
		out, err := w.s.conns[id].Invoke(w.ctx, connect.NewRequest(&functionv1.InvokeRequest{FunctionId: fnID, Request: &functionv1.HttpRequest{Method: "GET", Path: "/"}}))
		if err != nil || out.Msg.Status != 200 {
			t.Fatalf("a call on %s: %v, %v\n%s", id, out, err, logs[id])
		}
	}
	stored := func(id string) []string {
		files, _ := filepath.Glob(filepath.Join(dirs[id], "runner", "artifacts", "sha256", "*"))
		return files
	}
	for id := range dirs {
		deployed(id)
		if n := len(stored(id)); n != 2 || strings.Contains(logs[id].String(), "was not used") {
			t.Errorf("%s has %d files, want the component and its compiled code, used\n%s", id, n, logs[id])
		}
	}
	if len(w.kept()) != 1 {
		t.Errorf("Kild keeps %d files, want one for both", len(w.kept()))
	}
	for _, f := range stored("f/2") { // broken into: the compiled code is another now
		if filepath.Base(f) != strings.TrimPrefix(a.Digest, "sha256:") {
			b, _ := os.ReadFile(f)
			b[len(b)-1] ^= 1
			if err := os.WriteFile(f, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := w.s.conns["f/2"].Remove(w.ctx, connect.NewRequest(&functionv1.RemoveRequest{FunctionId: fnID})); err != nil {
		t.Fatal(err)
	}
	deployed("f/2")
	if !strings.Contains(logs["f/2"].String(), "was not used") {
		t.Errorf("changed code was not noticed:\n%s", logs["f/2"])
	}
}

// locked is a log several goroutines write.
type locked struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *locked) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *locked) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
