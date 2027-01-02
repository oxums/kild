package tcphttp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/oxums/kild/core/access"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// udpService plays the service: answer gets each datagram and a way to send
// back. nil: it echoes. at is where, nil for anywhere.
func udpService(t *testing.T, at *net.UDPAddr, answer func(m []byte, back func([]byte))) *net.UDPConn {
	t.Helper()
	if at == nil {
		at = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	}
	c, err := net.ListenUDP("udp", at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetReadBuffer(1 << 20)
	_ = c.SetWriteBuffer(1 << 18) // macOS sends nothing longer than this
	go func() {
		b := make([]byte, maxDatagram+1)
		for {
			n, from, err := c.ReadFromUDP(b)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil { // Windows: an answer went to somebody who is gone
				continue
			}
			back := func(m []byte) { _, _ = c.WriteToUDP(m, from) }
			if answer == nil {
				back(b[:n])
			} else {
				answer(bytes.Clone(b[:n]), back)
			}
		}
	}()
	return c
}

func (f *fixture) udpRoute(up *net.UDPConn) *ingressv1.L4Route {
	return &ingressv1.L4Route{Id: rid + ":udp:15432", Protocol: ProtoUDP, Port: publicPort, ResourceId: rid,
		Endpoints: []*ingressv1.Endpoint{{Address: up.LocalAddr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "dep_1"}}}
}

// newVoice is a fixture whose port is a UDP one.
func newVoice(t *testing.T, up *net.UDPConn) (*fixture, *Address) {
	t.Helper()
	f := newFixture(t)
	f.kind = ProtoUDP
	f.commit(f.doc(nil, publicPort))
	f.l4 = f.udpRoute(up)
	f.sync()
	return f, f.create()
}

func message(s string) []byte { return append([]byte{msgData}, s...) }

// until waits for something that takes a moment.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

func TestDatagramsStayWhole(t *testing.T) {
	up := udpService(t, nil, nil)
	f, a := newVoice(t, up)
	c := f.open(a, nil)
	// All at once: on a stream they would run together.
	var sent [][]byte
	for _, n := range []int{0, 1, 1200, 0, 9300, 65507, 3} {
		m := make([]byte, n)
		_, _ = rand.Read(m)
		sent = append(sent, m)
		send(t, c, append([]byte{msgData}, m...))
	}
	for i, m := range sent {
		if got := readOne(t, c); got != string(m) {
			t.Fatalf("datagram %d: %d bytes came back of %d", i, len(got), len(m))
		}
	}
	// The longest the protocol has, which IPv4 does not take: left out, counted, and the next one goes on.
	send(t, c, append([]byte{msgData}, make([]byte, maxDatagram)...))
	send(t, c, message("next"))
	if got := readOne(t, c); got != "next" {
		t.Fatalf("after one that is too long: %d bytes", len(got))
	}
	if now, _ := f.svc.Get(f.ctx, a.ID); now.Dropped != 1 {
		t.Errorf("dropped %d", now.Dropped)
	}

	for name, m := range map[string][]byte{"the end of a stream": {msgEnd}, "empty": {}} {
		c := f.open(a, nil)
		send(t, c, m)
		if _, _, code, _ := drain(t, c); code != websocket.StatusProtocolError {
			t.Errorf("%s: %d", name, code)
		}
	}
	c = f.open(a, nil)
	send(t, c, append([]byte{msgData}, make([]byte, maxDatagram+1)...))
	wantClose(t, c, websocket.StatusMessageTooBig)
}

// TestDatagramsFollowTheService: UDP says nothing when the service is gone, so
// Kild has to. An app that restarts where it was ends no connection, one that
// moved does.
func TestDatagramsFollowTheService(t *testing.T) {
	up := udpService(t, nil, nil)
	f, a := newVoice(t, up)
	running := StateRunning
	f.state.Store(&running)
	c := f.open(a, nil)
	ask := func(c *websocket.Conn) {
		t.Helper()
		send(t, c, message("hello"))
		got := readOne(t, c)
		for got == "anybody?" { // the last of those below may find the new socket
			got = readOne(t, c)
		}
		if got != "hello" {
			t.Fatalf("got %q", got)
		}
	}
	ask(c)
	f.sync()
	ask(c)

	at := up.LocalAddr().(*net.UDPAddr)
	_ = up.Close()
	if runtime.GOOS == "windows" { // Go keeps it from a UDP socket there (go.dev/issue/5834)
		f.svc.mu.Lock()
		f.svc.targets[a.key()].refused.Store(time.Now().UnixNano())
		f.svc.mu.Unlock()
	}
	until(t, "the port is known to refuse", func() bool {
		send(t, c, message("anybody?"))
		return f.svc.state(f.ctx, a) == StateNotListening
	})
	f.sync() // the mark outlives a route table
	if s := f.svc.state(f.ctx, a); s != StateNotListening {
		t.Errorf("after a route table: %s", s)
	}
	udpService(t, at, nil)
	ask(c)
	if s := f.svc.state(f.ctx, a); s != StateRunning {
		t.Errorf("it answers again, and is %s", s)
	}

	moved := udpService(t, nil, func(_ []byte, back func([]byte)) { back([]byte("the new one")) })
	f.l4 = f.udpRoute(moved)
	f.sync()
	wantClose(t, c, CloseRestarting)
	c = f.open(a, nil)
	send(t, c, message("hello"))
	if got := readOne(t, c); got != "the new one" {
		t.Errorf("after the move %q answered", got)
	}
	// Stopped for its sleep: the connection ends, and the next one hears why.
	asleep := StateAsleep
	f.state.Store(&asleep)
	f.l4.Endpoints = nil
	f.sync()
	wantClose(t, c, CloseRestarting)
	if st, code, _ := f.refused("/tcp/"+a.ID, nil); st != 503 || code != codeTarget {
		t.Errorf("asleep: %d %s", st, code)
	}
}

// TestTCPAndUDPPortOfOneNumber: each address reaches its own port, also the
// ones that were made when there was only TCP, and a client that speaks the
// other protocol is told before anything is upgraded.
func TestTCPAndUDPPortOfOneNumber(t *testing.T) {
	up := udpService(t, nil, func(_ []byte, back func([]byte)) { back([]byte("udp")) })
	f := newFixture(t)
	f.up = listen(t, func(c net.Conn) {
		_, _ = c.Write([]byte("tcp"))
		_, _ = io.Copy(io.Discard, c)
	})
	f.l4.Endpoints[0].Address, f.l4b = f.up.Addr().String(), f.udpRoute(up)
	doc := f.doc(nil, publicPort)
	doc.Resources[rid].Spec = json.RawMessage(strings.Replace(string(doc.Resources[rid].Spec), `"domains":[`, `"domains":[{"kind":"udp","port":9987,"publicPort":15432},`, 1))
	f.commit(doc)
	f.sync()
	in := f.input()
	in.Protocol = ProtoUDP
	udp, err := f.svc.Create(f.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	tcp := f.create()
	// As an older Kild wrote it.
	r, err := f.st.GetRecord(f.ctx, Kind, tcp.ID)
	if err != nil {
		t.Fatal(err)
	}
	var old map[string]any
	_ = json.Unmarshal(r.Data, &old)
	delete(old, "protocol")
	r.Data, _ = json.Marshal(old)
	if err := f.st.PutRecord(f.ctx, &store.Record{Kind: Kind, ID: r.ID, Scope: r.Scope, ScopeID: r.ScopeID, Data: r.Data, CreatedAt: r.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	f.sync()

	if got := readOne(t, f.open(tcp, nil)); got != "tcp" {
		t.Errorf("the TCP address reached %q", got)
	}
	if st, code, detail := f.refused("/tcp/"+udp.ID, nil); st != 426 || code != codeUpgrade || !strings.Contains(detail, "Update kild-tcp") {
		t.Errorf("an old kild-tcp at a UDP address: %d %s %s", st, code, detail)
	}
	f.kind = ProtoUDP
	c := f.open(udp, nil)
	send(t, c, message("?"))
	if got := readOne(t, c); got != "udp" {
		t.Errorf("the UDP address reached %q", got)
	}
	if st, code, _ := f.refused("/tcp/"+tcp.ID, nil); st != 426 || code != codeUpgrade {
		t.Errorf("datagrams for a TCP address: %d %s", st, code)
	}
}

// TestASlowClientGetsTheNewest: what the line can't take is dropped from the
// old end, and counted once however often the counts are written. Ending the
// address's access ends the connection although its client reads nothing.
func TestASlowClientGetsTheNewest(t *testing.T) {
	const n, size = 2000, 1000
	up := udpService(t, nil, func(m []byte, back func([]byte)) {
		if string(m) != "go" {
			back(m)
			return
		}
		for i := range n {
			m := make([]byte, size)
			binary.BigEndian.PutUint32(m, uint32(i))
			back(m)
			if i%8 == 7 {
				time.Sleep(time.Millisecond) // the system's buffer is not what is looked at
			}
		}
	})
	f, a := newVoice(t, up)
	f.set("tcp_http.udp_queue", 64<<10)
	f.set("tcp_http.udp_max_delay", 60_000) // only the queue's size drops here
	c := f.open(a, nil)
	send(t, c, message("hi"))
	readOne(t, c) // and answers the first ping, so that Kild knows from here on what is on its way
	send(t, c, message("go"))
	last, got := -1, 0
	dropped := func() int64 { now, _ := f.svc.Get(f.ctx, a.ID); return now.Dropped }
	until(t, "something is dropped", func() bool { return dropped() > 0 })
	f.svc.flush(f.ctx)
	until(t, "the service is done", func() bool { was := dropped(); time.Sleep(200 * time.Millisecond); return dropped() == was })
	for last < n-1 {
		m := readOne(t, c)
		at := int(binary.BigEndian.Uint32([]byte(m)))
		if at <= last || len(m) != size {
			t.Fatalf("%d after %d, %d bytes", at, last, len(m))
		}
		last = at
		got++
	}
	lost := int(dropped())
	if missing := n - got - lost; missing < 0 || missing > n/10 || lost < n/10 { // the system may have lost a few itself
		t.Errorf("sent %d, arrived %d, counted as dropped %d", n, got, lost)
	}
	f.svc.flush(f.ctx)

	// It reads no more, and the line fills up.
	send(t, c, message("go"))
	until(t, "more is dropped", func() bool { return int(dropped()) > lost })
	if _, err := f.svc.Revoke(f.ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-f.used:
		if code != int(CloseDisabled) {
			t.Errorf("ended with %d", code)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a client that reads nothing keeps its connection")
	}
}

func TestUDPAccess(t *testing.T) {
	f, a := newVoice(t, udpService(t, nil, nil))
	f.set("tcp_http.max_connections", 3)
	// Programs start together, and each socket is a connection.
	var in, many atomic.Int32
	var all sync.WaitGroup
	for range 12 {
		all.Go(func() {
			c, res, err := f.dial("/tcp/"+a.ID, nil)
			switch {
			case err == nil:
				c.CloseRead(f.ctx)
				in.Add(1)
			case res != nil && res.StatusCode == http.StatusTooManyRequests:
				many.Add(1)
			}
		})
	}
	all.Wait()
	if in.Load() != 3 || many.Load() != 9 {
		t.Errorf("%d let in, %d refused", in.Load(), many.Load())
	}
	// A rate limit is a 429 too: only this one tells kild-tcp to end a quiet connection.
	if _, code, _ := f.refused("/tcp/"+a.ID, nil); code != codeFull {
		t.Errorf("one more than allowed: %s", code)
	}
	f.set("tcp_http.max_connections", 100)

	f.policy(&access.Policy{Protected: true, Methods: access.Methods{Tokens: true}})
	f.sync()
	for range 3 {
		if code := <-f.used; code != int(CloseAccess) {
			t.Errorf("who may no longer connect was ended with %d", code)
		}
	}
	if st, code, _ := f.refused("/tcp/"+a.ID, nil); st != 401 || code != codeSignIn {
		t.Errorf("nobody: %d %s", st, code)
	}
	f.policy(nil)

	f.set("tcp_http.udp_idle_timeout", 300)
	f.set("tcp_http.ping_interval", 1000)
	wantClose(t, f.open(a, nil), CloseIdle)

	// Without the port it would otherwise send on to whoever has it next.
	f.set("tcp_http.udp_idle_timeout", 0)
	c := f.open(a, nil)
	f.commit(&domain.Document{SchemaVersion: 1, Resources: map[string]*domain.Resource{rid: {Kind: domain.KindService, Name: "Postgres", Spec: json.RawMessage(`{"source":{"image":"x"}}`)}}})
	f.l4 = nil
	f.sync()
	if _, _, code, _ := drain(t, c); code != CloseRestarting && code != CloseTarget {
		t.Errorf("the port is gone: %d", code)
	}
}

// heldConn is a connection whose writes wait while hold is locked.
type heldConn struct {
	net.Conn
	hold *sync.RWMutex
}

func (c heldConn) Write(b []byte) (int, error) {
	c.hold.RLock()
	defer c.hold.RUnlock()
	return c.Conn.Write(b)
}

type heldListener struct {
	net.Listener
	hold *sync.RWMutex
}

func (l heldListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return heldConn{c, l.hold}, err
}

// TestALongWriteLosesNoPing: the library gives a ping five seconds to get its
// turn. One that a stuck line kept waiting longer has to be made again, or the
// flow waits for its pong forever and sends nothing more.
func TestALongWriteLosesNoPing(t *testing.T) {
	t.Parallel()
	var hold sync.RWMutex
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conns <- ws
		for { // reads the pongs
			if _, _, err := ws.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	srv.Listener = heldListener{srv.Listener, &hold}
	srv.Start()
	t.Cleanup(srv.Close)
	c, _, err := websocket.Dial(t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	go func() {
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}()

	f := &flow{ws: <-conns, p: newPace(200 * time.Millisecond)}
	hold.Lock()
	wrote := make(chan error, 1)
	go func() { wrote <- f.ws.Write(context.Background(), websocket.MessageBinary, message("x")) }()
	time.Sleep(200 * time.Millisecond) // it has its turn, and waits for the line
	f.ask(context.Background(), 0)
	time.Sleep(5500 * time.Millisecond)
	hold.Unlock()
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.p.back:
	case <-time.After(5 * time.Second):
		t.Fatal("the line is back, and the flow still waits")
	}
}

// side is one end of a line that takes rate bytes a millisecond, and has load
// of them to send. What is on the line arrives one after the other.
type side struct {
	p          *pace
	rate, load int
	free       time.Time // when the line has taken everything
	line       []parcel
	due        int // bytes that wait to be sent, as long as they may
	got        int // bytes that arrived
	worst      time.Duration
}

type parcel struct {
	size     int // 0: a ping, -1: a pong
	sent, at time.Time
}

func (s *side) send(now time.Time, size int, way time.Duration) {
	if s.free.Before(now) {
		s.free = now
	}
	s.free = s.free.Add(time.Duration(max(size, 6)) * time.Millisecond / time.Duration(s.rate))
	s.line = append(s.line, parcel{size, now, s.free.Add(way)})
}

// drive lets both sides send as flow does, from one second to another, way
// being how long the line is.
func drive(from, to int, way time.Duration, both [2]*side) {
	const size = 1000
	start := time.Unix(1000, 0)
	for now := start.Add(time.Duration(from) * time.Second); now.Before(start.Add(time.Duration(to) * time.Second)); now = now.Add(time.Millisecond) {
		for i, s := range both {
			for len(s.line) > 0 && !s.line[0].at.After(now) {
				m := s.line[0]
				s.line = s.line[1:]
				switch m.size {
				case 0:
					both[1-i].send(now, -1, way)
				case -1:
					both[1-i].p.pong(now)
				default:
					s.got += m.size
					s.worst = max(s.worst, now.Sub(m.sent))
				}
			}
		}
		for _, s := range both {
			ready := s.p.ready(now)
			for s.due = min(s.due+s.load, s.load*int(s.p.late/time.Millisecond)); ready && s.due >= size; ready = s.p.ready(now) {
				s.send(now, size, way)
				s.p.wrote(size)
				s.due -= size
				if s.p.ask(now, s.p.late/8) {
					s.send(now, 0, way)
				}
			}
			if !ready && s.p.ask(now, 0) {
				s.send(now, 0, way)
			}
		}
	}
}

// TestPaceFindsALongerLine: one that became longer for good carries as much as
// before after a while, and two full directions, each of which holds up the
// other's pongs, are not taken for it: then seconds of delay would pile up.
func TestPaceFindsALongerLine(t *testing.T) {
	late := 200 * time.Millisecond
	a, b := &side{p: newPace(late), rate: 5000, load: 1000}, &side{p: newPace(late), rate: 5000}
	drive(0, 5, 20*time.Millisecond, [2]*side{a, b})
	drive(5, 15, 200*time.Millisecond, [2]*side{a, b})
	a.got = 0
	drive(15, 20, 200*time.Millisecond, [2]*side{a, b})
	if want := 5000 * a.load; a.got < want*9/10 {
		t.Errorf("ten seconds after the line became longer it carries %d bytes of %d", a.got, want)
	}

	a, b = &side{p: newPace(late), rate: 125, load: 375}, &side{p: newPace(late), rate: 125, load: 375}
	drive(0, 10, 20*time.Millisecond, [2]*side{a, b})
	a.worst, b.worst = 0, 0
	drive(10, 90, 20*time.Millisecond, [2]*side{a, b})
	if most := 4 * late; max(a.worst, b.worst) > most {
		t.Errorf("1 Mbit/s, both ways full: a datagram was on the line for %v and %v, more than %v", a.worst, b.worst, most)
	}
}
