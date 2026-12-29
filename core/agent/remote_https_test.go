package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	fakecontainer "github.com/lu2000luk/kild/plugins/container/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// The same agent and server where only a reverse proxy leads to the server, as
// behind Cloudflare Tunnel (D425 to D428).

// front is a proxy before v, which speaks http outside so that nobody has to
// trust a certificate; what core/nodes/link does with https is tested there.
func (v *server) front(t *testing.T) *nodetest.Front {
	return nodetest.NewFront(t, false, func(w http.ResponseWriter, r *http.Request, from netip.Addr) (int, string, string) {
		s := v.live.Load()
		if s == nil {
			return http.StatusBadGateway, "", ""
		}
		if p := s.ServeHTTPS(w, r, from); p != nil {
			return p.Status, p.Code, p.Detail
		}
		return 0, "", ""
	})
}

// behindProxy is a server without a port.
func behindProxy(t *testing.T, change ...func(*server)) (*server, *nodetest.Front) {
	t.Helper()
	var f *nodetest.Front
	v := newServer(t, append([]func(*server){func(v *server) {
		f = v.front(t)
		v.public.Store(&f.URL)
	}}, change...)...)
	v.set("cluster.listen", link.ListenOff)
	v.set("cluster.advertise", "")
	return v, f
}

// It joins, serves calls, renews and shows how it is connected.
func TestAgentThroughHTTPS(t *testing.T) {
	v, f := behindProxy(t)
	b, id, _ := v.join()
	ok(t, v.info(id.NodeID))
	if s := b.r.link(); s.Server != f.URL || s.State != "connected" {
		t.Fatalf("it says %+v", s)
	}
	if n := v.node(id.NodeID); n.Via != link.ViaHTTP || n.Address != "198.51.100.7" {
		t.Fatalf("%+v", n)
	}
	ok(t, b.r.renew(v.ctx))
	ok(t, v.info(id.NodeID))
	if saved, err := Identity(b.cfg); err != nil || saved.Way() != link.ViaHTTP || len(saved.Servers) != 1 || saved.Servers[0] != f.URL {
		t.Fatalf("%+v %v", saved, err)
	}
}

// kild agent join --check: it finds the server or says what is in the way, and
// neither spends the token nor changes this machine.
func TestCheckBeforeJoin(t *testing.T) {
	v, f := behindProxy(t)
	b := newBox(t)
	tok, servers := v.token()
	o := JoinOptions{Token: tok, Servers: servers}
	if via, err := Reach(v.ctx, b.cfg, o, nil); err != nil || via != link.ViaHTTP {
		t.Fatal(via, err)
	}
	login := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://auth.example.com/", http.StatusFound)
	})
	f.Answer.Store(&login)
	if _, err := Reach(v.ctx, b.cfg, o, nil); err == nil || !strings.Contains(err.Error(), "asks for a login at auth.example.com") {
		t.Fatal(err)
	}
	f.Answer.Store(nil)
	other := newServer(t)
	_, elsewhere := other.token()
	if _, err := Reach(v.ctx, b.cfg, JoinOptions{Token: tok, Servers: elsewhere}, nil); err == nil || !strings.Contains(err.Error(), "not the server the command came from") {
		t.Fatal(err)
	}
	if id, err := Identity(b.cfg); id != nil || err != nil {
		t.Fatalf("%+v %v", id, err)
	}
	_, err := Join(v.ctx, b.cfg, o)
	ok(t, err)
}

