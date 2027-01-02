package buildnodes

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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/registry"
	buildcachev1 "github.com/oxums/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/oxums/kild/gen/kild/builder/v1"
	"github.com/oxums/kild/gen/kild/builder/v1/builderv1connect"
)

// fleet is a server with machines that may build. They are in this process, and
// do what a test tells them to, good or not.
type fleet struct {
	*Manager
	t    *testing.T
	dir  string
	room atomic.Uint64 // free bytes on the server, for images
	desk atomic.Uint64 // and for sources

	mu       sync.Mutex
	places   []nodes.BuildPlace
	unknown  error // why the server does not know its machines
	machines map[string]*machine
	audits   []string
	changes  int
}

type asKey struct{}

func newFleet(t *testing.T, set map[string]any) *fleet {
	t.Helper()
	file := map[string]any{"build.nodes.look_interval": 100}
	for k, v := range set {
		file[k] = v
	}
	cfg := config.NewResolver(nil, file)
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	f := &fleet{t: t, dir: filepath.Join(t.TempDir(), "sources"), machines: map[string]*machine{}}
	f.room.Store(1 << 40)
	f.desk.Store(1 << 40)
	f.Manager = New(Options{Config: cfg, Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Registry: func() *registry.Registry { return reg }, Machines: f, Dir: f.dir,
		Settings: func(_ context.Context, instance string) (json.RawMessage, error) {
			return fmt.Appendf(nil, `{"of":%q}`, instance), nil
		},
		Audit: func(_ context.Context, action, node string, meta any) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.audits = append(f.audits, action+" "+node+" "+fmt.Sprint(meta))
		},
		Changed: func(string) { f.mu.Lock(); f.changes++; f.mu.Unlock() },
		free: func(dir string) uint64 {
			if dir == f.dir {
				return f.desk.Load()
			}
			return f.room.Load()
		},
		node: func(ctx context.Context) string { id, _ := ctx.Value(asKey{}).(string); return id },
	})
	return f
}

func (f *fleet) BuildPlaces() ([]nodes.BuildPlace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unknown != nil {
		return nil, f.unknown
	}
	return slices.Clone(f.places), nil
}

func (f *fleet) Name(id string) string { return strings.TrimPrefix(id, "nd_") }

func (f *fleet) Conn(node, name string) component.Conn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return component.Conn{HTTPClient: f.machines[node], BaseURL: "http://node/components/" + name}
}

func (f *fleet) audited() []string { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.audits) }

// change edits what the server knows of a machine.
func (f *fleet) change(id string, how func(*nodes.BuildPlace)) {
	f.mu.Lock()
	for i := range f.places {
		if f.places[i].ID == id {
			how(&f.places[i])
		}
	}
	f.mu.Unlock()
	f.Kick()
}

// machine is a node. build is what it does with a build, its answer included.
type machine struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	f             *fleet
	id            string
	build         func(ctx context.Context, c *call) error
	away, removed atomic.Bool

	mu        sync.Mutex
	calls     []*call
	cancelled []string
	cuts      []func()
}

// add has a machine named name join, for builds only.
func (f *fleet) add(name, arch string, build func(ctx context.Context, c *call) error) *machine {
	m := &machine{f: f, id: "nd_" + name, build: build}
	if build == nil {
		m.build = good
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines[m.id] = m
	f.places = append(f.places, nodes.BuildPlace{ID: m.id, Name: name, Arch: arch, Role: nodes.RoleBuilds, CPUCores: 4, MemoryTotal: 8 << 30, MemoryFree: 6 << 30, DiskFree: 1 << 40})
	return m
}

func (m *machine) count() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.calls) }

// first is what it was asked to build first.
func (m *machine) first() *builderv1.BuildRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[0].req
}

// call is one time that the server asks a machine for a build.
type call struct {
	m    *machine
	n    int // 0: the first time
	req  *builderv1.BuildRequest
	send func(*builderv1.BuildResponse) error
}

