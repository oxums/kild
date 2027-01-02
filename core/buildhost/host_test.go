package buildhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
)

// machine is a Host whose builders are in this process. What a build does is build.
type machine struct {
	*Host
	c     builderv1connect.BuilderServiceClient // as the server calls it
	build func(ctx context.Context, r *builderv1.BuildRequest, say func(string)) (*builderv1.BuildResult, error)
	room  atomic.Uint64 // free bytes
	deaf  atomic.Bool   // its builders do not end a build when they are told to

	mu       sync.Mutex
	trees    []*fakeTree
	sessions map[string]*session
}

type fakeTree struct {
	*tree
	place     int
	component string
	settings  map[string]any
	die       func(said string)
}

// session is a build in a builder, which has all its events for whoever asks again.
type session struct {
	mu   sync.Mutex
	log  []*builderv1.BuildResponse
	more chan struct{} // closed with the next event
	over bool
	err  error
	stop context.CancelFunc
}

func (s *session) add(m *builderv1.BuildResponse, over bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m != nil {
		s.log = append(s.log, m)
	}
	s.over, s.err = over, err
	close(s.more)
	s.more = make(chan struct{})
}

func line(text string) *builderv1.BuildResponse {
	return &builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: text}}}
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{sessions: map[string]*session{}}
	m.room.Store(1 << 40)
	m.build = func(context.Context, *builderv1.BuildRequest, func(string)) (*builderv1.BuildResult, error) {
		return &builderv1.BuildResult{Digest: "sha256:x"}, nil
	}
	is := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }
	m.Host = New(Options{Dir: filepath.Join(t.TempDir(), "builds"), Server: http.DefaultTransport, Log: slog.New(slog.NewTextHandler(t.Output(), nil)),
		Stop: is(time.Second), Start: is(5 * time.Second), Look: is(5 * time.Millisecond),
		tree: m.start, free: func(string) uint64 { return m.room.Load() }})
	mux := http.NewServeMux()
	m.Mount(mux)
	srv := httptest.NewServer(mux)
	m.c = builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL+"/components/dockerfile")
	t.Cleanup(func() { m.Close(); srv.CloseClientConnections(); srv.Close() })
	return m
}

func (m *machine) start(p *place, component, _ string) (*tree, error) {
	ctx, end := context.WithCancel(context.Background())
	f := &fakeTree{tree: &tree{hello: make(chan struct{}), done: make(chan struct{})}, place: p.n, component: component}
	var once sync.Once
	stop := func() { once.Do(func() { end(); close(f.done) }) }
	f.end = func(time.Duration) error { stop(); return nil }
	f.die = func(said string) { _, _ = f.last.Write([]byte(said + "\n")); stop() }
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(&fakeBuilder{m: m, ctx: ctx}))
	mux.Handle(componentv1connect.NewComponentServiceHandler(&fakeComponent{t: f}))
	srv := httptest.NewServer(mux)
	context.AfterFunc(ctx, func() { srv.CloseClientConnections(); srv.Close() })
	at, _ := url.Parse(srv.URL)
	f.Client = &http.Client{Transport: to{at}}
	close(f.hello)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trees = append(m.trees, f)
	return f.tree, os.MkdirAll(filepath.Join(p.dir, "work"), 0o700)
}

func (m *machine) tree(n int) *fakeTree { m.mu.Lock(); defer m.mu.Unlock(); return m.trees[n] }
func (m *machine) started() int         { m.mu.Lock(); defer m.mu.Unlock(); return len(m.trees) }
func (m *machine) running() int         { m.Host.mu.Lock(); defer m.Host.mu.Unlock(); return m.busy() }
func (m *machine) busy() (n int) {
	for _, p := range m.places {
		if p.build != nil {
			n++
		}
	}
	return n
}

type to struct{ *url.URL }

func (u to) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = u.Scheme, u.Host, u.Host
	return http.DefaultTransport.RoundTrip(r)
}

type fakeComponent struct {
	componentv1connect.UnimplementedComponentServiceHandler
	t *fakeTree
}

func (c *fakeComponent) Configure(_ context.Context, r *connect.Request[componentv1.ConfigureRequest]) (*connect.Response[componentv1.ConfigureResponse], error) {
	return connect.NewResponse(&componentv1.ConfigureResponse{}), json.Unmarshal(r.Msg.Config, &c.t.settings)
}

type fakeBuilder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	m   *machine
	ctx context.Context // of the tree
}

