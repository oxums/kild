package build

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

const (
	regHost = "127.0.0.1:5100"
	ownRepo = "kild/prj_a/svc_a"
)

// ---- the gate ----

func testGate(untrusted bool, h http.Handler) *registryGate {
	b := &IsolatedBuild{Project: "prj_A", ImageRef: regHost + "/" + ownRepo + ":dep_1", Repository: regHost + "/kild", Untrusted: untrusted, Reads: []string{regHost + "/kild/toolchains/wasm-go@sha256:1"},
		Cache: &buildcachev1.CacheDescriptors{
			Imports: []*buildcachev1.CacheRef{{Type: "registry", Attrs: map[string]string{"ref": regHost + "/cache/ws/main:amd64"}}, {Type: "registry", Attrs: map[string]string{"ref": "ghcr.io/kild/prj_b/svc_b:x"}}},
			Exports: []*buildcachev1.CacheRef{{Type: "registry", Attrs: map[string]string{"ref": "localhost:5100/cache/ws/feature:amd64"}}, {Type: "s3", Attrs: map[string]string{"ref": regHost + "/kild/prj_b/svc_b"}}},
		}}
	return b.gate(regHost, "mirror", func() (http.Handler, string, string) { return h, "kild", "registry-password" })
}

// raw sends bytes as they are: Go's client would tidy up what an attacker writes.
func raw(t *testing.T, address, request string) (int, string) {
	t.Helper()
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("%q: %v", request, err)
	}
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestRegistryGateRules(t *testing.T) {
	dg := "sha256:" + strings.Repeat("ab", 32)
	const passed = 299
	var mu sync.Mutex
	var seen []string
	reg := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(passed)
	})
	for _, untrusted := range []bool{false, true} {
		srv := httptest.NewServer(testGate(untrusted, reg))
		sibling := passed // the project's other images: only for code of the team's own
		if untrusted {
			sibling = 403
		}
		for _, c := range []struct {
			method, target string
			want           int
		}{
			{"GET", "/v2/", passed},
			{"GET", "/v2", passed},
			{"POST", "/v2/", 403},
			// its own images
			{"GET", "/v2/" + ownRepo + "/manifests/dep_1", passed},
			{"HEAD", "/v2/" + ownRepo + "/manifests/" + dg, passed},
			{"PUT", "/v2/" + ownRepo + "/manifests/dep_1", passed},
			{"HEAD", "/v2/" + ownRepo + "/blobs/" + dg, passed},
			{"GET", "/v2/" + ownRepo + "/tags/list?n=5", passed},
			{"GET", "/v2/" + ownRepo + "/referrers/" + dg, passed},
			{"POST", "/v2/" + ownRepo + "/blobs/uploads/", passed},
			{"PATCH", "/v2/" + ownRepo + "/blobs/uploads/0123", passed},
			{"PUT", "/v2/" + ownRepo + "/blobs/uploads/0123?digest=" + dg, passed},
			{"GET", "/v2/" + ownRepo + "/blobs/uploads/0123", passed},
			{"DELETE", "/v2/" + ownRepo + "/manifests/" + dg, 403},
			{"DELETE", "/v2/" + ownRepo + "/blobs/" + dg, 403},
			{"DELETE", "/v2/" + ownRepo + "/blobs/uploads/0123", 403},
			{"POST", "/v2/" + ownRepo + "/manifests/dep_1", 403},
			{"PUT", "/v2/" + ownRepo + "/blobs/" + dg, 403},
			{"PUT", "/v2/" + ownRepo + "/tags/list", 403},
			{"PATCH", "/v2/" + ownRepo + "/blobs/uploads/", 403},
			// its project
			{"GET", "/v2/kild/prj_a/svc_b/manifests/latest", sibling},
			{"GET", "/v2/kild/prj_a/svc_b/blobs/" + dg, sibling},
			{"PUT", "/v2/kild/prj_a/svc_b/manifests/latest", 403},
			{"POST", "/v2/kild/prj_a/svc_b/blobs/uploads/", 403},
			{"GET", "/v2/kild/prj_a/svc_b/blobs/uploads/0123", 403},
			{"GET", "/v2/kild/prj_a/manifests/latest", 403},
			// names that begin like its own
			{"PUT", "/v2/" + ownRepo + "2/manifests/latest", 403},
			{"PUT", "/v2/" + ownRepo + "/x/manifests/latest", 403},
			{"GET", "/v2/kild/prj_ab/svc/manifests/latest", 403},
			{"GET", "/v2/mirrored/x/manifests/latest", 403},
			// caches and base images
			{"GET", "/v2/cache/ws/main/manifests/amd64", passed},
			{"PUT", "/v2/cache/ws/main/manifests/amd64", 403},
			{"PUT", "/v2/cache/ws/feature/manifests/amd64", passed},
			{"POST", "/v2/cache/ws/feature/blobs/uploads/", passed},
			{"GET", "/v2/cache/ws/other/manifests/amd64", 403},
			{"GET", "/v2/mirror/docker.io/library/alpine/manifests/3.24?ns=docker.io", sibling}, // it has logins: not for a fork
			{"GET", "/v2/kild/toolchains/wasm-go/manifests/x", passed},
			{"PUT", "/v2/kild/toolchains/wasm-go/manifests/x", 403},
			{"PUT", "/v2/mirror/docker.io/library/alpine/manifests/3.24", 403},
			{"POST", "/v2/mirror/docker.io/library/alpine/blobs/uploads/", 403},
			// everybody else's
			{"GET", "/v2/_catalog", 403},
			{"GET", "/v2/kild/prj_b/svc_b/manifests/latest", 403},
			{"GET", "/v2/kild/prj_b/svc_b/tags/list", 403},
			{"PUT", "/v2/kild/prj_b/svc_b/manifests/latest", 403},
			{"GET", "/", 403},
			{"GET", "/v1/projects", 403},
			// one path for the gate, another for the registry
			{"GET", "/v2/" + ownRepo + "/../../prj_b/svc_b/manifests/latest", 403},
			{"GET", "/v2/" + ownRepo + "/%2e%2e/%2e%2e/prj_b/svc_b/manifests/latest", 403},
			{"GET", "/v2/kild%2Fprj_b%2Fsvc_b/manifests/latest", 403},
			{"GET", "/v2/" + ownRepo + "%2Fmanifests%2Flatest", 403},
			{"GET", "/v2/" + ownRepo + "/manifests/..%2F..%2Fprj_b", 403},
			{"GET", "/v2/" + ownRepo + "/manifests/..", 403},
			{"GET", "/v2/" + ownRepo + "/manifests/a/manifests/b", sibling},
			{"PUT", "/v2/" + ownRepo + "/manifests/a/manifests/b", 403},
			{"GET", "/v2//" + ownRepo + "/manifests/latest", 403},
			{"GET", "//v2/kild/prj_b/svc_b/manifests/latest", 403},
			{"GET", "/v2/./kild/prj_b/svc_b/manifests/latest", 403},
			{"GET", "/v2/KILD/PRJ_A/SVC_A/manifests/latest", 403},
			{"GET", `/v2/kild\prj_b\svc_b/manifests/latest`, 403},
			{"GET", "/v2/" + ownRepo + "/manifests/x%00", 403},
			{"GET", "/v2/kild/prj_b/svc_b/manifests/latest?/v2/" + ownRepo + "/manifests/latest", 403},
			{"GET", "http://registry.example/v2/kild/prj_b/svc_b/manifests/latest", 403},
			{"GET", "http://registry.example/v2/" + ownRepo + "/manifests/latest", passed},
			{"CONNECT", "registry.example:443", 403},
		} {
			got, body := raw(t, srv.Listener.Addr().String(), c.method+" "+c.target+" HTTP/1.1\r\nHost: other.example:5100\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			if got != c.want && (c.want != 403 || got != 400) { // net/http itself answers some of them with 400
				t.Errorf("untrusted %v: %s %s: %d, want %d (%s)", untrusted, c.method, c.target, got, c.want, body)
			}
			if got == 403 && c.method != "HEAD" && (!strings.HasPrefix(body, `{"errors":[{"code":"DENIED","message":"`) || !strings.Contains(body, "refused")) {
				t.Errorf("%s %s: %s", c.method, c.target, body)
			}
		}
		// Two requests in one, for a server that counts the body another way.
		smuggled := "GET /v2/kild/prj_b/svc_b/manifests/latest HTTP/1.1\r\nHost: x\r\n\r\n"
		_, _ = raw(t, srv.Listener.Addr().String(), fmt.Sprintf("POST /v2/%s/blobs/uploads/ HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n%s", ownRepo, len(smuggled)+5, smuggled))
		srv.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range seen {
		if strings.Contains(p, "prj_b") || strings.Contains(p, "..") {
			t.Errorf("the registry was asked for %s", p)
		}
	}
}

