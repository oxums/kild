package functions

// Functions that are compiled components (f/wasm; artifact.go, egress.go,
// stream.go) on a runner that behaves as the contract says, with Kild's real
// registry, store and deploy engine. What is pinned:
//
//	Code
//	  - the component goes to the runner once; the next deploy of it sends nothing
//	  - a rollback runs the earlier component by digest, also when newer ones were uploaded or the tag moved
//	  - over the limit, not a component, a wrong digest, a manifest of another function: refused, saying what to do
//	  - a copy in the same project takes the component over; one in another project cannot
//	  - files on this runner, a component on another, no code at all, an OCI source elsewhere: refused
//	  - a git or build source finds the .wasm file; none or several say what to set
//	  - retention keeps what a live deployment runs
//	Egress
//	  - the whole policy goes to a runner that enforces it, and no OTEL_* or KILD_TELEMETRY
//	  - a gateway: its device is brought up first; a proxy path, no such network and a tunnel that does not come up fail closed
//	  - the old tunnel stays until the deploy is through, then only the new one
//	  - a changed policy applies without a deploy, an unchanged one costs nothing
//	  - a gateway that is set and does not work: a function without one is let out nowhere until it does
//	  - one that sleeps is still called, so it follows the policy too; a tunnel that gets another name is followed
//	  - the reconciler never puts an older version over one deployed since it looked
//	  - while a newer deployment waits (approval), the serving version still follows the policy and comes back when lost
//	  - a removed function's tunnel goes before the function does; when that fails the function stays for the next try
//	  - retention, restarts of Kild (nothing remembered): policies are sent once more

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// compRunner is a runner that takes components, streams and enforces egress.
type compRunner struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	mu        sync.Mutex
	caps      *functionv1.Capabilities
	arts      map[string][]byte
	fns       map[string]*functionv1.Manifest
	deploys   []*functionv1.Manifest
	puts      int
	refuse    error // Deploy's answer
	order     *[]string
	ep        *functionv1.StreamEndpoint
	asked     int // GetStreamEndpoint
	logs      map[string][]*functionv1.LogLine
	invokes   int
	access    map[string]*functionv1.DataAccess // SetDataApi (token_test.go)
	address   string
	doorKey   string
	accessErr error
	invoke    func(context.Context, *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) // nil: "whole"
	compiles  []string                                                                             // the targets it was asked for (compiled_test.go)
	compiling error                                                                                // CompileArtifact's answer
	short     bool                                                                                 // its code breaks off
	noCode    bool                                                                                 // it takes no compiled code
}

func (r *compRunner) GetCapabilities(context.Context, *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&functionv1.GetCapabilitiesResponse{Capabilities: r.caps}), nil
}

func (r *compRunner) Deploy(_ context.Context, req *connect.Request[functionv1.DeployRequest]) (*connect.Response[functionv1.DeployResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := req.Msg.Manifest
	if a := m.Artifact; a != nil && r.arts[a.Digest] == nil {
		return connect.NewResponse(&functionv1.DeployResponse{MissingArtifact: true}), nil
	}
	if c := m.Artifact.GetCompiled(); c != nil && r.arts[c.Digest] == nil {
		return connect.NewResponse(&functionv1.DeployResponse{MissingCompiled: true}), nil
	}
	*r.order = append(*r.order, "deploy "+m.Version)
	if r.refuse != nil {
		return nil, r.refuse
	}
	r.fns[m.FunctionId] = m
	r.deploys = append(r.deploys, m)
	return connect.NewResponse(&functionv1.DeployResponse{Deployment: &functionv1.Deployment{FunctionId: m.FunctionId, Version: m.Version, State: "running"}}), nil
}

func (r *compRunner) PutArtifact(_ context.Context, st *connect.ClientStream[functionv1.PutArtifactRequest]) (*connect.Response[functionv1.PutArtifactResponse], error) {
	var a *functionv1.Artifact
	var b []byte
	for st.Receive() {
		if x := st.Msg().GetArtifact(); x != nil {
			a = x
		}
		b = append(b, st.Msg().GetChunk()...)
	}
	sum := sha256.Sum256(b)
	if st.Err() != nil || a == nil || a.Digest != "sha256:"+hex.EncodeToString(sum[:]) || a.Size != uint64(len(b)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the bytes are not what the first message named"))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noCode && a.MediaType == mediaCompiled {
		return nil, connect.NewError(connect.CodeInternal, errors.New("the disk is full"))
	}
	r.arts[a.Digest] = b
	r.puts++
	return connect.NewResponse(&functionv1.PutArtifactResponse{}), nil
}

func (r *compRunner) List(context.Context, *connect.Request[functionv1.ListRequest]) (*connect.Response[functionv1.ListResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := &functionv1.ListResponse{}
	for id, m := range r.fns {
		d := &functionv1.Deployment{FunctionId: id, Version: m.Version, EgressDevice: m.GetEgress().GetDevice()}
		if m.Artifact.GetNative() {
			d.NativeDigest = m.Artifact.Digest
		}
		d.TokenEndsAtMs = r.access[id].GetEndsAtMs()
		res.Deployments = append(res.Deployments, d)
	}
	return connect.NewResponse(res), nil
}

func (r *compRunner) Remove(_ context.Context, req *connect.Request[functionv1.RemoveRequest]) (*connect.Response[functionv1.RemoveResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.order = append(*r.order, "remove "+req.Msg.FunctionId)
	delete(r.fns, req.Msg.FunctionId)
	return connect.NewResponse(&functionv1.RemoveResponse{}), nil
}

func (r *compRunner) has(id string) *functionv1.Manifest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fns[id]
}

func (r *compRunner) sent() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.deploys)
}

