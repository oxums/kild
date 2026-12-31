package nodes

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// The way in through the dashboard's address (D425 to D428), over real TLS in
// real WebSockets through a proxy that does what the test says.

// tunnelled is a rig whose server opens no port: only what comes through the proxy gets in.
func tunnelled(t *testing.T, change ...func(*Options)) (*rig, *nodetest.Front) {
	t.Helper()
	var r *rig
	f := nodetest.NewFront(t, true, func(w http.ResponseWriter, q *http.Request, from netip.Addr) (int, string, string) {
		if p := r.s.ServeHTTPS(w, q, from); p != nil {
			return p.Status, p.Code, p.Detail
		}
		return 0, "", ""
	})
	r = newRig(t, append([]func(*Options){func(o *Options) {
		o.Public = func(context.Context) string { return f.URL }
		o.Proxied = func(context.Context) bool { return true }
		o.Outer = f.Trust
	}}, change...)...)
	r.outer = f.Trust
	r.set("cluster.listen", link.ListenOff)
	r.set("cluster.advertise", "")
	return r, f
}

// through makes a machine that knows only the proxy's address.
func (r *rig) through(boot string, f *nodetest.Front) *machine {
	m := r.machine(boot)
	m.addr = f.URL
	return m
}

func (r *rig) joinedThrough(name string, f *nodetest.Front) (*machine, func()) {
	r.t.Helper()
	m := r.through("boot-"+name, f)
	_, err := m.join(r.token(name, "").Token)
	must(r.t, err)
	cut, err := m.connect(0)
	must(r.t, err)
	eventually(r.t, name+" is ready", func() bool { n := r.node(name); return n.State == StateReady && n.Usage != nil })
	return m, cut
}

// No port is open, and a node does all it does otherwise.
func TestNodeThroughHTTPS(t *testing.T) {
	r, f := tunnelled(t)
	tok := r.token("berlin-1", "")
	if l := r.s.Listener(r.ctx); !l.Open || l.Error != "" || l.Warning != "" || !slices.Equal(l.Servers, []string{f.URL}) || !slices.Equal(tok.Servers, l.Servers) {
		t.Fatalf("%+v, and the command dials %v", l, tok.Servers)
	}
	r.s.mu.Lock()
	open := len(r.s.lis) > 0
	r.s.mu.Unlock()
	if open {
		t.Fatal("a port is open although cluster.listen is off")
	}
	m := r.through("a", f)
	_, err := m.join(tok.Token)
	must(t, err)
	must(t, m.renew())
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "ready", func() bool { n := r.node("berlin-1"); return n.State == StateReady && n.Usage != nil })
	if _, err := r.containers(m.id.NodeID).List(r.ctx, connect.NewRequest(&containerv1.ListRequest{})); err != nil {
		t.Fatal(err)
	}
	if n := r.node("berlin-1"); n.Via != link.ViaHTTP || n.Address != "198.51.100.7" {
		t.Fatalf("shown as %+v", n)
	}
}

// What a proxy says about an address is shown. It becomes no address anybody
// sends packets to and no DNS record: it could name any machine.
func TestForwardedAddressIsOnlyShown(t *testing.T) {
	r, f := tunnelled(t)
	from := "203.0.113.66"
	f.From.Store(&from)
	m, _ := r.joinedThrough("berlin-1", f)
	must(t, r.s.SetServing(r.ctx, "berlin-1", Serving{Public: ptr(true)}))
	if n := r.node("berlin-1"); n.Address != from {
		t.Fatalf("shown as %q", n.Address)
	}
	list, _ := r.s.Machines()
	if len(list) != 1 || list[0].Address != "" || slices.Contains(list[0].Addresses, from) {
		t.Errorf("others would send packets there: %+v", list)
	}
	places, _ := r.s.Places()
	if i := slices.IndexFunc(places, func(p Place) bool { return p.ID == m.id.NodeID }); i < 0 || len(places[i].Addresses) != 0 {
		t.Errorf("visitors would be sent there: %+v", places)
	}
	// A proxy on the server that names nobody: that address is its own, not the machine's.
	nobody := "127.0.0.1"
	f.From.Store(&nobody)
	_, err := m.connect(0)
	must(t, err)
	eventually(t, "no address is shown", func() bool { n := r.node("berlin-1"); return n.Via == link.ViaHTTP && n.Address == "" })
	// What an admin names counts.
	must(t, r.s.SetServing(r.ctx, "berlin-1", Serving{Addresses: &[]string{"203.0.113.7"}}))
	if list, _ := r.s.Machines(); !slices.Contains(list[0].Addresses, "203.0.113.7") {
		t.Errorf("the address an admin gave: %+v", list)
	}
}

