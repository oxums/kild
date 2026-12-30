package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/tailscale"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// The real agent against the real server, over TLS on loopback. What only a
// machine that lies can show is in core/nodes.

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

type server struct {
	t    *testing.T
	ctx  context.Context
	dir  string
	keys *secrets.Keyring
	cfg  *config.Resolver
	s    *nodes.Service
	stop func()

	public atomic.Pointer[string]        // the dashboard's address, for machines that use HTTP (remote_https_test.go)
	ready  func(*nodes.Service)          // called before the start
	live   atomic.Pointer[nodes.Service] // s, for the proxy in front

	tailscale func(context.Context) (*tailscale.Status, *tailscale.Prefs, error) // the server's own; nil: it has none
}

func newServer(t *testing.T, change ...func(*server)) *server {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	v := &server{t: t, ctx: ctx, dir: t.TempDir()}
	for _, f := range change {
		f(v)
	}
	master, _, _, err := secrets.LoadMasterKey(v.dir, func(string) string { return "" })
	ok(t, err)
	v.keys, err = secrets.New(master)
	ok(t, err)
	free, err := net.Listen("tcp", "127.0.0.1:0") // a fixed port, so a restarted server is found again
	ok(t, err)
	addr := free.Addr().String()
	ok(t, free.Close())
	v.start(map[string]any{"cluster.listen": addr, "cluster.advertise": "127.0.0.1", "cluster.heartbeat.interval": 100, "cluster.heartbeat.timeout": 1000, "cluster.join.refusal_delay": 0, "cluster.call.timeout": 2000, "cluster.reconnect.max_backoff": 200})
	t.Cleanup(func() { v.stop() })
	return v
}

func (v *server) set(key string, val any) {
	v.t.Helper()
	ok(v.t, v.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, val, ""))
}

func (v *server) start(settings map[string]any) {
	v.t.Helper()
	st, err := sqlite.Open(v.ctx, sqlite.Options{Path: filepath.Join(v.dir, "k.db"), Secrets: v.keys})
	ok(v.t, err)
	v.cfg = config.NewResolver(st.ConfigStore(), nil)
	for k, val := range settings {
		v.set(k, val)
	}
	var down atomic.Bool
	public := func(context.Context) string {
		if p := v.public.Load(); p != nil && !down.Load() {
			return *p
		}
		return ""
	}
	v.s = nodes.New(nodes.Options{Store: st, Config: v.cfg, Logger: slog.New(slog.DiscardHandler), Version: "1.4.0", Host: func(context.Context) string { return "127.0.0.1" }, Public: public, Tailscale: v.tailscale})
	if v.ready != nil {
		v.ready(v.s)
	}
	ctx, cancel := context.WithCancel(v.ctx)
	ok(v.t, v.s.Start(ctx))
	v.live.Store(v.s)
	eventually(v.t, "the server listens", func() bool { return v.s.Listener(v.ctx).Open })
	v.stop = sync.OnceFunc(func() {
		s := v.s
		down.Store(true)
		cancel()
		eventually(v.t, "the server stopped", func() bool {
			ms, _ := s.Machines()
			return !s.Listener(v.ctx).Open && !slices.ContainsFunc(ms, func(m nodes.Machine) bool { return m.Connected })
		})
		_ = st.Close()
	})
}

func (v *server) token() (string, []string) {
	v.t.Helper()
	tok, err := v.s.CreateToken(v.ctx, nodes.NewToken{})
	ok(v.t, err)
	return tok.Token, tok.Servers
}