// pathNet is a network that brings host paths up.
type pathNet struct {
	networkv1connect.UnimplementedNetworkServiceHandler
	mu    sync.Mutex
	can   bool
	fail  error
	name  string              // of its devices, before the path's id
	sets  map[string][]string // holder → path ids
	order *[]string
}

func (n *pathNet) GetCapabilities(context.Context, *connect.Request[networkv1.GetCapabilitiesRequest]) (*connect.Response[networkv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&networkv1.GetCapabilitiesResponse{Capabilities: &networkv1.Capabilities{HostPaths: n.can}}), nil
}

func (n *pathNet) SetHostPaths(_ context.Context, req *connect.Request[networkv1.SetHostPathsRequest]) (*connect.Response[networkv1.SetHostPathsResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.fail != nil {
		return nil, n.fail
	}
	res := &networkv1.SetHostPathsResponse{}
	var ids []string
	for _, p := range req.Msg.Paths {
		ids = append(ids, p.Id)
		res.Paths = append(res.Paths, &networkv1.HostPath{Id: p.Id, Device: cmp.Or(n.name, "kwg-") + p.Id})
	}
	if ids == nil {
		delete(n.sets, req.Msg.Holder)
	} else {
		n.sets[req.Msg.Holder] = ids
	}
	*n.order = append(*n.order, "paths "+strings.Join(ids, ","))
	return connect.NewResponse(res), nil
}

func (n *pathNet) of(holder string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.sets[holder], ",")
}

type compHost struct {
	deploy.Components
	net     networkv1connect.NetworkServiceClient
	runners []*domain.ComponentInstance // instead of f/test
}

func (c *compHost) Instances(_ context.Context, kind string) ([]*domain.ComponentInstance, error) {
	if kind == Kind && c.runners != nil {
		return c.runners, nil
	}
	id := map[string]string{Kind: "f/test", deploy.KindNetwork: "net/test"}[kind]
	return []*domain.ComponentInstance{{ID: id, Component: id, Enabled: true}}, nil
}

func (c *compHost) Network(string) (networkv1connect.NetworkServiceClient, error) { return c.net, nil }

type world struct {
	*testing.T
	ctx   context.Context
	s     *Service
	st    store.Store
	cfg   *config.Resolver
	r     *compRunner
	host  *compHost
	net   *pathNet
	reg   *registry.Registry
	proj  *domain.Project
	env   *domain.Environment
	order []string
	pol   *networkv1.EgressPolicy
	polE  error
	revs  int64
}

const fnID = "res_01jfn"

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_t")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	w := &world{T: t, ctx: ctx, st: st, cfg: cfg}
	if w.reg, err = registry.Open(registry.Options{Dir: t.TempDir(), Config: cfg}); err != nil {
		t.Fatal(err)
	}
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	w.proj = &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, w.proj); err != nil {
		t.Fatal(err)
	}
	w.env = w.environment(w.proj.ID, "production", fnID, nil)

	w.r = &compRunner{arts: map[string][]byte{}, fns: map[string]*functionv1.Manifest{}, order: &w.order, logs: map[string][]*functionv1.LogLine{},
		caps: &functionv1.Capabilities{Tier: functionv1.Tier_TIER_ISOLATE, Available: true, Artifacts: true, HttpStream: true, EgressPolicy: true}}
	w.net = &pathNet{can: true, sets: map[string][]string{}, order: &w.order}
	mux := http.NewServeMux()
	mux.Handle(functionv1connect.NewFunctionServiceHandler(w.r))
	mux.Handle(networkv1connect.NewNetworkServiceHandler(w.net))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	w.host = &compHost{net: networkv1connect.NewNetworkServiceClient(srv.Client(), srv.URL)}
	w.s = &Service{Config: cfg, Store: st, Log: slog.New(slog.DiscardHandler), Artifacts: w.reg, ImageFiles: w.reg.ImageFiles,
		Engine: deploy.New(deploy.Options{Store: st, Config: cfg, Components: w.host, Logger: slog.New(slog.DiscardHandler)}),
		OTEL: func(string, string, string, string, string) map[string]string {
			return map[string]string{"OTEL_X": "1"}
		},
		Logs: func(string, string, string, ...string) {}, Publish: func(domain.Event) {},
		conns: map[string]functionv1connect.FunctionServiceClient{"f/test": functionv1connect.NewFunctionServiceClient(srv.Client(), srv.URL)},
		cons:  map[string]*consumer{}, rate: map[string]*window{}, counts: map[string]*Count{}, booked: map[string]bool{}, fires: map[string]bool{}}
	t.Cleanup(w.s.late.Wait)
	old := deploy.EgressPolicy
	deploy.EgressPolicy = func(context.Context, string, string, *domain.Resource) (*networkv1.EgressPolicy, error) {
		return w.pol, w.polE
	}
	t.Cleanup(func() { deploy.EgressPolicy = old })
	return w
}

