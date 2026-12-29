package link

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// WireGuard's packets where UDP does not get through (D427). Each side has a
// socket on its own loopback that its kernel's WireGuard is told is the other
// machine; what arrives there goes over one connection to the server, node port
// or HTTPS, and out of the socket on the other side. The packets stay encrypted
// for the other kernel, and a socket passes nothing to or from any program but
// this machine's WireGuard.
//
// The connection is TCP and what is inside mostly too, so whatever waits here
// makes both slow at once (Honda et al. 2005, "Understanding TCP over TCP"). So
// little is under way at a time: a window that grows while answers come back
// quickly and shrinks when they take longer than the way there and back plus a
// small allowance (delay as the sign of a full line: LEDBAT, RFC 6817). What
// does not fit is dropped, as a full link would, and the TCP inside slows down by
// that. Neither delay nor memory grows, on a slow line as on a fast one.
// Tailscale's DERP drops for the same reason, by a count of packets ("almost pure
// buffer bloat").
//
// Frames: two bytes length and a packet, or two zero bytes, a kind, and eight
// bytes: how many bytes of packets have arrived, or the UDP port of the
// receiver's own WireGuard, which only the server says.
const (
	packetsUpgrade = "kild-packets"
	portHeader     = "Kild-Packets-Port"
	// BootHeader names the run of the agent on every request beside its tunnel:
	// only the one that holds the tunnel is the node, a copy of its disk is not.
	BootHeader = "Kild-Boot"

	frameHead    = 2
	controlSize  = frameHead + 1 + 8
	kindReceived = 1
	kindPort     = 2
	ackEvery     = 32 << 10

	// Ten full packets are always let through, like the first flight of a TCP (RFC 6928).
	leastWindow = 16 << 10
	firstWindow = 64 << 10
	// A buffer that grew beyond this in a burst is given back.
	keepBuffer = 1 << 20
)

// Carrier is one side of it. It outlives the connections it uses, so the
// address WireGuard was given stays right while a proxy cuts one after the other.
type Carrier struct {
	o    CarrierOptions
	sock socket
	port atomic.Uint32 // of this machine's WireGuard; 0: not known yet

	mu   sync.Mutex
	flow *flow  // the connection in use, nil for none
	far  uint16 // where the other machine's WireGuard listens, as it is told
}

// socket is a *net.UDPConn, except in tests with a clock of their own.
type socket interface {
	ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error)
	WriteToUDPAddrPort(b []byte, to netip.AddrPort) (int, error)
	LocalAddr() net.Addr
	Close() error
}

// CarrierOptions are what the two sides and the settings differ in.
type CarrierOptions struct {
	Delay  func() time.Duration // how long bytes may wait beyond the way there and back
	Window func() int           // the most bytes under way
	// Told: the other side says where this machine's WireGuard listens. Only a node
	// lets itself be told: one that could tell the server would reach every program
	// that listens on the server's loopback.
	Told bool
}

// CarrierOptionsFrom reads them from the settings; told: this is the node's side.
func CarrierOptionsFrom(cfg *config.Resolver, told bool) CarrierOptions {
	return CarrierOptions{Told: told,
		Delay:  func() time.Duration { return SetPacketsDelay.Get(cfg, config.Instance) },
		Window: func() int { return SetPacketsWindow.Get(cfg, config.Instance) << 10 }}
}

// NewCarrier opens the socket.
func NewCarrier(o CarrierOptions) (*Carrier, error) {
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, fmt.Errorf("open a local UDP socket for the network between nodes: %w", err)
	}
	return newCarrier(o, sock), nil
}

func newCarrier(o CarrierOptions, sock socket) *Carrier {
	c := &Carrier{o: o, sock: sock}
	go c.listen()
	return c
}

// Addr is where this machine's WireGuard sends packets that are to be carried.
func (c *Carrier) Addr() netip.AddrPort {
	return c.sock.LocalAddr().(*net.UDPAddr).AddrPort()
}

// SetPort says where this machine's WireGuard listens.
func (c *Carrier) SetPort(port uint16) { c.port.Store(uint32(port)) }

// SetFarPort says where the other machine's does, which is told there.
func (c *Carrier) SetFarPort(port uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.far != port && c.flow != nil {
		c.flow.setPort(port)
	}
	c.far = port
}

// Close ends it, with the connection in use.
func (c *Carrier) Close() {
	_ = c.sock.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flow != nil {
		c.flow.end()
	}
}