func ptr[T any](v T) *T { return &v }

// A proxy that writes down what passes sees no secret, and one byte it changes
// ends the connection.
func TestProxyReadsAndChangesNothing(t *testing.T) {
	r, f := tunnelled(t)
	var mu sync.Mutex
	var seen bytes.Buffer
	watch := func(m nodetest.Message) [][]byte {
		mu.Lock()
		defer mu.Unlock()
		seen.Write(m.Data)
		return [][]byte{m.Data}
	}
	f.Change.Store(&watch)
	tok := r.token("berlin-1", "")
	m := r.through("a", f)
	m.facts.Hostname = "a-name-nobody-else-has"
	_, err := m.join(tok.Token)
	must(t, err)
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "ready", func() bool { return r.node("berlin-1").State == StateReady })
	parsed, err := link.ParseToken(tok.Token)
	must(t, err)
	mu.Lock()
	all := seen.String()
	mu.Unlock()
	for what, s := range map[string]string{"the token": parsed.Secret, "its id": parsed.ID, "the host name": m.facts.Hostname, "the node": m.id.NodeID, "the certificate": string(m.id.Certificate), "a call": "NodeAgentService"} {
		if strings.Contains(all, s) {
			t.Errorf("the proxy read %s", what)
		}
	}
	if len(all) < 2000 {
		t.Fatalf("only %d bytes passed: nothing was looked at", len(all))
	}

	// One bit, in whatever passes once the connection is open.
	var flips atomic.Int32
	for _, toKild := range []bool{true, false} {
		flips.Store(0)
		flip := func(m nodetest.Message) [][]byte {
			if m.ToKild == toKild && len(m.Data) > 30 && flips.Add(1) == 1 {
				m.Data[len(m.Data)/2] ^= 1
			}
			return [][]byte{m.Data}
		}
		before := m.listed(0)
		f.Change.Store(&flip)
		eventually(t, "the changed connection ends", func() bool { return flips.Load() > 0 && m.listed(0) != before })
		f.Change.Store(nil)
		_, err = m.connect(0)
		must(t, err)
	}

	// The same while a machine joins: no node comes of it, and the token is not spent.
	tok = r.token("paris-1", "")
	for _, nth := range []int{1, 2, 3} {
		flips.Store(0)
		others := f.Opened.Load() // berlin-1 goes on answering
		sent := map[int64]int{}   // by connection: the server looks at its own address beside the join
		flip := func(m nodetest.Message) [][]byte {
			mu.Lock()
			defer mu.Unlock()
			if m.Conn > others && m.ToKild {
				if sent[m.Conn]++; sent[m.Conn] == nth {
					m.Data[len(m.Data)-1] ^= 1
					flips.Add(1)
				}
			}
			return [][]byte{m.Data}
		}
		f.Change.Store(&flip)
		if _, err := r.through("b", f).join(tok.Token); err == nil || flips.Load() == 0 {
			t.Fatalf("joined although message %d was changed: %v", nth, err)
		}
	}
	f.Change.Store(nil)
	_, err = r.through("b", f).join(tok.Token)
	must(t, err)
}