// The registry sees a request of the gate's own, with the login the VM never had.
func TestRegistryGateRequest(t *testing.T) {
	var got *http.Request
	g := testGate(true, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r }))
	r := httptest.NewRequest("POST", "http://evil.example/v2/"+ownRepo+"/blobs/uploads/?mount=sha256:1&%66rom=kild/prj_b/svc_b&ns=x&digest=d", strings.NewReader("body"))
	for k, v := range map[string]string{"Authorization": "Bearer mine", "X-Forwarded-For": "1.2.3.4", "Cookie": "a=b", "Content-Range": "0-3", "Content-Type": "application/octet-stream"} {
		r.Header.Set(k, v)
	}
	g.ServeHTTP(httptest.NewRecorder(), r)
	if got == nil {
		t.Fatal("it was refused")
	}
	if u, p, _ := got.BasicAuth(); u != "kild" || p != "registry-password" {
		t.Errorf("login %q %q", u, p)
	}
	if got.URL.RawQuery != "digest=d&ns=x" || got.Host != "registry" || got.ContentLength != 4 || got.Header.Get("Content-Range") != "0-3" {
		t.Errorf("%s host %s length %d header %v", got.URL, got.Host, got.ContentLength, got.Header)
	}
	if got.Header.Get("X-Forwarded-For")+got.Header.Get("Cookie") != "" {
		t.Errorf("headers %v", got.Header)
	}
	w := httptest.NewRecorder()
	g.Registry = func() (http.Handler, string, string) { return nil, "", "" }
	g.ServeHTTP(w, httptest.NewRequest("GET", "/v2/", nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "registry.enabled") {
		t.Errorf("without a registry: %d %s", w.Code, w.Body)
	}
}

