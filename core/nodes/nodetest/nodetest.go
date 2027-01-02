// Package nodetest is a machine that joins a Kild in tests: the real token,
// certificate and connection, and behind them an agent that runs the fake
// components instead of containerd. A test imports the fakes it needs.
package nodetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/nodes/link"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// Machine is a joined and connected machine.
type Machine struct {
	ID, Name string
	Hang     atomic.Bool  // it takes calls and never answers, except for its heartbeat
	Slow     atomic.Int64 // milliseconds until it says which components it has
	Lacks    atomic.Value
	Arch     atomic.Value                              // the processor its checks name
	Login    atomic.Pointer[nodev1.SetRegistryRequest] // what it was given for the server's image registry

	Check   func(context.Context, *agentv1.RunCheckRequest) (*agentv1.RunCheckResponse, error) // nil: an agent from before checks
	Emulate func(architecture string, on bool) *agentv1.Emulator                               // nil: an agent from before emulation; on is what is asked, "" only asks

	Memory   func() hostmem.Answer                                            // nil: an agent from before the question
	SwapFile func(set *agentv1.SetSwapFileRequest) (*agentv1.SwapFile, error) // nil: an agent from before swap files; set is what is asked, nil only asks

	// OpenProbe and DialProbe are what it does to find out who gets to its public ports; nil: an agent from before that.
	OpenProbe func(ctx context.Context, r *nodev1.OpenProbeRequest, send func(*nodev1.OpenProbeResponse) error) error
	DialProbe func(context.Context, *nodev1.DialProbeRequest) *nodev1.DialProbeResponse

	Addresses []string // of its network interfaces, as it says; 203.0.113.7 when a change says nothing

	Via string // the way of its command, as it says; "": an agent from before D463

	Builds atomic.Pointer[nodev1.NodeBuilds] // what it says of building images; nil: an agent from before builds
	// Build is what its builders do.
	Build func(ctx context.Context, r *builderv1.BuildRequest, send func(*builderv1.BuildResponse) error) error

	agentv1connect.UnimplementedAgentServiceHandler
	t     testing.TB
	ident *link.Identity
	facts *nodev1.NodeFacts
	addrs []string
	host  *component.Host

	mu    sync.Mutex
	comps []*agentv1.ComponentInstance
	insts map[string]string // component name to instance id
	stop  context.CancelFunc
	boot  string
	own   *http.Transport // for Ask
}

// Join makes a machine join with token and connects it. change sees it before that.
func Join(t testing.TB, token string, servers []string, hostname string, change ...func(*Machine)) *Machine {
	t.Helper()
	m := &Machine{t: t, addrs: servers, insts: map[string]string{}, facts: &nodev1.NodeFacts{Hostname: hostname, Version: "dev", Os: "Test Linux 1", Arch: "arm64"}, Addresses: []string{"203.0.113.7"}}
	m.Lacks.Store("")
	m.Arch.Store(m.facts.Arch)
	for _, f := range change {
		f(m)
	}
	m.facts.Arch, m.facts.Addresses = m.Arch.Load().(string), m.Addresses
	tok, err := link.ParseToken(token)
	m.ok(err)
	key, csr, err := link.NewRequest()
	m.ok(err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	d := &link.Dialer{RootHash: tok.RootHash, Timeout: 10 * time.Second}
	conn, err := d.Dial(ctx, servers)
	m.ok(err)
	defer func() { _ = conn.Close() }()
	res, err := nodev1connect.NewNodeServiceClient(&http.Client{Transport: link.Single(conn)}, "http://"+link.ServerName).
		Join(ctx, connect.NewRequest(&nodev1.JoinRequest{TokenId: tok.ID, Secret: tok.Secret, Csr: csr, Facts: m.facts, Via: m.Via}))
	m.ok(err)
	m.ID, m.Name = res.Msg.NodeId, res.Msg.Name
	m.ident = &link.Identity{NodeID: m.ID, Name: m.Name, Root: d.Root(), Certificate: res.Msg.Certificate, Key: key}
	m.host = component.New(component.Options{Store: component.NewMemStore(), Config: config.NewResolver(nil, nil), StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	m.host.RegisterBuiltins()
	m.ok(m.host.Start(context.Background()))
	t.Cleanup(func() {
		m.Cut()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.host.Close(ctx)
	})
	m.add("container", "c/container")
	m.add("bridge", "net/bridge")
	m.add("dir", "v/dir")
	m.Connect()
	return m
}

func (m *Machine) ok(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

// add runs the fake of a component's kind under the component's name.
func (m *Machine) add(name, comp string) *agentv1.ComponentInstance {
	kind, _, _ := strings.Cut(comp, "/")
	var cfg []byte
	if kind == "c" {
		cfg = []byte(`{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0}`)
	}
	ci := &agentv1.ComponentInstance{Name: name, Component: comp, Kind: kind, State: "serving", Healthy: true, Config: []byte("{}")}
	if s, err := m.host.Create(context.Background(), component.CreateRequest{Component: kind + "/fake", Name: name, Config: cfg}); err == nil { // the test may not have that fake
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if g, err := m.host.Get(s.ID); err == nil && g.State.Running() {
				break
			}
		}
		m.mu.Lock()
		m.insts[name] = s.ID
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.comps = append(m.comps, ci)
	m.mu.Unlock()
	return ci
}

// Connect opens the machine's connections, as its agent does after a restart.
func (m *Machine) Connect() {
	m.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.stop = cancel
	m.mu.Unlock()
	cert, err := m.ident.TLS()
	m.ok(err)
	mux := http.NewServeMux()
	mux.Handle(nodev1connect.NewNodeAgentServiceHandler(pulse{m: m}))
	mux.Handle(agentv1connect.NewAgentServiceHandler(m))
	mux.HandleFunc("/components/{name}/", m.component)
	_, builds := builderv1connect.NewBuilderServiceHandler(builder{m: m})
	mux.Handle("/components/dockerfile/", http.StripPrefix("/components/dockerfile", builds))
	boot := time.Now().String()
	m.mu.Lock()
	m.boot, m.own = boot, &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&link.Dialer{RootHash: link.Hash(m.ident.Root), Cert: cert, Timeout: 10 * time.Second}).Dial(ctx, m.addrs)
	}}
	m.mu.Unlock()
	for i := range uint32(2) {
		c, err := (&link.Dialer{RootHash: link.Hash(m.ident.Root), Cert: cert, Timeout: 10 * time.Second}).Dial(ctx, m.addrs)
		m.ok(err)
		tun, _, err := link.OpenTunnel(ctx, c, &nodev1.TunnelHello{BootId: boot, Index: i, Facts: m.facts, TimeMs: time.Now().UnixMilli()}, 10*time.Second)
		m.ok(err)
		go func() {
			_ = link.Serve(ctx, tun, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if m.Hang.Load() && !strings.Contains(r.URL.Path, "NodeAgentService") {
					<-r.Context().Done()
					return
				}
				mux.ServeHTTP(w, r)
			}), 10*time.Second, 100)
			_ = c.Close()
		}()
	}
}