// Frames sent twice, in another order, or once more on a connection of the
// proxy's own.
func TestReplayedAndReorderedFrames(t *testing.T) {
	r, f := tunnelled(t)
	m, _ := r.joinedThrough("berlin-1", f)
	var hold []byte
	var done atomic.Bool
	for name, change := range map[string]func(nodetest.Message) [][]byte{
		"twice": func(m nodetest.Message) [][]byte {
			if m.ToKild && !done.Swap(true) {
				return [][]byte{m.Data, m.Data}
			}
			return [][]byte{m.Data}
		},
		"in another order": func(m nodetest.Message) [][]byte {
			switch {
			case !m.ToKild || done.Load():
			case hold == nil:
				hold = bytes.Clone(m.Data)
				return nil
			default:
				done.Store(true)
				return [][]byte{m.Data, hold}
			}
			return [][]byte{m.Data}
		},
		"left out": func(m nodetest.Message) [][]byte {
			if m.ToKild && !done.Swap(true) {
				return nil
			}
			return [][]byte{m.Data}
		},
	} {
		done.Store(false)
		before := m.listed(0)
		f.Change.Store(&change)
		eventually(t, name+": the connection ends", func() bool { return done.Load() && m.listed(0) != before })
		f.Change.Store(nil)
		_, err := m.connect(0)
		must(t, err)
	}

	// A whole recorded join, played again: the keys of the inner connection are new each time.
	var mu sync.Mutex
	said := map[int64][][]byte{}
	old := f.Opened.Load()
	record := func(m nodetest.Message) [][]byte {
		if m.ToKild && m.Conn > old { // not what the first node says meanwhile
			mu.Lock()
			defer mu.Unlock()
			said[m.Conn] = append(said[m.Conn], bytes.Clone(m.Data))
		}
		return [][]byte{m.Data}
	}
	f.Change.Store(&record)
	_, err := r.through("b", f).join(r.token("paris-1", "").Token)
	must(t, err)
	f.Change.Store(nil)
	nodes := len(r.s.ids())
	mu.Lock()
	defer mu.Unlock()
	if len(said) == 0 {
		t.Fatal("nothing was recorded")
	}
	for _, conn := range said {
		ws, _, err := websocket.Dial(r.ctx, f.URL+link.Path, &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: f.Trust}}})
		must(t, err)
		for _, b := range conn {
			if ws.Write(r.ctx, websocket.MessageBinary, b) != nil {
				break
			}
		}
		for err == nil {
			_, _, err = ws.Read(r.ctx)
		}
	}
	if len(r.s.ids()) != nodes || r.ctx.Err() != nil {
		t.Fatal("a recorded join was taken")
	}
}

// Somebody in between answers instead of Kild, with a certificate of its own.
func TestProxyAnswersItself(t *testing.T) {
	r, _ := tunnelled(t)
	tok := r.token("berlin-1", "")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: link.ServerName}, DNSNames: []string{link.ServerName}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	must(t, err)
	for name, chain := range map[string][][]byte{"its own authority": {der}, "with Kild's real root beside it": {der, r.s.authority.root.Raw}} {
		heard := make(chan int64, 4)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			c, err := link.AcceptHTTPS(w, q, &net.TCPAddr{}, time.Second)
			if err != nil {
				return
			}
			in := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{{Certificate: chain, PrivateKey: key}}, MinVersion: tls.VersionTLS13})
			_ = in.SetDeadline(time.Now().Add(5 * time.Second))
			n, _ := io.Copy(io.Discard, in)
			heard <- n
		}))
		m := r.machine("a")
		m.addr, r.outer = srv.URL, srv.Client().Transport.(*http.Transport).TLSClientConfig
		_, err = m.join(tok.Token)
		var e *link.DialError
		if !errors.As(err, &e) || e.Kind != "pin" || !strings.Contains(err.Error(), "Nothing secret was sent") {
			t.Errorf("%s: %v", name, err)
		}
		if n := <-heard; n != 0 {
			t.Errorf("%s: it heard %d bytes", name, n)
		}
		srv.Close()
	}
}