func (w *world) environment(projectID, name, resID string, a *Artifact) *domain.Environment {
	w.Helper()
	doc := domain.NewDocument()
	doc.Resources[resID] = function(&Spec{Artifact: a})
	e := &domain.Environment{ProjectID: projectID, Name: name}
	if err := w.st.CreateEnvironment(w.ctx, e, doc); err != nil {
		w.Fatal(err)
	}
	return e
}

func function(sp *Spec) *domain.Resource {
	r := &domain.Resource{Kind: domain.KindFunction, Name: "fn", Bindings: map[string]string{Aspect: "f/test"}}
	sp.Tier = TierIsolate
	if err := Put(r, sp); err != nil {
		panic(err)
	}
	return r
}

// component is a small one with its own digest: a custom section after the header.
func component(name string) []byte {
	return append([]byte("\x00asm\x0d\x00\x01\x00\x00"), append([]byte{byte(len(name) + 1), byte(len(name))}, name...)...)
}

func (w *world) upload(resID, name string) *Artifact {
	w.Helper()
	a, err := w.s.Upload(w.ctx, w.r.caps, resID, bytes.NewReader(component(name)), name+".wasm")
	if err != nil {
		w.Fatal(err)
	}
	return a
}

// deployment stores one in state.
func (w *world) deployment(r *domain.Resource, state domain.DeploymentState) *domain.Deployment {
	w.Helper()
	w.revs++
	raw, _ := json.Marshal(deploy.Snapshot{Resource: r, ProjectID: w.proj.ID})
	d := &domain.Deployment{EnvironmentID: w.env.ID, ResourceID: fnID, Revision: w.revs, State: state, Snapshot: raw}
	if err := w.st.CreateDeployment(w.ctx, d); err != nil {
		w.Fatal(err)
	}
	return d
}

// put runs a deployment's isolate step and wants it to succeed.
func (w *world) put(d *domain.Deployment) {
	w.Helper()
	if msg := w.try(d); msg != "" {
		w.Fatal(msg)
	}
}

func (w *world) try(d *domain.Deployment) string {
	w.Helper()
	snap := deploy.ReadSnapshot(d)
	msg, err := w.s.deployIsolate(w.ctx, d, snap.Resource, map[string]string{"A": "b"})
	if err != nil {
		w.Fatal(err)
	}
	return msg
}

func (w *world) reconcile() {
	w.Helper()
	if err := w.s.Reconcile(w.ctx); err != nil {
		w.Fatal(err)
	}
}

func viaGateway(id string) *networkv1.EgressPolicy {
	return &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: id, Wireguard: &networkv1.WireGuardPath{Endpoint: "gw.example.com:51820"}}}
}

func TestComponentDeployAndRollback(t *testing.T) {
	w := newWorld(t)
	one, two := w.upload(fnID, "one"), w.upload(fnID, "two")
	if one.Digest == two.Digest || one.Size != int64(len(component("one"))) || one.Name != "one.wasm" {
		t.Fatalf("uploads: %+v %+v", one, two)
	}
	first := w.deployment(function(&Spec{Artifact: one}), domain.DeployActive)
	w.put(first)
	m := w.r.has(fnID)
	if m.Artifact.Digest != one.Digest || m.Artifact.Size != uint64(one.Size) || m.Artifact.MediaType != "application/wasm" || m.Artifact.Ref != "functions/"+fnID+"@"+one.Manifest {
		t.Errorf("the runner got %v, want %+v", m.Artifact, one)
	}
	if !maps.Equal(m.Env, map[string]string{"A": "b"}) || len(m.EgressAllow) != 0 {
		t.Errorf("env %v, allow %v: only the function's own variables, and the policy in egress", m.Env, m.EgressAllow)
	}
	w.put(w.deployment(function(&Spec{Artifact: two}), domain.DeployActive))
	if w.r.puts != 2 || w.r.has(fnID).Artifact.Digest != two.Digest {
		t.Errorf("%d uploads to the runner, runs %v", w.r.puts, w.r.has(fnID).Artifact)
	}
	w.put(w.deployment(deploy.ReadSnapshot(first).Resource, domain.DeployActive)) // a rollback reuses the snapshot
	if w.r.puts != 2 || w.r.has(fnID).Artifact.Digest != one.Digest {
		t.Errorf("rollback: %d uploads, runs %v, want %s without sending it again", w.r.puts, w.r.has(fnID).Artifact, one.Digest)
	}
	w.r.mu.Lock()
	clear(w.r.arts) // the runner's disk was wiped
	w.r.mu.Unlock()
	w.put(first)
	if w.r.puts != 3 || !bytes.Equal(w.r.arts[one.Digest], component("one")) {
		t.Errorf("a runner without it: %d uploads, want the same bytes again", w.r.puts)
	}
}