// Every step of a build reaches the gate, so what one build sends has an end.
func TestRegistryGateBudget(t *testing.T) {
	got := 0
	g := testGate(true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if got += int(n); err != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	g.Max = 1 << 20
	send := func(method, path string, size int, known bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/v2/"+ownRepo+path, bytes.NewReader(make([]byte, size)))
		if !known {
			r.ContentLength = -1
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	if w := send("PATCH", "/blobs/uploads/1", 600<<10, true); w.Code != 200 || got != 600<<10 {
		t.Fatalf("within it: %d, %d bytes", w.Code, got)
	}
	if w := send("PATCH", "/blobs/uploads/1", 600<<10, false); w.Code != 400 || got > 1<<20 || !g.full.Load() {
		t.Errorf("past it, chunked: %d, %d bytes", w.Code, got)
	}
	if w := send("PUT", "/blobs/uploads/1", 1, true); w.Code != 413 || !strings.Contains(w.Body.String(), "builder.microvm.max_upload") {
		t.Errorf("after it: %d %s", w.Code, w.Body)
	}
	if w := send("GET", "/manifests/x", 0, true); w.Code != 200 {
		t.Errorf("reading: %d", w.Code)
	}
}

// With Kild's registry behind it: another project's layer cannot be taken over
// by its digest, and a push of one's own works.
func TestRegistryGateMount(t *testing.T) {
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, map[string]any{"registry.auth.username": "kild", "registry.auth.password": "registry-password"})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	do := func(h http.Handler, method, target string, body []byte, login bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, bytes.NewReader(body))
		if login {
			r.SetBasicAuth("kild", "registry-password")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	secret := []byte("a layer of prj_b")
	sum := sha256.Sum256(secret)
	dg := "sha256:" + hex.EncodeToString(sum[:])
	if w := do(reg.Handler(), "POST", "/v2/kild/prj_b/svc_b/blobs/uploads/?digest="+dg, secret, true); w.Code != 201 {
		t.Fatalf("prepare: %d %s", w.Code, w.Body)
	}
	gate := testGate(true, reg.Handler())
	start := do(gate, "POST", "/v2/"+ownRepo+"/blobs/uploads/?mount="+dg+"&from=kild/prj_b/svc_b", nil, false)
	if start.Code != 202 { // an upload, not a mount
		t.Fatalf("mount: %d %s", start.Code, start.Body)
	}
	if w := do(gate, "GET", "/v2/"+ownRepo+"/blobs/"+dg, nil, false); w.Code != 404 {
		t.Fatalf("the other project's layer: %d %q", w.Code, w.Body)
	}
	if w := do(gate, "PUT", start.Header().Get("Location")+"?digest="+dg, secret, false); w.Code != 201 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	if w := do(gate, "GET", "/v2/"+ownRepo+"/blobs/"+dg, nil, false); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), secret) {
		t.Fatalf("its own layer: %d %q", w.Code, w.Body)
	}
}

// ---- the VM ----

// fakeVMs is what an Isolator needs of a server: a c/microvm (vmBackend) and a network (vmNetwork).
type fakeVMs struct {
	client containerv1connect.ContainerServiceClient

	mu        sync.Mutex
	vms       map[string]*containerv1.Workload
	nets      map[string]*networkv1.AttachRequest
	specs     []*containerv1.WorkloadSpec // every one applied
	instances map[string][]*domain.ComponentInstance
	snapshots []component.Snapshot
	allowlist bool // the network enforces one
	state     containerv1.WorkloadState
	message   string
	oomKills  uint64
	silent    bool          // BuildKit never answers
	inside    chan net.Conn // what connects to the registry's port in the VM
}

func (f *fakeVMs) List() []component.Snapshot          { return f.snapshots }
func (f *fakeVMs) Conn(string) (component.Conn, error) { return component.Conn{}, errors.New("no") }
func (f *fakeVMs) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return f.client, nil
}
func (f *fakeVMs) Network(string) (networkv1connect.NetworkServiceClient, error) {
	return vmNetwork{fakeVMs: f}, nil
}
func (f *fakeVMs) Instances(_ context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return f.instances[kind], nil
}

// left is what is on the machine: VMs and networks.
func (f *fakeVMs) left() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for h := range f.vms {
		out = append(out, "vm "+h)
	}
	for n := range f.nets {
		out = append(out, "net "+n)
	}
	slices.Sort(out)
	return out
}

func (f *fakeVMs) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

type vmNetwork struct {
	networkv1connect.NetworkServiceClient
	*fakeVMs
}

func (n vmNetwork) GetCapabilities(context.Context, *connect.Request[networkv1.GetCapabilitiesRequest]) (*connect.Response[networkv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&networkv1.GetCapabilitiesResponse{Capabilities: &networkv1.Capabilities{EgressAllowlist: n.allowlist}}), nil
}
func (n vmNetwork) EnsureNetwork(_ context.Context, r *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	n.set(func() { n.nets[r.Msg.Spec.Id] = nil })
	return connect.NewResponse(&networkv1.EnsureNetworkResponse{Network: &networkv1.Network{Spec: r.Msg.Spec, GatewayIpv4: "10.9.0.1"}}), nil
}
func (n vmNetwork) Attach(_ context.Context, r *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	n.set(func() { n.nets[r.Msg.NetworkId] = r.Msg })
	return connect.NewResponse(&networkv1.AttachResponse{Attachment: &networkv1.Attachment{Id: "att", NetnsPath: "/run/netns/x"}}), nil
}
func (n vmNetwork) DeleteNetwork(_ context.Context, r *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	n.set(func() { delete(n.nets, r.Msg.Id) })
	return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil
}
func (n vmNetwork) ListNetworks(context.Context, *connect.Request[networkv1.ListNetworksRequest]) (*connect.Response[networkv1.ListNetworksResponse], error) {
	res := &networkv1.ListNetworksResponse{}
	n.set(func() {
		for id := range n.nets {
			res.Networks = append(res.Networks, &networkv1.Network{Spec: &networkv1.NetworkSpec{Id: id}})
		}
	})
	return connect.NewResponse(res), nil
}

