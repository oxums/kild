package nodes

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// What a security review of D350 asked for: races around taking a node's place,
// machines that only look alike, spent commands, and nodes that never answer.

func (r *rig) member(ref string) *member {
	r.t.Helper()
	m, err := r.s.find(ref)
	must(r.t, err)
	return m
}

// A connection of the old machine that was already let through the door loses to
// a replacement that joins while it waits.
func TestOldConnectionLosesToReplacement(t *testing.T) {
	r := newRig(t)
	old := r.machine("old")
	_, err := old.join(r.token("berlin-1", "").Token)
	must(t, err)
	mem := r.member("berlin-1")
	mem.admit.Lock()
	res := make(chan error, 1)
	go func() { _, err := old.connect(0); res <- err }()
	time.Sleep(200 * time.Millisecond) // its certificate was checked, and it waits
	fresh := r.machine("fresh")
	_, err = fresh.join(r.token("", "berlin-1").Token)
	must(t, err)
	mem.admit.Unlock()
	refused(t, <-res, "certificate_replaced")
	_, err = fresh.connect(0)
	must(t, err)
}

// A renewal waits for a replacement under way, and then gets nothing.
func TestRenewalCannotOvertakeReplacement(t *testing.T) {
	r := newRig(t)
	old, _ := r.joined("berlin-1")
	fresh, tok := r.machine("fresh"), r.token("", "berlin-1")
	r.s.wmu.Lock()
	joined, renewed := make(chan error, 1), make(chan error, 1)
	go func() { _, err := fresh.join(tok.Token); joined <- err }()
	time.Sleep(time.Second) // it is first in the queue, also on a busy machine
	go func() { renewed <- old.renew() }()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-renewed:
		t.Fatalf("renewed in the middle of another change: %v", err)
	default:
	}
	r.s.wmu.Unlock()
	must(t, <-joined)
	refused(t, <-renewed, "certificate_replaced")
	_, err := fresh.connect(0)
	must(t, err)
}

// A copy that hangs up at once must not make the healthy node look silent.
func TestCopyThatHangsUpChangesNothing(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	ctx, cancel := context.WithCancel(r.ctx)
	cancel()
	if ref := r.s.oneMachine(ctx, r.member("berlin-1"), "copy", "203.0.113.9", false); ref == nil || ref.Code != "duplicate" {
		t.Fatalf("let in: %+v", ref)
	}
	if _, err := r.containers(m.id.NodeID).List(r.ctx, connect.NewRequest(&containerv1.ListRequest{})); err != nil {
		t.Fatalf("the node lost its connection: %v", err)
	}
}

// 3: a command works once, also for the machine that used it.
func TestSpentTokenIsSpentForGood(t *testing.T) {
	r := newRig(t)
	tok := r.token("berlin-1", "")
	old := r.machine("old")
	_, err := old.join(tok.Token)
	must(t, err)
	_, err = r.machine("fresh").join(r.token("", "berlin-1").Token) // before the old one ever connected
	must(t, err)
	_, err = old.join(tok.Token)
	refused(t, err, "token_used")

	tok = r.token("paris-1", "")
	m := r.machine("m")
	_, err = m.join(tok.Token)
	must(t, err)
	_, err = m.connect(0)
	must(t, err)
	_, err = m.join(tok.Token)
	refused(t, err, "token_used")
}

// 4: machines from one image share a machine id. The second does not become
// the first, not in its first moments and not after its place was taken.
func TestSharedMachineIDTakesNothingOver(t *testing.T) {
	r := newRig(t)
	id := strings.Repeat("d", 64)
	twin := func(boot string) *machine { m := r.machine(boot); m.facts.Machine = id; return m }
	a := twin("a")
	_, err := a.join(r.token("", "").Token)
	must(t, err)
	b, tok := twin("b"), r.token("", "")
	_, err = b.join(tok.Token)
	if ref := refused(t, err, "already_node"); !strings.Contains(ref.Fix, "--separate") || !strings.Contains(ref.Fix, "--replace") {
		t.Fatal(ref.Fix)
	}
	res, err := b.join(tok.Token, func(q *nodev1.JoinRequest) { q.Separate = true })
	must(t, err)
	if res.NodeId == a.id.NodeID {
		t.Fatal("two machines are one node")
	}
	_, err = a.connect(0)
	must(t, err)
	must(t, func() error { _, err := r.s.Remove(r.ctx, res.NodeId, ""); return err }())

	// Its place is taken: what ran on it belongs to the new machine alone.
	_, err = r.machine("fresh").join(r.token("", a.id.NodeID).Token, func(q *nodev1.JoinRequest) { q.Facts.Machine = id })
	must(t, err)
	r.advance(time.Hour)
	_, err = twin("c").join(r.token("", "").Token)
	refused(t, err, "already_node")
}