// A stranger opens a thousand WebSockets. No more are held than the setting
// allows, and nodes get in all the same. One who reads nothing: core/nodes/link,
// TestConnectionNobodyReadsEnds.
func TestThousandStrangers(t *testing.T) {
	r, f := tunnelled(t)
	r.set("cluster.listen.max_pending", 16)
	m, _ := r.joinedThrough("berlin-1", f)
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: f.Trust}}
	var wg sync.WaitGroup
	var in atomic.Int32
	next := make(chan int)
	for range 16 {
		wg.Go(func() {
			for i := range next {
				from := fmt.Sprintf("198.51.100.%d", i%250)
				ws, _, err := websocket.Dial(r.ctx, f.URL+link.Path, &websocket.DialOptions{HTTPClient: hc, HTTPHeader: http.Header{"X-Forwarded-For": {from}}})
				if err == nil {
					in.Add(1)
					_ = ws.Write(r.ctx, websocket.MessageBinary, []byte("GET / HTTP/1.1\r\n\r\n"))
				} // left open
			}
		})
	}
	for i := range 1000 {
		next <- i
	}
	close(next)
	wg.Wait()
	if in.Load() < 900 {
		t.Fatalf("only %d of the thousand were opened", in.Load())
	}
	eventually(t, "they are closed again", func() bool { return f.Open() <= 2*16+4 }) // both ends of each
	fresh := r.through("b", f)
	_, err := fresh.join(r.token("paris-1", "").Token)
	must(t, err)
	_, err = fresh.connect(0)
	must(t, err)
	if n := r.node("berlin-1"); n.State != StateReady || m.listed(0) == nil {
		t.Fatalf("the node that was there is %s", n.State)
	}
	if n := len(r.audits("node.join.refused")); n != 0 {
		t.Errorf("%d entries in the audit log for noise", n)
	}
}

// Strangers behind the same proxy used up the attempts of its address. A good
// token still gets in, and a wrong one does not.
func TestSharedAddressKeepsNobodyOut(t *testing.T) {
	r, f := tunnelled(t)
	r.set("cluster.join.max_attempts", 2)
	for i, from := range []string{"10.0.0.2", "203.0.113.5"} { // the tunnel's own container, and a proxy on another machine
		f.From.Store(&from)
		good := r.token("", "").Token
		wrong := good[:len(good)-64] + strings.Repeat("0", 64)
		m := r.through("boot-"+from, f)
		for range 2 {
			_, err := m.join(wrong)
			refused(t, err, "token_unknown")
		}
		_, err := m.join(wrong)
		refused(t, err, "too_many_attempts")
		if n := len(r.audits("node.join.refused")); n != 2*(i+1) {
			t.Errorf("%s: %d entries in the audit log, want one for each that counted", from, n)
		}
		_, err = m.join(good)
		must(t, err)
	}
}

// Browsers send an Origin with every WebSocket. No page gets in, not even one of
// this Kild's own address.
func TestBrowserGetsNowhere(t *testing.T) {
	r, f := tunnelled(t)
	r.token("", "")
	for _, origin := range []string{"https://evil.example", "null", f.URL} {
		_, res, err := websocket.Dial(r.ctx, f.URL+link.Path, &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: f.Trust}}, HTTPHeader: http.Header{"Origin": {origin}}})
		if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("a page of %s: %v", origin, err)
		}
		var p struct{ Code string }
		if err := json.NewDecoder(res.Body).Decode(&p); err != nil || p.Code != link.CodeBrowser {
			t.Errorf("a page of %s: %q %v", origin, p.Code, err)
		}
	}
}