type vmBackend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	*fakeVMs
}

func (b vmBackend) Apply(_ context.Context, r *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	w := &containerv1.Workload{Handle: "h-" + r.Msg.Spec.WorkloadId, WorkloadId: r.Msg.Spec.WorkloadId, Spec: r.Msg.Spec}
	b.set(func() { b.vms[w.Handle] = w; b.specs = append(b.specs, r.Msg.Spec) })
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: w}), nil
}
func (b vmBackend) List(_ context.Context, r *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	res := &containerv1.ListResponse{}
	b.set(func() {
		for _, w := range b.vms {
			if want := r.Msg.Labels[LabelBuild]; want == "" || w.Spec.Labels[LabelBuild] == want {
				res.Workloads = append(res.Workloads, &containerv1.Workload{Handle: w.Handle, WorkloadId: w.WorkloadId, Spec: w.Spec, State: b.state, Message: b.message})
			}
		}
	})
	return connect.NewResponse(res), nil
}
func (b vmBackend) Delete(_ context.Context, r *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	b.set(func() { delete(b.vms, r.Msg.Handle) })
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}
func (b vmBackend) Logs(_ context.Context, _ *connect.Request[containerv1.LogsRequest], st *connect.ServerStream[containerv1.LogsResponse]) error {
	return st.Send(&containerv1.LogsResponse{Entries: []*containerv1.LogEntry{{Text: "buildkitd: no worker found"}}})
}
func (b vmBackend) Stats(_ context.Context, r *connect.Request[containerv1.StatsRequest], st *connect.ServerStream[containerv1.StatsResponse]) error {
	return st.Send(&containerv1.StatsResponse{Stats: []*containerv1.WorkloadStats{{Handle: r.Msg.Handles[0], OomKills: b.oomKills}}})
}

// PortForward: BuildKit's socket gives back what it is sent; listen gives what comes through inside.
func (b vmBackend) PortForward(ctx context.Context, st *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	var c net.Conn
	switch s := m.GetStart(); {
	case s.Listen && s.Port == 5100:
		select {
		case c = <-b.inside:
		case <-ctx.Done():
			return ctx.Err()
		}
	case s.UnixPath == vmSocket && !b.silent:
		var far net.Conn
		c, far = net.Pipe()
		go func() { _, _ = io.Copy(far, far); _ = far.Close() }()
	default:
		return connect.NewError(connect.CodeUnavailable, errors.New("nothing answers"))
	}
	if err := st.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Connected{Connected: true}}); err != nil {
		return err
	}
	go func() {
		defer func() { _ = c.Close() }()
		for {
			m, err := st.Receive()
			if err != nil {
				return
			}
			if _, err := c.Write(m.GetData()); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := c.Read(buf)
		if n > 0 && st.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Data{Data: buf[:n]}}) != nil || err != nil {
			return nil
		}
	}
}

func newIsolator(t *testing.T, set map[string]any) (*Isolator, *fakeVMs) {
	t.Helper()
	f := &fakeVMs{vms: map[string]*containerv1.Workload{}, nets: map[string]*networkv1.AttachRequest{}, inside: make(chan net.Conn), state: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING,
		instances: map[string][]*domain.ComponentInstance{"c": {{ID: "cmp_c", Component: "c/container", Enabled: true, IsDefault: true}, {ID: "cmp_vm", Component: "c/microvm", Enabled: true}},
			"net": {{ID: "cmp_net", Component: "net/bridge", Enabled: true}}}}
	mux := http.NewServeMux()
	mux.Handle(containerv1connect.NewContainerServiceHandler(vmBackend{fakeVMs: f}))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	f.client = containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL)
	dir, err := os.MkdirTemp("", "k") // not t.TempDir: a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &Isolator{Config: config.NewResolver(nil, set), Comps: f, Dir: filepath.Join(dir, "s"), Log: slog.New(slog.DiscardHandler),
		Registry: func() (http.Handler, string, string) {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from the registry") }), "kild", "registry-password"
		}}, f
}

func isolatedBuild(t *testing.T) (IsolatedBuild, *[]string) {
	lines := &[]string{}
	keys := map[string]string{"access_key_id": "AKID", "secret_access_key": "s3-secret", "session_token": "tok"}
	return IsolatedBuild{Deployment: "dep_1", Project: "prj_a", Environment: "env_1", ImageRef: regHost + "/" + ownRepo + ":dep_1", Repository: regHost + "/kild",
		Cache: &buildcachev1.CacheDescriptors{Exports: []*buildcachev1.CacheRef{{Type: "s3", SecretAttrs: keys}}}, Chain: config.Instance,
		Log: func(l string) { *lines = append(*lines, l); t.Log(l) }}, lines
}

