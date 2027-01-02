package nodes

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/gen/kild/node/v1/nodev1connect"
)

// Everything here runs over real TLS on loopback, with a clock the test moves.
// The numbers in the names of the comments are the edge cases of docs/33-p4-build.md.

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type rig struct {
	t    *testing.T
	ctx  context.Context
	dir  string
	keys *secrets.Keyring
	st   store.Store
	cfg  *config.Resolver
	o    Options
	s    *Service
	stop context.CancelFunc
	off  atomic.Int64 // what the test added to the clock
	work *fakeWork

	ready func(*Service) // called before the start
	outer *tls.Config    // what machines trust at https:// addresses

	mu    sync.Mutex
	notes []string
}

func (r *rig) now() time.Time          { return time.Now().Add(time.Duration(r.off.Load())) }
func (r *rig) advance(d time.Duration) { r.off.Add(int64(d)) }

func (r *rig) set(key string, v any) {
	r.t.Helper()
	must(r.t, r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

// open starts the server on the rig's database, as a restart does.
func (r *rig) open() {
	r.t.Helper()
	st, err := sqlite.Open(r.ctx, sqlite.Options{Path: filepath.Join(r.dir, "k.db"), Secrets: r.keys})
	must(r.t, err)
	r.st, r.cfg = st, config.NewResolver(st.ConfigStore(), nil)
	r.o.Store, r.o.Config = st, r.cfg
	r.s = New(r.o)
	r.s.SetWorkloads(r.work)
	if r.ready != nil {
		r.ready(r.s)
	}
	var ctx context.Context
	ctx, r.stop = context.WithCancel(r.ctx)
	must(r.t, r.s.Start(ctx))
}

func (r *rig) close() {
	r.stop()
	r.s.closeAll()
	_ = r.st.Close()
}

func newRig(t *testing.T, change ...func(*Options)) *rig {
	t.Helper()
	ctx, cancel := context.WithTimeout(store.WithActor(context.Background(), "usr_admin"), time.Minute)
	r := &rig{t: t, ctx: ctx, dir: t.TempDir(), work: &fakeWork{on: map[string][]Work{}}}
	master, _, _, err := secrets.LoadMasterKey(r.dir, func(string) string { return "" })
	must(t, err)
	r.keys, err = secrets.New(master)
	must(t, err)
	r.o = Options{Logger: slog.New(slog.DiscardHandler), Version: "1.4.0", Now: r.now, Host: func(context.Context) string { return "127.0.0.1" },
		Notify: func(_ context.Context, title, _ string, _ bool) {
			r.mu.Lock()
			r.notes = append(r.notes, title)
			r.mu.Unlock()
		}}
	for _, f := range change {
		f(&r.o)
	}
	// The settings are written before the start, so the listener takes a free port at once.
	// A slow machine can be silent for seconds, so only a test about silence makes the timeout short.
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(r.dir, "k.db"), Secrets: r.keys})
	must(t, err)
	r.cfg = config.NewResolver(st.ConfigStore(), nil)
	for k, v := range map[string]any{"cluster.listen.default": "127.0.0.1:0", "cluster.advertise": "127.0.0.1", "cluster.heartbeat.interval": 100, "cluster.heartbeat.timeout": 5000, "cluster.join.refusal_delay": 0, "cluster.call.timeout": 3000, "cluster.dial.timeout": 4000} {
		r.set(k, v)
	}
	must(t, st.Close())
	r.open()
	t.Cleanup(func() { r.close(); cancel() })
	return r
}

// A Kild without other machines knows that it has none, also when the key it would let them in with cannot be read.
func TestNoNodesIsKnown(t *testing.T) {
	r := newRig(t)
	broken := func(kind string) bool {
		must(t, r.st.PutRecord(r.ctx, &store.Record{Kind: kind, ID: "root", Scope: "instance", Data: []byte(`{"root":"","name":7}`)}))
		s := New(r.o)
		if s.load(r.ctx) == nil {
			t.Fatal("it could be read")
		}
		_, known := s.Places()
		return known
	}
	if !broken(kindAuthority) {
		t.Error("no nodes, and it does not know")
	}
	if broken(kindNode) {
		t.Error("a node that cannot be read is no node")
	}
}

func (r *rig) token(name, replace string) *JoinToken {
	r.t.Helper()
	tok, err := r.s.CreateToken(r.ctx, NewToken{Name: name, Replace: replace})
	must(r.t, err)
	return tok
}

func (r *rig) addr() string { return "127.0.0.1:" + r.s.port() }

func (r *rig) node(ref string) *Node {
	r.t.Helper()
	n, err := r.s.Get(r.ctx, ref)
	must(r.t, err)
	return n
}

func (r *rig) audits(action string) []*domain.AuditEntry {
	r.t.Helper()
	l, err := r.st.(interface {
		ListAudit(context.Context, audit.Filter, store.Page) (store.List[*domain.AuditEntry], error)
	}).ListAudit(r.ctx, audit.Filter{}, store.Page{Limit: 500})
	must(r.t, err)
	return slices.DeleteFunc(l.Items, func(e *domain.AuditEntry) bool { return e.Action != action })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// fakeWork is what sandboxes and dev boxes are to this package.
type fakeWork struct {
	mu   sync.Mutex
	on   map[string][]Work
	lost []string
	gone []string
	fail error
	hang map[string]chan struct{} // nodes whose Clear waits
}

func (f *fakeWork) On(context.Context) (map[string][]Work, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]Work{}
	for k, v := range f.on {
		out[k] = slices.Clone(v)
	}
	return out, nil
}

func (f *fakeWork) Clear(_ context.Context, node string, force bool) ([]string, error) {
	f.mu.Lock()
	hang := f.hang[node]
	f.mu.Unlock()
	if hang != nil {
		<-hang
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var did []string
	for i := range f.on[node] {
		if w := &f.on[node][i]; w.Running && (force || !w.InUse) {
			w.Running, w.State = false, "paused"
			did = append(did, "paused "+w.Name)
		}
	}
	return did, nil
}

func (f *fakeWork) Arriving(context.Context, string) error { return nil }

func (f *fakeWork) Delete(_ context.Context, node string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.gone = append(f.gone, node)
	delete(f.on, node)
	return nil
}

func (f *fakeWork) Lost(_ context.Context, node string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lost = append(f.lost, node)
	delete(f.on, node)
	return nil
}

func (f *fakeWork) put(node string, w ...Work) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.on[node] = w
}