// The machine that was turned away as a copy is the node once an admin says so.
func TestReplacedNodeIsNoCopy(t *testing.T) {
	r := newRig(t)
	a, _ := r.joined("berlin-1")
	b := r.machine("b")
	b.id, b.root = a.id, a.root
	_, err := b.connect(0)
	refused(t, err, "duplicate")
	_, err = b.join(r.token("", "berlin-1").Token)
	must(t, err)
	_, err = b.connect(0)
	must(t, err)
	eventually(t, "ready", func() bool { n := r.node("berlin-1"); return n.State == StateReady && len(n.Warnings) == 0 })
}

// 23: with the authority unreadable nothing is overwritten, and no node is taken for removed.
func TestUnreadableAuthorityIsKept(t *testing.T) {
	r := newRig(t)
	m, cut := r.joined("berlin-1")
	cut()
	r.close()
	master, _, _, err := secrets.LoadMasterKey(t.TempDir(), func(string) string { return "" }) // not the key it was written with
	must(t, err)
	wrong, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(r.ctx, sqlite.Options{Path: filepath.Join(r.dir, "k.db"), Secrets: wrong})
	must(t, err)
	before, err := st.GetRecord(r.ctx, kindAuthority, authorityID)
	must(t, err)
	o := r.o
	o.Store, o.Config, o.Logger = st, config.NewResolver(st.ConfigStore(), nil), slog.New(slog.DiscardHandler)
	s := New(o)
	if err := s.Start(r.ctx); err == nil || !strings.Contains(err.Error(), "master key") {
		t.Fatal(err)
	}
	var p *Problem
	if _, err := s.CreateToken(r.ctx, NewToken{Name: "x"}); !errors.As(err, &p) || p.Code != "nodes_not_loaded" || !strings.Contains(p.Detail, "restart") {
		t.Fatalf("made a command: %v", err)
	}
	if after, err := st.GetRecord(r.ctx, kindAuthority, authorityID); err != nil || string(after.Data) != string(before.Data) {
		t.Fatalf("the authority was overwritten: %v", err)
	}
	if !s.Has(m.id.NodeID) {
		t.Fatal("its node counts as removed")
	}
	if _, err := s.List(r.ctx); err == nil {
		t.Fatal("says there are no nodes")
	}
	c := s.Conn(m.id.NodeID, "gvisor")
	r.s = s
	if _, err := r.containers(m.id.NodeID).List(r.ctx, connect.NewRequest(&containerv1.ListRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("a call to %s: %v", c.BaseURL, err)
	}
	must(t, st.Close())
	r.open() // the right key again
	_, err = m.connect(0)
	must(t, err)
}

// Strangers who hold connections open cannot keep a node out, and none is held for
// ever: neither when they take every place, nor when they take all that one address
// gets, which a node shares with what runs on it.
func TestStrangersCannotHoldTheDoor(t *testing.T) {
	t.Run("every place", func(t *testing.T) { holdTheDoor(t, 4, 6) })
	t.Run("all of one address", func(t *testing.T) { holdTheDoor(t, 64, 2*maxIndex+2) })
}

func holdTheDoor(t *testing.T, most, held int) {
	r := newRig(t)
	r.set("cluster.listen.max_pending", most)
	r.set("cluster.dial.timeout", 1000)
	tok := r.token("berlin-1", "")
	x := r.machine("x")
	x.root = r.root()
	var last func(string) error
	for range held {
		c, _, err := x.dial()
		must(t, err)
		defer func() { _ = c.Close() }()
		cl := &http.Client{Transport: link.Single(c)}
		last = func(p string) error {
			res, err := cl.Get("http://x" + p)
			if err != nil {
				return err
			}
			_, err = io.Copy(io.Discard, res.Body)
			return errors.Join(err, res.Body.Close())
		}
	}
	m := r.machine("m")
	_, err := m.join(tok.Token)
	must(t, err)
	_, err = m.connect(0)
	must(t, err)
	// This one stays busy, so no idle limit catches it.
	must(t, last("/time"))
	eventually(t, "a connection that proves nothing ends", func() bool { return last("/time") != nil })
	eventually(t, "the node stays", func() bool { return r.node("berlin-1").State == StateReady })
}

// The port closes when the last open command expires, not at the next cleanup.
func TestPortClosesWithTheLastCommand(t *testing.T) {
	r := newRig(t)
	r.token("", "")
	if !r.s.Listener(r.ctx).Open {
		t.Fatal("closed while a command is open")
	}
	r.advance(61 * time.Minute)
	eventually(t, "closed", func() bool { return !r.s.Listener(r.ctx).Open })
}

// 16: what is removed how is what the admin agreed to, whatever the connection does meanwhile.
func TestRemoveDoesWhatWasAgreed(t *testing.T) {
	r := newRig(t)
	code := func(err error) string {
		var p *Problem
		if errors.As(err, &p) {
			return p.Code
		}
		return ""
	}
	m, cut := r.joined("berlin-1")
	r.work.put(m.id.NodeID, Work{Kind: "sandbox", Name: "a", Running: true})
	cut()
	eventually(t, "it is gone for a moment", func() bool { return r.s.Reach(m.id.NodeID) != nil })
	if _, err := r.s.Remove(r.ctx, "berlin-1", ""); code(err) != "node_reconnecting" {
		t.Fatalf("a node that is reconnecting: %v", err)
	}
	if _, err := r.s.Remove(r.ctx, "berlin-1", RemoveDelete); code(err) != "node_unreachable" {
		t.Fatalf("nothing can be deleted there now: %v", err)
	}
	if n := r.node("berlin-1"); n.Cordoned || len(r.work.lost)+len(r.work.gone) != 0 {
		t.Fatalf("a refused removal changed something: %+v", n)
	}
	_, err := m.connect(0)
	must(t, err)

	r.work.fail = errors.New("the machine\x1b[2J says no")
	_, err = r.s.Remove(r.ctx, "berlin-1", RemoveDelete)
	if code(err) != "node_work_stays" || !strings.Contains(err.Error(), "says no") || strings.Contains(err.Error(), "\x1b") || !strings.Contains(err.Error(), "--leave-work") {
		t.Fatal(err)
	}
	left, err := r.s.Remove(r.ctx, "berlin-1", RemoveLeave) // connected, and no longer trusted
	must(t, err)
	if !strings.Contains(left, "1 of its sandboxes and services may still run") || !slices.Equal(r.work.lost, []string{m.id.NodeID}) || len(r.work.gone) != 0 {
		t.Fatalf("left %q, lost %v, deleted %v", left, r.work.lost, r.work.gone)
	}
	_, err = m.connect(0)
	refused(t, err, "removed")
}

// A machine that got its certificate and never connected can be taken off the list.
func TestRemoveNeverConnected(t *testing.T) {
	r := newRig(t)
	_, err := r.machine("a").join(r.token("berlin-1", "").Token)
	must(t, err)
	_, err = r.s.Remove(r.ctx, "berlin-1", "")
	must(t, err)
}

// 13: a call to a node that never answers ends, and says that nobody knows how it went.
func TestCallWithoutAnswerEnds(t *testing.T) {
	r := newRig(t)
	r.set("cluster.call.max_time", 1000)
	m, _ := r.joined("berlin-1")
	m.block = make(chan struct{})
	defer close(m.block)
	start := time.Now()
	_, err := r.containers(m.id.NodeID).Stop(context.WithoutCancel(r.ctx), connect.NewRequest(&containerv1.StopRequest{}))
	var unknown *Unknown
	if !errors.As(err, &unknown) || !strings.Contains(err.Error(), "cluster.call.max_time") || time.Since(start) > 10*time.Second {
		t.Fatalf("after %s: %v", time.Since(start), err)
	}
	if !r.s.connected(r.member("berlin-1")) {
		t.Fatal("one slow call ended the connection")
	}
}

// A drain that hangs on one node does not hold up another's.
func TestDrainsDoNotWaitForEachOther(t *testing.T) {
	r := newRig(t)
	a, _ := r.joined("berlin-1")
	b, _ := r.joined("paris-1")
	hang := make(chan struct{})
	defer close(hang)
	for _, m := range []*machine{a, b} {
		r.work.put(m.id.NodeID, Work{Kind: "sandbox", Name: "x", Running: true, InUse: true})
		must(t, r.s.StartDrain(r.ctx, m.id.NodeID, false))
	}
	r.work.mu.Lock()
	r.work.hang = map[string]chan struct{}{a.id.NodeID: hang}
	r.work.mu.Unlock()
	time.Sleep(300 * time.Millisecond)                        // the first one hangs by now
	r.work.put(b.id.NodeID, Work{Kind: "sandbox", Name: "x"}) // nothing runs there any more
	eventually(t, "the other is drained", func() bool { return r.node("paris-1").State == StateDrained })
	if st := r.node("berlin-1").State; st != StateDraining {
		t.Fatal(st)
	}
}

// Readers count bytes in signed numbers.
func TestUsageFitsSignedNumbers(t *testing.T) {
	u := UsageOf(&nodev1.HeartbeatResponse{MemoryTotal: math.MaxUint64, MemoryAvailable: math.MaxUint64, DiskTotal: math.MaxUint64, DiskFree: math.MaxUint64})
	if int64(u.MemoryTotal) < 0 || int64(u.MemoryAvailable) < 0 || int64(u.DiskTotal) < 0 || int64(u.DiskFree) < 0 { //nolint:gosec // that is the point
		t.Fatalf("%+v", u)
	}
}

// An authority that ran out makes room for the next one, and is announced before.
func TestAuthorityEnds(t *testing.T) {
	r := newRig(t)
	r.joined("berlin-1")
	if _, soon := r.s.Expiring(); soon {
		t.Fatal("warns ten years early")
	}
	old := r.root()
	r.advance(10*365*24*time.Hour - 24*time.Hour)
	if _, soon := r.s.Expiring(); !soon {
		t.Fatal("no warning a day before")
	}
	r.advance(48 * time.Hour)
	m := r.machine("again")
	_, err := m.join(r.token("", "berlin-1").Token)
	must(t, err)
	if r.root() == old {
		t.Fatal("still the authority that ran out")
	}
	_, err = m.connect(0)
	must(t, err)
}