// box is a machine with a running agent.
type box struct {
	cfg  *config.Resolver
	dir  string
	r    *remote
	log  *lockedBuffer
	api  *fakeAPI
	left atomic.Int32 // how often it took back what a server set up
	dirs string       // where containerd reads its logins
	// how often it dropped its router because the server removed this machine
	removed atomic.Int32
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// fakeAPI is the agent's own API behind the connection.
type fakeAPI struct {
	agentv1connect.UnimplementedAgentServiceHandler
	calls   atomic.Int32
	auth    atomic.Value
	release chan struct{} // GetInfo waits for it when set
}

func (f *fakeAPI) GetInfo(ctx context.Context, r *connect.Request[agentv1.GetInfoRequest]) (*connect.Response[agentv1.GetInfoResponse], error) {
	f.auth.Store(r.Header().Get("Authorization"))
	f.calls.Add(1)
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return connect.NewResponse(&agentv1.GetInfoResponse{Version: "1.4.0"}), nil
}

func newBox(t *testing.T) *box {
	t.Helper()
	b := &box{dir: t.TempDir(), dirs: t.TempDir(), log: &lockedBuffer{}, api: &fakeAPI{}}
	b.cfg = config.NewResolver(nil, map[string]any{"agent.state.dir": b.dir, "agent.require_root": false, "cluster.identity.poll": 100, "cluster.reconnect.max_backoff": 200, "cluster.https.ask_interval": 200})
	return b
}

// run starts the agent; the returned function stops it, as a restart does.
func (b *box) run(t *testing.T) func() {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(agentv1connect.NewAgentServiceHandler(b.api))
	b.r = newRemote(b.cfg, &Agent{log: slog.New(slog.NewTextHandler(b.log, nil))}, mux)
	b.r.leave = func(context.Context) bool { b.left.Add(1); return true }
	b.r.removed = func(context.Context) { b.removed.Add(1) }
	b.r.certs = func(context.Context) []string { return []string{b.dirs} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r := b.r
	go func() { defer close(done); r.run(ctx) }()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return stop
}

func (b *box) state() string { return b.r.link().GetState() }

// join makes a connected node, which uses what the server prefers.
func (v *server) join() (*box, *link.Identity, func()) {
	v.t.Helper()
	tok, servers := v.token()
	return v.joinBy(tok, servers)
}

func (v *server) joinBy(tok string, servers []string) (*box, *link.Identity, func()) {
	v.t.Helper()
	b := newBox(v.t)
	stop := b.run(v.t)
	id, err := Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: servers, Separate: true}) // test machines share one machine id
	ok(v.t, err)
	eventually(v.t, "connected", func() bool { return b.state() == "connected" })
	eventually(v.t, "ready", func() bool { return v.node(id.NodeID).State == nodes.StateReady })
	return b, id, stop
}

func (v *server) node(id string) *nodes.Node {
	v.t.Helper()
	n, err := v.s.Get(v.ctx, id)
	ok(v.t, err)
	return n
}

func (v *server) info(id string) error {
	_, err := Over(v.s.Client(id)).Agent.GetInfo(v.ctx, connect.NewRequest(&agentv1.GetInfoRequest{}))
	return err
}

// 2: whoever sits between the machine and the server never sees the secret, not
// even when it shows the server's real root certificate.
func TestJoinPinsRootBeforeSecret(t *testing.T) {
	v := newServer(t)
	tok, servers := v.token()
	parsed, err := link.ParseToken(tok)
	ok(t, err)
	d := &link.Dialer{RootHash: parsed.RootHash, Timeout: 5 * time.Second}
	c, err := d.Dial(v.ctx, servers)
	ok(t, err)
	_ = c.Close()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ok(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: link.ServerName}, DNSNames: []string{link.ServerName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	ok(t, err)
	for name, chain := range map[string][][]byte{"its own authority": {der}, "the real root behind its own certificate": {der, d.Root()}} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			ok(t, err)
			defer func() { _ = ln.Close() }()
			heard := make(chan string, 4)
			go func() {
				for {
					raw, err := ln.Accept()
					if err != nil {
						return
					}
					c := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{{Certificate: chain, PrivateKey: key}}, MinVersion: tls.VersionTLS13})
					_ = c.SetDeadline(time.Now().Add(5 * time.Second))
					b, _ := io.ReadAll(c)
					heard <- string(b)
					_ = c.Close()
				}
			}()
			b := newBox(t)
			_, err = Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: []string{ln.Addr().String()}})
			if err == nil || !strings.Contains(err.Error(), "Nothing secret was sent") && !strings.Contains(err.Error(), "not as Kild's node address") {
				t.Fatalf("joined through a stranger: %v", err)
			}
			if s := <-heard; s != "" {
				t.Fatalf("the stranger heard %d bytes: %q", len(s), s)
			}
			if id, _ := Identity(b.cfg); id != nil {
				t.Fatal("it saved an identity")
			}
		})
	}
	b := newBox(t) // and the token still works for the real one
	_, err = Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: servers})
	ok(t, err)
}