// machine is a joining machine driven by hand: it can lie, which the real agent cannot.
type machine struct {
	r        *rig
	boot     string
	facts    *nodev1.NodeFacts
	key, csr []byte
	id       *link.Identity
	root     string
	clock    time.Duration
	addr     string // dialled instead of the server, for a proxy in between
	https    bool   // it says that it knows https:// addresses

	containerv1connect.UnimplementedContainerServiceHandler
	mute   atomic.Bool // heartbeats hang
	beats  atomic.Int32
	asked  atomic.Bool              // the last heartbeat asked for a new certificate
	told   atomic.Pointer[[]string] // the addresses of the server it heard last
	calls  atomic.Int32
	block  chan struct{}                     // calls wait for it
	builds atomic.Pointer[nodev1.NodeBuilds] // what its heartbeats say about builds
	looks  atomic.Pointer[nodev1.NodeBuilds] // what it finds when it is asked to look

	noBuilds atomic.Bool // it was told that it builds nothing

	goOver atomic.Pointer[func(*nodev1.SetViaRequest) error] // told to connect another way; nil: it knows only one
	memory atomic.Pointer[func(*nodev1.ReadMemoryRequest) (*connect.Response[nodev1.ReadMemoryResponse], error)]
}

func (r *rig) machine(boot string) *machine {
	r.t.Helper()
	key, csr, err := link.NewRequest()
	must(r.t, err)
	return &machine{r: r, boot: boot, key: key, csr: csr, facts: &nodev1.NodeFacts{Hostname: "berlin-1.example.net", Version: "1.4.0", Os: "Debian", Arch: "arm64"}}
}

func (m *machine) dialer() *link.Dialer {
	d := &link.Dialer{RootHash: m.root, Timeout: 5 * time.Second, Outer: m.r.outer, Now: func() time.Time { return m.r.now().Add(m.clock) }}
	if m.id != nil {
		c, err := m.id.TLS()
		must(m.r.t, err)
		d.Cert = c
	}
	return d
}

func (m *machine) dial() (*tls.Conn, []byte, error) {
	d := m.dialer()
	a := m.addr
	if a == "" {
		a = m.r.addr()
	}
	c, err := d.Dial(m.r.ctx, []string{a})
	return c, d.Root(), err
}

func (m *machine) service() (nodev1connect.NodeServiceClient, []byte, func(), error) {
	c, root, err := m.dial()
	if err != nil {
		return nil, nil, nil, err
	}
	return nodev1connect.NewNodeServiceClient(&http.Client{Transport: link.Single(c)}, "http://"+link.ServerName), root, func() { _ = c.Close() }, nil
}

func (m *machine) join(tok string, change ...func(*nodev1.JoinRequest)) (*nodev1.JoinResponse, error) {
	t, err := link.ParseToken(tok)
	if err != nil {
		return nil, err
	}
	m.root = t.RootHash
	cl, root, done, err := m.service()
	if err != nil {
		return nil, err
	}
	defer done()
	req := &nodev1.JoinRequest{TokenId: t.ID, Secret: t.Secret, Csr: m.csr, Facts: m.facts}
	for _, f := range change {
		f(req)
	}
	res, err := cl.Join(m.r.ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	m.id = &link.Identity{NodeID: res.Msg.NodeId, Name: res.Msg.Name, Root: root, Certificate: res.Msg.Certificate, Key: m.key}
	return res.Msg, nil
}

func (m *machine) renew() error {
	cl, _, done, err := m.service()
	if err != nil {
		return err
	}
	defer done()
	key, csr, err := link.NewRequest()
	must(m.r.t, err)
	res, err := cl.Renew(m.r.ctx, connect.NewRequest(&nodev1.RenewRequest{Csr: csr, BootId: m.boot}))
	if err != nil {
		return err
	}
	next := *m.id
	next.Key, next.Certificate = key, res.Msg.Certificate
	m.id = &next
	return nil
}

// listed is the connection the server has for this machine under that number.
func (m *machine) listed(index uint32) *tunnel {
	if m.id == nil {
		return nil
	}
	m.r.s.mu.Lock()
	defer m.r.s.mu.Unlock()
	if mem := m.r.s.members[m.id.NodeID]; mem != nil {
		for _, t := range mem.conns {
			if t.index == int(index) {
				return t
			}
		}
	}
	return nil
}

// connect opens one tunnel and serves it; the returned function cuts it.
func (m *machine) connect(index uint32) (cut func(), err error) {
	c, _, err := m.dial()
	if err != nil {
		return nil, err
	}
	before := m.listed(index)
	tun, w, err := link.OpenTunnel(m.r.ctx, c, &nodev1.TunnelHello{BootId: m.boot, Index: index, Facts: m.facts, TimeMs: m.r.now().Add(m.clock).UnixMilli(), Https: m.https}, 5*time.Second)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	m.told.Store(&w.ServerAddresses)
	mux := http.NewServeMux()
	mux.Handle(nodev1connect.NewNodeAgentServiceHandler(pulse{m: m}))
	mux.Handle("/components/gvisor/", http.StripPrefix("/components/gvisor", second(containerv1connect.NewContainerServiceHandler(m))))
	ctx, stop := context.WithCancel(m.r.ctx)
	timeout := dur(m.r.cfg, link.SetHeartbeatTimeout) // read here: a test that restarts the server replaces cfg
	go func() { _ = link.Serve(ctx, tun, mux, timeout, 100) }()
	// The server lists it a moment after its welcome; a call in between takes another one. It may also turn it down there.
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if t := m.listed(index); t != nil && t != before { // nil: it only noticed that the one before is gone
			break
		}
	}
	return func() { stop(); _ = c.Close() }, nil
}

func second(_ string, h http.Handler) http.Handler { return h }

type pulse struct {
	nodev1connect.UnimplementedNodeAgentServiceHandler
	m *machine
}

func (p pulse) Heartbeat(ctx context.Context, req *connect.Request[nodev1.HeartbeatRequest]) (*connect.Response[nodev1.HeartbeatResponse], error) {
	p.m.beats.Add(1)
	p.m.asked.Store(req.Msg.Renew)
	p.m.noBuilds.Store(req.Msg.NoBuilds)
	p.m.told.Store(&req.Msg.ServerAddresses)
	if p.m.mute.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if b := p.m.looks.Load(); b != nil && req.Msg.CheckBuilds {
		p.m.builds.Store(b)
	}
	return connect.NewResponse(&nodev1.HeartbeatResponse{CpuCores: 4, MemoryTotal: 8 << 30, MemoryAvailable: 6 << 30, DiskTotal: 100 << 30, DiskFree: 90 << 30, Builds: p.m.builds.Load()}), nil
}

func (p pulse) ReadMemory(_ context.Context, req *connect.Request[nodev1.ReadMemoryRequest]) (*connect.Response[nodev1.ReadMemoryResponse], error) {
	if f := p.m.memory.Load(); f != nil {
		return (*f)(req.Msg)
	}
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this machine is too old to know the question"))
}