// Without a node or an open command the path is as shut as the port, and says so.
func TestPathIsClosedWithoutNodes(t *testing.T) {
	r, f := tunnelled(t)
	tok := r.token("", "")
	root := r.root()
	must(t, r.s.RevokeToken(r.ctx, tok.ID))
	try := func() string {
		m := r.through("a", f)
		m.root = root
		_, _, err := m.dial()
		var e *link.DialError
		if !errors.As(err, &e) {
			return ""
		}
		return e.Kind
	}
	if k := try(); k != "closed" {
		t.Fatalf("nobody is expected: %q", k)
	}
	r.token("", "")
	if k := try(); k != "" {
		t.Fatalf("an open command: %q", k)
	}
	r.set("cluster.https.enabled", false)
	if k := try(); k != "off" {
		t.Fatalf("switched off: %q", k)
	}
	if l := r.s.Listener(r.ctx); l.Open || !strings.Contains(l.Ways[1].Problem, "cluster.https.enabled true") || !strings.Contains(l.Ways[0].Problem, "cluster.listen :7443") {
		t.Errorf("neither the port nor the path is open: %+v", l)
	}
	r.set("cluster.https.enabled", true)
	r.advance(2 * time.Hour)
	if k := try(); k != "closed" {
		t.Fatalf("the command ran out: %q", k)
	}
}

// Removed while it is connected this way: everything of it ends at once, and
// what still knocks learns why.
func TestRemovedWhileThroughHTTPS(t *testing.T) {
	r, f := tunnelled(t)
	started := make(chan struct{}, 1)
	r.close()
	r.ready = func(s *Service) {
		s.Handle("/x/", http.HandlerFunc(func(_ http.ResponseWriter, q *http.Request) { started <- struct{}{}; <-q.Context().Done() }))
	}
	r.open()
	m, _ := r.joinedThrough("berlin-1", f)
	pc := m.packets(t)
	req := m.ask("/x/")
	<-started
	r.token("", "") // so that the path stays open
	_, err := r.s.Remove(r.ctx, "berlin-1", RemoveLeave)
	must(t, err)
	for what, c := range map[string]<-chan error{"its packets": pc, "its request": req} {
		select {
		case err := <-c:
			t.Logf("%s ended: %v", what, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s go on", what)
		}
	}
	if here, _ := r.s.Carry(m.id.NodeID, 1, 2); here.IsValid() {
		t.Error("its carrier stays")
	}
	_, err = m.connect(0)
	refused(t, err, "removed")
}

// packets opens the machine's connection for WireGuard's packets; the channel says when it ended.
func (m *machine) packets(t *testing.T) <-chan error {
	t.Helper()
	c, _, err := m.dial()
	must(t, err)
	carrier, err := link.NewCarrier(link.CarrierOptionsFrom(m.r.cfg, true))
	must(t, err)
	t.Cleanup(carrier.Close)
	p, err := link.OpenPackets(m.r.ctx, c, m.boot, carrier.Addr().Port(), 5*time.Second)
	must(t, err)
	over := make(chan error, 1)
	go func() { over <- carrier.Run(m.r.ctx, p, dur(m.r.cfg, link.SetHeartbeatTimeout)) }()
	eventually(t, "the server carries its packets", func() bool {
		here, there := m.r.s.Carry(m.id.NodeID, 1, 2)
		return here.IsValid() && there == carrier.Addr()
	})
	return over
}

// The certificate runs out in the middle: whatever was opened with it ends.
func TestCertificateEndsThroughHTTPS(t *testing.T) {
	r, f := tunnelled(t)
	started := make(chan struct{}, 1)
	r.close()
	r.ready = func(s *Service) {
		s.Handle("/x/", http.HandlerFunc(func(_ http.ResponseWriter, q *http.Request) { started <- struct{}{}; <-q.Context().Done() }))
	}
	r.open()
	m, _ := r.joinedThrough("berlin-1", f)
	r.advance(r.node("berlin-1").Certificate.Sub(r.now()) - 3*time.Second)
	pc, req := m.packets(t), m.ask("/x/")
	<-started
	r.advance(4 * time.Second)
	eventually(t, "its connection ends", func() bool { return r.node("berlin-1").Stale })
	for what, c := range map[string]<-chan error{"its packets": pc, "its request": req} {
		select {
		case err := <-c:
			t.Logf("%s ended: %v", what, err)
		case <-time.After(6 * time.Second):
			t.Fatalf("%s go on", what)
		}
	}
	_, err := m.connect(0)
	refused(t, err, "certificate_expired")
	must(t, m.renew())
	_, err = m.connect(0)
	must(t, err)
}

// ask makes one request of the machine's own; the channel gets how it ended.
func (m *machine) ask(path string) <-chan error {
	over := make(chan error, 1)
	go func() {
		_, err := m.get(path)
		over <- err
	}()
	return over
}

func (m *machine) get(path string) (string, error) {
	c, _, err := m.dial()
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	q, _ := http.NewRequestWithContext(m.r.ctx, http.MethodGet, "http://x"+path, nil)
	q.Header.Set(link.BootHeader, m.boot)
	res, err := (&http.Client{Transport: link.Single(c)}).Do(q)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.Status + " " + string(b), err
}

// What a node asks for itself is asked by that node, whatever it writes, and
// only by the run of its agent that is connected.
func TestRequestsOfItsOwn(t *testing.T) {
	r, f := tunnelled(t)
	r.close()
	r.ready = func(s *Service) {
		s.Handle("/x/", http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { _, _ = io.WriteString(w, "you are "+NodeOf(q.Context())) }))
	}
	r.open()
	m, cut := r.joinedThrough("berlin-1", f)
	if got, err := m.get("/x/"); err != nil || got != "200 OK you are "+m.id.NodeID {
		t.Fatal(got, err)
	}
	clone := r.through("boot-clone", f) // a copy of the disk has the certificate too
	clone.id, clone.root = m.id, m.root
	stranger := r.through("a", f)
	stranger.root = m.root
	for who, x := range map[string]*machine{"a copy": clone, "a stranger": stranger} {
		for _, path := range []string{"/x/", "/packets"} {
			if got, err := x.get(path); err != nil || !strings.HasPrefix(got, "40") || strings.Contains(got, "you are") {
				t.Errorf("%s at %s: %q %v", who, path, got, err)
			}
		}
	}
	cut()
	eventually(t, "disconnected", func() bool { return r.node("berlin-1").Stale })
	if got, err := m.get("/x/"); err != nil || !strings.HasPrefix(got, "200") { // between two connections it is still the same run
		t.Error(got, err)
	}
}