func (b *fakeBuilder) Build(ctx context.Context, r *connect.Request[builderv1.BuildRequest], st *connect.ServerStream[builderv1.BuildResponse]) error {
	b.m.mu.Lock()
	s := b.m.sessions[r.Msg.BuildId]
	if s == nil {
		s = &session{more: make(chan struct{})}
		b.m.sessions[r.Msg.BuildId] = s
		ctx, stop := context.WithCancel(b.ctx)
		s.stop = stop
		go func() {
			defer stop()
			res, err := b.m.build(ctx, r.Msg, func(l string) { s.add(line(l), false, nil) })
			var last *builderv1.BuildResponse
			if res != nil {
				last = &builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: res}}
			}
			s.add(last, true, err)
		}()
	}
	b.m.mu.Unlock()
	for sent := 0; ; {
		s.mu.Lock()
		log, over, err, more := s.log[sent:], s.over, s.err, s.more
		s.mu.Unlock()
		for _, m := range log {
			if err := st.Send(m); err != nil {
				return err
			}
		}
		sent += len(log)
		if over {
			return err
		}
		select {
		case <-more:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *fakeBuilder) Cancel(_ context.Context, r *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	b.m.mu.Lock()
	defer b.m.mu.Unlock()
	s := b.m.sessions[r.Msg.BuildId]
	if s != nil && !b.m.deaf.Load() {
		s.stop()
	}
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: s != nil}), nil
}

func buildOf(deployment, id string) *builderv1.BuildRequest {
	return &builderv1.BuildRequest{BuildId: id, ImageRef: "the-server/kild/a:1",
		Source: &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Digest: "sha256:0"}}},
		Remote: &builderv1.Remote{Right: "right-of-" + strings.Repeat("0", 16) + id, Deployment: deployment, AtOnce: 1, IdleMs: 60_000, DetachMs: 60_000}}
}

type outcome struct {
	log    []string
	usage  *builderv1.BuildUsage
	result *builderv1.BuildResult
	err    error
}

// ask is one call of the server. at hears every line.
func (m *machine) ask(ctx context.Context, r *builderv1.BuildRequest, at func(string)) (o outcome) {
	st, err := m.c.Build(ctx, connect.NewRequest(r))
	if err != nil {
		return outcome{err: err}
	}
	defer func() { _ = st.Close() }()
	for st.Receive() {
		switch e := st.Msg().Event.(type) {
		case *builderv1.BuildResponse_Usage:
			o.usage = e.Usage
		case *builderv1.BuildResponse_Result:
			o.result = e.Result
		case *builderv1.BuildResponse_Log:
			if o.log = append(o.log, e.Log.Text); at != nil {
				at(e.Log.Text)
			}
		}
	}
	o.err = st.Err()
	return o
}

