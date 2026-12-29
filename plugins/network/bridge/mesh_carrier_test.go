package bridge

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// What the bridge decides about the way over a node's own connection (D427). The packets
// themselves go through real kernels in core/mesh's root tests.

const carrierAt = "127.0.0.1:40001"

// road is a node, "one", whose packets may also be carried.
type road struct {
	t    *testing.T
	mem  *memDP
	n    *network
	peer *networkv1.MeshPeer
	gen  uint64
	open map[string]int // by address: the largest ping that comes back from there; the carrier takes all
}

func newRoad(t *testing.T) *road {
	r := &road{t: t, mem: newMem(), peer: meshPeerOf("one", 1, "10.89.255.1"), open: map[string]int{}}
	r.peer.Carrier = carrierAt
	r.mem.rtt = map[netip.Addr]time.Duration{netip.MustParseAddr("10.89.255.1"): 3 * time.Millisecond}
	r.mem.lost = func(e echo, at string) bool { return at != r.peer.Carrier && e.size > r.open[at]-1 }
	r.n = testNet(t, r.mem, nil)
	r.n.mesh.looping = true // the test says when time passes
	r.tell()
	return r
}

func (r *road) tell() *networkv1.MeshPeerStatus {
	r.t.Helper()
	r.gen++
	req := meshReq(r.gen, []*networkv1.MeshPeer{r.peer})
	req.CarrierAfterSeconds, req.CarrierRetrySeconds, req.CarrierRetryMaxSeconds, req.CheckSeconds, req.EndpointTrySeconds = 10, 30, 600, 5, 5
	return setMesh(r.t, r.n, req).Peers[0]
}

// after lets time pass, with a look every five seconds and one at the end, and
// says which addresses the bridge set in it.
func (r *road) after(d time.Duration, probe ...string) (tried []string) {
	r.t.Helper()
	r.mem.mu.Lock()
	r.mem.tried, r.mem.muted = nil, nil
	r.mem.mu.Unlock()
	for first := true; first || d > 0; first = false {
		step := min(d, 5*time.Second)
		d -= step
		r.n.mu.Lock()
		l := r.n.mesh.live["one"]
		for _, at := range []*time.Time{&l.seen, &l.pong, &l.full, &l.tried, &l.direct, &l.retry, &l.left, &l.knocked} {
			if !at.IsZero() {
				*at = at.Add(-step)
			}
		}
		r.n.mu.Unlock()
		r.n.lookAtPeers(context.Background(), probe)
	}
	r.mem.mu.Lock()
	defer r.mem.mu.Unlock()
	return slices.Clone(r.mem.tried)
}

func (r *road) want(what string, got []string, want ...string) {
	r.t.Helper()
	if !slices.Equal(got, want) {
		r.t.Fatalf("%s: set %v, want %v", what, got, want)
	}
}

func (r *road) status() *networkv1.MeshPeerStatus {
	r.n.mu.Lock()
	defer r.n.mu.Unlock()
	return r.n.meshStatus(nil).Peers[0]
}

const all = 1 << 16

// UDP works, stops, and works again.
func TestPeerGoesToItsCarrierAndBack(t *testing.T) {
	r := newRoad(t)
	one, two := r.peer.Endpoints[0], r.peer.Endpoints[1]
	r.open[one] = all
	r.want("the first address works", r.after(0))
	r.after(5 * time.Second)
	if s := r.status(); s.Carried || s.SilentMs < 0 || s.RttMicros != 3000 {
		t.Fatalf("direct: %v", s)
	}
	r.want("nothing changes", r.after(time.Hour))

	r.open[one] = 0
	r.want("one ping lost says nothing", r.after(9*time.Second))
	r.want("ten seconds of silence", r.after(2*time.Second), carrierAt)
	r.want("heard on it", r.after(5*time.Second))
	if s := r.status(); !s.Carried || s.SilentMs < 0 || s.Endpoint != carrierAt {
		t.Fatalf("carried: %v", s)
	}
	r.want("no try before its time", r.after(20*time.Second))
	r.want("one address, and back at once", r.after(10*time.Second), two, carrierAt)
	if len(r.mem.muted) != 2 || !slices.Equal(r.mem.muted[0], []uint16{40001}) || len(r.mem.muted[1]) != 0 {
		t.Fatalf("the carrier is kept quiet for the try and no longer: %v", r.mem.muted)
	}
	if s := r.status(); !s.Carried {
		t.Fatalf("after a try that failed: %v", s)
	}
	r.want("the other one with the next look", r.after(5*time.Second), one, carrierAt)
	r.want("then twice the wait", r.after(55*time.Second))

	r.open[one] = all
	r.want("the first of the next round", r.after(5*time.Second), two, carrierAt)
	r.want("UDP works again", r.after(5*time.Second), one)
	if len(r.mem.muted) != 2 || !slices.Equal(r.mem.muted[1], []uint16{40001}) {
		t.Fatalf("what is still on its way through the carrier would undo it: %v", r.mem.muted)
	}
	r.want("and it stays", r.after(5*time.Second))
	if s := r.status(); s.Carried || s.Endpoint != one {
		t.Fatalf("direct again: %v", s)
	}
}