func (m *machine) Build(ctx context.Context, r *connect.Request[builderv1.BuildRequest], out *connect.ServerStream[builderv1.BuildResponse]) error {
	m.mu.Lock()
	c := &call{m: m, n: len(m.calls), req: r.Msg, send: out.Send}
	m.calls = append(m.calls, c)
	m.mu.Unlock()
	return m.build(ctx, c)
}

func (m *machine) Cancel(_ context.Context, r *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelled = append(m.cancelled, r.Msg.BuildId)
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: true}), nil
}

func (m *machine) ended() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.cancelled)
}

// Do is the server's connection to the machine.
func (m *machine) Do(r *http.Request) (*http.Response, error) {
	if m.removed.Load() {
		return nil, connect.NewError(connect.CodeNotFound, &nodes.Unreachable{Node: m.id, Detail: "node " + m.id + " was removed"})
	}
	if m.away.Load() {
		return nil, connect.NewError(connect.CodeUnavailable, &nodes.Unreachable{Node: m.id, Detail: "node " + m.id + " has been unreachable since 10:00 UTC"})
	}
	_, h := builderv1connect.NewBuilderServiceHandler(m)
	mux := http.NewServeMux()
	mux.Handle("/components/dockerfile/", http.StripPrefix("/components/dockerfile", h))
	ctx, cancel := context.WithCancel(r.Context())
	b := &cuttable{}
	m.mu.Lock()
	m.cuts = append(m.cuts, func() { b.cut.Store(true); cancel() })
	m.mu.Unlock()
	res, err := (&local{h: mux}).Do(r.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, b.lost(err)
	}
	b.ReadCloser, res.Body = res.Body, b
	return res, nil
}

// lose cuts the connection. The machine goes on.
func (m *machine) lose() {
	m.away.Store(true)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cut := range m.cuts {
		cut()
	}
	m.cuts = nil
}

type cuttable struct {
	io.ReadCloser
	cut atomic.Bool
}

func (c *cuttable) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if err = c.lost(err); c.cut.Load() { // what it wrote since then did not get here
		n = 0
	}
	return n, err
}

// lost is what the server's end of a connection says once that broke.
func (c *cuttable) lost(err error) error {
	if c.cut.Load() {
		return connect.NewError(connect.CodeUnknown, &nodes.Unknown{Node: "it", Call: "Build"})
	}
	return err
}

// ---- what a machine does ----

// from is a request of a node's own, as it arrives here.
func (f *fleet) from(node, method, path string, body []byte, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://kild"+path, bytes.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), asKey{}, node)))
	return w
}

// ask is a request with the right of this build.
func (c *call) ask(method, path string, body []byte, hdr ...string) *httptest.ResponseRecorder {
	return c.m.f.from(c.m.id, method, "/build/"+c.req.Remote.Right+path, body, hdr...)
}

func (c *call) line(text string) {
	_ = c.send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: text}}})
}

func (c *call) result(r *builderv1.BuildResult) error {
	return c.send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: r}})
}

func digest(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }

// place is the repository and the tag of its image.
func (c *call) place() (repo, tag string) {
	_, image, _ := strings.Cut(c.req.ImageRef, "/")
	repo, tag, _ = strings.Cut(image, ":")
	return repo, tag
}

func (c *call) layer(b []byte) *httptest.ResponseRecorder {
	repo, _ := c.place()
	r := c.ask("POST", "/v2/"+repo+"/blobs/uploads/", nil)
	if r.Code != http.StatusAccepted {
		return r
	}
	return c.ask("PUT", r.Header().Get("Location")+"?digest="+digest(b), b)
}

// refused: a build that was cancelled meanwhile may not hand in anything more. It fails by itself then.
func refused(r *httptest.ResponseRecorder) bool {
	return r.Code == http.StatusForbidden && strings.Contains(r.Body.String(), "this build is over")
}