func (p pulse) SetVia(_ context.Context, req *connect.Request[nodev1.SetViaRequest]) (*connect.Response[nodev1.SetViaResponse], error) {
	if f := p.m.goOver.Load(); f != nil {
		return connect.NewResponse(&nodev1.SetViaResponse{}), (*f)(req.Msg)
	}
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this machine does not know the two ways"))
}

func (m *machine) wait(ctx context.Context) {
	m.calls.Add(1)
	if m.block != nil {
		select {
		case <-m.block:
		case <-ctx.Done():
		}
	}
}

func (m *machine) List(ctx context.Context, _ *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	m.wait(ctx)
	return connect.NewResponse(&containerv1.ListResponse{}), nil
}

func (m *machine) Stop(ctx context.Context, _ *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	m.wait(ctx)
	return connect.NewResponse(&containerv1.StopResponse{}), nil
}

// Exec floods its caller, as an image pull does.
func (m *machine) Exec(_ context.Context, s *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	m.calls.Add(1)
	for block := make([]byte, 256<<10); ; {
		if err := s.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: block}}); err != nil {
			return err
		}
	}
}

// joined makes a node that is connected and ready.
func (r *rig) joined(name string) (*machine, func()) {
	r.t.Helper()
	m := r.machine("boot-" + name)
	_, err := m.join(r.token(name, "").Token)
	must(r.t, err)
	cut, err := m.connect(0)
	must(r.t, err)
	eventually(r.t, name+" is ready", func() bool { n := r.node(name); return n.State == StateReady && n.Usage != nil })
	return m, cut
}

func (r *rig) containers(node string) containerv1connect.ContainerServiceClient {
	c := r.s.Conn(node, "gvisor")
	return containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
}

// refused checks that err is the server's refusal with that code and a fix.
func refused(t *testing.T, err error, code string) *nodev1.Refusal {
	t.Helper()
	ref, ok := link.RefusalOf(err)
	if !ok || ref.Code != code || ref.Fix == "" {
		t.Fatalf("want a refusal %q with a fix, got %v (%v)", code, ref, err)
	}
	return ref
}

// 1: used, expired, revoked and cut short each say which it was, and how to get a new one.
func TestJoinTokenRefusals(t *testing.T) {
	r := newRig(t)
	used := r.token("", "")
	_, err := r.machine("a").join(used.Token)
	must(t, err)
	_, err = r.machine("b").join(used.Token)
	if ref := refused(t, err, "token_used"); !strings.Contains(ref.Fix, "kild nodes add") {
		t.Fatal(ref.Fix)
	}
	revoked := r.token("", "")
	must(t, r.s.RevokeToken(r.ctx, revoked.ID))
	_, err = r.machine("b").join(revoked.Token)
	refused(t, err, "token_revoked")

	late := r.token("", "")
	r.advance(61 * time.Minute)
	_, err = r.machine("b").join(late.Token)
	refused(t, err, "token_expired")

	good := r.token("", "")
	for _, n := range []int{1, 40, 100} {
		if _, err := r.machine("b").join(good.Token[:len(good.Token)-n]); err == nil || !strings.Contains(err.Error(), "cut short") || !strings.Contains(err.Error(), "kild nodes add") {
			t.Fatalf("a token without its last %d characters: %v", n, err)
		}
	}
	// A right id with a wrong secret learns nothing about the token, used or not.
	for _, tok := range []string{good.Token, used.Token} {
		wrong := tok[:len(tok)-64] + strings.Repeat("0", 64)
		_, err = r.machine("b").join(wrong)
		refused(t, err, "token_unknown")
	}
	if l, err := r.s.Tokens(r.ctx); err != nil || len(l) != 1 || l[0].ID != good.ID || l[0].Token != "" {
		t.Fatalf("only the open token is listed, without its secret: %+v %v", l, err)
	}
	// The database holds the secret's hash only.
	rec, err := r.st.GetRecord(r.ctx, kindJoin, good.ID)
	must(t, err)
	if strings.Contains(string(rec.Data), good.Token[len(good.Token)-64:]) {
		t.Fatal("the secret is in the database")
	}
}

// 3: of many machines with one token exactly one gets in.
func TestJoinTokenSingleUseConcurrent(t *testing.T) {
	r := newRig(t)
	tok := r.token("", "")
	const n = 8
	errs := make(chan error, n)
	for i := range n {
		m := r.machine(strconv.Itoa(i))
		go func() { _, err := m.join(tok.Token); errs <- err }()
	}
	in := 0
	for range n {
		if err := <-errs; err == nil {
			in++
		} else {
			refused(t, err, "token_used")
		}
	}
	if in != 1 || len(r.s.ids()) != 1 {
		t.Fatalf("%d machines joined with one token, %d nodes", in, len(r.s.ids()))
	}
}

// 4: a lost answer is given again to the same key, and a machine that died
// before it saved anything takes its half-made place with a new token.
func TestJoinResumesHalfDone(t *testing.T) {
	r := newRig(t)
	tok := r.token("", "")
	m := r.machine("a")
	m.facts.Machine = strings.Repeat("a", 64)
	first, err := m.join(tok.Token)
	must(t, err)
	again, err := m.join(tok.Token) // same key, same token
	must(t, err)
	if again.NodeId != first.NodeId {
		t.Fatalf("asked again and became another node: %s, %s", first.NodeId, again.NodeId)
	}
	r.advance(2 * time.Hour)
	_, err = m.join(tok.Token)
	refused(t, err, "token_expired") // but not forever

	fresh := r.machine("b") // its disk lost the key
	fresh.facts.Machine = m.facts.Machine
	res, err := fresh.join(r.token("", "").Token)
	must(t, err)
	if res.NodeId != first.NodeId || len(r.s.ids()) != 1 {
		t.Fatalf("a half-joined machine left a second node: %s and %s", first.NodeId, res.NodeId)
	}
	// The certificate nobody saved is worth nothing now.
	_, err = m.connect(0)
	refused(t, err, "certificate_replaced")
	_, err = fresh.connect(0)
	must(t, err)
}