func TestIsolatedBuild(t *testing.T) {
	i, f := newIsolator(t, nil)
	b, lines := isolatedBuild(t)
	v, err := i.Start(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	spec := f.specs[0]
	if r := spec.Resources; r.CpuMillis != 2000 || r.MemoryBytes != 4<<30 || r.Pids == 0 || !strings.Contains(spec.Image.Ref, "@sha256:") {
		t.Errorf("resources %v, image %s", spec.Resources, spec.Image.Ref)
	}
	if l := spec.Labels; l[LabelBuild] != "dep_1" || l["kild.environment"] != "env_1" || !slices.Equal(spec.Nested.GetScratch(), []string{vmRoot}) {
		t.Errorf("labels %v, nested %v", spec.Labels, spec.Nested)
	}
	if n := spec.Network; n.NetnsPath != "/run/netns/x" || !slices.Equal(n.DnsServers, []string{"10.9.0.1"}) || strings.Contains(n.Hostname, "_") {
		t.Errorf("network %v", n)
	}
	if len(*lines) != 1 || !strings.HasPrefix((*lines)[0], "Building in a microVM (2 vCPUs, 4 GiB), ready in ") {
		t.Errorf("log %q", *lines)
	}

	// The builder's side: a private socket that leads to BuildKit.
	sock := strings.TrimPrefix(v.Address, "unix://")
	if st, err := os.Stat(sock); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("the socket %v %v", st, err)
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	got := make([]byte, 5)
	if _, err := io.WriteString(c, "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "hello" {
		t.Fatalf("through the socket: %q %v", got, err)
	}

	// The VM's side: more connections at once than wait for one, all of them to the gate.
	var wg sync.WaitGroup
	for n := range 12 {
		wg.Go(func() {
			ours, theirs := net.Pipe()
			f.inside <- theirs
			path, want := "/v2/"+ownRepo+"/manifests/dep_1", "from the registry"
			if n%2 == 1 {
				path, want = "/v2/_catalog", "DENIED"
			}
			_ = ours.SetDeadline(time.Now().Add(10 * time.Second))
			_, _ = io.WriteString(ours, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
			res, err := http.ReadResponse(bufio.NewReader(ours), nil)
			if err != nil {
				t.Error(err)
				return
			}
			if body, _ := io.ReadAll(res.Body); !strings.Contains(string(body), want) {
				t.Errorf("%s: %s", path, body)
			}
			_ = ours.Close()
		})
	}
	wg.Wait()

	if err := i.Sweep(t.Context()); err != nil || len(f.left()) != 2 {
		t.Fatalf("a sweep in the middle of the build: %v, %v left", err, f.left())
	}
	v.Close()
	v.Close()
	if left := f.left(); len(left) != 0 || i.owns(v.ID) {
		t.Errorf("left: %v", left)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("the socket is still there: %v", err)
	}
	if _, err := c.Read(got); err == nil {
		t.Error("a connection outlived its VM")
	}

	again, err := i.Start(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.ID == v.ID {
		t.Error("the second try has the id of the first: the builder would replay it")
	}
}

// Nothing in an untrusted build's VM is a secret, and the registry's login is in nobody's.
func TestIsolatedSecrets(t *testing.T) {
	for _, untrusted := range []bool{false, true} {
		i, f := newIsolator(t, map[string]any{"registry.auth.username": "kild", "registry.auth.password": "registry-password"})
		b, _ := isolatedBuild(t)
		b.Untrusted = untrusted
		ref := &buildcachev1.CacheRef{Type: "registry", Attrs: map[string]string{"ref": regHost + "/cache/x:amd64"}, SecretAttrs: map[string]string{"username": "kild", "password": "registry-password"}}
		other := &buildcachev1.CacheRef{Type: "registry", Attrs: map[string]string{"ref": "ghcr.io/x/y:amd64"}, SecretAttrs: map[string]string{"username": "me", "password": "other-password"}}
		b.Cache.Imports = []*buildcachev1.CacheRef{ref, other}
		DropLogins(b.Cache, i.Config)
		if ref.SecretAttrs != nil || other.SecretAttrs == nil {
			t.Errorf("logins: own %v, other %v", ref.SecretAttrs, other.SecretAttrs)
		}
		v, err := i.Start(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		v.Close()
		text := f.specs[0].String()
		if strings.Contains(text, "registry-password") || strings.Contains(text, "other-password") {
			t.Errorf("untrusted %v: a login is in the VM: %s", untrusted, text)
		}
		if strings.Contains(text, "s3-secret") == untrusted || strings.Contains(text, "AWS_") == untrusted {
			t.Errorf("untrusted %v: the S3 keys: %s", untrusted, text)
		}
		if strings.Contains(text, "mirror/docker.io") == untrusted {
			t.Errorf("untrusted %v: the pull-through cache, which has logins of its own: %s", untrusted, text)
		}
		for _, m := range f.specs[0].Files {
			if m.Mode != 0o600 || m.Uid != 0 {
				t.Errorf("%s has mode %o and owner %d", m.Path, m.Mode, m.Uid)
			}
		}
	}
}

// Every way not to get a VM says why and what to do, and leaves nothing.
func TestIsolatedRefusals(t *testing.T) {
	vm := func(ci domain.ComponentInstance) func(*Isolator, *fakeVMs) {
		return func(_ *Isolator, f *fakeVMs) { f.instances["c"] = []*domain.ComponentInstance{&ci} }
	}
	for name, c := range map[string]struct {
		set    map[string]any
		change func(*Isolator, *fakeVMs)
		want   []string
	}{
		"no instance": {nil, vm(domain.ComponentInstance{ID: "x", Component: "c/container", Enabled: true}), []string{"no MicroVMs component", "Add it in Settings, Components", "/dev/kvm"}},
		"turned off":  {nil, vm(domain.ComponentInstance{ID: "x", Component: "c/microvm"}), []string{"turned off", "Turn it on"}},
		"not serving": {nil, func(_ *Isolator, f *fakeVMs) {
			f.snapshots = []component.Snapshot{{ID: "cmp_vm", State: component.StateDegraded, Reason: "this machine has no /dev/kvm"}}
		}, []string{"is degraded: this machine has no /dev/kvm"}},
		"no network": {nil, func(_ *Isolator, f *fakeVMs) { f.instances["net"] = nil }, []string{"needs a network", "net/bridge"}},
		"no allowlist": {nil, func(i *Isolator, _ *fakeVMs) {
			i.Egress = func(context.Context, string, string) (*networkv1.EgressPolicy, error) {
				return &networkv1.EgressPolicy{Allowlist: true}, nil
			}
		}, []string{"egress allow-list", "Use net/bridge"}},
		"egress unread": {nil, func(i *Isolator, _ *fakeVMs) {
			i.Egress = func(context.Context, string, string) (*networkv1.EgressPolicy, error) {
				return nil, errors.New("the gateway is gone")
			}
		}, []string{"egress policy cannot be applied", "the gateway is gone"}},
		"registry elsewhere": {map[string]any{"registry.listen": "10.0.0.5:5100"}, func(*Isolator, *fakeVMs) {}, []string{"registry.listen is 10.0.0.5:5100", "kild config set registry.listen 127.0.0.1:5100"}},
		"registry open": {map[string]any{"registry.listen": "0.0.0.0:5100"}, func(i *Isolator, _ *fakeVMs) {
			i.Registry = func() (http.Handler, string, string) { return http.NotFoundHandler(), "", "" }
		}, []string{"0.0.0.0:5100 without a login", "registry.auth.username"}},
		"long path": {nil, func(i *Isolator, _ *fakeVMs) { i.Dir = filepath.Join(i.Dir, strings.Repeat("x", 100)) }, []string{"unix socket", "shorter path"}},
		"it fails": {nil, func(_ *Isolator, f *fakeVMs) {
			f.silent, f.state, f.message = true, containerv1.WorkloadState_WORKLOAD_STATE_FAILED, "the image has no /bin/sh"
		}, []string{"did not start: the image has no /bin/sh", "buildkitd: no worker found"}},
		"too slow": {map[string]any{"builder.microvm.start_timeout": 1000}, func(_ *Isolator, f *fakeVMs) { f.silent = true }, []string{"within 1s (builder.microvm.start_timeout)", "it is running"}},
	} {
		t.Run(name, func(t *testing.T) {
			i, f := newIsolator(t, c.set)
			c.change(i, f)
			b, _ := isolatedBuild(t)
			_, err := i.Start(t.Context(), b)
			if err == nil {
				t.Fatal("it started")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q does not say %q", err, w)
				}
			}
			if code := connect.CodeOf(err); code == connect.CodeUnavailable {
				t.Errorf("%v would be tried again: %v", code, err)
			}
			socks, _ := filepath.Glob(filepath.Join(i.Dir, "*"))
			if left := f.left(); len(left)+len(socks) != 0 {
				t.Errorf("left: %v %v", left, socks)
			}
		})
	}
	if s := WayOut("builder.isolation.untrusted", true); !strings.Contains(s, "kild config set builder.isolation.untrusted container") || !strings.Contains(s, "fork") {
		t.Error(s)
	}
}

// How much memory a build's VM gets: a project may not take all of the machine.
func TestIsolatedMemory(t *testing.T) {
	project := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: "prj_a"}}
	for name, c := range map[string]struct {
		total   uint64
		percent int
		project int // what the project asks for, 0: nothing
		want    uint64
		err     []string
	}{
		"enough":        {64 << 30, 50, 0, 4 << 30, nil},
		"not known":     {0, 50, 64 << 30, 64 << 30, nil},
		"small machine": {4 << 30, 50, 0, 2 << 30, nil},
		"asks for more": {16 << 30, 50, 12 << 30, 0, []string{"microVM with 12 GiB (builder.microvm.memory)", "8 GiB together, 50% of this machine's memory (builder.microvm.max_memory)",
			"kild config set builder.microvm.memory 8589934592", "kild config set builder.microvm.max_memory 76"}},
		"more than all": {16 << 30, 50, 17 << 30, 0, []string{"17 GiB"}},
	} {
		t.Run(name, func(t *testing.T) {
			i, _ := newIsolator(t, nil)
			i.Config = config.NewResolver(config.NewMemStore(), map[string]any{setMaxMemory.Key: c.percent})
			i.Memory = func() uint64 { return c.total }
			if c.project > 0 {
				if err := i.Config.Set(project[1], setMemory.Key, c.project, "test"); err != nil {
					t.Fatal(err)
				}
			}
			if name == "small machine" { // a bound above that changes nothing: nobody asked for a size
				if err := i.Config.Set(config.Ref{Scope: config.ScopeInstance}, setLimitMaxMemory.Key, 3<<30, "test"); err != nil {
					t.Fatal(err)
				}
			}
			l, err := i.LimitsFor(project)
			got := l.Memory.Value
			if got>>21 != c.want>>21 || (err != nil) != (c.err != nil) {
				t.Fatalf("%d %v, want %d", got, err, c.want)
			}
			for _, w := range c.err {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q does not say %q", err, w)
				}
			}
			if name == "more than all" && strings.Contains(err.Error(), "max_memory 1") {
				t.Errorf("no setting gives it that: %v", err)
			}
			if err != nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("%v would be tried again", err)
			}
		})
	}
}