// A machine that gets out through a company's proxy only. The agent, a service, does
// not see the shell that joined it, and still uses the proxy that was named there, and
// so does what it starts: the components that pull images, the updater.
func TestProxyOfTheJoinIsKept(t *testing.T) {
	joined := [2]string{"http://user:secret@proxy.example:3128", "10.0.0.0/8"} // loopback, where this test runs, never goes through one
	setenv := func(p [2]string) { t.Setenv("HTTPS_PROXY", p[0]); t.Setenv("NO_PROXY", p[1]) }
	setenv(joined)
	v := newServer(t)
	b, _, _ := v.join()
	ok(t, b.r.renew(v.ctx))
	saved, err := Identity(b.cfg)
	ok(t, err)
	if strings.Contains(b.log.String(), "secret") {
		t.Error("the proxy's password is in the log")
	}

	h := component.New(component.Options{Logger: slog.New(slog.DiscardHandler), StateDir: t.TempDir()})
	h.Register(component.Definition{ID: "c/container", Mode: component.ModeInProc, Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := fakecontainer.New(env)
		if err == nil {
			p.Info.ID = "c/container"
		}
		return p, err
	}})
	ok(t, h.Start(t.Context()))
	defer func() { _ = h.Close(context.Background()) }()
	snap, err := h.Create(t.Context(), component.CreateRequest{Component: "c/container", Name: "container"})
	ok(t, err)
	started := func() (at time.Time) {
		t.Helper()
		eventually(t, "the component runs", func() bool {
			s, err := h.Get(snap.ID)
			if err == nil && s.State == component.StateServing && s.StartedAt != nil {
				at = *s.StartedAt
			}
			return !at.IsZero()
		})
		return at
	}
	now := func() (p [2]string) { p[0], p[1] = link.ProxyFromEnvironment(); return p }
	last := started()
	use := func(what string, a *Agent, id *link.Identity, want [2]string, restarted bool) {
		t.Helper()
		a.useProxy(t.Context(), id)
		if now() != want {
			t.Errorf("%s: %q", what, now())
		}
		if at := started(); at.After(last) != restarted {
			t.Errorf("%s: the component started at %s, before that at %s", what, at, last)
		} else {
			last = at
		}
	}
	log := slog.New(slog.DiscardHandler)
	setenv([2]string{}) // the service
	a := &Agent{host: h, log: log}
	use("a node that has no proxy", a, &link.Identity{NoProxy: "x"}, [2]string{}, false)
	use("it joined through one", a, saved, joined, true)
	use("nothing changed", a, saved, joined, false)
	use("it left", a, nil, [2]string{}, true)

	own := [2]string{"http://other.example:3128", ""}
	setenv(own)
	use("the service names another", &Agent{host: h, log: log, env: own}, saved, own, false)
	setenv([2]string{"", "192.168.0.0/16"})
	use("the service says who needs none", &Agent{host: h, log: log, env: now()}, saved, [2]string{joined[0], "192.168.0.0/16"}, true)
}

// The agent restarts. The login for the server's images leads to the port it opens
// now, as anybody on this machine may have the one from before.
func TestLoginFollowsThePullPort(t *testing.T) {
	v, _ := behindProxy(t)
	b, id, stop := v.join()
	_, err := (&nodeService{r: b.r}).SetRegistry(v.ctx, connect.NewRequest(&nodev1.SetRegistryRequest{Host: "10.0.0.1:5000", Username: id.NodeID, Password: "secret", OverLink: true}))
	ok(t, err)
	port := func() string { at, err := b.r.pulls.open(&b.r.own, b.r.log); ok(t, err); return at }
	ours, theirs := filepath.Join(b.dirs, "10.0.0.1_5000_", "hosts.toml"), filepath.Join(b.dirs, "docker.io", "hosts.toml")
	read := func(p string) string { s, err := os.ReadFile(p); ok(t, err); return string(s) }
	before, old, mirror := read(ours), port(), "server = \"http://127.0.0.1:5001\"\n"
	ok(t, os.MkdirAll(filepath.Dir(theirs), 0o755))
	ok(t, os.WriteFile(theirs, []byte(mirror), 0o644))
	stop()
	b.run(t)
	eventually(t, "connected again", func() bool { return b.state() == "connected" })
	if after := read(ours); port() == old || strings.Contains(after, old) || after != strings.ReplaceAll(before, old, port()) {
		t.Errorf("the port was %s and is %s now:\n%s", old, port(), after)
	}
	if read(theirs) != mirror {
		t.Error("somebody else's mirror was changed")
	}
}