func TestComponentRefused(t *testing.T) {
	w := newWorld(t)
	mustSet(t, w.cfg, SetArtifactMax.Key, 1024)
	for name, c := range map[string]struct {
		body []byte
		want string
	}{
		"too large":        {append(component("x"), make([]byte, 2000)...), "functions.artifact.max_bytes"},
		"not wasm":         {[]byte("#!/bin/sh\n"), "WebAssembly"},
		"a core module":    {[]byte("\x00asm\x01\x00\x00\x00"), "component"},
		"nothing":          {nil, "WebAssembly"},
		"compiled for one": {[]byte("\x7fELF\x02\x01\x01\x00"), "WebAssembly"}, // a .cwasm
	} {
		_, err := w.s.Upload(w.ctx, w.r.caps, fnID, bytes.NewReader(c.body), "x.wasm")
		if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want invalid naming %q", name, err, c.want)
		}
	}
	caps := &functionv1.Capabilities{Artifacts: true, MaxBundleBytes: 10}
	if _, err := w.s.Upload(w.ctx, caps, fnID, bytes.NewReader(component("longer than ten")), ""); err == nil {
		t.Error("the runner's lower limit does not count")
	}

	a := w.upload(fnID, "a")
	wrong := *a
	wrong.Digest = "sha256:" + strings.Repeat("0", 64)
	other := w.upload("res_01jother", "secret")
	gone := *a
	gone.Manifest = "sha256:" + strings.Repeat("1", 64)
	for name, a := range map[string]*Artifact{"wrong digest": &wrong, "another function's": other, "never uploaded": &gone, "no digest at all": {Manifest: "latest"}} {
		sp := &Spec{Artifact: a}
		if err := w.s.CheckCode(w.ctx, w.r.caps, w.proj.ID, fnID, sp); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if msg := w.try(w.deployment(function(&Spec{Artifact: a}), domain.DeployDeploying)); msg == "" {
			t.Errorf("%s: deployed", name)
		}
	}
	sp := &Spec{Artifact: &Artifact{Digest: a.Digest, Manifest: a.Manifest, Size: 7, Name: "lie"}}
	if err := w.s.CheckCode(w.ctx, w.r.caps, w.proj.ID, fnID, sp); err != nil || *sp.Artifact != *a {
		t.Errorf("%v, %+v: Kild fills in size and name", err, sp.Artifact)
	}
	w.s.Artifacts = nil
	if err := w.s.CheckCode(w.ctx, w.r.caps, w.proj.ID, fnID, sp); err == nil || !strings.Contains(err.Error(), "registry.enabled") {
		t.Errorf("registry off: %v", err)
	}
}

func TestComponentOfACopy(t *testing.T) {
	w := newWorld(t)
	a := w.upload(fnID, "a")
	doc := domain.NewDocument()
	doc.Resources[fnID] = function(&Spec{Artifact: a})
	if _, err := w.st.AppendRevision(w.ctx, w.env.ID, 1, doc, "upload"); err != nil {
		t.Fatal(err)
	}
	const copied = "res_01jcopy"
	w.environment(w.proj.ID, "preview", copied, a)
	got, f, err := w.s.OpenArtifact(w.ctx, w.proj.ID, copied, a)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	_ = f.Close()
	if *got != *a || !bytes.Equal(b, component("a")) {
		t.Errorf("the copy has %+v, want %+v", got, a)
	}
	if _, f, err := w.reg.OpenWasm(w.ctx, artifactRepo(copied), a.Manifest); err != nil {
		t.Errorf("the copy must have its own from now on: %v", err)
	} else {
		_ = f.Close()
	}
	ws, err := w.st.GetProject(w.ctx, w.proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.WorkspaceID, Name: "other"}
	if err := w.st.CreateProject(w.ctx, p); err != nil {
		t.Fatal(err)
	}
	w.environment(p.ID, "production", "res_01jthief", a)
	if _, _, err := w.s.OpenArtifact(w.ctx, p.ID, "res_01jthief", a); !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "upload") {
		t.Errorf("another project's component: %v, want refused with what to do", err)
	}
}

// A copy of an environment as it was (core/timetravel) runs a component that
// nobody's settings name any more: the function hands it over.
func TestHandOver(t *testing.T) {
	w := newWorld(t)
	then, now := w.upload(fnID, "a"), w.upload(fnID, "b")
	doc := domain.NewDocument()
	doc.Resources[fnID] = function(&Spec{Artifact: now})
	if _, err := w.st.AppendRevision(w.ctx, w.env.ID, 1, doc, "upload"); err != nil {
		t.Fatal(err)
	}
	const copied = "res_01jcopy"
	w.environment(w.proj.ID, "as it was", copied, then)
	if _, f, err := w.s.OpenArtifact(w.ctx, w.proj.ID, copied, then); err == nil {
		_ = f.Close()
		t.Fatal("it was found without that, so this test shows nothing")
	}
	for range 2 { // again after a crash
		if err := w.s.HandOver(w.ctx, w.proj.ID, fnID, copied, function(&Spec{Artifact: then})); err != nil {
			t.Fatal(err)
		}
	}
	_, f, err := w.s.OpenArtifact(w.ctx, w.proj.ID, copied, then)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if b, _ := io.ReadAll(f); !bytes.Equal(b, component("a")) {
		t.Errorf("%q", b)
	}
	if err := w.s.HandOver(w.ctx, w.proj.ID, fnID, copied, function(&Spec{Entry: "index.ts"})); err != nil {
		t.Errorf("one without a component: %v", err)
	}
}