// 5: a machine that is a node already is told which, and --replace takes the
// place only with that node's own key or with a command an admin made for it.
func TestJoinTwiceSameMachine(t *testing.T) {
	r := newRig(t)
	hash := strings.Repeat("c", 64)
	m := r.machine("a")
	m.facts.Machine = hash
	_, err := m.join(r.token("berlin-1", "").Token)
	must(t, err)
	cut, err := m.connect(0)
	must(t, err)

	other := r.machine("b") // the same machine id, without the key
	other.facts.Machine = hash
	tok := r.token("", "")
	_, err = other.join(tok.Token)
	if ref := refused(t, err, "already_node"); !strings.Contains(ref.Message, "berlin-1") || !strings.Contains(ref.Fix, "--replace") || !strings.Contains(ref.Fix, "--separate") {
		t.Fatal(ref)
	}
	replace := func(j *nodev1.JoinRequest) { j.Replace = true }
	_, err = other.join(tok.Token, replace)
	refused(t, err, "replace_refused")

	key, csr, err := link.NewRequest() // with the old key in hand it keeps its place, and the token still works
	must(t, err)
	was := m.id.NodeID
	m.key, m.csr = key, csr
	_, err = m.join(tok.Token, replace) // but not while that node is connected: a copy of its disk has the key too
	if ref := refused(t, err, "replace_refused"); !strings.Contains(ref.Fix, "kild nodes add --replace berlin-1") {
		t.Fatal(ref.Fix)
	}
	cut()
	eventually(t, "disconnected", func() bool { return r.node("berlin-1").Stale })
	res, err := m.join(tok.Token, replace)
	must(t, err)
	if res.NodeId != was || res.Name != "berlin-1" {
		t.Fatalf("replaced as %s %s, was %s", res.NodeId, res.Name, was)
	}

	// An admin's command for that node needs no key; the old machine is out at once.
	lost, err := other.join(r.token("", "berlin-1").Token)
	must(t, err)
	if lost.NodeId != was {
		t.Fatal("another node")
	}
	_, err = m.connect(0)
	refused(t, err, "certificate_replaced")

	twin := r.machine("c")
	twin.facts.Machine = hash
	res, err = twin.join(r.token("", "").Token, func(j *nodev1.JoinRequest) { j.Separate = true })
	must(t, err)
	if res.NodeId == was {
		t.Fatal("--separate took the other machine's place")
	}
}

// 5, the server's own machine: it is the first node already.
func TestServerMachineCannotJoin(t *testing.T) {
	hash := strings.Repeat("d", 64)
	r := newRig(t, func(o *Options) { o.Machine = func(string) string { return hash } })
	m := r.machine("a")
	m.facts.Machine = hash
	_, err := m.join(r.token("", "").Token)
	refused(t, err, "already_node")
}

// 6: a cloned disk. The machine that was there first keeps running.
func TestDuplicateIdentity(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	clone := r.machine("boot-clone")
	clone.id, clone.root = m.id, m.root
	_, err := clone.connect(0)
	if ref := refused(t, err, "duplicate"); !strings.Contains(ref.Fix, "kild agent leave") {
		t.Fatal(ref.Fix)
	}
	n := r.node("berlin-1")
	if n.State != StateReady || len(n.Warnings) != 1 || !strings.Contains(n.Warnings[0], "both connect from 127.0.0.1") {
		t.Fatalf("state %s, warnings %q", n.State, n.Warnings)
	}
	if got := len(r.audits("node.duplicate")); got != 1 {
		t.Fatalf("%d audit entries", got)
	}
	// While the first machine restarts, the copy that was refused does not slip in.
	cut()
	eventually(t, "disconnected", func() bool { return r.node("berlin-1").Stale })
	_, err = clone.connect(0)
	refused(t, err, "duplicate")
	m.boot = "boot-after-restart"
	_, err = m.connect(0)
	must(t, err)
}

// 6, the other way round: a machine that lost power comes back while its old
// connection still looks open. It is the same machine and gets in.
func TestRebootedNodeReplacesSilentConnection(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	r.set("cluster.heartbeat.timeout", 60_000) // the old connection would count as live for a minute
	m.mute.Store(true)
	again := r.machine("boot-2")
	again.id, again.root = m.id, m.root
	_, err := again.connect(0)
	must(t, err)
	eventually(t, "ready again", func() bool { return again.beats.Load() > 0 && r.node("berlin-1").State == StateReady })
}

// 7: the error names both clocks and the command; five minutes are fine.
func TestClockSkewMessage(t *testing.T) {
	r := newRig(t)
	for _, off := range []time.Duration{-9 * time.Hour, 200 * time.Hour} {
		m := r.machine("a")
		m.clock = off
		_, err := m.join(r.token("", "").Token)
		var clock *link.ClockError
		if !errors.As(err, &clock) {
			t.Fatalf("clock %s off: %v", off, err)
		}
		if d := clock.Here.Sub(clock.Server) - off; d.Abs() > 5*time.Second {
			t.Fatalf("said %s", clock)
		}
		for _, w := range []string{clock.Here.UTC().Format("2006-01-02 15:04"), clock.Server.UTC().Format("2006-01-02 15:04"), "timedatectl set-ntp true"} {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("%q lacks %q", err, w)
			}
		}
	}
	if open, _ := r.s.Tokens(r.ctx); len(open) != 2 {
		t.Fatalf("a wrong clock cost a token: %d left", len(open))
	}
	m := r.machine("a")
	m.clock = -4 * time.Minute
	_, err := m.join(r.token("", "").Token)
	must(t, err)
}

// 8: off for longer than the certificate lives, it renews with the expired
// one, until the grace ends.
func TestRenewAfterLongOffline(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	cut()
	r.advance(20 * 24 * time.Hour)
	_, err := m.connect(0)
	refused(t, err, "certificate_expired")
	must(t, m.renew())
	cut, err = m.connect(0)
	must(t, err)
	cut()
	r.advance(38 * 24 * time.Hour)
	if ref := refused(t, m.renew(), "certificate_expired"); !strings.Contains(ref.Fix, "kild nodes add --replace berlin-1") {
		t.Fatal(ref.Fix)
	}
}

// A renewed certificate ends the older one once it was used, and not before: a
// crash between the two costs nothing.
func TestRenewKeepsOldUntilNewIsUsed(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	old := *m.id
	must(t, m.renew())
	cut()
	fresh := m.id
	m.id = &old
	eventually(t, "disconnected", func() bool { return r.node("berlin-1").Stale })
	cut, err := m.connect(0)
	must(t, err)
	cut()
	m.id = fresh
	_, err = m.connect(0)
	must(t, err)
	m.id = &old
	_, err = m.connect(1)
	refused(t, err, "certificate_replaced")
	refused(t, m.renew(), "certificate_replaced")
}

// An open connection does not outlive the certificate it was opened with.
func TestTunnelEndsWithCertificate(t *testing.T) {
	r := newRig(t)
	r.joined("berlin-1")
	r.advance(8 * 24 * time.Hour)
	eventually(t, "the connection closed", func() bool { return r.node("berlin-1").Stale })
}