// The whole way: join, call, and what is on the disk.
func TestJoinConnectsAndServes(t *testing.T) {
	v := newServer(t)
	b, id, _ := v.join()
	ok(t, v.info(id.NodeID))
	if a := b.api.auth.Load(); a != "" {
		t.Fatalf("the server sent a token to a node: %q", a)
	}
	path := link.IdentityPath(b.dir)
	raw, err := os.ReadFile(path)
	ok(t, err)
	if fi, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi.Mode(), err)
	}
	if strings.Contains(string(raw), "kjn1_") {
		t.Fatal("the token is on the disk")
	}
	tok, servers := v.token()
	if _, err := Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: servers}); err == nil || !strings.Contains(err.Error(), "already node "+id.Name) || !strings.Contains(err.Error(), "--replace") {
		t.Fatal(err)
	}
	if _, err := Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: servers, Replace: true}); err == nil || !strings.Contains(err.Error(), "copy of its disk") {
		t.Fatalf("an ordinary command took a connected node's place: %v", err)
	}
	its, err := v.s.CreateToken(v.ctx, nodes.NewToken{Replace: id.NodeID})
	ok(t, err)
	again, err := Join(v.ctx, b.cfg, JoinOptions{Token: its.Token, Servers: servers, Replace: true})
	ok(t, err)
	if again.NodeID != id.NodeID {
		t.Fatal("--replace made another node")
	}
	eventually(t, "connected with the new certificate", func() bool { return v.node(id.NodeID).State == nodes.StateReady && v.info(id.NodeID) == nil })
	ok(t, Forget(b.cfg))
	eventually(t, "the agent let go", func() bool { return b.r.link() == nil && v.node(id.NodeID).Stale })
}

// 11: the server restarts; the agent comes back by itself and its workloads never notice.
func TestServerRestartKeepsWorkloads(t *testing.T) {
	v := newServer(t)
	b, id, _ := v.join()
	boot := b.r.boot
	v.stop()
	eventually(t, "the agent noticed", func() bool { return b.state() == "connecting" })
	before := b.api.calls.Load()
	v.start(nil)
	if n := v.node(id.NodeID); n.State == nodes.StateUnreachable {
		t.Fatal("a restarted server calls its nodes unreachable before they had time to come back")
	}
	eventually(t, "ready again", func() bool { return v.node(id.NodeID).State == nodes.StateReady })
	if b.r.boot != boot || b.api.calls.Load() != before {
		t.Fatal("the restart touched the machine")
	}
	ok(t, v.info(id.NodeID))
}

// 17: a removed node's machine comes back later. Its agent is told once, says
// so, stops asking, and leaves everything on the machine alone.
func TestRemovedNodeAgentBehaviour(t *testing.T) {
	v := newServer(t)
	b, id, stop := v.join()
	stop()
	eventually(t, "unreachable", func() bool { return v.node(id.NodeID).State == nodes.StateUnreachable })
	left, err := v.s.Remove(v.ctx, id.NodeID, "")
	ok(t, err)
	if !strings.Contains(left, "sudo kild agent leave") {
		t.Fatal(left)
	}
	v.set("cluster.listen", v.s.Listener(v.ctx).Address) // stays open without nodes
	calls := b.api.calls.Load()
	b.run(t)
	eventually(t, "refused", func() bool { return b.state() == "refused" })
	if d := b.r.link().Detail; !strings.Contains(d, "removed") || !strings.Contains(d, "kild agent leave") {
		t.Fatal(d)
	}
	said := func() int { return strings.Count(b.log.String(), "the agent stops asking") }
	eventually(t, "it says so", func() bool { return said() > 0 })
	time.Sleep(time.Second) // five times the longest backoff
	if n := said(); n != 1 || b.state() != "refused" {
		t.Fatalf("it asked again: said it %d times, state %s", n, b.state())
	}
	if b.api.calls.Load() != calls {
		t.Fatal("something was called on the machine")
	}
	if i, err := Identity(b.cfg); err != nil || i == nil {
		t.Fatalf("the identity is for kild agent leave to delete: %v", err)
	}
	if b.removed.Load() == 0 {
		t.Fatal("its router and the certificates stay")
	}
}