// listen takes packets from this machine's WireGuard until the socket closes.
func (c *Carrier) listen() {
	buf := make([]byte, 1<<16)
	for {
		n, from, err := c.sock.ReadFromUDPAddrPort(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil || n == 0 || uint32(from.Port()) != c.port.Load() { // the socket is bound to loopback; the port says that it is the kernel
			continue
		}
		c.mu.Lock()
		f := c.flow
		c.mu.Unlock()
		if f != nil { // without a connection it is lost, like on a cut cable
			f.add(buf[:n])
		}
	}
}

// Run carries packets over conn until it ends, is silent for too long, or
// another connection takes its place. It closes conn.
func (c *Carrier) Run(ctx context.Context, conn net.Conn, silence time.Duration) error {
	f := &flow{conn: conn, wake: make(chan struct{}, 1), gone: make(chan struct{}), window: firstWindow}
	stop := context.AfterFunc(ctx, f.end)
	defer stop()
	defer f.end()
	c.mu.Lock()
	f.setPort(c.far) // from a node it is ignored, and only measures the way
	old := c.flow
	c.flow = f
	c.mu.Unlock()
	if old != nil {
		old.end()
	}
	defer func() {
		c.mu.Lock()
		if c.flow == f {
			c.flow = nil
		}
		c.mu.Unlock()
	}()
	go f.write(silence)
	return c.read(f, silence)
}

func (c *Carrier) read(f *flow, silence time.Duration) error {
	r := bufio.NewReaderSize(f.conn, copySize)
	buf := make([]byte, 1<<16)
	unsaid := 0
	for {
		_ = f.conn.SetReadDeadline(time.Now().Add(silence)) // the other side says something three times as often
		if _, err := io.ReadFull(r, buf[:frameHead]); err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint16(buf))
		if n == 0 {
			if _, err := io.ReadFull(r, buf[:controlSize-frameHead]); err != nil {
				return err
			}
			switch v := binary.BigEndian.Uint64(buf[1:]); buf[0] {
			case kindReceived:
				f.received(v, c.o.Delay(), c.o.Window())
			case kindPort:
				if c.o.Told && v < 1<<16 {
					c.port.Store(uint32(v))
				}
				unsaid += controlSize
			}
		} else {
			if _, err := io.ReadFull(r, buf[:n]); err != nil {
				return err
			}
			if port := c.port.Load(); port != 0 {
				_, _ = c.sock.WriteToUDPAddrPort(buf[:n], netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port))) //nolint:gosec // a port
			}
			unsaid += frameHead + n
		}
		if unsaid >= ackEvery || unsaid > 0 && r.Buffered() == 0 {
			f.acknowledge(unsaid)
			unsaid = 0
		}
	}
}

// flow is the sending side of one connection.
type flow struct {
	conn net.Conn
	wake chan struct{}
	gone chan struct{}
	once sync.Once

	mu      sync.Mutex
	waiting []byte // whole frames the writer has not taken yet
	sent    uint64 // bytes of packets handed to the connection
	acked   uint64 // of them, arrived
	done    uint64 // the end of the last write that arrived whole
	marks   []mark // the writes under way, oldest first
	window  int
	busy    bool          // the window was more than half full since it was last looked at
	trip    time.Duration // the way there and back
	cut     uint64        // the window shrank when this much was sent: what was under way then says nothing new
	got     uint64        // bytes of packets that came from the other side
	owes    bool          // they are to be acknowledged
}

// mark is one write to the connection.
type mark struct {
	end   uint64 // the count of bytes up to its last
	at    time.Time
	alone bool // nothing else was under way: its answer takes exactly the way there and back
}

func (f *flow) end() { f.once.Do(func() { close(f.gone); _ = f.conn.Close() }) }

func (f *flow) poke() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// add queues a packet, or drops it when enough is under way.
func (f *flow) add(packet []byte) {
	f.mu.Lock()
	n := int(f.sent-f.acked) + len(f.waiting) + len(packet) //nolint:gosec // at most the window and one packet
	fits := n <= f.window
	f.busy = f.busy || n > f.window/2
	if fits {
		f.waiting = binary.BigEndian.AppendUint16(f.waiting, uint16(len(packet))) //nolint:gosec // read into 64 KiB
		f.waiting = append(f.waiting, packet...)
	}
	f.mu.Unlock()
	if fits {
		f.poke()
	}
}

func control(kind byte, v uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0, 0, kind}, v)
}