func problemOf(err error) *builderv1.BuildProblem {
	if ce := new(connect.Error); errors.As(err, &ce) {
		for _, d := range ce.Details() {
			if v, err := d.Value(); err == nil {
				if p, ok := v.(*builderv1.BuildProblem); ok {
					return p
				}
			}
		}
	}
	return &builderv1.BuildProblem{}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// until is a build that says "on" and runs until ch is closed or it is ended.
func until(ch chan struct{}) func(context.Context, *builderv1.BuildRequest, func(string)) (*builderv1.BuildResult, error) {
	return func(ctx context.Context, _ *builderv1.BuildRequest, say func(string)) (*builderv1.BuildResult, error) {
		say("on")
		select {
		case <-ch:
			say("off")
			return &builderv1.BuildResult{Digest: "sha256:x"}, nil
		case <-ctx.Done():
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		}
	}
}

// What the builder gets: nothing of the server's but the build, and the address
// and login of this build's way to it.
func TestHostBuild(t *testing.T) {
	m := newMachine(t)
	var got *builderv1.BuildRequest
	m.build = func(_ context.Context, r *builderv1.BuildRequest, say func(string)) (*builderv1.BuildResult, error) {
		got = r
		say("one")
		say("two")
		return &builderv1.BuildResult{Digest: "sha256:x", Sbom: []byte("long"), Provenance: []byte("long")}, nil
	}
	r := buildOf("d", "1")
	r.Resources = &builderv1.BuildResources{TimeoutMs: 1000, CpuMillis: 500, MemoryBytes: 1 << 30}
	r.Cache = &buildcachev1.CacheDescriptors{Disabled: true, MountNamespace: "p"}
	r.RegistryLogins = []*builderv1.RegistryLogin{{Server: "docker.io", Username: "u", Password: "p"}}
	r.Remote.BuilderConfig = `{"workDir":"/var/lib/kild","rootless":"auto","buildkitAddress":"tcp://10.0.0.1:1","mirrors":true,"registryInsecure":false,"statusLines":7}`
	o := m.ask(t.Context(), r, nil)
	if o.err != nil || !slices.Equal(o.log, []string{"one", "two"}) || o.result.GetDigest() != "sha256:x" || o.usage == nil {
		t.Fatalf("%+v", o)
	}
	if len(o.result.Sbom)+len(o.result.Provenance) > 0 {
		t.Error("what nobody asks for is kept in this process")
	}
	src, _ := url.Parse(got.GetSource().GetArchive().GetUrl())
	pw, _ := src.User.Password()
	if host, _, _ := net.SplitHostPort(src.Host); host != "127.0.0.1" || src.Path != "/source" || pw == "" || got.ImageRef != src.Host+"/kild/a:1" {
		t.Errorf("source %s, image %s", src, got.ImageRef)
	}
	if n := len(got.RegistryLogins); n != 2 || got.RegistryLogins[1].Server != src.Host || got.RegistryLogins[1].Password != pw {
		t.Errorf("logins: %v", got.RegistryLogins)
	}
	if got.Remote != nil || got.Resources.MemoryBytes != 0 || got.Resources.CpuMillis != 0 || got.Resources.TimeoutMs != 1000 || !got.Cache.Disabled || got.Cache.MountNamespace != "p" {
		t.Errorf("the builder got %v", got)
	}
	s := m.tree(0).settings
	if s["workDir"] != filepath.ToSlash(filepath.Join(m.o.Dir, "0"))+"/work" || s["secretDir"] != secretDir || s["rootless"] != "never" || s["buildkitAddress"] != "" || s["mirrors"] != false || s["registryInsecure"] != true || s["statusLines"] != 7.0 {
		t.Errorf("settings: %v", s)
	}
	if c, err := net.DialTimeout("tcp", src.Host, time.Second); err == nil {
		_ = c.Close()
		t.Error("the build's way to the server is still open")
	}
}

func TestHostRefuses(t *testing.T) {
	m := newMachine(t)
	for name, change := range map[string]func(*builderv1.BuildRequest){
		"a repository": func(r *builderv1.BuildRequest) {
			r.Source = &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: "https://git.example/x", Password: "p"}}}
		},
		"no right":        func(r *builderv1.BuildRequest) { r.Remote.Right = "" },
		"no remote":       func(r *builderv1.BuildRequest) { r.Remote = nil },
		"a path as right": func(r *builderv1.BuildRequest) { r.Remote.Right = "../../v2/other/blobs/x" },
		"no deployment":   func(r *builderv1.BuildRequest) { r.Remote.Deployment = "" },
		"no id":           func(r *builderv1.BuildRequest) { r.BuildId = "" },
		"no image":        func(r *builderv1.BuildRequest) { r.ImageRef = "the-server" },
		"a microVM":       func(r *builderv1.BuildRequest) { r.Isolation = &builderv1.Isolation{} },
		"a cgroup": func(r *builderv1.BuildRequest) {
			r.Resources = &builderv1.BuildResources{Cgroup: "/system.slice"}
		},
		"a cache of the server": func(r *builderv1.BuildRequest) {
			r.Cache = &buildcachev1.CacheDescriptors{Imports: []*buildcachev1.CacheRef{{}}}
		},
	} {
		r := buildOf("d", "1")
		change(r)
		if o := m.ask(t.Context(), r, nil); connect.CodeOf(o.err) != connect.CodeInvalidArgument || problemOf(o.err).Code != "" {
			t.Errorf("%s: %v", name, o.err)
		}
	}
	if m.started() != 0 {
		t.Error("a builder was started")
	}
}

// The connection is cut in the middle: the build goes on, and the server gets
// all of it again, also when it is over by then.
func TestHostAttach(t *testing.T) {
	m := newMachine(t)
	finish := make(chan struct{})
	m.build = until(finish)
	r := buildOf("d", "1")
	ctx, cut := context.WithCancel(t.Context())
	if o := m.ask(ctx, r, func(string) { cut() }); o.err == nil {
		t.Fatal("the connection was not cut")
	}
	r.Remote.Attach = true
	for range 2 { // while it runs, and after it
		o := m.ask(t.Context(), r, func(l string) {
			if finish != nil && l == "on" {
				close(finish)
				finish = nil
			}
		})
		if o.err != nil || !slices.Equal(o.log, []string{"on", "off"}) || o.result.GetDigest() == "" {
			t.Fatalf("%+v", o)
		}
	}
	if len(m.sessions) != 1 || m.started() != 1 {
		t.Errorf("%d builds in %d builders", len(m.sessions), m.started())
	}
	r = buildOf("d", "2")
	r.Remote.Attach = true // the agent was restarted: it must not build again by itself
	if o := m.ask(t.Context(), r, nil); problemOf(o.err).Code != Gone || len(m.sessions) != 1 {
		t.Errorf("a build it does not have: %v", o.err)
	}
}