func TestCheckRunner(t *testing.T) {
	wasm, files := &functionv1.Capabilities{Artifacts: true}, &functionv1.Capabilities{}
	src := func(kind string) *Source { return &Source{Kind: kind, Repo: "github.com/a/b", Ref: "ghcr.io/a/b:1"} }
	for name, c := range map[string]struct {
		caps *functionv1.Capabilities
		sp   Spec
		want string // "" is fine
	}{
		"component on f/wasm":  {wasm, Spec{Artifact: &Artifact{}}, ""},
		"files on f/deno":      {files, Spec{Files: []File{{Path: "index.ts"}}}, ""},
		"git on f/wasm":        {wasm, Spec{Source: src(SourceGit)}, ""},
		"oci on f/wasm":        {wasm, Spec{Source: src(SourceOCI)}, ""},
		"files on f/wasm":      {wasm, Spec{Files: []File{{Path: "index.ts"}}}, "f/deno"},
		"component on f/deno":  {files, Spec{Artifact: &Artifact{}}, "f/wasm"},
		"oci on f/deno":        {files, Spec{Source: src(SourceOCI)}, "f/wasm"},
		"nothing on f/wasm":    {wasm, Spec{}, "upload"},
		"fetched, but nothing": {wasm, Spec{Source: src(SourceGit), Origin: &Origin{}}, "upload"},
	} {
		err := checkRunner(c.caps, &c.sp)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	both := Spec{Artifact: &Artifact{}, Entry: "index.ts", Files: []File{{Path: "index.ts"}}}
	if both.Check(1<<20) == nil {
		t.Error("files and a component together were accepted")
	}
	for name, s := range map[string]Source{"no ref": {Kind: SourceOCI}, "spaces": {Kind: SourceOCI, Ref: " ghcr.io/a/b"}, "a repo": {Kind: SourceOCI, Ref: "ghcr.io/a/b", Repo: "github.com/a/b"}} {
		if (&Spec{Source: &s}).Check(0) == nil {
			t.Errorf("oci source with %s was accepted", name)
		}
	}
}

func TestPickWasm(t *testing.T) {
	f := func(p ...string) (out []registry.ImageFile) {
		for _, x := range p {
			out = append(out, registry.ImageFile{Path: x})
		}
		return out
	}
	for _, c := range []struct {
		files      []registry.ImageFile
		want       string
		path, fail string
	}{
		{f("app.wasm"), "", "app.wasm", ""},
		{f("README.md", "dist/App.WASM"), "", "dist/App.WASM", ""},
		{f("a.wasm", "b.wasm"), "b.wasm", "b.wasm", ""},
		{f("a.wasm", "b.wasm"), "", "", "Entry"},
		{f("a.wasm"), "c.wasm", "", "a.wasm"},
		{f("main.rs"), "", "", "build source"},
		{nil, "", "", "no .wasm"},
	} {
		got, err := pickWasm(c.files, c.want)
		if got.Path != c.path || (err != nil) != (c.fail != "") || err != nil && !strings.Contains(err.Error(), c.fail) {
			t.Errorf("%v want %q: %q %v", c.files, c.want, got.Path, err)
		}
	}
}

// fakeStore answers PullWasm like a registry whose tag moves.
type tagStore struct {
	*registry.Registry
	now string
}

func (s *tagStore) PullWasm(ctx context.Context, ref, repo string, limit int64, _ ...string) (registry.Wasm, error) {
	if s.now == "" {
		return registry.Wasm{}, context.DeadlineExceeded
	}
	a, err := s.PushWasm(ctx, repo, bytes.NewReader(component(s.now)), limit, "")
	a.Source = ref + "@" + a.Digest
	return a, err
}

func TestOCISource(t *testing.T) {
	w := newWorld(t)
	tags := &tagStore{Registry: w.reg, now: "one"}
	w.s.Artifacts = tags
	r := function(&Spec{Source: &Source{Kind: SourceOCI, Ref: "ghcr.io/acme/app:latest"}})
	fetch := func() *domain.Resource {
		p := plan(r)
		if p == nil || !p.Pull || p.Repo != "" {
			t.Fatalf("plan %+v: an OCI source builds nothing", p)
		}
		p.ResourceID = fnID
		out, _, fail := w.s.fetched(w.ctx, &deploy.Snapshot{Resource: r, ProjectID: w.proj.ID}, p, "")
		if fail != "" {
			t.Fatal(fail)
		}
		if plan(out) != nil {
			t.Error("a fetched deployment would be fetched again: a rollback must not pull")
		}
		return out
	}
	first := fetch()
	sp := Of(first)
	if sp.Artifact == nil || sp.Origin == nil || sp.Origin.Ref != "ghcr.io/acme/app:latest" || !strings.Contains(sp.Origin.Image, "@sha256:") || Of(r).Artifact != nil {
		t.Errorf("fetched %+v from %+v", sp.Artifact, sp.Origin)
	}
	tags.now = "two" // the tag moves
	second := fetch()
	if Of(second).Artifact.Digest == sp.Artifact.Digest {
		t.Error("a deploy did not follow the tag")
	}
	w.put(w.deployment(second, domain.DeployActive))
	w.put(w.deployment(first, domain.DeployActive))
	if got := w.r.has(fnID).Artifact.Digest; got != sp.Artifact.Digest {
		t.Errorf("a rollback runs %s, want what the first deployment pulled (%s)", got, sp.Artifact.Digest)
	}
	tags.now = ""
	p := plan(r)
	p.ResourceID = fnID
	if _, _, fail := w.s.fetched(w.ctx, &deploy.Snapshot{Resource: r}, p, ""); !strings.Contains(fail, "functions.source.read_timeout") {
		t.Errorf("a slow registry: %q, want the setting named", fail)
	}
}

func TestRetentionKeepsWhatRuns(t *testing.T) {
	w := newWorld(t)
	a := w.upload(fnID, "a")
	d := w.deployment(function(&Spec{Artifact: a}), domain.DeployActive)
	keep, err := deploy.ProtectedImages(w.st)(w.ctx)
	if err != nil || !keep("functions/"+fnID, a.Manifest) {
		t.Errorf("%v: the component of live deployment %s is not protected", err, d.ID)
	}
	if keep("functions/"+fnID, w.upload(fnID, "b").Manifest) {
		t.Error("everything is protected")
	}
}

func TestEgressPolicyReachesTheRunner(t *testing.T) {
	w := newWorld(t)
	a := w.upload(fnID, "a")
	w.pol = &networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"api.stripe.com", "*.github.com"}, AllowCidrs: []string{"203.0.113.0/24"}}
	d := w.deployment(function(&Spec{Artifact: a}), domain.DeployActive)
	w.put(d)
	eg := w.r.has(fnID).Egress
	if !eg.Allowlist || !slices.Equal(eg.AllowDomains, w.pol.AllowDomains) || !slices.Equal(eg.AllowCidrs, w.pol.AllowCidrs) || eg.Device != "" {
		t.Errorf("the runner got %v, want the whole policy, wildcards and ranges too", eg)
	}
	w.reconcile()
	w.reconcile()
	if n := w.r.sent(); n != 1 {
		t.Errorf("%d deploys with nothing changed, want 1", n)
	}
	w.pol = &networkv1.EgressPolicy{Allowlist: true}
	w.reconcile()
	if eg := w.r.has(fnID).Egress; w.r.sent() != 2 || !eg.Allowlist || len(eg.AllowDomains)+len(eg.AllowCidrs) != 0 {
		t.Errorf("%d deploys, policy %v: a changed policy must apply without a deploy", w.r.sent(), eg)
	}
	w.polE = errors.New("the egress component is down")
	w.reconcile()
	if w.r.sent() != 2 || w.r.has(fnID) == nil {
		t.Error("a function that may reach nothing already needs no other deploy")
	}
	if msg := w.try(d); !strings.Contains(msg, "the egress component is down") {
		t.Errorf("a deploy with no readable policy: %q, want refused", msg)
	}
	w.polE = nil
	w.s.egress = nil // Kild restarted: what the runner has is not known
	w.reconcile()
	w.reconcile()
	if w.r.sent() != 3 {
		t.Errorf("%d deploys after a restart, want the policy sent once more", w.r.sent()-2)
	}
	// Asleep it still answers schedules and calls, so it follows as well.
	w.move(d, domain.DeployActive, domain.DeploySleeping)
	w.pol = viaGateway("one")
	w.reconcile()
	if eg := w.r.has(fnID).Egress; eg.Device != "kwg-one" {
		t.Errorf("a sleeping function has %v, want the project's gateway", eg)
	}
	// Settings that could not be read for a moment change nothing.
	sent := w.r.sent()
	w.pol, w.polE = nil, fmt.Errorf("%w: database is locked", deploy.ErrEgressUnread)
	w.reconcile()
	if w.r.sent() != sent {
		t.Error("deployed again because of a failed read")
	}
	w.pol, w.polE = viaGateway("one"), nil
	// The network component lost its state and names the tunnel differently.
	w.net.name = "new-"
	w.reconcile()
	n := w.r.sent()
	w.reconcile()
	if eg := w.r.has(fnID).Egress; eg.Device != "new-one" || w.r.sent() != n {
		t.Errorf("the function has %v after %d more deploys, want its tunnel's new name", eg, w.r.sent()-n)
	}
}