// The proxy cuts every connection again and again, as Cloudflare does when its
// edge restarts. The node is never called unreachable, and calls work in between.
func TestProxyCutsEveryConnection(t *testing.T) {
	v, f := behindProxy(t)
	b, id, _ := v.join()
	boot := b.r.boot
	for i := range 8 {
		f.Cut()
		eventually(t, "a call works again", func() bool { return v.info(id.NodeID) == nil })
		if s := v.node(id.NodeID).State; s == nodes.StateUnreachable {
			t.Fatalf("called unreachable after cut %d", i+1)
		}
	}
	if b.r.boot != boot || v.node(id.NodeID).State != nodes.StateReady {
		t.Fatal(v.node(id.NodeID).State)
	}
}

// The server restarts; its proxy answers for it meanwhile.
func TestServerRestartThroughHTTPS(t *testing.T) {
	v, f := behindProxy(t)
	b, id, _ := v.join()
	bad := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	f.Answer.Store(&bad)
	v.stop()
	eventually(t, "it says why", func() bool {
		return b.state() == "connecting" && strings.Contains(b.r.link().Detail, "what stands in front cannot reach Kild (502 Bad Gateway)")
	})
	v.start(nil)
	f.Answer.Store(nil)
	eventually(t, "ready again", func() bool { return v.node(id.NodeID).State == nodes.StateReady })
	ok(t, v.info(id.NodeID))
}

// The dashboard moves to another name while the node is connected. It learned
// that one from the server, so the old one may go away.
func TestPublicAddressChanges(t *testing.T) {
	v, f := behindProxy(t)
	b, id, _ := v.join()
	next := v.front(t)
	v.public.Store(&next.URL)
	eventually(t, "the new address is saved", func() bool { i, _ := Identity(b.cfg); return i != nil && i.Servers[0] == next.URL })
	gone := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
	f.Answer.Store(&gone)
	f.Cut()
	eventually(t, "connected at the new one", func() bool { return b.r.link().Server == next.URL && v.info(id.NodeID) == nil })
}

// wire is a machine's WireGuard as both sides of a carrier see it.
func wire(t *testing.T) (*net.UDPConn, uint16) {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	ok(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c, c.LocalAddr().(*net.UDPAddr).AddrPort().Port()
}

// crosses sends from one to the other until one arrives: each may be lost, as UDP is.
func crosses(from, to *net.UDPConn, at netip.AddrPort, what string) bool {
	buf := make([]byte, 2000)
	if _, err := from.WriteToUDPAddrPort([]byte(what), at); err != nil {
		return false
	}
	_ = to.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	for {
		n, _, err := to.ReadFromUDPAddrPort(buf)
		if err != nil {
			return false
		}
		if string(buf[:n]) == what {
			return true
		}
	}
}

// WireGuard's packets cross both ways, and again after the proxy cut the
// connection and after the server restarted. Where the kernels send stays the same.
func TestPacketsThroughHTTPS(t *testing.T) {
	v, f := behindProxy(t)
	_, id, _ := v.join()
	server, own := wire(t)
	node, its := wire(t)
	var here, there netip.AddrPort
	both := func(what string) {
		t.Helper()
		eventually(t, what, func() bool {
			here, there = v.s.Carry(id.NodeID, own, its)
			return here.IsValid() && crosses(server, node, here, what+" >") && crosses(node, server, there, what+" <")
		})
	}
	both("packets cross")
	h, th := here, there
	f.Cut()
	both("they cross after a cut")
	if here != h || there != th {
		t.Errorf("the addresses changed from %s and %s to %s and %s", h, th, here, there)
	}
	v.stop()
	v.start(nil)
	both("they cross after a restart of the server")
	if there != th {
		t.Errorf("the node's side changed from %s to %s", th, there)
	}
	v.set("mesh.carry.enabled", false)
	if a, b := v.s.Carry(id.NodeID, own, its); a.IsValid() || b.IsValid() {
		t.Error("switched off, and still offered")
	}
}

// oldServer is a Kild from before D427: it takes nodes in, and knows no request
// but the ones of D350. asked counts what else a node wanted.
type oldServer struct {
	addr  string
	root  *x509.Certificate
	key   *ecdsa.PrivateKey
	up    atomic.Int32
	asked atomic.Int32
	https atomic.Bool // the agent said it understands https:// addresses
}

func newOldServer(t *testing.T) *oldServer {
	t.Helper()
	s := &oldServer{}
	cert := func(tpl *x509.Certificate, pub any) *x509.Certificate {
		tpl.NotBefore, tpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
		parent := s.root
		if parent == nil {
			parent = tpl
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, parent, pub, s.key)
		ok(t, err)
		c, err := x509.ParseCertificate(der)
		ok(t, err)
		return c
	}
	var err error
	s.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ok(t, err)
	s.root = cert(&x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "root"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, &s.key.PublicKey)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ok(t, err)
	leaf := cert(&x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: link.ServerName}, DNSNames: []string{link.ServerName}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, &leafKey.PublicKey)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /time", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /tunnel", func(w http.ResponseWriter, r *http.Request) {
		hello, err := link.ReadHello(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.https.Store(hello.Https)
		c, err := link.AcceptTunnel(w, &nodev1.TunnelWelcome{NodeName: "berlin-1", ServerVersion: "1.3.0", Connections: 2, HeartbeatTimeoutMs: 5000, MaxBackoffMs: 200, MaxStreams: 100, RenewAt: 0.5}, 5*time.Second)
		if err != nil {
			return
		}
		cc, err := link.NewClient(t.Context(), c, 5*time.Second)
		if err != nil {
			return
		}
		s.up.Add(1)
		t.Cleanup(func() { _ = cc.Close() })
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { s.asked.Add(1); http.NotFound(w, r) })
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequestClientCert, NextProtos: []string{"http/1.1"},
		Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw, s.root.Raw}, PrivateKey: leafKey}}})
	ok(t, err)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s.addr = ln.Addr().String()
	return s
}