// Ask makes a request of the machine's own to the server, as its agent does for a build.
func (m *Machine) Ask(ctx context.Context, method, path, contentType string, body []byte) (status int, location, answer string, err error) {
	r, err := http.NewRequestWithContext(ctx, method, "http://"+link.ServerName+path, bytes.NewReader(body))
	if err != nil {
		return 0, "", "", err
	}
	m.mu.Lock()
	r.Header.Set(link.BootHeader, m.boot)
	own := m.own
	m.mu.Unlock()
	r.Header.Set("Content-Type", contentType)
	res, err := own.RoundTrip(r)
	if err != nil {
		return 0, "", "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, res.Header.Get("Location"), string(b), err
}

// HandIn uploads an image with one layer as BuildKit does at the end of a build:
// the parts, then the manifest under the name the build was asked for.
func (m *Machine) HandIn(ctx context.Context, r *builderv1.BuildRequest, arch, layer string) (digest string, err error) {
	sum := func(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }
	_, image, _ := strings.Cut(r.ImageRef, "/")
	repo, tag, _ := strings.Cut(image, ":")
	at := "/build/" + r.GetRemote().GetRight()
	config := fmt.Appendf(nil, `{"architecture":%q,"os":"linux"}`, arch)
	for _, b := range [][]byte{config, []byte(layer)} {
		status, to, said, err := m.Ask(ctx, "POST", at+"/v2/"+repo+"/blobs/uploads/", "", nil)
		if err == nil && status == http.StatusAccepted {
			status, _, said, err = m.Ask(ctx, "PUT", at+to+"?digest="+sum(b), "application/octet-stream", b)
		}
		if err != nil || status != http.StatusCreated {
			return "", fmt.Errorf("a layer: %d %s %w", status, said, err)
		}
	}
	const kind = "application/vnd.oci.image.manifest.v1+json"
	manifest := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		kind, sum(config), len(config), sum([]byte(layer)), len(layer))
	status, _, said, err := m.Ask(ctx, "PUT", at+"/v2/"+repo+"/manifests/"+tag, kind, manifest)
	if err != nil || status != http.StatusCreated {
		return "", fmt.Errorf("the manifest: %d %s %w", status, said, err)
	}
	return sum(manifest), nil
}

type builder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	m *Machine
}

func (b builder) Build(ctx context.Context, r *connect.Request[builderv1.BuildRequest], out *connect.ServerStream[builderv1.BuildResponse]) error {
	if b.m.Build == nil {
		return b.UnimplementedBuilderServiceHandler.Build(ctx, r, out)
	}
	return b.m.Build(ctx, r.Msg, out.Send)
}