// Many builds at once: their VMs never have more than their share, all of
// them run in the end, and one that is cancelled while it waits is forgotten.
func TestIsolatedQueue(t *testing.T) {
	i, f := newIsolator(t, nil)
	i.Memory = func() uint64 { return 16 << 30 } // two of 4 GiB at a time
	var most int
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			b, _ := isolatedBuild(t)
			b.Log = func(string) {}
			v, err := i.Start(t.Context(), b)
			if err != nil {
				t.Error(err)
				return
			}
			// Until two ran together once: on a slow machine the next one takes longer to start than any fixed wait.
			for seen, end := 0, time.Now().Add(10*time.Second); seen < 2 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				f.set(func() { most = max(most, len(f.vms)); seen = most })
			}
			time.Sleep(20 * time.Millisecond) // room for a third, which must not come
			f.set(func() { most = max(most, len(f.vms)) })
			v.Close()
		})
	}
	wg.Wait()
	if most != 2 {
		t.Errorf("%d microVMs at once, want 2", most)
	}

	start := func(ctx context.Context) (*Isolated, *[]string, error) {
		b, lines := isolatedBuild(t)
		v, err := i.Start(ctx, b)
		return v, lines, err
	}
	one, _, err1 := start(t.Context())
	two, _, err2 := start(t.Context())
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	_, lines, err := start(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || len(f.left()) != 4 {
		t.Errorf("the third: %v, %v on the machine", err, f.left())
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "8 GiB of the 9.6 GiB that builds may have together (builder.microvm.max_memory), and this one needs 4 GiB") {
		t.Errorf("log %q", *lines)
	}
	one.Close()
	three, _, err := start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	three.Close()
	two.Close()
	if len(i.owned)+len(i.queue) != 0 {
		t.Errorf("still counted: %v %v", i.owned, i.queue)
	}
}