// A new agent on an old server is connected as before. It asks once for what
// that one does not know, and leaves it alone until it is another version.
func TestNewAgentOldServer(t *testing.T) {
	s := newOldServer(t)
	b := newBox(t)
	key, csr, err := link.NewRequest()
	ok(t, err)
	req, err := x509.ParseCertificateRequest(csr)
	ok(t, err)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "nod_1"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, s.root, req.PublicKey, s.key)
	ok(t, err)
	id := &link.Identity{NodeID: "nod_1", Name: "berlin-1", Servers: []string{s.addr}, Root: s.root.Raw, Certificate: der, Key: key}
	ok(t, id.Save(link.IdentityPath(b.dir)))
	b.run(t)
	eventually(t, "both connections are up", func() bool { return s.up.Load() == 2 && b.state() == "connected" })
	eventually(t, "it asked for more", func() bool { return s.asked.Load() == 1 })
	time.Sleep(1500 * time.Millisecond) // six times the first wait
	if n := s.asked.Load(); n != 1 || s.up.Load() != 2 || b.state() != "connected" || !s.https.Load() {
		t.Fatalf("it asked %d times, %d connections, %s", n, s.up.Load(), b.state())
	}
}

// containerd on the node pulls through the node's own connection to the server
// while the network between nodes has no UDP. Nobody but Kild's registry is there.
func TestPullsOverLink(t *testing.T) {
	v, _ := behindProxy(t, func(v *server) {
		v.ready = func(s *nodes.Service) {
			s.Handle("/v2/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, pass, _ := r.BasicAuth()
				w.Header().Set("Docker-Content-Digest", "sha256:1")
				_, _ = fmt.Fprintf(w, "%s %s?%s by %s as %s:%s range %s", r.Method, r.URL.Path, r.URL.RawQuery, nodes.NodeOf(r.Context()), user, pass, r.Header.Get("Range"))
			}))
		}
	})
	b, id, _ := v.join()
	n := &nodeService{r: b.r}
	set := func(over bool) string {
		t.Helper()
		_, err := n.SetRegistry(v.ctx, connect.NewRequest(&nodev1.SetRegistryRequest{Host: "10.0.0.1:5000", Username: id.NodeID, Password: "secret", OverLink: over}))
		ok(t, err)
		text, err := os.ReadFile(filepath.Join(b.dirs, "10.0.0.1_5000_", "hosts.toml"))
		ok(t, err)
		_, at, _ := strings.Cut(string(text), "server = \"")
		at, _, _ = strings.Cut(at, "\"")
		return at
	}
	if at := set(false); at != "http://10.0.0.1:5000" {
		t.Fatal(at)
	}
	at := set(true)
	if !strings.HasPrefix(at, "http://127.0.0.1:") || set(true) != at {
		t.Fatal(at)
	}
	ask := func(method, path string) (int, string, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(v.ctx, method, at+path, nil)
		ok(t, err)
		req.SetBasicAuth(id.NodeID, "secret")
		req.Header.Set("Range", "bytes=5-")
		res, err := http.DefaultClient.Do(req)
		ok(t, err)
		defer func() { _ = res.Body.Close() }()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body), res.Header
	}
	if code, body, h := ask("GET", "/v2/shop/api/blobs/sha256:1?ns=x"); code != 200 || h.Get("Docker-Content-Digest") != "sha256:1" ||
		body != "GET /v2/shop/api/blobs/sha256:1?ns=x by "+id.NodeID+" as "+id.NodeID+":secret range bytes=5-" {
		t.Fatal(code, body)
	}
	for _, x := range [][2]string{{"GET", "/"}, {"GET", "/tunnel"}, {"GET", "/kild.node.v1.NodeService/Renew"}, {"POST", "/v2/shop/api/blobs/uploads/"}, {"GET", "/v2/../tunnel"}} {
		if code, body, _ := ask(x[0], x[1]); code != http.StatusNotFound {
			t.Errorf("%s %s: %d %s", x[0], x[1], code, body)
		}
	}
}