// A way that works for a moment and breaks again is not gone back to every time:
// each change costs what is under way.
func TestUnsteadyDirectWayIsLeftAlone(t *testing.T) {
	r := newRoad(t)
	one := r.peer.Endpoints[0]
	r.peer.Endpoints = r.peer.Endpoints[:1]
	r.open[one] = all
	r.tell()
	r.after(0)
	r.after(5 * time.Second)
	for _, wait := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		r.open[one] = 0
		r.want("silence", r.after(15*time.Second), carrierAt)
		r.open[one] = all
		r.want("too early after it broke again", r.after(wait-5*time.Second))
		r.want("tried", r.after(10*time.Second), one)
	}
	r.want("this time it holds", r.after(11*time.Minute))
	r.open[one] = 0
	r.want("silence", r.after(15*time.Second), carrierAt)
	r.open[one] = all
	r.want("it was good for long, so it is tried again soon", r.after(35*time.Second), one)
}

// A machine that just joined answers within a second or two, whether UDP gets
// through or not, and its addresses are tried right then.
func TestNewPeerDoesNotWait(t *testing.T) {
	r := newRoad(t)
	one, two := r.peer.Endpoints[0], r.peer.Endpoints[1]
	r.want("its first address was set with it", r.after(0))
	r.want("a head start", r.after(1100*time.Millisecond), carrierAt)
	r.want("the addresses now", r.after(time.Second), two, carrierAt)
	r.want("and the other", r.after(5*time.Second), one, carrierAt)
	r.want("then it is left alone", r.after(20*time.Second))

	r = newRoad(t)
	r.peer.Endpoints = nil // it knows none of its own
	r.tell()
	r.want("nothing else to try", r.after(1100*time.Millisecond), carrierAt)
	r.want("ever", r.after(time.Hour))
	if s := r.status(); !s.Carried || s.SilentMs < 0 {
		t.Fatalf("carried: %v", s)
	}
}

// Small packets pass and full ones are lost: every transfer would hang there.
func TestLargePacketsLost(t *testing.T) {
	r := newRoad(t)
	one := r.peer.Endpoints[0]
	r.peer.Endpoints = r.peer.Endpoints[:1]
	r.open[one] = all
	r.tell()
	r.after(0)
	r.want("both sizes pass", r.after(20*time.Second))
	r.open[one] = 1000
	r.after(5 * time.Second)
	if s := r.status(); s.Narrow {
		t.Fatal("one lost packet")
	}
	r.want("large ones are lost", r.after(6*time.Second), carrierAt)
	r.after(time.Second)
	if s := r.status(); !s.Carried || !s.Narrow {
		t.Fatalf("carried, and it is known why: %v", s)
	}
	r.want("a try with both sizes", r.after(31*time.Second), one, carrierAt)
	if s := r.status(); !s.Carried || !s.Narrow {
		t.Fatalf("small ones alone do not count: %v", s)
	}
	r.open[one] = all
	r.want("both pass", r.after(61*time.Second), one)
	if s := r.status(); s.Carried || s.Narrow {
		t.Fatalf("direct again: %v", s)
	}
}