// 9: a removed node is refused at once, with a certificate that is still valid,
// and its open connection ends.
func TestRemovedNodeRefused(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	r.work.put(m.id.NodeID, Work{Kind: "sandbox", Name: "a", Running: true})
	cmd := r.token("", "berlin-1") // a command to take its place, not used yet
	left, err := r.s.Remove(r.ctx, "berlin-1", "")
	must(t, err)
	if left != "" || !slices.Equal(r.work.gone, []string{m.id.NodeID}) || len(r.work.lost) != 0 {
		t.Fatalf("left %q, deleted %v, lost %v", left, r.work.gone, r.work.lost)
	}
	_, err = m.connect(0)
	refused(t, err, "removed")
	refused(t, m.renew(), "removed")
	if _, err := r.containers(m.id.NodeID).List(r.ctx, connect.NewRequest(&containerv1.ListRequest{})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a call to a removed node: %v", err)
	}
	_, err = r.machine("b").join(cmd.Token)
	refused(t, err, "token_revoked")
	eventually(t, "the port closes with the last node", func() bool { return !r.s.Listener(r.ctx).Open })
	if len(r.audits("node.remove")) != 1 {
		t.Fatal("not in the audit log")
	}
}

// When deleting the work fails, the node stays, closed for new work.
func TestRemoveStopsWhenWorkCannotBeDeleted(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	r.work.fail = errors.New("disk is read-only")
	if _, err := r.s.Remove(r.ctx, "berlin-1", ""); err == nil || !strings.Contains(err.Error(), "disk is read-only") || !strings.Contains(err.Error(), "Try again") {
		t.Fatal(err)
	}
	if n := r.node(m.id.NodeID); n.State != StateCordoned {
		t.Fatal(n.State)
	}
}

// 10: a call cut in the middle says "unknown outcome"; one that only reads is
// asked once more on another connection.
func TestTunnelDropMidCall(t *testing.T) {
	r := newRig(t)
	m, cut0 := r.joined("berlin-1")
	cut1, err := m.connect(1)
	must(t, err)
	defer cut1()
	m.block = make(chan struct{})
	cl := r.containers(m.id.NodeID)
	res := make(chan error, 1)
	go func() {
		_, err := cl.Stop(r.ctx, connect.NewRequest(&containerv1.StopRequest{}))
		res <- err
	}()
	eventually(t, "the call arrived", func() bool { return m.calls.Load() == 1 })
	cut0()
	err = <-res
	var unknown *Unknown
	if !errors.As(err, &unknown) || !strings.Contains(err.Error(), "berlin-1") || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("a cut call that changes something: %v", err)
	}
	if n := m.calls.Load(); n != 1 {
		t.Fatalf("it was sent %d times", n)
	}

	cut0, err = m.connect(0)
	must(t, err)
	go func() {
		_, err := cl.List(r.ctx, connect.NewRequest(&containerv1.ListRequest{}))
		res <- err
	}()
	eventually(t, "the read arrived", func() bool { return m.calls.Load() == 2 })
	cut0()
	eventually(t, "the read was repeated", func() bool { return m.calls.Load() == 3 })
	close(m.block)
	must(t, <-res)
}

// 12: the cable is pulled. Nothing says goodbye; the silence is noticed in time.
func TestHalfOpenDetected(t *testing.T) {
	r := newRig(t)
	r.set("cluster.heartbeat.timeout", 1000)
	hole := newProxy(t, r.addrOnce())
	m := r.machine("a")
	m.addr = hole.addr
	_, err := m.join(r.token("berlin-1", "").Token)
	must(t, err)
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "ready", func() bool { return r.node("berlin-1").State == StateReady })
	hole.dead.Store(true)
	start := time.Now()
	eventually(t, "unreachable", func() bool { return r.node("berlin-1").State == StateUnreachable })
	if d := time.Since(start); d > 10*time.Second { // the timeout is 1 s; the rest is a slow machine
		t.Fatalf("noticed after %s", d)
	}
	n := r.node("berlin-1")
	if !strings.HasPrefix(n.Detail, "Unreachable since ") || !strings.Contains(n.Detail, "keeps running") {
		t.Fatal(n.Detail)
	}
	_, err = r.containers(n.ID).List(r.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	var away *Unreachable
	if !errors.As(err, &away) || !strings.Contains(err.Error(), "node berlin-1 has been unreachable since ") || !strings.Contains(err.Error(), "journalctl -u kild-agent") {
		t.Fatal(err)
	}
	eventually(t, "the admins were told", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Contains(r.notes, "Node berlin-1 is unreachable")
	})
}

// addrOnce opens the listener before anybody has a token, for a proxy in front of it.
func (r *rig) addrOnce() string {
	r.t.Helper()
	r.token("", "")
	return r.addr()
}

// proxy passes TCP on until it is dead; then both sides hear nothing, as when a cable is pulled.
type proxy struct {
	addr string
	dead atomic.Bool
}

func newProxy(t *testing.T, to string) *proxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	p := &proxy{addr: ln.Addr().String()}
	pipe := func(dst, src net.Conn) {
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if err != nil {
				if !p.dead.Load() {
					_ = dst.Close()
				}
				return
			}
			if !p.dead.Load() {
				_, _ = dst.Write(b[:n])
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", to)
			if err != nil {
				_ = c.Close()
				continue
			}
			t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
			go pipe(s, c)
			go pipe(c, s)
		}
	}()
	return p
}