// The server does not come back: nothing goes on for nobody.
func TestHostDetach(t *testing.T) {
	m := newMachine(t)
	m.build = until(nil)
	r := buildOf("d", "1")
	r.Remote.DetachMs = 20
	ctx, cut := context.WithCancel(t.Context())
	m.ask(ctx, r, func(string) { cut() })
	eventually(t, "it ends", func() bool { return m.tree(0).over() && m.running() == 0 })
	r.Remote.Attach = true
	if o := m.ask(t.Context(), r, nil); problemOf(o.err).Code != Gone {
		t.Errorf("the server is back too late: %v", o.err)
	}
}

func TestHostCancel(t *testing.T) {
	m := newMachine(t)
	m.build = until(nil)
	cancel := func() bool {
		r, err := m.c.Cancel(t.Context(), connect.NewRequest(&builderv1.CancelRequest{BuildId: "1"}))
		return err == nil && r.Msg.Cancelled
	}
	if cancel() {
		t.Error("a build it does not have was cancelled")
	}
	o := m.ask(t.Context(), buildOf("d", "1"), func(string) {
		if !cancel() {
			t.Error("it was not cancelled")
		}
	})
	if connect.CodeOf(o.err) != connect.CodeCanceled || problemOf(o.err).Code != "" {
		t.Errorf("it ended with %v", o.err)
	}
	if !m.tree(0).over() || cancel() {
		t.Error("processes of a cancelled build go on")
	}
}

// A machine has so many places and no more. An older build of the same
// deployment never keeps one, and neither does one that nobody asks for.
func TestHostPlaces(t *testing.T) {
	m := newMachine(t)
	m.build = until(nil)
	begin := func(ctx context.Context, deployment, id string, atOnce uint32) chan outcome {
		on, end := make(chan struct{}), make(chan outcome, 1)
		r := buildOf(deployment, id)
		r.Remote.AtOnce = atOnce
		go func() { end <- m.ask(ctx, r, func(string) { close(on) }) }()
		select {
		case <-on:
		case o := <-end:
			end <- o
		case <-time.After(5 * time.Second):
			t.Fatalf("%s neither runs nor ends", id)
		}
		return end
	}
	first := begin(t.Context(), "a", "1", 1)
	if o := <-begin(t.Context(), "b", "2", 1); problemOf(o.err).Code != Busy {
		t.Fatalf("a second build in the only place: %v", o.err)
	}
	ctx, cut := context.WithCancel(t.Context())
	second := begin(ctx, "b", "3", 2)
	if m.running() != 2 || m.tree(1).place != 1 {
		t.Fatalf("%d run", m.running())
	}
	again := begin(t.Context(), "a", "4", 2)
	if o := <-first; problemOf(o.err).Code != Gone || !m.tree(0).over() {
		t.Errorf("the older build of the same deployment: %v", o.err)
	}
	cut()
	<-second
	eventually(t, "nobody asks for b any more", func() bool {
		m.Host.mu.Lock()
		defer m.Host.mu.Unlock()
		return m.places[1].build.watchers == 0
	})
	third := begin(t.Context(), "c", "5", 2)
	if m.tree(1).over() != true || m.running() != 2 {
		t.Error("a build that nobody asks for keeps the place of another one")
	}
	select {
	case o := <-again:
		t.Errorf("a build that somebody waits for ended: %v", o.err)
	case o := <-third:
		t.Errorf("it did not get the place: %v", o.err)
	default:
	}
}

// The builder and its BuildKit stay for the next build, and go when none comes.
func TestHostIdle(t *testing.T) {
	m := newMachine(t)
	for i := range 2 {
		if o := m.ask(t.Context(), buildOf("d", strconv.Itoa(i)), nil); o.err != nil {
			t.Fatal(o.err)
		}
	}
	if m.started() != 1 || m.tree(0).over() {
		t.Fatalf("%d builders for two builds", m.started())
	}
	r := buildOf("d", "3")
	r.Remote.IdleMs = 10
	m.ask(t.Context(), r, nil)
	eventually(t, "it ends", func() bool { return m.tree(0).over() && m.running() == 0 })
	if o := m.ask(t.Context(), buildOf("d", "4"), nil); o.err != nil || m.started() != 2 {
		t.Errorf("the build after it: %v, %d builders", o.err, m.started())
	}
	if _, err := os.Stat(filepath.Join(m.o.Dir, "0")); err != nil {
		t.Errorf("the cache went with the processes: %v", err)
	}
}