// The server restarts: its carrier is another socket, and the kernel still sends
// to the one before.
func TestCarrierOfAProcessThatIsGone(t *testing.T) {
	r := newRoad(t)
	r.after(1100 * time.Millisecond)
	r.after(time.Second)
	r.peer.Carrier = "127.0.0.1:40002"
	r.tell()
	r.want("the new one at once", r.after(0), "127.0.0.1:40002")
	r.after(time.Second)
	if s := r.status(); !s.Carried || s.SilentMs < 0 || s.Endpoint != "127.0.0.1:40002" {
		t.Fatalf("carried: %v", s)
	}
	// Switched off: only its own addresses are left.
	r.peer.Carrier = ""
	r.tell()
	if got := r.after(6 * time.Second); len(got) != 1 || !slices.Contains(r.peer.Endpoints, got[0]) {
		t.Fatalf("no carrier any more: set %v", got)
	}
}

// An admin asks: every address is tried in one go.
func TestAskedTriesEveryAddressAtOnce(t *testing.T) {
	r := newRoad(t)
	one, two := r.peer.Endpoints[0], r.peer.Endpoints[1]
	r.after(1100 * time.Millisecond)
	r.after(time.Second)
	r.after(5 * time.Second)
	r.want("asked", r.after(time.Second, "one"), two, carrierAt, one, carrierAt)
	r.open[one] = all
	r.want("asked again", r.after(time.Second, "one"), two, carrierAt, one)
	if s := r.status(); s.Carried {
		t.Fatalf("the second address works: %v", s)
	}
}