func TestEgressGateway(t *testing.T) {
	w := newWorld(t)
	a := w.upload(fnID, "a")
	h := holder("f/test", fnID)
	res := function(&Spec{Artifact: a})

	w.pol = &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: "ts", RedirectTcpPort: 1080}}
	if msg := w.try(w.deployment(res, domain.DeployFailed)); !strings.Contains(msg, "e/gateway") {
		t.Errorf("a proxy path: %q, want refused with what works", msg)
	}
	w.pol = viaGateway("one")
	w.net.can = false
	if msg := w.try(w.deployment(res, domain.DeployFailed)); !strings.Contains(msg, "net/bridge") {
		t.Errorf("no network with host paths: %q", msg)
	}
	w.net.can, w.net.fail = true, connect.NewError(connect.CodeFailedPrecondition, errors.New("the kernel has no WireGuard"))
	if msg := w.try(w.deployment(res, domain.DeployFailed)); !strings.Contains(msg, "the kernel has no WireGuard") {
		t.Errorf("a tunnel that does not come up: %q", msg)
	}
	if w.r.sent() != 0 {
		t.Fatal("the function runs without its gateway")
	}

	w.net.fail = nil
	w.order = nil
	first := w.deployment(res, domain.DeployActive)
	w.put(first)
	if got := w.r.has(fnID).Egress.Device; got != "kwg-one" || !slices.Equal(w.order, []string{"paths one", "deploy " + first.ID}) {
		t.Errorf("device %q after %v: the tunnel comes first", got, w.order)
	}

	// The project moves to another gateway: both tunnels until the runner uses the new one.
	w.pol = viaGateway("two")
	w.order = nil
	second := w.deployment(res, domain.DeployActive)
	w.put(second)
	if w.net.of(h) != "two,one" || w.r.has(fnID).Egress.Device != "kwg-two" {
		t.Errorf("tunnels %q, device %s", w.net.of(h), w.r.has(fnID).Egress.Device)
	}
	w.finish(first)
	w.reconcile()
	if w.net.of(h) != "two" {
		t.Errorf("tunnels %q after the reconcile, want the old one gone", w.net.of(h))
	}

	// A deploy that fails after its tunnel came up leaves nothing behind.
	w.pol = nil
	w.reconcile()
	if w.net.of(h) != "" || w.r.has(fnID).Egress.Device != "" {
		t.Errorf("no gateway any more: tunnels %q, device %q", w.net.of(h), w.r.has(fnID).Egress.Device)
	}
	w.pol = viaGateway("three")
	w.r.refuse = connect.NewError(connect.CodeInvalidArgument, errors.New("no"))
	if msg := w.try(w.deployment(res, domain.DeployFailed)); msg == "" || w.net.of(h) != "three" {
		t.Errorf("%q, tunnels %q", msg, w.net.of(h))
	}
	w.r.refuse, w.pol = nil, nil
	w.reconcile()
	if w.net.of(h) != "" {
		t.Errorf("tunnels %q are left of the failed deploy", w.net.of(h))
	}

	// Removed: the tunnel goes first, and while that fails the function stays, with no way out.
	w.pol = viaGateway("four")
	w.reconcile()
	w.finish(second)
	w.net.fail = errors.New("busy")
	w.reconcile()
	if w.r.has(fnID) == nil {
		t.Error("removed although its tunnel is still up: nothing would try again")
	}
	w.net.fail, w.order = nil, nil
	w.reconcile()
	if w.r.has(fnID) != nil || w.net.of(h) != "" || !slices.Equal(w.order, []string{"paths ", "remove " + fnID}) {
		t.Errorf("after the removal: %v, tunnels %q, %v", w.r.has(fnID), w.net.of(h), w.order)
	}
}