const manifestType = "application/vnd.oci.image.manifest.v1+json"

// image hands in an image for arch as BuildKit does, and returns its digest.
func (c *call) image(arch, content string) string {
	repo, tag := c.place()
	cfg, layer := fmt.Appendf(nil, `{"architecture":%q,"os":"linux"}`, arch), []byte(content)
	for _, b := range [][]byte{cfg, layer} {
		if r := c.layer(b); r.Code != http.StatusCreated && !refused(r) {
			c.m.f.t.Errorf("a layer was not taken: %d %s", r.Code, r.Body)
		}
	}
	m := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		manifestType, digest(cfg), len(cfg), digest(layer), len(layer))
	if r := c.ask("PUT", "/v2/"+repo+"/manifests/"+tag, m, "Content-Type", manifestType); r.Code != http.StatusCreated && !refused(r) {
		c.m.f.t.Errorf("the manifest was not taken: %d %s", r.Code, r.Body)
	}
	return digest(m)
}

func (c *call) arch() string { return ArchOf(c.req) }

// good builds what it is asked for.
func good(_ context.Context, c *call) error {
	c.line("built by " + c.m.id)
	c.image(c.arch(), "the app of "+c.req.ImageRef)
	return c.result(&builderv1.BuildResult{})
}

// trouble is an error that is the machine's.
func trouble(code string, free uint64, detail string) error {
	e := connect.NewError(connect.CodeUnavailable, errors.New(detail))
	d, _ := connect.NewErrorDetail(&builderv1.BuildProblem{Code: code, FreeBytes: free, Detail: detail})
	e.AddDetail(d)
	return e
}

func fails(err error) func(context.Context, *call) error {
	return func(context.Context, *call) error { return err }
}

// ---- what is built ----

const packedSource = "the packed source, 100 bytes or so of it"

// packer is the server's own builder.
type packer struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	mu    sync.Mutex
	times int
	err   error
	hangs chan struct{} // closed when it begins, and it never ends by itself. nil: it packs
}

func (p *packer) PackSource(ctx context.Context, r *connect.Request[builderv1.PackSourceRequest], out *connect.ServerStream[builderv1.PackSourceResponse]) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.times++
	if p.hangs != nil {
		close(p.hangs)
		<-ctx.Done()
		return ctx.Err()
	}
	_ = out.Send(&builderv1.PackSourceResponse{Part: &builderv1.PackSourceResponse_Log{Log: &builderv1.BuildLog{Text: "cloning " + r.Msg.GetSource().GetGit().GetUrl()}}})
	for _, half := range []string{packedSource[:10], packedSource[10:]} {
		if err := out.Send(&builderv1.PackSourceResponse{Part: &builderv1.PackSourceResponse_Data{Data: []byte(half)}}); err != nil {
			return err
		}
	}
	return p.err
}

// order is a build that somebody wants, and what they got to see of it.
type order struct {
	*Job
	f      *fleet
	packer *packer
	ctx    context.Context // of who reads it; nil: the test's

	mu     sync.Mutex
	log    []string
	places []build.Place
	others []*builderv1.BuildResponse // events that are no log and no step
	steps  int
	step   func(*builderv1.StepStarted) // nil: nobody asks
	result *builderv1.BuildResult
}