// Somebody asks for a test and closes the page in the middle of it, or its time runs
// out: the peer is back on its carrier then, not at an address that is dead.
func TestBrokenOffTestIsUndone(t *testing.T) {
	r := newRoad(t)
	two := r.peer.Endpoints[1]
	r.after(1100 * time.Millisecond)
	r.after(time.Second)
	r.after(5 * time.Second)
	r.want("carried", r.after(time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	inner := r.mem.lost
	r.mem.lost = func(e echo, at string) bool {
		if at == two {
			cancel()
		}
		return inner(e, at)
	}
	r.mem.tried, r.mem.muted = nil, nil
	r.n.lookAtPeers(ctx, []string{"one"})
	if ctx.Err() == nil {
		t.Fatal("no address was tried")
	}
	r.want("the one address, and back", r.mem.tried, two, carrierAt)
	if last := r.mem.muted[len(r.mem.muted)-1]; len(last) != 0 {
		t.Errorf("its carrier is still kept quiet: %v", r.mem.muted)
	}
	r.want("nothing is left to put right", r.after(5*time.Second))
	if s := r.status(); !s.Carried || s.SilentMs < 0 || s.SilentMs > 1000 {
		t.Fatalf("carried: %v", s)
	}
}

// Packets get out on the direct way and no answer comes back. The other machine
// heard the try and sends there now, so the last word goes over the carrier.
func TestOneWayTryIsUndoneOnTheOtherSide(t *testing.T) {
	r := newRoad(t)
	one, two := r.peer.Endpoints[0], r.peer.Endpoints[1]
	r.after(1100 * time.Millisecond)
	r.after(time.Second)
	r.after(5 * time.Second)
	var at []string
	inner := r.mem.lost
	r.mem.lost = func(e echo, to string) bool { at = append(at, to); return inner(e, to) }
	r.want("both addresses", r.after(time.Second, "one"), two, carrierAt, one, carrierAt)
	r.want("pings", at, carrierAt, two, two, carrierAt, one, one, carrierAt)
	r.open[two], at = all, nil
	r.want("this one works", r.after(time.Second, "one"), two)
	r.want("nobody is called back from it", at, carrierAt, two, two, two, two)
}

// Packets that got here before the direct way broke do not make this machine's
// firewall look guilty. Those of a later try do.
func TestWhatArrivesWhileCarried(t *testing.T) {
	r := newRoad(t)
	one := r.peer.Endpoints[0]
	r.open[one] = all
	r.after(0)
	r.after(5 * time.Second)
	r.open[one] = 0
	r.mem.arrived = map[netip.Addr]bool{netip.MustParseAddr("203.0.113.1"): true} // the set keeps them for a minute
	r.after(11 * time.Second)
	r.after(time.Second)
	if s := r.status(); !s.Carried || s.Arriving {
		t.Fatalf("from before: %v", s)
	}
	r.after(55 * time.Second)
	if r.status().Arriving {
		t.Fatal("still from before: the set has them for a minute")
	}
	r.after(15 * time.Second)
	if !r.status().Arriving {
		t.Fatal("a try of the other side arrived")
	}
	r.mem.arrived = nil
	r.after(10 * time.Minute)
	if !r.status().Arriving {
		t.Fatal("forgotten before the other side tries again")
	}
	r.after(11 * time.Minute)
	if r.status().Arriving {
		t.Fatal("nothing arrived for twenty minutes")
	}
}

// Two peers are tried at once; the one that cannot be reached goes back, and the
// other one stays quiet on its carrier.
func TestTwoPeersTriedTogether(t *testing.T) {
	r := newRoad(t)
	other := meshPeerOf("two", 2, "10.89.255.3")
	other.Carrier = "127.0.0.1:40009"
	r.mem.rtt[netip.MustParseAddr("10.89.255.3")] = 5 * time.Millisecond
	r.open[other.Endpoints[0]] = 0
	r.open[r.peer.Endpoints[0]] = 0
	r.mem.lost = func(e echo, at string) bool { return !carried(at) && e.size > r.open[at]-1 }
	req := meshReq(9, []*networkv1.MeshPeer{r.peer, other})
	req.CarrierAfterSeconds, req.CarrierRetrySeconds, req.CarrierRetryMaxSeconds, req.CheckSeconds, req.EndpointTrySeconds = 10, 30, 600, 5, 5
	setMesh(t, r.n, req)
	look := func() []string {
		r.mem.mu.Lock()
		r.mem.tried, r.mem.muted = nil, nil
		r.mem.mu.Unlock()
		r.n.lookAtPeers(context.Background(), []string{"one", "two"})
		return r.mem.tried
	}
	look()
	look()
	r.open[r.peer.Endpoints[0]] = all
	look()
	r.n.mu.Lock()
	st := r.n.meshStatus(nil)
	r.n.mu.Unlock()
	if st.Peers[0].Carried || !st.Peers[1].Carried || st.Peers[1].Endpoint != other.Carrier {
		t.Fatalf("%v", st.Peers)
	}
	if last := r.mem.muted[len(r.mem.muted)-1]; !slices.Equal(last, []uint16{40001}) {
		t.Errorf("at the end only the one that was left is kept quiet: %v", r.mem.muted)
	}
}

// A carrier is a socket of this machine. Anywhere else, whoever names it would
// have this node's packets sent there.
func TestCarrierMustBeLocal(t *testing.T) {
	for _, bad := range []string{"203.0.113.9:51871", "10.0.0.1:40001", "127.0.0.1:0", "127.0.0.1", "localhost:5", "[::]:5"} {
		n := testNet(t, newMem(), nil)
		p := meshPeerOf("one", 1, "10.89.255.1")
		p.Carrier = bad
		if _, err := n.SetMesh(context.Background(), connect.NewRequest(meshReq(1, []*networkv1.MeshPeer{p}))); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "own loopback") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// The rules: what a carrier brings can be kept out for a moment, and is never
// taken for a packet that came from outside.
func TestCarrierRules(t *testing.T) {
	r := newRoad(t)
	s := r.mem.script
	mute := strings.Index(s, `input iifname "lo" udp dport 51871 udp sport @msmt drop`)
	for _, want := range []string{"add set inet kild-t-bridge msmt { type inet_service; size 4096; flags timeout; }",
		`input iifname != "lo" udp dport 51871 update @msin4 { ip saddr timeout 60s }`, `input iifname != "lo" udp dport 51871 update @msin6 { ip6 saddr timeout 60s }`} {
		if !strings.Contains(s, want) {
			t.Errorf("rules lack %q", want)
		}
	}
	if mute < 0 || strings.Count(s, "@msmt") != 1 {
		t.Error("only what comes from this machine's own loopback is muted")
	}
	setMesh(t, r.n, &networkv1.SetMeshRequest{Generation: 99})
	if !strings.Contains(r.mem.script, "delete set inet kild-t-bridge msmt\n") {
		t.Error("switched off, the set stays")
	}
}