// 13: a stream nobody reads fast enough does not hold up short calls.
func TestBulkStreamDoesNotBlockControl(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	_, err := m.connect(1)
	must(t, err)
	if a, b := r.s.pick(m.id.NodeID, false, nil), r.s.pick(m.id.NodeID, true, nil); a.index != 0 || b.index != 1 {
		t.Fatalf("short calls on connection %d, streams on %d", a.index, b.index)
	}
	cl := r.containers(m.id.NodeID)
	st := cl.Exec(r.ctx)
	must(t, st.Send(&containerv1.ExecRequest{}))
	stopped := make(chan struct{})
	defer close(stopped)
	go func() { // a slow reader: the connection's window stays full
		for {
			if _, err := st.Receive(); err != nil {
				return
			}
			select {
			case <-stopped:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	eventually(t, "the stream runs", func() bool { return m.calls.Load() == 1 })
	for range 20 {
		ctx, cancel := context.WithTimeout(r.ctx, time.Second)
		_, err := cl.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
		cancel()
		must(t, err)
	}
	before := m.beats.Load()
	eventually(t, "heartbeats go on", func() bool { return m.beats.Load() > before+3 })
	if n := r.node("berlin-1"); n.State != StateReady {
		t.Fatal(n.State)
	}
}

// 15: idle work moves at once; work in use is waited for, then asked about.
func TestDrainWaitsThenAsks(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	id := m.id.NodeID
	r.work.put(id, Work{Kind: "sandbox", Name: "idle", Running: true}, Work{Kind: "sandbox", Name: "busy", Running: true, InUse: true})
	must(t, r.s.StartDrain(r.ctx, "berlin-1", false))
	n := r.node(id)
	if n.State != StateDraining || !n.Cordoned || n.Usable || n.Drain.Asks || n.Work[0].Running || !n.Work[1].Running {
		t.Fatalf("%+v %+v", n, n.Drain)
	}
	if err := r.s.MayWake(id); err == nil {
		t.Fatal("something may start on a node that is being emptied")
	}
	r.advance(time.Hour) // cluster.drain.timeout
	if n := r.node(id); !n.Drain.Asks || n.Drain.Done || !n.Work[1].Running {
		t.Fatalf("it has to ask, not stop work by itself: %+v", n.Drain)
	}
	must(t, r.s.StartDrain(r.ctx, "berlin-1", true))
	eventually(t, "drained", func() bool { return r.node(id).State == StateDrained })
	// A drained node stays closed until someone opens it.
	if n := r.node(id); !n.Cordoned || n.Usable {
		t.Fatalf("%+v", n)
	}
	must(t, r.s.Cordon(r.ctx, "berlin-1", false))
	if n := r.node(id); n.State != StateReady || n.Drain != nil {
		t.Fatalf("%+v", n)
	}
	// Cancelling goes back to what it was: closed stays closed.
	must(t, r.s.Cordon(r.ctx, "berlin-1", true))
	r.work.put(id, Work{Name: "busy", Running: true, InUse: true})
	must(t, r.s.StartDrain(r.ctx, "berlin-1", false))
	must(t, r.s.CancelDrain(r.ctx, "berlin-1"))
	if n := r.node(id); n.State != StateCordoned {
		t.Fatal(n.State)
	}
}

// 16: nobody can stop what runs on an unreachable node, and nobody says so.
func TestRemoveUnreachable(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	r.work.put(m.id.NodeID, Work{Kind: "sandbox", Name: "a", Running: true}, Work{Kind: "sandbox", Name: "b", State: "paused"})
	cut()
	eventually(t, "unreachable", func() bool { return r.node("berlin-1").State == StateUnreachable })
	if err := r.s.StartDrain(r.ctx, "berlin-1", false); err == nil {
		t.Fatal("drained a node nobody can reach")
	}
	left, err := r.s.Remove(r.ctx, "berlin-1", "")
	must(t, err)
	if !strings.Contains(left, "1 of its sandboxes and services may still run") || !strings.Contains(left, "sudo kild agent leave") || strings.Contains(left, "deleted") {
		t.Fatal(left)
	}
	if !slices.Equal(r.work.lost, []string{m.id.NodeID}) || len(r.work.gone) != 0 {
		t.Fatalf("lost %v, deleted %v", r.work.lost, r.work.gone)
	}
	_, err = m.connect(0) // it comes back later
	if ref := refused(t, err, "removed"); !strings.Contains(ref.Fix, "kild agent leave") {
		t.Fatal(ref.Fix)
	}
}

// 19: the same version or one minor older works.
func TestVersionSkew(t *testing.T) {
	for _, c := range []struct {
		server, node string
		ok           bool
	}{
		{"1.4.0", "1.4.0", true}, {"1.4.2", "1.4.0", true}, {"1.4.0", "1.3.9", true}, {"1.4.0", "1.2.9", false}, {"1.4.0", "1.4.1", false},
		{"1.4.0", "1.5.0", false}, {"2.0.0", "1.9.0", false}, {"1.4.0", "1.4.0-beta.1", true}, {"dev", "1.4.0", true}, {"1.4.0", "dev", true},
	} {
		ok, why := Skew(c.server, c.node)
		if ok != c.ok || ok == (why != "") {
			t.Errorf("server %s, node %s: %v %q", c.server, c.node, ok, why)
		}
	}
	r := newRig(t)
	m := r.machine("a")
	m.facts.Version = "1.2.0"
	_, err := m.join(r.token("berlin-1", "").Token)
	must(t, err)
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "needs update", func() bool { return r.node("berlin-1").State == StateNeedsUpdate })
	if _, err := r.s.Usable("berlin-1"); err == nil || !strings.Contains(err.Error(), "kild nodes update") {
		t.Fatalf("new work on an old node: %v", err)
	}
	if len(r.s.Ready()) != 0 {
		t.Fatal("offered for new work")
	}
}

// 20, the server's half: a taken port names the program and another port.
func TestListenAndDialErrors(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = taken.Close() }()
	r := newRig(t, func(o *Options) {
		o.PortOwner = func(p string) string {
			if p != strconv.Itoa(taken.Addr().(*net.TCPAddr).Port) {
				return ""
			}
			return "nginx (pid 812)"
		}
	})
	r.set("cluster.listen.default", taken.Addr().String())
	_, err = r.s.CreateToken(r.ctx, NewToken{})
	var p *Problem
	if !errors.As(err, &p) || !strings.Contains(p.Detail, "nginx (pid 812)") || !strings.Contains(p.Detail, "kild config set cluster.listen :7443") {
		t.Fatal(err)
	}
	if l, _ := r.s.Tokens(r.ctx); len(l) != 0 {
		t.Fatal("a command that cannot work was kept")
	}

	// The node's half: refused and timed out are different problems.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := free.Addr().String()
	_ = free.Close()
	_, err = (&link.Dialer{RootHash: "x", Timeout: 5 * time.Second}).Dial(r.ctx, []string{addr})
	_, port, _ := net.SplitHostPort(addr)
	if err == nil || !strings.Contains(err.Error(), "refused the connection") || !strings.Contains(err.Error(), port) {
		t.Fatal(err)
	}
	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts and says nothing, as a firewall that drops
	must(t, err)
	defer func() { _ = silent.Close() }()
	_, err = (&link.Dialer{RootHash: "x", Timeout: 500 * time.Millisecond}).Dial(r.ctx, []string{silent.Addr().String()})
	_, port, _ = net.SplitHostPort(silent.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "did not answer") || !strings.Contains(err.Error(), "ufw allow "+port+"/tcp") {
		t.Fatal(err)
	}
}

// 21: behind a tunnel or proxy that nobody named, neither way works, and the page
// says what each needs.
func TestAdvertiseBehindTunnel(t *testing.T) {
	r := newRig(t, func(o *Options) {
		o.Proxied = func(context.Context) bool { return true }
		o.Host = func(context.Context) string { return "kild.example.com" }
	})
	r.set("cluster.advertise", "")
	if l := r.s.Listener(r.ctx); !strings.Contains(l.Warning, "tunnel or proxy, which does not carry TCP") || !strings.Contains(l.Ways[1].Problem, "kild config set server.public_url https://") {
		t.Fatalf("%+v", l)
	}
	r.set("cluster.advertise", "100.64.0.7, [2001:db8::7]:9000, bad host")
	l := r.s.Listener(r.ctx)
	if l.Warning != "" || !slices.Equal(l.Servers, []string{"100.64.0.7:" + r.s.port(), "[2001:db8::7]:9000"}) {
		t.Fatalf("%+v", l)
	}
	r.set("cluster.advertise", "localhost")
	if w := r.s.Listener(r.ctx).Warning; !strings.Contains(w, "Give it an address that other machines reach directly: kild config set cluster.advertise ") {
		t.Fatal(w)
	}
}

// 22: one listener takes both families.
func TestClusterDualStack(t *testing.T) {
	r := newRig(t)
	r.set("cluster.listen.default", ":0")
	tok := r.token("", "")
	four, six := r.machine("a"), r.machine("b")
	four.addr, six.addr = "127.0.0.1:"+r.s.port(), "[::1]:"+r.s.port()
	_, err := four.join(tok.Token)
	must(t, err)
	if c, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		t.Skip("no IPv6 on this machine")
	} else {
		_ = c.Close()
	}
	_, err = six.join(r.token("", "").Token)
	must(t, err)
	if n := r.node(six.id.NodeID); n.Address != "::1" {
		t.Fatal(n.Address)
	}
}