// A setting that cannot be read, or that this version does not know, must not
// mean "in a container".
func TestCheckIsolation(t *testing.T) {
	ws, prj := config.Ref{Scope: config.ScopeWorkspace, ID: "ws_a"}, config.Ref{Scope: config.ScopeProject, ID: "prj_a"}
	chain := config.Chain{{Scope: config.ScopeInstance}, ws, prj}
	broken := false
	st := config.NewMemStore()
	stored := func(_ context.Context, refs []config.Ref) ([]config.Override, error) {
		if broken {
			return nil, errors.New("the database is busy")
		}
		return st.ListOverrides(refs)
	}
	check := func(cfg *config.Resolver) error { return CheckIsolation(t.Context(), cfg, chain, stored) }
	if err := check(config.NewResolver(st, nil)); err != nil {
		t.Errorf("nothing is set: %v", err)
	}
	_ = st.SetOverride(config.Override{Ref: ws, Key: setIsolation.Key, Value: []byte(`"microvm"`)})
	if err := check(config.NewResolver(st, nil)); err != nil {
		t.Errorf("a value that is known: %v", err)
	}
	if err := check(config.NewResolver(nil, nil)); connect.CodeOf(err) != connect.CodeUnavailable { // the settings are not read the moment after
		t.Errorf("the resolver did not see what is stored: %v", err)
	}
	broken = true
	if err := check(config.NewResolver(st, nil)); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "the database is busy") {
		t.Errorf("the database does not answer: %v", err)
	}
	broken = false
	_ = st.SetOverride(config.Override{Ref: prj, Key: setUntrusted.Key, Value: []byte(`"gvisor"`)}) // of a newer Kild
	err := check(config.NewResolver(st, nil))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a value nobody knows: %v", err)
	}
	for _, w := range []string{`builder.isolation.untrusted is "gvisor" for the project prj_a`, "knows container and microvm only", "kild config set builder.isolation.untrusted microvm --scope project --id prj_a"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%q does not say %q", err, w)
		}
	}
	_ = st.DeleteOverride(prj, setUntrusted.Key)
	t.Setenv("KILD_BUILDER_ISOLATION", "microVM")
	if err := check(config.NewResolver(st, nil)); err == nil || !strings.Contains(err.Error(), "KILD_BUILDER_ISOLATION") {
		t.Errorf("a typo in the environment: %v", err)
	}
	t.Setenv("KILD_BUILDER_ISOLATION", "")
	if err := check(config.NewResolver(st, map[string]any{setIsolation.Key: "microVM"})); err == nil || !strings.Contains(err.Error(), `"microVM" in instance.yaml`) {
		t.Errorf("a typo in instance.yaml: %v", err)
	}
}

func TestIsolationFor(t *testing.T) {
	for _, c := range []struct {
		all, forks string
		untrusted  bool
		want       string
	}{
		{"container", "container", true, ""},
		{"container", "microvm", false, ""},
		{"container", "microvm", true, "builder.isolation.untrusted"},
		{"microvm", "container", false, "builder.isolation"},
		{"microvm", "container", true, "builder.isolation"}, // the stricter one
	} {
		cfg := config.NewResolver(nil, map[string]any{"builder.isolation": c.all, "builder.isolation.untrusted": c.forks})
		if got, vm := IsolationFor(cfg, config.Instance, c.untrusted); got != c.want || vm != (c.want != "") {
			t.Errorf("%+v: %q %v", c, got, vm)
		}
	}
}