// A gateway is set and does not work: the function, which ran without one, may
// not go on leaving from the host's address, and works again once the gateway does.
func TestEgressShutUntilItsPathWorks(t *testing.T) {
	w := newWorld(t)
	var said []string
	w.s.Logs = func(_, _, _ string, lines ...string) { said = append(said, lines...) }
	d := w.deployment(function(&Spec{Artifact: w.upload(fnID, "a")}), domain.DeployActive)
	shut := func(name string) {
		t.Helper()
		w.reconcile()
		n := w.r.sent()
		w.reconcile()
		eg := w.r.has(fnID).Egress
		if !eg.Allowlist || len(eg.AllowDomains)+len(eg.AllowCidrs) != 0 || eg.Device != "" || w.r.has(fnID).Version != d.ID {
			t.Errorf("%s: the function has %v, want nothing allowed", name, eg)
		}
		if w.r.sent() != n || len(said) != 1 || !strings.Contains(said[0], "blocked") {
			t.Errorf("%s: %d more deploys, said %q; want it blocked and said once", name, w.r.sent()-n, said)
		}
		said = nil
	}
	opens := func(device string) {
		t.Helper()
		w.reconcile()
		if eg := w.r.has(fnID).Egress; eg.Allowlist || eg.Device != device {
			t.Errorf("the function has %v, want it open through %q", eg, device)
		}
	}
	w.put(d)
	said = nil
	w.pol, w.net.fail = viaGateway("one"), errors.New("no route to the gateway")
	shut("the tunnel does not come up")
	w.net.fail = nil
	opens("kwg-one")

	// One that has a tunnel keeps it: nothing leaves from the host.
	n := w.r.sent()
	w.pol, w.net.fail = viaGateway("two"), errors.New("no route to the gateway")
	w.reconcile()
	w.pol, w.net.fail, w.polE = nil, nil, errors.New("e/gateway is not running")
	w.reconcile()
	if eg := w.r.has(fnID).Egress; w.r.sent() != n || eg.Device != "kwg-one" || len(said) != 0 {
		t.Errorf("%d more deploys, the function has %v", w.r.sent()-n, eg)
	}

	w.polE = nil
	opens("")
	w.polE = errors.New("e/gateway is not running")
	shut("the path is not known")
	w.polE = nil
	opens("")
	w.pol = &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: "ts", RedirectTcpPort: 1080}}
	shut("a proxy path")
	w.pol = nil
	opens("")

	// Kild restarted before it could apply the gateway: the runner says that the function has none.
	w.s.egress = nil
	w.pol, w.net.fail = viaGateway("one"), errors.New("no route to the gateway")
	shut("after a restart")
	w.net.fail = nil
	opens("kwg-one")
	// And with its tunnel up, while the components start again: it stays as it is.
	w.s.egress, w.polE = nil, errors.New("e/gateway is not running")
	n = w.r.sent()
	w.reconcile()
	if w.r.sent() != n {
		t.Error("cut off although it has its tunnel")
	}
}