// 23: it joins, shows what is missing with the fix, and gets no work.
func TestJoinWithMissingRequirements(t *testing.T) {
	var ok atomic.Bool
	r := newRig(t, func(o *Options) {
		o.Inspect = func(context.Context, string, bool) ([]Check, error) {
			return []Check{{Step: "containerd", Name: "containerd", OK: ok.Load(), Detail: "not found\x1b[2J", Fix: "containerd is not installed", Command: "sudo apt-get install -y containerd"}}, nil
		}
	})
	m := r.machine("a")
	_, err := m.join(r.token("berlin-1", "").Token)
	must(t, err)
	if n := r.node("berlin-1"); n.State != StateJoining || n.Steps[1].State != "done" || n.Steps[2].State != "running" {
		t.Fatalf("%s %+v", n.State, n.Steps)
	}
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "checked", func() bool { return r.node("berlin-1").CheckedAt != nil })
	n := r.node("berlin-1")
	if n.State != StateNotReady || n.Usable || n.Steps[3].State != "failed" || n.Checks[0].Command == "" || strings.Contains(n.Checks[0].Detail, "\x1b") {
		t.Fatalf("%s %+v %+v", n.State, n.Steps, n.Checks)
	}
	if _, err := r.s.Usable("berlin-1"); err == nil {
		t.Fatal("it took work")
	}
	ok.Store(true)
	n, err = r.s.Check(r.ctx, "berlin-1") // Check again
	must(t, err)
	eventually(t, "ready", func() bool { return r.node("berlin-1").State == StateReady })
	for _, s := range r.node("berlin-1").Steps {
		if s.State != "done" {
			t.Fatalf("%+v", n.Steps)
		}
	}
}

// A component that was slow after a reboot, or that somebody repaired there, does
// not need another click. A node that lacks nothing is left alone.
func TestCheckRepeatsUntilReady(t *testing.T) {
	var runs atomic.Int32
	r := newRig(t, func(o *Options) {
		o.Inspect = func(context.Context, string, bool) ([]Check, error) {
			switch n := runs.Add(1); n {
			case 1:
				return nil, errors.New("the component is still starting")
			default:
				return []Check{{Step: "sandboxes", Name: "A sandbox starts", OK: n > 2}}, nil
			}
		}
	})
	r.set("cluster.check.retry", 20)
	r.joined("berlin-1")
	eventually(t, "ready by itself", func() bool { return r.node("berlin-1").State == StateReady })
	time.Sleep(100 * time.Millisecond)
	if n := runs.Load(); n != 3 {
		t.Fatalf("checked %d times", n)
	}
}

// TestFirstSetupOncePerMachine: a node's first setup does not run again, also not
// after a restart, so what people change there stays. One that did not finish
// does, and a machine that takes the node's place gets its own.
func TestFirstSetupOncePerMachine(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	runs := 0
	setup := func(done bool, err error) error {
		return r.s.FirstSetup(r.ctx, m.id.NodeID, func() (bool, error) { runs++; return done, err })
	}
	if err := setup(false, errors.New("no answer")); err == nil {
		t.Fatal("why it failed got lost")
	}
	must(t, setup(false, nil)) // not possible yet
	must(t, setup(true, nil))
	must(t, setup(true, nil))
	cut()
	r.close()
	r.open()
	must(t, setup(true, nil))
	if runs != 3 {
		t.Fatalf("ran %d times, want 3: failed, not yet, done", runs)
	}
	_, err := r.machine("b").join(r.token("", "berlin-1").Token)
	must(t, err)
	must(t, setup(true, nil))
	if runs != 4 {
		t.Fatalf("ran %d times: not for the machine that took its place", runs)
	}
	if err := r.s.FirstSetup(r.ctx, "nd_gone", func() (bool, error) { return true, nil }); !errors.Is(err, errNoNode) {
		t.Fatalf("a node that was removed: %v", err)
	}
}

// 24: the authority outlives a rotated master key and a restored database, so
// nodes reconnect without joining again.
func TestAuthoritySurvivesRotationAndRestore(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	cut()
	_, err := secrets.Rotate(r.ctx, r.dir, r.keys, func(ctx context.Context, fn func(secrets.KeyStore) error) error {
		return r.st.Tx(ctx, func(tx store.Tx) error { return fn(tx) })
	}, time.Now())
	must(t, err)
	r.close()
	// Another machine: the database and the new master key are all it has.
	master, _, _, err := secrets.LoadMasterKey(r.dir, func(string) string { return "" })
	must(t, err)
	r.keys, err = secrets.New(master)
	must(t, err)
	r.open()
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "ready", func() bool { return r.node("berlin-1").State == StateReady })
}

// 27: a new name changes nothing else, and names cannot be mistaken for ids.
func TestRenameKeepsIds(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	r.joined("paris-1")
	must(t, r.s.Rename(r.ctx, "berlin-1", "berlin-2"))
	if n := r.node("berlin-2"); n.ID != m.id.NodeID || n.State != StateReady || r.s.Name(n.ID) != "berlin-2" {
		t.Fatalf("%+v", n)
	}
	for _, bad := range []string{"paris-1", "server", "nd_x", "", "Berlin", "a b", "-a", strings.Repeat("a", 41)} {
		if err := r.s.Rename(r.ctx, "berlin-2", bad); err == nil {
			t.Errorf("renamed to %q", bad)
		}
	}
}