// One machine cannot take every connection of the server.
func TestRequestsAtOnce(t *testing.T) {
	r, f := tunnelled(t)
	r.set("cluster.tunnel.max_streams", 10)
	r.close()
	started, over := make(chan struct{}, 20), make(chan struct{})
	r.ready = func(s *Service) {
		s.Handle("/x/", http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { started <- struct{}{}; <-over }))
	}
	r.open()
	m, _ := r.joinedThrough("berlin-1", f)
	other, _ := r.joinedThrough("oslo-1", f)
	var open []<-chan error
	for range 10 {
		open = append(open, m.ask("/x/"))
		<-started
	}
	if got, err := m.get("/x/"); err != nil || !strings.HasPrefix(got, "429") || !strings.Contains(got, "10 requests open, the most it may (cluster.tunnel.max_streams)") {
		t.Errorf("one more: %q %v", got, err)
	}
	open = append(open, other.ask("/x/"))
	<-started // another machine is not held up by it
	close(over)
	for _, c := range open {
		must(t, <-c)
	}
	if got, err := m.get("/x/"); err != nil || !strings.HasPrefix(got, "200") {
		t.Errorf("once they are over: %q %v", got, err)
	}
}

// A machine that stops reading what it asked for holds the server up for as long
// as a silent node may, and no longer. It learns that the connection ended, not
// that somebody damaged the data.
func TestStuckRequestEnds(t *testing.T) {
	r, f := tunnelled(t)
	r.close()
	wrote := make(chan error, 1)
	var waited time.Duration
	r.ready = func(s *Service) {
		s.Handle("/x/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			var err error
			for b := make([]byte, 1<<20); err == nil; {
				began := time.Now()
				_, err = w.Write(b)
				waited = time.Since(began)
			}
			wrote <- err
		}))
	}
	r.open()
	m, _ := r.joinedThrough("berlin-1", f)
	r.set("cluster.heartbeat.timeout", 500)
	c, _, err := m.dial()
	must(t, err)
	defer func() { _ = c.Close() }()
	q, _ := http.NewRequestWithContext(r.ctx, http.MethodGet, "http://x/x/", nil)
	q.Header.Set(link.BootHeader, m.boot)
	res, err := (&http.Client{Transport: link.Single(c)}).Do(q)
	must(t, err)
	select {
	case err := <-wrote:
		if t.Logf("the server gave up after %s: %v", waited, err); waited > 4*time.Second { // TLS waits 5 s until somebody takes its goodbye
			t.Error("that is far longer than the 500 ms of a silent node")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the server still waits for a machine that reads nothing")
	}
	if _, err := io.Copy(io.Discard, res.Body); err == nil || strings.Contains(err.Error(), "MAC") {
		t.Fatalf("the machine reads %v", err)
	}
	_ = res.Body.Close()
}