// setPort tells the other side its WireGuard's port. It counts like a packet, so
// it is answered, and the way there and back is known before the first one.
func (f *flow) setPort(port uint16) {
	f.mu.Lock()
	f.waiting = append(f.waiting, control(kindPort, uint64(port))...)
	f.mu.Unlock()
	f.poke()
}

func (f *flow) acknowledge(n int) {
	f.mu.Lock()
	f.got += uint64(n) //nolint:gosec // a count
	f.owes = true
	f.mu.Unlock()
	f.poke()
}

// received takes in that everything up to end arrived, and fits the window to
// how long that took.
func (f *flow) received(end uint64, delay time.Duration, most int) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if end <= f.acked || end > f.sent {
		return
	}
	f.acked = end
	n, took := 0, time.Duration(0)
	for ; n < len(f.marks) && f.marks[n].end <= end; n++ {
		took = now.Sub(f.marks[n].at)
		if f.marks[n].alone || f.trip == 0 || took < f.trip {
			f.trip = took
		}
	}
	if n == 0 {
		return
	}
	last := f.marks[n-1].end
	more, busy := int(last-f.done), f.busy //nolint:gosec // at most the window
	f.marks, f.done, f.busy = append(f.marks[:0], f.marks[n:]...), last, false
	switch limit := f.trip + delay; {
	case took > limit && last > f.cut:
		f.cut = f.sent
		if f.window = int(int64(f.window) * int64(limit) / int64(took)); f.window < leastWindow {
			f.window, f.trip = leastWindow, took // with so little under way it is the line itself that takes this long now
		}
	case took <= f.trip+delay/2 && busy:
		f.window = min(f.window+more, max(most, leastWindow))
	}
}

// write sends what waits, an acknowledgement when one is owed, and one anyway
// often enough that neither the other side nor a proxy takes the connection for dead.
func (f *flow) write(silence time.Duration) {
	defer f.end()
	every := min(silence/3, quietest)
	tick := time.NewTicker(every)
	defer tick.Stop()
	var out []byte
	for {
		beat := false
		select {
		case <-f.gone:
			return
		case <-tick.C:
			beat = true
		case <-f.wake:
		}
		now := time.Now()
		f.mu.Lock()
		if len(f.marks) > 0 && now.Sub(f.marks[0].at) > every { // it swallows everything: another one may not
			f.mu.Unlock()
			return
		}
		out = out[:0]
		if f.owes || beat {
			out, f.owes = append(out, control(kindReceived, f.got)...), false
		}
		if n := len(f.waiting); n > 0 {
			f.sent += uint64(n)
			f.marks = append(f.marks, mark{end: f.sent, at: now, alone: len(f.marks) == 0})
			out = append(out, f.waiting...)
			if f.waiting = f.waiting[:0]; cap(f.waiting) > keepBuffer {
				f.waiting = nil
			}
		}
		f.mu.Unlock()
		if len(out) == 0 {
			continue
		}
		_ = f.conn.SetWriteDeadline(now.Add(silence))
		if _, err := f.conn.Write(out); err != nil {
			return
		}
		if cap(out) > keepBuffer {
			out = nil
		}
	}
}

// OpenPackets asks the server, over a connection that proved it, to carry this
// node's packets; own is the port of this side's socket. The server's answers no
// are a *Refused, ErrNoPackets when it is too old to know the question.
func OpenPackets(ctx context.Context, conn *tls.Conn, boot string, own uint16, timeout time.Duration) (net.Conn, error) {
	c, _, err := upgraded(ctx, conn, "/packets", packetsUpgrade, http.Header{portHeader: {strconv.Itoa(int(own))}, BootHeader: {boot}}, timeout)
	return c, err
}

// ErrNoPackets is the answer of a server from before D427.
var ErrNoPackets = errors.New("this server does not carry the network between nodes yet")

// ReadPackets reads such a request on the server: the port of the node's socket.
func ReadPackets(r *http.Request) (uint16, error) {
	port, err := strconv.ParseUint(r.Header.Get(portHeader), 10, 16)
	if r.Header.Get("Upgrade") != packetsUpgrade || err != nil || port == 0 {
		return 0, errors.New("this address only takes connections from Kild nodes")
	}
	return uint16(port), nil
}

// AcceptPackets answers it and returns the bare connection.
func AcceptPackets(w http.ResponseWriter, timeout time.Duration) (net.Conn, error) {
	return takeOver(w, packetsUpgrade, "", timeout)
}