// A renewal opens the next connection before it ends the last, so running calls
// finish; the machine's address book changes without a new connection at all.
func TestRenewalAndAddressChangeKeepCalls(t *testing.T) {
	v := newServer(t)
	b, id, _ := v.join()
	b.api.release = make(chan struct{})
	res := make(chan error, 1)
	go func() { res <- v.info(id.NodeID) }()
	eventually(t, "the call runs", func() bool { return b.api.calls.Load() == 1 })

	old := b.r.identity()
	ok(t, b.r.renew(v.ctx))
	if saved, err := Identity(b.cfg); err != nil || bytes.Equal(saved.Certificate, old.Certificate) || bytes.Equal(saved.Key, old.Key) {
		t.Fatalf("renewed without a new key and certificate: %v", err)
	}
	// The server knows the newer certificate once a connection was opened with it.
	eventually(t, "the old certificate is refused", func() bool {
		c, err := old.TLS()
		ok(t, err)
		d := &link.Dialer{RootHash: link.Hash(old.Root), Cert: c, Timeout: 5 * time.Second}
		conn, err := d.Dial(v.ctx, old.Servers)
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		_, _, err = link.OpenTunnel(v.ctx, conn, helloOf(b), 5*time.Second)
		ref, _ := link.RefusalOf(err)
		return ref.GetCode() == "certificate_replaced"
	})

	_, port, _ := net.SplitHostPort(old.Servers[0])
	v.set("cluster.advertise", "localhost:"+port)
	eventually(t, "the address is saved", func() bool { i, _ := Identity(b.cfg); return i != nil && i.Servers[0] == "localhost:"+port })
	time.Sleep(500 * time.Millisecond) // the agent has looked at its file again
	select {
	case err := <-res:
		t.Fatalf("the call was cut: %v", err)
	default:
	}
	close(b.api.release)
	ok(t, <-res)
}

// The answer to a join gets lost after the token was spent: the command still works.
func TestJoinSurvivesLostAnswer(t *testing.T) {
	v := newServer(t)
	tok, servers := v.token()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	ok(t, err)
	defer func() { _ = ln.Close() }()
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", servers[0])
			if err != nil {
				_ = c.Close()
				return
			}
			first := conns.Add(1) == 1
			go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
			go func() {
				if first {
					waitForNode(v) // the server has answered: drop it
					_ = c.Close()
					return
				}
				_, _ = io.Copy(c, s)
				_ = c.Close()
			}()
			if first { // the handshake and the clock have to get through
				go passUntilNode(v, c, s)
			}
		}
	}()
	b := newBox(t)
	id, err := Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: []string{ln.Addr().String()}, Separate: true})
	ok(t, err)
	l, err := v.s.List(v.ctx)
	ok(t, err)
	if len(l) != 1 || l[0].ID != id.NodeID || conns.Load() != 2 {
		t.Fatalf("%d nodes after %d connections", len(l), conns.Load())
	}
}

func waitForNode(v *server) {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && !v.s.Exists(); time.Sleep(time.Millisecond) {
	}
}

// passUntilNode copies the server's bytes until the node exists, so the join's answer is cut off.
func passUntilNode(v *server, to, from net.Conn) {
	b := make([]byte, 32<<10)
	for {
		n, err := from.Read(b)
		if v.s.Exists() || err != nil {
			return
		}
		_, _ = to.Write(b[:n])
	}
}

// 7 and 20 on the machine: a wrong clock and a wrong address explain themselves.
func TestJoinExplainsItself(t *testing.T) {
	v := newServer(t)
	tok, _ := v.token()
	b := newBox(t)
	web, err := net.Listen("tcp", "127.0.0.1:0") // the dashboard's port, or a proxy: HTTP without TLS
	ok(t, err)
	defer func() { _ = web.Close() }()
	go func() { _ = http.Serve(web, http.NotFoundHandler()) }() //nolint:gosec // a test
	_, err = Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: []string{web.Addr().String()}})
	if err == nil || !strings.Contains(err.Error(), "not as Kild's node address") || !strings.Contains(err.Error(), "https://kild.example.com") {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "a b", "x;id", "$(id)", "a\nb", "-x"} {
		var de *link.DialError
		if _, err := Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: []string{bad}}); !errors.As(err, &de) || de.Kind != "address" {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	root := newBox(t)
	root.cfg = config.NewResolver(nil, map[string]any{"agent.state.dir": root.dir})
	if os.Getuid() != 0 {
		if _, err := Join(v.ctx, root.cfg, JoinOptions{Token: tok}); err == nil || !strings.Contains(err.Error(), "sudo") {
			t.Fatal(err)
		}
	}
}