// Both ways are up at the same time, as while a node moves from one to the
// other. It stays one node, and both connections are its own.
func TestBothWaysOneNode(t *testing.T) {
	r, f := tunnelled(t)
	r.set("cluster.listen", "")
	m, _ := r.joined("berlin-1")
	if n := r.node("berlin-1"); n.Via != link.ViaTCP || n.Address != "127.0.0.1" {
		t.Fatalf("%+v", n)
	}
	direct := &machine{r: r, boot: m.boot, facts: m.facts, key: m.key, csr: m.csr, id: m.id, root: m.root}
	m.addr = f.URL
	_, err := m.connect(1)
	must(t, err)
	for i := range uint32(2) {
		x := m.listed(i)
		if x == nil {
			t.Fatalf("connection %d is gone", i)
		}
		if _, err := x.pulse.Heartbeat(r.ctx, connect.NewRequest(&nodev1.HeartbeatRequest{})); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
	}
	was := m.listed(0)
	_, err = m.connect(0) // and now the first one moves over as well
	must(t, err)
	if x := m.listed(0); x == was || x.addr != "198.51.100.7" {
		t.Fatalf("still at %s", x.addr)
	}
	first := direct.packets(t)
	second := m.packets(t)
	select {
	case err := <-first:
		t.Logf("the newer one took its place: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("two connections carry one node's packets")
	}
	select {
	case err := <-second:
		t.Fatal(err)
	case <-time.After(50 * time.Millisecond):
	}
	if n := r.node("berlin-1"); len(r.s.ids()) != 1 || n.State != StateReady || n.Via != link.ViaHTTP || len(n.Warnings) != 0 || len(r.audits("node.duplicate")) != 0 {
		t.Fatalf("%d nodes, %+v", len(r.s.ids()), n)
	}
}

// A proxy may cut messages as it likes. One that keeps the data for itself is
// named, with what to change.
func TestProxyHoldsDataBack(t *testing.T) {
	r, f := tunnelled(t)
	pieces := func(m nodetest.Message) [][]byte { return slices.Collect(slices.Chunk(m.Data, 7)) }
	f.Change.Store(&pieces)
	_, err := r.through("a", f).join(r.token("berlin-1", "").Token)
	must(t, err)
	nothing := func(nodetest.Message) [][]byte { return nil }
	f.Change.Store(&nothing)
	m := r.through("b", f)
	d := m.dialer()
	d.RootHash, d.Timeout = r.root(), 500*time.Millisecond
	_, err = d.Dial(r.ctx, []string{f.URL})
	var e *link.DialError
	if !errors.As(err, &e) || e.Kind != "held" || !strings.Contains(err.Error(), "buffering") || !strings.Contains(err.Error(), link.Path) {
		t.Fatal(err)
	}
}

// An agent from before knows no https:// addresses: neither the welcome nor a
// heartbeat names one to it, and one that knows them is told all.
func TestOldAgentNewAddress(t *testing.T) {
	r, f := tunnelled(t)
	for _, x := range []struct {
		name  string
		https bool
		first []string // with the welcome, before anything was set
		then  []string // with the next heartbeat
	}{{"old", false, nil, []string{"100.64.0.7:7443"}}, {"new", true, []string{f.URL}, []string{"100.64.0.7:7443", f.URL}}} {
		r.set("cluster.advertise", "")
		m := r.through("boot-"+x.name, f)
		m.https = x.https
		res, err := m.join(r.token(x.name, "").Token)
		must(t, err)
		if len(res.ServerAddresses) != 0 {
			t.Errorf("%s: whoever joins has not said yet that it knows https://, and is told %v", x.name, res.ServerAddresses)
		}
		_, err = m.connect(0)
		must(t, err)
		if got := *m.told.Load(); !slices.Equal(got, x.first) {
			t.Errorf("%s is told %v", x.name, got)
		}
		r.set("cluster.advertise", "100.64.0.7:7443,"+f.URL)
		eventually(t, x.name+" hears of the new addresses", func() bool { return slices.Equal(*m.told.Load(), x.then) })
	}
}

// Something in front asks machines for a login. The page knows before the
// command fails on another machine, and notices when it is gone.
func TestLoginInFrontIsSeen(t *testing.T) {
	r, f := tunnelled(t)
	var asked atomic.Int32
	login := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		asked.Add(1)
		http.Redirect(w, q, "https://team.cloudflareaccess.com/cdn-cgi/access/login/kild", http.StatusFound)
	})
	f.Answer.Store(&login)
	tok := r.token("", "") // looks at once
	eventually(t, "the warning", func() bool {
		w := r.s.Listener(r.ctx).Warning
		return strings.Contains(w, "Cloudflare Access asks for a sign-in at "+f.URL) && strings.Contains(w, link.Path)
	})
	for range 20 {
		r.s.Listener(r.ctx)
	}
	if n := asked.Load(); n != 1 || tok.Token == "" {
		t.Errorf("looked %d times within the interval", n)
	}
	f.Answer.Store(nil)
	r.advance(11 * time.Minute)
	eventually(t, "no warning", func() bool { return r.s.Listener(r.ctx).Warning == "" })

	// Two people have the page open under two names, and both have a login in front:
	// what is known about one name does not end what is known about the other.
	f.Answer.Store(&login)
	g := nodetest.NewFront(t, true, func(http.ResponseWriter, *http.Request, netip.Addr) (int, string, string) { return 0, "", "" })
	g.Answer.Store(&login)
	names := []string{f.URL, g.URL}
	r.advance(11 * time.Minute)
	look := func(name string) string { r.s.look(name, false); return r.s.standsInFront(name) }
	eventually(t, "both are known", func() bool { return look(names[0]) != "" && look(names[1]) != "" })
	before := asked.Load()
	for i := range 20 {
		if look(names[i%2]) == "" {
			t.Fatalf("%s is forgotten", names[i%2])
		}
	}
	if n := asked.Load() - before; n != 0 {
		t.Errorf("looked %d times more", n)
	}

	// A server that cannot reach its own public address knows nothing about it.
	broken := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	f.Answer.Store(&broken)
	r.advance(11 * time.Minute)
	r.s.Listener(r.ctx)
	time.Sleep(200 * time.Millisecond)
	if w := r.s.Listener(r.ctx).Warning; w != "" {
		t.Error(w)
	}
}