// finish ends a serving deployment (it was replaced or removed).
func (w *world) finish(d *domain.Deployment) {
	w.Helper()
	w.move(d, domain.DeployActive, domain.DeployDraining, domain.DeployRemoved)
}

func (w *world) move(d *domain.Deployment, states ...domain.DeploymentState) {
	w.Helper()
	for i := range states[1:] {
		err := w.st.Tx(w.ctx, func(tx store.Tx) error {
			_, err := tx.TransitionDeployment(w.ctx, d.ID, states[i], states[i+1], "", "")
			return err
		})
		if err != nil {
			w.Fatal(err)
		}
	}
}

func TestReconcileLeavesNewerVersionsAlone(t *testing.T) {
	w := newWorld(t)
	one, two := w.upload(fnID, "one"), w.upload(fnID, "two")
	old := w.deployment(function(&Spec{Artifact: one}), domain.DeployActive)
	w.put(old)
	snap := deploy.ReadSnapshot(old)
	listed := time.Now()
	time.Sleep(20 * time.Millisecond) // a deploy begins after the reconciler read what serves
	next := w.deployment(function(&Spec{Artifact: two}), domain.DeployDeploying)
	w.put(next)
	w.pol = &networkv1.EgressPolicy{Allowlist: true} // and a setting changes
	if err := w.s.followEgress(w.ctx, "f/test", w.r.caps, old, &snap, &functionv1.Deployment{}, listed); err != nil {
		t.Fatal(err)
	}
	if got := w.r.has(fnID).Version; got != next.ID {
		t.Errorf("the runner has %s, want the newer %s", got, next.ID)
	}
	if ok, err := w.s.leave(w.ctx, "f/test", fnID, listed); ok || err != nil {
		t.Errorf("leave = %v, %v: it was deployed since", ok, err)
	}
	w.reconcile() // the deployment is on its way: its own business
	if got := w.r.has(fnID).Version; got != next.ID || w.r.sent() != 2 {
		t.Errorf("the runner has %s after %d deploys", got, w.r.sent())
	}
	// The new version failed and the old one still serves: the runner gets it back.
	time.Sleep(20 * time.Millisecond)
	w.move(next, domain.DeployDeploying, domain.DeployFailed)
	w.reconcile()
	if got := w.r.has(fnID).Version; got != old.ID {
		t.Errorf("the runner has %s, want the serving %s", got, old.ID)
	}
}

// A deployment can wait for approval for days. The version that serves follows
// a stricter policy meanwhile, and one the runner lost comes back.
func TestReconcileWhileADeploymentWaits(t *testing.T) {
	w := newWorld(t)
	one, two := w.upload(fnID, "one"), w.upload(fnID, "two")
	old := w.deployment(function(&Spec{Artifact: one}), domain.DeployActive)
	w.put(old)
	w.deployment(function(&Spec{Artifact: two}), domain.DeployWaiting)
	w.pol = &networkv1.EgressPolicy{Allowlist: true}
	w.reconcile()
	if m := w.r.has(fnID); m.Version != old.ID || !m.Egress.Allowlist {
		t.Errorf("the runner has %s with %v, want the serving %s with the allow-list", m.Version, m.Egress, old.ID)
	}
	w.r.mu.Lock()
	clear(w.r.fns)
	w.r.mu.Unlock()
	w.reconcile()
	if m := w.r.has(fnID); m == nil || m.Version != old.ID {
		t.Errorf("the lost function did not come back: %v", m)
	}
}

func mustSet(t *testing.T, cfg *config.Resolver, key string, v any) {
	t.Helper()
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		t.Fatal(err)
	}
}