// Whose fault it is decides what the server does: an error of the code is the
// end, one of this machine goes to the next one.
func TestHostErrors(t *testing.T) {
	fails := func(code connect.Code, text string) func(*machine) {
		return func(m *machine) {
			m.build = func(context.Context, *builderv1.BuildRequest, func(string)) (*builderv1.BuildResult, error) {
				return nil, connect.NewError(code, errors.New(text))
			}
		}
	}
	for _, c := range []struct {
		name          string
		set           func(*machine)
		code          connect.Code
		problem, says string
		warm, cache   bool
	}{
		{"its Dockerfile", fails(connect.CodeAborted, "step 3 failed: exit code 1"), connect.CodeAborted, "", "exit code 1", true, true},
		{"its source", fails(connect.CodeFailedPrecondition, "no Dockerfile"), connect.CodeFailedPrecondition, "", "no Dockerfile", true, true},
		{"its time", fails(connect.CodeDeadlineExceeded, "ran out of time"), connect.CodeDeadlineExceeded, "", "out of time", true, true},
		{"the disk", fails(connect.CodeAborted, "write /x: no space left on device"), connect.CodeUnavailable, DiskFull, "no space left", false, true},
		{"a command that says so", fails(connect.CodeAborted, `process "/bin/sh -c echo no space left on device; false" did not complete successfully: exit code: 1`), connect.CodeAborted, "", "exit code: 1", true, true},
		{"the builder does not start", fails(connect.CodeUnavailable, "BuildKit needs more"), connect.CodeUnavailable, NoStart, "BuildKit needs more", false, true},
		{"the way to the server", func(m *machine) {
			m.build = func(_ context.Context, r *builderv1.BuildRequest, _ func(string)) (*builderv1.BuildResult, error) {
				res, err := http.Get(r.Source.GetArchive().Url) //nolint:gosec,noctx // the gateway, and nobody is behind it
				if err != nil {
					return nil, err
				}
				_ = res.Body.Close()
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("fetch the source: "+res.Status))
			}
		}, connect.CodeUnavailable, NoServer, "fetch the source: 502", true, true},
		{"a broken cache", fails(connect.CodeUnavailable, brokenState+": invalid database"), connect.CodeUnavailable, NoStart, "invalid database", false, false},
		{"no result", func(m *machine) {
			m.build = func(context.Context, *builderv1.BuildRequest, func(string)) (*builderv1.BuildResult, error) {
				return nil, nil
			}
		}, connect.CodeInternal, "", "no result", true, true},
		{"the builder ends", func(m *machine) {
			m.build = func(ctx context.Context, _ *builderv1.BuildRequest, _ func(string)) (*builderv1.BuildResult, error) {
				m.tree(0).die("panic: oh no")
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, connect.CodeUnavailable, NoStart, "panic: oh no", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t)
			c.set(m)
			r := buildOf("d", "1")
			r.Remote.DetachMs = 50 // so long it also waits for the server
			o := m.ask(t.Context(), r, nil)
			if connect.CodeOf(o.err) != c.code || problemOf(o.err).Code != c.problem || !strings.Contains(o.err.Error(), c.says) {
				t.Errorf("%v (%q)", o.err, problemOf(o.err).Code)
			}
			if warm := !m.tree(0).over(); warm != c.warm {
				t.Errorf("the builder goes on: %v", warm)
			}
			if _, err := os.Stat(filepath.Join(m.o.Dir, "0")); (err == nil) != c.cache {
				t.Errorf("its cache: %v", err)
			}
		})
	}
}

// The disk belongs to the services. Caches of builds go first, then no build
// starts, and one that runs ends before the disk is full.
func TestHostDisk(t *testing.T) {
	m := newMachine(t)
	if o := m.ask(t.Context(), buildOf("d", "1"), nil); o.err != nil {
		t.Fatal(o.err)
	}
	r := buildOf("d", "2")
	r.Remote.MinFreeDisk = 1 << 30
	m.room.Store(1 << 20)
	o := m.ask(t.Context(), r, nil)
	if p := problemOf(o.err); p.Code != LowDisk || p.FreeBytes != 1<<20 || p.NeedBytes != 1<<30 {
		t.Errorf("a build on a full disk: %v", o.err)
	}
	if _, err := os.Stat(filepath.Join(m.o.Dir, "0")); err == nil || !m.tree(0).over() {
		t.Error("a cache was more important than the disk")
	}
	m.room.Store(1 << 40)
	m.build = until(nil)
	r = buildOf("d", "3")
	r.Remote.MinFreeDisk = 1 << 30
	o = m.ask(t.Context(), r, func(string) { m.room.Store(1 << 28) })
	if p := problemOf(o.err); p.Code != DiskFull || p.FreeBytes != 1<<28 || !m.tree(1).over() {
		t.Errorf("the disk ran full: %v", o.err)
	}
}