// order wants the image of a service for arch, from a private repository, with a secret.
func (f *fleet) order(deployment, arch string) *order {
	o := &order{f: f, packer: &packer{}}
	_, h := builderv1connect.NewBuilderServiceHandler(o.packer)
	o.Job = &Job{
		IsolatedBuild: build.IsolatedBuild{Deployment: deployment, Project: "prj_1", Environment: "env_1", Service: "svc_1", Name: "shop",
			Log: o.line, At: func(p build.Place) { o.mu.Lock(); defer o.mu.Unlock(); o.places = append(o.places, p) }},
		Component: "b/dockerfile", Instance: "docker-main", Emulate: true, Progress: 20 * time.Millisecond,
		Builder: builderv1connect.NewBuilderServiceClient(&local{h: h}, "http://server"),
		Request: &builderv1.BuildRequest{BuildId: deployment, CacheOwner: "prj_1/env_1/svc_1", Platforms: []string{"linux/" + arch}, ImageRef: registry.RefHost(f.o.Config) + "/kild/prj_1/svc_1:" + deployment,
			Source:  &builderv1.Source{RootDir: "web", ConfigPath: "Dockerfile.prod", Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: "https://git.example/shop.git", Username: "kild", Password: "the-git-login"}}},
			Secrets: []*builderv1.SecretMount{{Id: "NPM_TOKEN", Value: "the-npm-token"}}, BuildArgs: map[string]string{"A": "1"},
			RegistryLogins: []*builderv1.RegistryLogin{{Server: "ghcr.io", Username: "u", Password: "the-base-login"}},
			Resources:      &builderv1.BuildResources{TimeoutMs: 60_000},
			Cache: &buildcachev1.CacheDescriptors{MountNamespace: "ws/prj_1/svc_1/main", OwnKey: "the-key", DropBefore: "the-key", Imports: []*buildcachev1.CacheRef{{Type: "s3", SecretAttrs: map[string]string{"secret_access_key": "the-cache-key"}}},
				Exports: []*buildcachev1.CacheRef{{Type: "local"}}}},
		Server: func() error {
			o.line("built by the server")
			o.result = &builderv1.BuildResult{Digest: "sha256:server"}
			return nil
		},
	}
	o.Node = func(b builderv1connect.BuilderServiceClient) error {
		stream, err := b.Build(cmp.Or(o.ctx, f.t.Context()), connect.NewRequest(&builderv1.BuildRequest{}))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
			o.saw(proto.CloneOf(stream.Msg()))
		}
		return stream.Err()
	}
	return o
}

func (o *order) line(l string) { o.mu.Lock(); defer o.mu.Unlock(); o.log = append(o.log, l) }

func (o *order) saw(m *builderv1.BuildResponse) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch ev := m.Event.(type) {
	case *builderv1.BuildResponse_Log:
		o.log = append(o.log, ev.Log.Text)
	case *builderv1.BuildResponse_StepStarted, *builderv1.BuildResponse_StepFinished:
		if o.steps++; o.step != nil && m.GetStepStarted() != nil {
			o.step(m.GetStepStarted())
		}
	case *builderv1.BuildResponse_Result:
		o.result = ev.Result
	default:
		o.others = append(o.others, m)
	}
}

func (o *order) said() string { o.mu.Lock(); defer o.mu.Unlock(); return strings.Join(o.log, "\n") }

func (o *order) seen() []build.Place { o.mu.Lock(); defer o.mu.Unlock(); return slices.Clone(o.places) }

// build waits for the end, which comes within a few seconds in every test.
func (o *order) build() error { return o.within(o.f.t.Context()) }

func (o *order) within(ctx context.Context) error {
	o.f.t.Helper()
	o.ctx = ctx
	done := make(chan error, 1)
	go func() { done <- o.f.Build(ctx, o.Job) }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		o.f.t.Errorf("the build does not end. So far:\n%s", o.said())
		return nil
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("not within 10 s: " + what)
}

func has(t *testing.T, where, text string, all ...string) {
	t.Helper()
	for _, s := range all {
		if !strings.Contains(text, s) {
			t.Errorf("%s does not say %q:\n%s", where, s, text)
		}
	}
}

// left are the files of packed sources.
func (f *fleet) left() int {
	es, err := os.ReadDir(f.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}
	return len(es)
}

// stored is what a pull of the image of a deployment gets, "" when nothing.
func (f *fleet) stored(deployment string) string {
	d, err := f.o.Registry().Resolve(f.t.Context(), "kild/prj_1/svc_1", deployment)
	if err != nil {
		return ""
	}
	return d.Digest
}