// A VM that was taken over cannot make this process hold connections without end.
func TestIsolatedConnections(t *testing.T) {
	i, f := newIsolator(t, nil)
	b, _ := isolatedBuild(t)
	v, err := i.Start(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	dial := func(wait time.Duration) net.Conn {
		ours, theirs := net.Pipe()
		select {
		case f.inside <- theirs:
			return ours
		case <-time.After(wait):
			return nil
		}
	}
	var held []net.Conn
	for range maxGateConns {
		c := dial(10 * time.Second)
		if c == nil {
			t.Fatalf("only %d connections", len(held))
		}
		held = append(held, c)
	}
	if dial(300*time.Millisecond) != nil {
		t.Errorf("more than %d connections", maxGateConns)
	}
	_ = held[0].Close()
	if dial(10*time.Second) == nil {
		t.Error("one that ended still counts")
	}
}

func TestIsolatedCancel(t *testing.T) {
	i, f := newIsolator(t, nil)
	f.silent = true
	b, _ := isolatedBuild(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err := i.Start(ctx, b); !errors.Is(err, context.Canceled) {
		t.Errorf("a build cancelled while its VM starts: %v", err)
	}
	if left := f.left(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// After a restart of the server nobody owns what the builds before it had.
func TestIsolatedSweep(t *testing.T) {
	i, f := newIsolator(t, nil)
	b, _ := isolatedBuild(t)
	old, err := i.Start(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(old.Close) // the server that was stopped: only its connections
	f.vms["sandbox"] = &containerv1.Workload{Handle: "sandbox", WorkloadId: "sbx_1", Spec: &containerv1.WorkloadSpec{Labels: map[string]string{"kild.sandbox": "sbx_1"}}}
	f.nets["env_1"], f.nets["bld_only-a-network"] = nil, nil
	sock := filepath.Join(i.Dir, "0123456789ab.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	next := &Isolator{Config: i.Config, Comps: i.Comps, Dir: i.Dir, Log: i.Log, Registry: i.Registry}
	if err := next.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := f.left(); !slices.Equal(left, []string{"net env_1", "vm sandbox"}) {
		t.Errorf("left: %v", left)
	}
	if socks, _ := filepath.Glob(filepath.Join(i.Dir, "*.sock")); len(socks) != 0 {
		t.Errorf("sockets left: %v", socks)
	}

	// The VMs' component is off by now: the networks go all the same.
	f.nets["bld_network"] = nil
	f.instances["c"][1].Enabled = false
	_ = next.Sweep(t.Context())
	if left := f.left(); !slices.Equal(left, []string{"net env_1", "vm sandbox"}) {
		t.Errorf("left without c/microvm: %v", left)
	}
}

// Which text comes from which sign.
func TestBuildMicrovmOom(t *testing.T) {
	const step = `process "/bin/sh -c make" did not complete successfully: `
	const memory, disk, ended, full = "ran out of memory", "Writable disk", "ended in the middle of it", "wanted to send more than 20 GiB"
	for _, c := range []struct {
		signs  vmSigns
		failed string
		want   string
	}{
		{vmSigns{oom: true}, step + "exit code: 137", memory},
		{vmSigns{oom: true, gone: true}, "connection lost", memory},
		{vmSigns{}, step + "cannot allocate memory", memory},
		{vmSigns{}, step + "exit code: 137", ""}, // somebody may have killed it: not a sign
		{vmSigns{}, step + "exit code: 1", ""},
		{vmSigns{}, "write /var/lib/buildkit/x: no space left on device", disk},
		{vmSigns{gone: true, message: "the VM ended by itself"}, "connection lost", ended + " (the VM ended by itself)"},
		{vmSigns{sent: 20 << 30}, "unexpected status 413", full},
	} {
		c.signs.memory = Limit{Value: 4 << 30, Key: setMemory.Key}
		got := c.signs.explain(c.failed)
		if !strings.Contains(got, c.want) || c.want == "" && got != "" {
			t.Errorf("%+v %q: %q", c.signs, c.failed, got)
		}
		if c.want == memory && (!strings.Contains(got, "It has 4 GiB (builder.microvm.memory)") || !strings.Contains(got, "kild config set builder.microvm.memory 8589934592")) {
			t.Error(got)
		}
	}

	for limit, want := range map[uint64]string{6 << 30: "to 6 GiB with kild config set builder.microvm.memory 6442450944", 4 << 30: "all the microVMs of builds may have together (builder.microvm.max_memory)"} {
		if got := (vmSigns{oom: true, memory: Limit{Value: 4 << 30, Key: setMemory.Key}, max: limit}).explain(""); !strings.Contains(got, want) {
			t.Errorf("with a limit of %d: %s", limit, got)
		}
	}

	i, f := newIsolator(t, nil)
	b, _ := isolatedBuild(t)
	v, err := i.Start(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	failed := connect.NewError(connect.CodeUnavailable, errors.New(step+"exit code: 137"))
	if got := v.Explain(t.Context(), failed); got != error(failed) {
		t.Errorf("without a sign: %v", got)
	}
	f.set(func() { f.oomKills = 1 })
	if got := v.Explain(t.Context(), failed); !strings.Contains(got.Error(), memory) || !strings.Contains(got.Error(), "exit code: 137. The build's") || connect.CodeOf(got) != connect.CodeAborted {
		t.Errorf("with the kernel's count: %v", got)
	}
	f.set(func() {
		f.oomKills, f.state, f.message = 0, containerv1.WorkloadState_WORKLOAD_STATE_FAILED, "the guest's kernel panicked"
	})
	if got := v.Explain(t.Context(), failed); !strings.Contains(got.Error(), "the guest's kernel panicked") {
		t.Errorf("a VM that is gone: %v", got)
	}
}