// After a restart the agent knows whether the update that caused it held.
func TestUpdateOutcome(t *testing.T) {
	file := filepath.Join(t.TempDir(), "update.json")
	was := Version
	t.Cleanup(func() { Version = was })
	if s := updateOutcome(file); s != "" {
		t.Fatal(s)
	}
	ok(t, os.WriteFile(file, []byte(`{"version":"1.5.0"}`), 0o600))
	Version = "1.4.0"
	if s := updateOutcome(file); !strings.Contains(s, "1.5.0 did not stay up") || !strings.Contains(s, "1.4.0 is back") {
		t.Fatal(s)
	}
	Version = "1.5.0"
	if s := updateOutcome(file); s != "" {
		t.Fatal(s)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("asked again after every restart")
	}
}

func helloOf(b *box) *nodev1.TunnelHello {
	return &nodev1.TunnelHello{BootId: b.r.boot, Index: 5, Facts: facts(""), TimeMs: time.Now().UnixMilli()}
}

// kild agent leave deletes the key while a renewal or an address change is on
// its way: neither writes it back.
func TestDeletedIdentityStaysDeleted(t *testing.T) {
	v := newServer(t)
	b := newBox(t)
	b.cfg = config.NewResolver(nil, map[string]any{"agent.state.dir": b.dir, "agent.require_root": false, "cluster.identity.poll": 60_000}) // the agent has not noticed yet
	tok, servers := v.token()
	_, err := Join(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: servers, Separate: true})
	ok(t, err)
	b.run(t)
	eventually(t, "connected", func() bool { return b.r.link().GetState() == "connected" })
	ok(t, Forget(b.cfg))
	if err := b.r.renew(v.ctx); err == nil || !strings.Contains(err.Error(), "left") {
		t.Fatalf("renewed after leaving: %v", err)
	}
	if err := b.r.adopt("", []string{"203.0.113.1:7443"}); err == nil {
		t.Error("an address was saved after leaving")
	}
	if id, err := Identity(b.cfg); err != nil || id != nil {
		t.Fatalf("the key is back: %v", err)
	}
}

// The server may ask for fewer connections and later for more again.
func TestConnectionCountFollowsServer(t *testing.T) {
	v := newServer(t)
	b, _, _ := v.join()
	up := func() int { b.r.mu.Lock(); defer b.r.mu.Unlock(); return b.r.up }
	for _, n := range []int{2, 1, 3} {
		v.set("cluster.tunnel.connections", n)
		v.stop()
		eventually(t, "the agent noticed", func() bool { return up() == 0 })
		v.start(nil)
		eventually(t, fmt.Sprintf("%d connections", n), func() bool { return up() == n })
	}
}

// A copy of this machine's disk shows up while it is connected: the server asks
// for a new certificate, the agent gets one by itself, and the copy is out.
func TestCopyMakesAgentRenew(t *testing.T) {
	v := newServer(t)
	b, id, _ := v.join()
	copied := b.r.identity()
	try := func() string {
		c, err := copied.TLS()
		ok(t, err)
		d := &link.Dialer{RootHash: link.Hash(copied.Root), Cert: c, Timeout: 5 * time.Second}
		conn, err := d.Dial(v.ctx, copied.Servers)
		ok(t, err)
		defer func() { _ = conn.Close() }()
		_, _, err = link.OpenTunnel(v.ctx, conn, &nodev1.TunnelHello{BootId: "the copy", Facts: facts(""), TimeMs: time.Now().UnixMilli()}, 5*time.Second)
		ref, _ := link.RefusalOf(err)
		return ref.GetCode()
	}
	if got := try(); got != "duplicate" {
		t.Fatalf("a copy got %q", got)
	}
	eventually(t, "the copied certificate is dead", func() bool { return try() == "certificate_replaced" })
	var saved *link.Identity
	eventually(t, "the new identity can be read", func() bool { // Windows refuses while it is being replaced
		var err error
		saved, err = Identity(b.cfg)
		return err == nil
	})
	if bytes.Equal(saved.Certificate, copied.Certificate) || v.node(id.NodeID).State != nodes.StateReady {
		t.Fatalf("the machine itself: %s", v.node(id.NodeID).State)
	}
	ok(t, v.info(id.NodeID))
}