// Caches that no build will use again go: those above a number that somebody
// lowered, and all when the machine is for services only or its disk is full.
// What an agent from before left counts as well, and nothing else in the folder does.
func TestHostCaches(t *testing.T) {
	m := newMachine(t)
	before := func(names ...string) {
		t.Helper()
		for _, n := range names {
			if err := os.MkdirAll(filepath.Join(m.o.Dir, n, "work"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	there := func() string {
		var names []string
		all, _ := os.ReadDir(m.o.Dir)
		for _, d := range all {
			names = append(names, d.Name())
		}
		return strings.Join(names, " ")
	}
	build := func(id string, atOnce uint32, at func(string)) {
		t.Helper()
		r := buildOf(id, id)
		r.Remote.AtOnce, r.Remote.MinFreeDisk = atOnce, 1<<30
		if o := m.ask(t.Context(), r, at); o.err != nil {
			t.Errorf("build %s: %v", id, o.err)
		}
	}

	before("0", "1", "3", "theirs")
	finish := make(chan struct{})
	m.build = until(finish)
	var both sync.WaitGroup
	both.Go(func() { build("1", 2, nil) })
	both.Go(func() { build("2", 2, nil) })
	eventually(t, "two builds run, and the caches of more are gone", func() bool { return m.running() == 2 && there() == "0 1 theirs" })
	close(finish)
	both.Wait()
	build("3", 1, nil)
	eventually(t, "one at a time leaves one cache", func() bool { return there() == "0 theirs" && m.running() == 0 })

	finish = make(chan struct{})
	m.build = until(finish)
	build("4", 1, func(l string) {
		if l == "on" {
			m.Clear()
			if there() != "0 theirs" || m.running() != 1 {
				t.Errorf("a build lost its place while it ran: %q", there())
			}
			close(finish)
		}
	})
	m.Clear()
	if there() != "theirs" || m.running() != 0 {
		t.Errorf("a machine for services only has %q", there())
	}
	for i := range m.started() {
		if !m.tree(i).over() {
			t.Errorf("the builder %d still runs", i)
		}
	}

	m.Close()
	m.Open()
	before("3")
	m.o.free = func(string) uint64 { // that cache is what fills the disk
		if there() == "theirs" {
			return 1 << 40
		}
		return 0
	}
	build("5", 1, nil)
}

// The agent stops, or its machine leaves the server and joins another one.
func TestHostCloses(t *testing.T) {
	m := newMachine(t)
	m.build = until(nil)
	o := m.ask(t.Context(), buildOf("d", "1"), func(string) { go m.Close() })
	if problemOf(o.err).Code != Stopped || !m.tree(0).over() {
		t.Fatalf("a build while the agent stops: %v", o.err)
	}
	m.Close() // again
	if o := m.ask(t.Context(), buildOf("d", "2"), nil); problemOf(o.err).Code != Stopped || m.started() != 1 {
		t.Errorf("a build after it: %v", o.err)
	}
	m.Open()
	m.build = until(closed())
	if o := m.ask(t.Context(), buildOf("d", "3"), nil); o.err != nil {
		t.Errorf("a build after it joined again: %v", o.err)
	}
	ends := make(chan struct{})
	for _, f := range []func(){m.Forget, m.Forget, m.Close} { // it is told to leave twice, and stopped
		go func() { f(); ends <- struct{}{} }()
	}
	for range 3 {
		select {
		case <-ends:
		case <-time.After(10 * time.Second):
			t.Fatal("they wait for each other")
		}
	}
	if _, err := os.Stat(m.o.Dir); !errors.Is(err, os.ErrNotExist) || !m.tree(1).over() {
		t.Errorf("what this machine built is still here: %v", err)
	}
}

func closed() chan struct{} { c := make(chan struct{}); close(c); return c }

// Another builder in a place starts anew, with the same cache.
func TestHostOtherBuilder(t *testing.T) {
	m := newMachine(t)
	mux := http.NewServeMux()
	m.Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	m.ask(t.Context(), buildOf("d", "1"), nil)
	m.c = builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL+"/components/railpack")
	if o := m.ask(t.Context(), buildOf("d", "2"), nil); o.err != nil || !m.tree(0).over() || m.tree(1).component != "b/railpack" || m.tree(1).place != 0 {
		t.Errorf("%v, %+v", o.err, m.tree(1))
	}
}

// Everything on a machine shares its loopback. Only a build's own builder gets
// through, and only to what that build is about.
func TestGateway(t *testing.T) {
	type call struct{ path, auth, body string }
	calls := make(chan call, 1)
	g, err := openGateway(roundTrip(func(r *http.Request) (*http.Response, error) {
		b := []byte{}
		if r.Body != nil {
			b, _ = io.ReadAll(r.Body)
		}
		calls <- call{r.URL.RequestURI(), r.Header.Get("Authorization"), string(b)}
		return &http.Response{StatusCode: 202, Header: http.Header{"Location": {"/v2/kild/a/blobs/uploads/1"}}, Body: http.NoBody}, nil
	}), "the-right", nil, 0, 0, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	do := func(path, user, pw string) (int, string) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+g.addr+path, strings.NewReader("layer"))
		if user != "" {
			req.SetBasicAuth(user, pw)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		_ = res.Body.Close()
		return res.StatusCode, res.Header.Get("Location")
	}
	for _, who := range [][2]string{{"", ""}, {gatewayUser, "wrong"}, {gatewayUser, ""}, {"other", g.password}} {
		if code, _ := do("/v2/kild/a/blobs/uploads/", who[0], who[1]); code != http.StatusUnauthorized {
			t.Errorf("%q got %d", who, code)
		}
	}
	for _, path := range []string{"/", "/build/other/source", "/source/x", "/v2x/"} {
		if code, _ := do(path, gatewayUser, g.password); code != http.StatusNotFound {
			t.Errorf("%s: %d", path, code)
		}
	}
	if code, at := do("/v2/kild/a/blobs/uploads/?digest=sha256:0", gatewayUser, g.password); code != 202 || at != "/v2/kild/a/blobs/uploads/1" {
		t.Fatalf("%d, %q", code, at)
	}
	if c := <-calls; c != (call{"/build/the-right/v2/kild/a/blobs/uploads/?digest=sha256:0", "", "layer"}) {
		t.Errorf("the server was asked %+v", c)
	}
	g.close()
	if code, _ := do("/source", gatewayUser, g.password); code != 0 {
		t.Error("the way to the server outlived its build")
	}
}

// BuildKit gives up on a request of its own: that is no trouble of the line, which the
// next one finds as it was.
func TestCancelledRequestLeavesTheLineUp(t *testing.T) {
	g, err := openGateway(roundTrip(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}), "the-right", nil, time.Hour, time.Millisecond, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://server/v2/", nil)
	if _, err := g.RoundTrip(r); err == nil || g.down.Load() != 0 { //nolint:bodyclose // there is none
		t.Errorf("%v, the line is down since %d", err, g.down.Load())
	}
}

// The line to the server is down for a while. A request that has sent nothing yet
// waits for it, and any other one goes back to BuildKit, which has its body.
func TestLineIsDown(t *testing.T) {
	const limit = 300 * time.Millisecond
	var down, tries atomic.Int32 // how many tries find it down
	g, err := openGateway(roundTrip(func(r *http.Request) (*http.Response, error) {
		tries.Add(1)
		if strings.HasSuffix(r.URL.Path, "/half") {
			_, _ = r.Body.Read(make([]byte, 1))
		}
		if down.Add(-1) >= 0 {
			_ = r.Body.Close() // as every transport
			return nil, errors.New("the line is down")
		}
		b, _ := io.ReadAll(r.Body)
		return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Location": {string(b)}}, Body: http.NoBody}, nil
	}), "r", nil, limit, time.Millisecond, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	put := func(path string, finds int32) (code int, got string, asked int32) {
		tries.Store(0)
		down.Store(finds)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://"+g.addr+path, strings.NewReader("a layer"))
		req.SetBasicAuth(gatewayUser, g.password)
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = res.Body.Close()
			code, got = res.StatusCode, res.Header.Get("Location")
		}
		return code, got, tries.Load()
	}
	if code, got, n := put("/v2/a", 5); code != 201 || got != "a layer" || n != 6 || g.broken.Load() {
		t.Errorf("it is back at the sixth try: %d, %q, %d tries", code, got, n)
	}
	if code, _, n := put("/v2/half", 1); code != http.StatusBadGateway || n != 1 || !g.broken.Load() {
		t.Errorf("in the middle of a body: %d, %d tries", code, n)
	}
	if code, got, _ := put("/v2/half", 0); code != 201 || got != "layer" { // without the byte that was read
		t.Errorf("BuildKit asks again: %d, %q", code, got)
	}
	began := time.Now()
	if code, _, n := put("/v2/a", 1<<30); code != http.StatusBadGateway || n < 2 || time.Since(began) < limit {
		t.Errorf("it stays down: %d after %d tries and %s", code, n, time.Since(began))
	}
	if code, _, n := put("/v2/a", 1<<30); code != http.StatusBadGateway || n != 1 {
		t.Errorf("the time counts from when it went down, not anew for each request: %d, %d tries", code, n)
	}
	if code, _, _ := put("/v2/a", 0); code != 201 {
		t.Errorf("it is back: %d", code)
	}
	left := make(chan struct{})
	go func() { defer close(left); put("/v2/a", 1<<30) }()
	eventually(t, "it waits", func() bool { return tries.Load() > 1 })
	g.close()
	<-left
	eventually(t, "nothing waits for the line after the build", func() bool {
		n := tries.Load()
		time.Sleep(20 * time.Millisecond)
		return tries.Load() == n
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A build can put any file where its builder's socket was. This process, which
// may be root, says nothing to whoever else answers there.
func TestForeignSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "kild") // short: the path of a socket is
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	p := &place{dir: dir}
	ln, err := net.Listen("unix", socketOf(p))
	if err != nil {
		t.Skip("no unix sockets here:", err)
	}
	asked := make(chan string, 1)
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Protocols: &protocols, ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { asked <- r.Header.Get("Authorization") })}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	who, known := 7, true
	h := &Host{o: Options{Peer: func(net.Conn) (int, bool) { return who, known }}}
	get := func() error {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://builder/", nil)
		res, err := h.client(p, "the-token", 7).Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		return err
	}
	if err := get(); err != nil || <-asked != "Bearer the-token" {
		t.Fatalf("the builder itself: %v", err)
	}
	who = 0
	if err := get(); err == nil || !strings.Contains(err.Error(), "somebody else") {
		t.Errorf("a service of this machine: %v", err)
	}
	who, known = 7, false
	if err := get(); err == nil {
		t.Error("nobody knows who that is")
	}
	if len(asked) > 0 {
		t.Error("it got the login of the builder")
	}
}

// A builder is a program of its own, and what it writes is of any length.
func TestLines(t *testing.T) {
	var got []string
	l := lines{each: func(s string) { got = append(got, s) }}
	for _, s := range []string{"a", "b\n\n  c \nd\xff\n", strings.Repeat("x", 3*maxLine), "\n", "no end"} {
		if n, err := l.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatal(n, err)
		}
	}
	if !slices.Equal(got, []string{"ab", "c", "d", strings.Repeat("x", maxLine)}) {
		t.Errorf("%.80q", got)
	}
	for range 2 * maxLines {
		_, _ = l.Write([]byte("more\n"))
	}
	if len(l.kept) != maxLines {
		t.Errorf("%d lines are kept", len(l.kept))
	}
}

// A build that has to clear its cache is ended by its own builder, which then clears.
// Until its commands are gone nobody else builds there, and the disk does not fill up
// further. One whose builder does not do it in time ends like any other.
func TestHostStopsAndClears(t *testing.T) {
	m := newMachine(t)
	r := buildOf("d", "1")
	r.Cache = &buildcachev1.CacheDescriptors{Clear: true}
	r.Remote.MinFreeDisk, r.Remote.IdleMs = 1<<30, 0
	m.build = until(nil)
	o := m.ask(t.Context(), r, func(string) { m.room.Store(1 << 28) })
	m.mu.Lock()
	first := m.sessions["1"]
	m.mu.Unlock()
	first.mu.Lock()
	over := first.over
	first.mu.Unlock()
	if problemOf(o.err).Code != DiskFull || !over || m.tree(0).over() {
		t.Errorf("%v, its commands ended: %v, its builder is gone: %v", o.err, over, m.tree(0).over())
	}
	m.room.Store(1 << 40)
	m.build = until(closed())
	if o := m.ask(t.Context(), buildOf("d", "2"), nil); o.err != nil || m.started() != 1 {
		t.Errorf("the next build: %v, %d builders", o.err, m.started())
	}

	m.deaf.Store(true)
	m.build = until(nil)
	r = buildOf("d", "3")
	r.Cache = &buildcachev1.CacheDescriptors{Clear: true}
	m.ask(t.Context(), r, func(string) {
		_, _ = m.c.Cancel(t.Context(), connect.NewRequest(&builderv1.CancelRequest{BuildId: "3"}))
	})
	if !m.tree(0).over() {
		t.Error("the commands of a cancelled build go on beside the next one")
	}
}

// BuildKit took a layer from the cache that the machines share, and it does not come:
// the build fails, and that is the line and not the code. All else about caches is spare.
func TestLayerOfTheSharedCacheIsLost(t *testing.T) {
	g, err := openGateway(roundTrip(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("the line is down")
	}), "r", &buildcachev1.CacheDescriptors{Imports: []*buildcachev1.CacheRef{{Attrs: map[string]string{"ref": "kild-cache/a:arm64"}}}}, 0, time.Millisecond, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	for _, x := range []struct {
		method, path string
		broken       bool
	}{{"GET", "/v2/kild-cache/a/manifests/arm64", false}, {"POST", "/v2/kild-cache/a/blobs/uploads/", false}, {"GET", "/v2/kild-cache/a/blobs/sha256:0", true}} {
		req, _ := http.NewRequestWithContext(t.Context(), x.method, "http://"+g.addr+x.path, nil)
		req.SetBasicAuth(gatewayUser, g.password)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if g.broken.Load() != x.broken {
			t.Errorf("%s %s: broken is %v", x.method, x.path, !x.broken)
		}
	}
}