// 28: refused joins from one address are counted, blocked and written down.
func TestJoinRateLimit(t *testing.T) {
	r := newRig(t)
	r.set("cluster.join.max_attempts", 3)
	good := r.token("", "").Token
	wrong := good[:len(good)-64] + strings.Repeat("0", 64)
	for range 3 {
		_, err := r.machine("a").join(wrong)
		refused(t, err, "token_unknown")
	}
	_, err := r.machine("a").join(good) // even the right token has to wait now
	ref := refused(t, err, "too_many_attempts")
	if ref.RetryAfterMs <= 0 || ref.RetryAfterMs > time.Hour.Milliseconds() {
		t.Fatal(ref.RetryAfterMs)
	}
	a := r.audits("node.join.refused")
	if len(a) != 3 || !strings.Contains(string(a[0].Meta), "127.0.0.1") {
		t.Fatalf("%d audit entries: %+v", len(a), a)
	}
	r.advance(21 * time.Minute)
	good = r.token("", "").Token
	_, err = r.machine("a").join(good)
	must(t, err)
}

// IPv6 addresses inside one /64 are one machine.
func TestJoinLimitCountsSubnets(t *testing.T) {
	key := func(s string) any { c := caller{}; must(t, c.addr.UnmarshalText([]byte(s))); return c.key() }
	if key("2001:db8::1") != key("2001:db8::ffff:1") || key("2001:db8::1") == key("2001:db8:0:1::1") || key("::ffff:203.0.113.7") != key("203.0.113.7") {
		t.Fatal("wrong key")
	}
}

// No port is open before the first node, and none stays open without a reason.
func TestListenerOpensOnlyForNodes(t *testing.T) {
	r := newRig(t)
	if l := r.s.Listener(r.ctx); l.Open || r.s.Exists() {
		t.Fatalf("%+v", l)
	}
	tok := r.token("", "")
	if !r.s.Listener(r.ctx).Open {
		t.Fatal("closed with an open command")
	}
	must(t, r.s.RevokeToken(r.ctx, tok.ID))
	eventually(t, "closed again", func() bool { return !r.s.Listener(r.ctx).Open })
	must(t, r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "cluster.listen", "127.0.0.1:0", ""))
	eventually(t, "cluster.listen opens it", func() bool { return r.s.Listener(r.ctx).Open })
}

// A node cannot be the server, another node, or anything a certificate request asks for.
func TestCertificateNamesOnlyTheNode(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	c, err := m.id.TLS()
	must(t, err)
	if _, err := link.VerifyServer([]*x509.Certificate{c.Leaf, r.s.authority.root}, m.root, r.now()); err == nil {
		t.Fatal("a node's certificate passes for the server's")
	}
	if len(c.Leaf.URIs) != 1 || c.Leaf.URIs[0].String() != "kild://node/"+m.id.NodeID || len(c.Leaf.DNSNames) != 0 || c.Leaf.IsCA {
		t.Fatalf("%v %v", c.Leaf.URIs, c.Leaf.DNSNames)
	}
	// The server's own certificate, or one of another Kild's authority, is no node's.
	srv, err := r.s.authority.serverCertificate(r.now(), time.Hour)
	must(t, err)
	other, err := createAuthority(r.ctx, newRig(t).st, r.now(), time.Hour)
	must(t, err)
	req, err := readRequest(m.csr)
	must(t, err)
	der, _, err := other.issueNode(m.id.NodeID, req, nil, r.now(), time.Hour)
	must(t, err)
	forged := *m.id
	forged.Certificate = der
	fc, err := forged.TLS()
	must(t, err)
	for _, chain := range [][]*x509.Certificate{nil, {srv.Leaf}, {fc.Leaf}, {r.s.authority.root}} {
		if id, _, _, err := r.s.authority.identify(chain, r.now()); err == nil {
			t.Fatalf("taken for node %s", id)
		}
	}
	m.id = &forged
	_, err = m.connect(1)
	refused(t, err, "certificate_invalid")
	m.id = nil // no certificate at all
	_, err = m.connect(1)
	refused(t, err, "certificate_invalid")
}

// What a node says about itself is shown to people: no control characters, no
// endless strings, no numbers that break the page.
func TestNodeWordsAreCleaned(t *testing.T) {
	f := FactsOf(&nodev1.NodeFacts{Hostname: "a\x1b[31mb\u202e" + strings.Repeat("x", 500), Version: "1.4.0\n2", Arch: "../../etc", Machine: "short", Addresses: []string{"203.0.113.7", "<b>", "2001:db8::1"}})
	if strings.ContainsAny(f.Hostname+f.Version, "\x1b\n\u202e") || len(f.Hostname) > 64 || f.Arch != "" || f.Machine != "" || !slices.Equal(f.Addresses, []string{"203.0.113.7", "2001:db8::1"}) {
		t.Fatalf("%+v", f)
	}
	u := UsageOf(&nodev1.HeartbeatResponse{CpuCores: -1, MemoryTotal: 5, MemoryAvailable: 9})
	if u.CPUCores != 0 || u.MemoryAvailable != 5 {
		t.Fatalf("%+v", u)
	}
}

// Strangers reach nothing but the three calls.
func TestStrangersReachNothing(t *testing.T) {
	r := newRig(t)
	r.joined("berlin-1")
	m := r.machine("x")
	m.root = r.root()
	for _, path := range []string{"/", "/v1/nodes", "/components/gvisor/", "/kild.agent.v1.AgentService/GetInfo", "/kild.node.v1.NodeAgentService/Heartbeat"} {
		c, _, err := m.dial()
		must(t, err)
		res, err := (&http.Client{Transport: link.Single(c)}).Get("http://x" + path)
		must(t, err)
		_ = res.Body.Close()
		_ = c.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s answered %s", path, res.Status)
		}
	}
}

func (r *rig) root() string { return link.Hash(r.s.authority.root.Raw) }

// Two nodes update after each other, and a development server never starts one.
func TestUpdateOneNodeAtATime(t *testing.T) {
	r := newRig(t)
	r.joined("berlin-1")
	r.joined("paris-1")
	r.s.mu.Lock()
	for _, m := range r.s.members {
		if m.rec.Name == "berlin-1" {
			m.updating = r.now()
		}
	}
	r.s.mu.Unlock()
	if err := r.s.Update(r.ctx, "paris-1"); err == nil || !strings.Contains(err.Error(), "berlin-1") {
		t.Fatal(err)
	}
	// A restart with another version: the running server reads it from its connections.
	r.close()
	r.o.Version = "dev"
	r.open()
	if err := r.s.Update(r.ctx, "paris-1"); err == nil || !strings.Contains(err.Error(), "development build") {
		t.Fatal(err)
	}
}