func (builder) Cancel(context.Context, *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: true}), nil
}

// Cut ends the connections, as a machine that loses its network.
func (m *Machine) Cut() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stop()
}

// Conn reaches one of the machine's fakes directly, to look at what runs there.
func (m *Machine) Conn(name string) (component.Conn, bool) {
	m.mu.Lock()
	id, ok := m.insts[name]
	m.mu.Unlock()
	if !ok {
		return component.Conn{}, false
	}
	c, err := m.host.Conn(id)
	return c, err == nil
}

// component passes a call on to the fake, both directions at once.
func (m *Machine) component(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	c, ok := m.Conn(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, c.BaseURL+strings.TrimPrefix(r.URL.Path, "/components/"+name), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	out.Header, out.ContentLength = r.Header.Clone(), r.ContentLength
	res, err := c.HTTPClient.Do(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = res.Body.Close() }()
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(res.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	for b := make([]byte, 32<<10); ; {
		n, err := res.Body.Read(b)
		if n > 0 {
			if _, werr := w.Write(b[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	for k, v := range res.Trailer {
		w.Header()[http.TrailerPrefix+k] = v
	}
}

type pulse struct {
	nodev1connect.UnimplementedNodeAgentServiceHandler
	m *Machine
}

func (p pulse) SetRegistry(_ context.Context, r *connect.Request[nodev1.SetRegistryRequest]) (*connect.Response[nodev1.SetRegistryResponse], error) {
	p.m.Login.Store(r.Msg)
	return connect.NewResponse(&nodev1.SetRegistryResponse{}), nil
}

func (p pulse) Heartbeat(context.Context, *connect.Request[nodev1.HeartbeatRequest]) (*connect.Response[nodev1.HeartbeatResponse], error) {
	return connect.NewResponse(&nodev1.HeartbeatResponse{CpuCores: 4, Load: 0.5, MemoryTotal: 8 << 30, MemoryAvailable: 6 << 30, DiskTotal: 100 << 30, DiskFree: 90 << 30, Builds: p.m.Builds.Load()}), nil
}

func (p pulse) ReadMemory(ctx context.Context, r *connect.Request[nodev1.ReadMemoryRequest]) (*connect.Response[nodev1.ReadMemoryResponse], error) {
	if p.m.Memory == nil {
		return p.UnimplementedNodeAgentServiceHandler.ReadMemory(ctx, r)
	}
	return connect.NewResponse(link.AnswerOf(p.m.Memory())), nil
}

func (p pulse) OpenProbe(ctx context.Context, r *connect.Request[nodev1.OpenProbeRequest], out *connect.ServerStream[nodev1.OpenProbeResponse]) error {
	if p.m.OpenProbe == nil {
		return p.UnimplementedNodeAgentServiceHandler.OpenProbe(ctx, r, out)
	}
	return p.m.OpenProbe(ctx, r.Msg, out.Send)
}

func (p pulse) DialProbe(ctx context.Context, r *connect.Request[nodev1.DialProbeRequest]) (*connect.Response[nodev1.DialProbeResponse], error) {
	if p.m.DialProbe == nil {
		return p.UnimplementedNodeAgentServiceHandler.DialProbe(ctx, r)
	}
	return connect.NewResponse(p.m.DialProbe(ctx, r.Msg)), nil
}

func (m *Machine) GetInfo(context.Context, *connect.Request[agentv1.GetInfoRequest]) (*connect.Response[agentv1.GetInfoResponse], error) {
	return connect.NewResponse(&agentv1.GetInfoResponse{Version: "dev", Os: "Test Linux 1", Checks: []*agentv1.Check{{Name: "containerd", Ok: true}, {Name: "cgroup v2", Ok: true}}}), nil
}

// CheckRequirements finds everything but what the test took away in Lacks.
func (m *Machine) CheckRequirements(_ context.Context, r *connect.Request[agentv1.CheckRequirementsRequest]) (*connect.Response[agentv1.CheckRequirementsResponse], error) {
	res := &agentv1.CheckRequirementsResponse{Facts: &agentv1.HostFacts{Goos: "linux", Arch: m.Arch.Load().(string), OsId: "debian", OsName: "Test Linux 1", OsVersion: "13", Root: true, Managers: []string{"apt-get"}}}
	for _, c := range r.Msg.Components {
		cr := &agentv1.ComponentRequirements{Component: c}
		for _, name := range []string{"containerd", "crun (or runc)", "runsc (gVisor)", "ip (iproute2)", "nft (nftables)", "wg (wireguard-tools)", "QEMU user emulation"} {
			f := &agentv1.RequirementFound{Name: name, Met: name != m.Lacks.Load(), Path: "/usr/bin/x"}
			if !f.Met {
				f.Path, f.Problem = "", "not on PATH"
			}
			cr.Found = append(cr.Found, f)
		}
		res.Components = append(res.Components, cr)
	}
	return connect.NewResponse(res), nil
}

func (m *Machine) ListComponents(context.Context, *connect.Request[agentv1.ListComponentsRequest]) (*connect.Response[agentv1.ListComponentsResponse], error) {
	time.Sleep(time.Duration(m.Slow.Load()) * time.Millisecond)
	m.mu.Lock()
	defer m.mu.Unlock()
	return connect.NewResponse(&agentv1.ListComponentsResponse{Components: slices.Clone(m.comps)}), nil
}

func (m *Machine) PutComponent(_ context.Context, r *connect.Request[agentv1.PutComponentRequest]) (*connect.Response[agentv1.PutComponentResponse], error) {
	var ci *agentv1.ComponentInstance
	m.mu.Lock()
	if i := slices.IndexFunc(m.comps, func(c *agentv1.ComponentInstance) bool { return c.Name == r.Msg.Name }); i >= 0 { // it runs already: only its configuration changes
		c := m.comps[i]
		ci = &agentv1.ComponentInstance{Name: c.Name, Component: c.Component, Kind: c.Kind, State: c.State, Healthy: c.Healthy, Config: r.Msg.Config}
		m.comps[i] = ci
	}
	m.mu.Unlock()
	if ci == nil {
		ci = m.add(r.Msg.Name, r.Msg.Component)
	}
	return connect.NewResponse(&agentv1.PutComponentResponse{Component: ci}), nil
}

func (m *Machine) DeleteComponent(ctx context.Context, r *connect.Request[agentv1.DeleteComponentRequest]) (*connect.Response[agentv1.DeleteComponentResponse], error) {
	m.mu.Lock()
	id := m.insts[r.Msg.Name]
	delete(m.insts, r.Msg.Name)
	m.comps = slices.DeleteFunc(m.comps, func(c *agentv1.ComponentInstance) bool { return c.Name == r.Msg.Name })
	m.mu.Unlock()
	if err := m.host.Delete(ctx, id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	return connect.NewResponse(&agentv1.DeleteComponentResponse{}), nil
}

func (m *Machine) RunCheck(ctx context.Context, r *connect.Request[agentv1.RunCheckRequest]) (*connect.Response[agentv1.RunCheckResponse], error) {
	if m.Check == nil {
		return m.UnimplementedAgentServiceHandler.RunCheck(ctx, r)
	}
	res, err := m.Check(ctx, r.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (m *Machine) ListImages(context.Context, *connect.Request[agentv1.ListImagesRequest]) (*connect.Response[agentv1.ListImagesResponse], error) {
	return connect.NewResponse(&agentv1.ListImagesResponse{Images: []*agentv1.Image{{Ref: "docker.io/library/alpine:3.22", SizeBytes: 10 << 20}}}), nil
}

func (m *Machine) GetEmulation(ctx context.Context, r *connect.Request[agentv1.GetEmulationRequest]) (*connect.Response[agentv1.GetEmulationResponse], error) {
	if m.Emulate == nil {
		return m.UnimplementedAgentServiceHandler.GetEmulation(ctx, r)
	}
	return connect.NewResponse(&agentv1.GetEmulationResponse{Emulators: []*agentv1.Emulator{m.Emulate("", false)}}), nil
}

func (m *Machine) SetEmulation(ctx context.Context, r *connect.Request[agentv1.SetEmulationRequest]) (*connect.Response[agentv1.SetEmulationResponse], error) {
	if m.Emulate == nil {
		return m.UnimplementedAgentServiceHandler.SetEmulation(ctx, r)
	}
	return connect.NewResponse(&agentv1.SetEmulationResponse{Emulator: m.Emulate(strings.ToLower(strings.TrimPrefix(r.Msg.Architecture.String(), "ARCHITECTURE_")), r.Msg.On)}), nil
}

func (m *Machine) GetSwapFile(ctx context.Context, r *connect.Request[agentv1.GetSwapFileRequest]) (*connect.Response[agentv1.GetSwapFileResponse], error) {
	if m.SwapFile == nil {
		return m.UnimplementedAgentServiceHandler.GetSwapFile(ctx, r)
	}
	f, err := m.SwapFile(nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentv1.GetSwapFileResponse{File: f}), nil
}

func (m *Machine) SetSwapFile(ctx context.Context, r *connect.Request[agentv1.SetSwapFileRequest]) (*connect.Response[agentv1.SetSwapFileResponse], error) {
	if m.SwapFile == nil {
		return m.UnimplementedAgentServiceHandler.SetSwapFile(ctx, r)
	}
	f, err := m.SwapFile(r.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentv1.SetSwapFileResponse{File: f}), nil
}