// A large image goes to the node while the server asks for signs of life. None of
// them waits for it, and nothing piles up in memory on either side. Real sizes
// between two machines: scripts/two-nodes.sh.
func TestBigPullBesideHeartbeat(t *testing.T) {
	size := int64(256 << 20) // the race detector makes a gigabyte take minutes on a small machine
	if testing.Short() {
		size = 64 << 20
	}
	v, _ := behindProxy(t, func(v *server) {
		v.ready = func(s *nodes.Service) {
			s.Handle("/v2/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				block := make([]byte, 1<<20)
				for sent := int64(0); sent < size; sent += int64(len(block)) {
					if _, err := w.Write(block); err != nil {
						return
					}
				}
			}))
		}
	})
	b, id, _ := v.join()
	v.set("cluster.heartbeat.timeout", 5000) // a busy test machine may stand still for one second
	pulled := make(chan error, 1)
	start := time.Now()
	go func() {
		req, _ := http.NewRequestWithContext(v.ctx, http.MethodGet, "http://x/v2/big", nil)
		res, err := b.r.own.RoundTrip(req)
		if err == nil {
			var n int64
			if n, err = io.Copy(io.Discard, res.Body); err == nil && n != size {
				err = fmt.Errorf("%d bytes of %d", n, size)
			}
		}
		pulled <- err
	}()
	var slowest time.Duration
	var most uint64
	calls := 0
	for done := false; !done; calls++ {
		at := time.Now()
		ok(t, v.info(id.NodeID))
		slowest = max(slowest, time.Since(at))
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		most = max(most, mem.HeapInuse)
		select {
		case err := <-pulled:
			ok(t, err)
			done = true
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Logf("%d MiB in %s beside %d calls, the slowest %s, at most %d MiB in memory", size>>20, time.Since(start).Round(time.Millisecond), calls, slowest.Round(time.Millisecond), most>>20)
	if slowest > get(v.cfg, link.SetHeartbeatTimeout) || v.node(id.NodeID).State != nodes.StateReady {
		t.Errorf("a call took %s", slowest)
	}
	if most > 128<<20 {
		t.Errorf("%d MiB in memory", most>>20)
	}
}
