package builtin

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// clock is a settable test clock.
type clock struct{ ms atomic.Int64 }

func (c *clock) now() time.Time            { return time.UnixMilli(c.ms.Load()) }
func (c *clock) add(d time.Duration)       { c.ms.Add(d.Milliseconds()) }
func newClock() *clock                     { c := &clock{}; c.ms.Store(1_700_000_000_000); return c }
func req[T any](m *T) *connect.Request[T]  { return connect.NewRequest(m) }
func out(b string) *queuev1.OutMessage     { return &queuev1.OutMessage{Body: []byte(b)} }
func gout(b, g string) *queuev1.OutMessage { return &queuev1.OutMessage{Body: []byte(b), Group: g} }

type rig struct {
	t   *testing.T
	e   *Engine
	db  *projdb.Manager
	c   *clock
	dir string
	cfg *config.Resolver
	q   string
}

func newRig(t *testing.T, s *queuev1.Settings, set map[string]any) *rig {
	t.Helper()
	dir := t.TempDir()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	r := &rig{t: t, dir: dir, cfg: cfg, c: newClock(), q: "prj_test/res_01jabcdefghjkmnpqrstvwxyz0"}
	r.open()
	if s == nil {
		s = &queuev1.Settings{}
	}
	if _, err := r.e.Ensure(context.Background(), req(&queuev1.EnsureRequest{Queue: r.q, Settings: s})); err != nil {
		t.Fatal(err)
	}
	return r
}

// open (re)starts the engine on the same directory, as a restart does.
func (r *rig) open() {
	r.db = projdb.New(projdb.Options{Dir: filepath.Join(r.dir, "appdata"), Config: r.cfg})
	r.e = NewEngine(r.db, r.cfg, "builtin")
	r.e.Now = r.c.now
	db := r.db
	r.t.Cleanup(func() { _ = db.Close() })
}

func (r *rig) pub(msgs ...*queuev1.OutMessage) []string {
	r.t.Helper()
	res, err := r.e.Publish(context.Background(), req(&queuev1.PublishRequest{Queue: r.q, Messages: msgs}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg.Ids
}

func (r *rig) pull(n uint32, vis uint32) []*queuev1.Message {
	r.t.Helper()
	res, err := r.e.Pull(context.Background(), req(&queuev1.PullRequest{Queue: r.q, Max: n, VisibilityMs: vis}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg.Messages
}

func (r *rig) ack(receipts ...string) []queuev1.AckStatus {
	r.t.Helper()
	res, err := r.e.Ack(context.Background(), req(&queuev1.AckRequest{Queue: r.q, Receipts: receipts}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg.Statuses
}

func (r *rig) nack(receipt string, delay int64, why string) *queuev1.NackResponse {
	r.t.Helper()
	res, err := r.e.Nack(context.Background(), req(&queuev1.NackRequest{Queue: r.q, Receipt: receipt, DelayMs: delay, Error: why}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg
}

func (r *rig) stats() *queuev1.StatsResponse {
	r.t.Helper()
	res, err := r.e.Stats(context.Background(), req(&queuev1.StatsRequest{Queue: r.q}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg
}

// counted compares the counters with a scan of the table.
func (r *rig) counted() {
	r.t.Helper()
	s := r.stats()
	var got [4]uint64
	err := r.db.Read(context.Background(), "prj_test", FileName("res_01jabcdefghjkmnpqrstvwxyz0"), func(q projdb.Querier) error {
		rows, err := q.QueryContext(context.Background(), `SELECT state, COUNT(*) FROM messages GROUP BY state`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var st int
			var n uint64
			if err := rows.Scan(&st, &n); err != nil {
				return err
			}
			got[st] = n
		}
		return rows.Err()
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if s.Ready != got[1] || s.Inflight != got[2] || s.Dead != got[3] {
		r.t.Fatalf("counters ready %d inflight %d dead %d, table %v", s.Ready, s.Inflight, s.Dead, got[1:])
	}
}

// Edge case 1: a consumer dies after its work and before its ack.
func TestRedeliveryAfterTimeout(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 1000}, nil)
	r.pub(out("job"))
	first := r.pull(1, 0)
	if len(first) != 1 {
		t.Fatalf("pull: %v", first)
	}
	r.c.add(999 * time.Millisecond)
	if got := r.pull(1, 0); len(got) != 0 {
		t.Fatalf("redelivered before the visibility timeout: %v", got)
	}
	r.c.add(time.Millisecond)
	again := r.pull(1, 0)
	if len(again) != 1 || again[0].Id != first[0].Id || again[0].Attempts != 2 || again[0].Receipt == first[0].Receipt {
		t.Fatalf("redelivery: %v", again)
	}
	r.counted()
}

// Edge case 2: an ack with a receipt from before a redelivery is stale and
// leaves the message with the new consumer.
func TestStaleReceipt(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 100}, nil)
	r.pub(out("job"))
	old := r.pull(1, 0)[0]
	r.c.add(time.Second)
	cur := r.pull(1, 0)[0]
	if st := r.ack(old.Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_STALE {
		t.Fatalf("old receipt: %v", st)
	}
	if s := r.stats(); s.Inflight != 1 {
		t.Fatalf("the message left its new consumer: %v", s)
	}
	_, err := r.e.Nack(context.Background(), req(&queuev1.NackRequest{Queue: r.q, Receipt: old.Receipt, DelayMs: -1}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("nack with the old receipt: %v", err)
	}
	if st := r.ack(cur.Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_ACKED {
		t.Fatalf("current receipt: %v", st)
	}
	// Idempotent: the same ack again is gone, not an error.
	if st := r.ack(cur.Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_GONE {
		t.Fatalf("second ack: %v", st)
	}
	r.counted()
}

// Edge case 3: extend on an expired receipt.
func TestExtendExpired(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 1000}, nil)
	r.pub(out("job"))
	m := r.pull(1, 0)[0]
	res, err := r.e.Extend(context.Background(), req(&queuev1.ExtendRequest{Queue: r.q, Receipt: m.Receipt, VisibilityMs: 5000}))
	if err != nil || res.Msg.VisibleAtMs != r.c.now().UnixMilli()+5000 {
		t.Fatalf("extend: %v %v", res, err)
	}
	r.c.add(5 * time.Second)
	_, err = r.e.Extend(context.Background(), req(&queuev1.ExtendRequest{Queue: r.q, Receipt: m.Receipt, VisibilityMs: 5000}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "ran out") {
		t.Fatalf("extend after expiry: %v", err)
	}
}

// Edge case 4: a message that always fails is dead after the last attempt,
// with its last error; one whose lease runs out on the last attempt too.
func TestDeadLetter(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 1000, MaxAttempts: 3, RetryBaseMs: 100, RetryMaxMs: 150}, nil)
	r.pub(out("poison"), out("lost"))
	for attempt := 1; attempt <= 3; attempt++ {
		ms := r.pull(2, 0)
		var poison *queuev1.Message
		for _, m := range ms {
			if string(m.Body) == "poison" {
				poison = m
			}
		}
		if poison == nil {
			t.Fatalf("attempt %d: poison not delivered: %v", attempt, ms)
		}
		res := r.nack(poison.Receipt, -1, fmt.Sprintf("failure %d", attempt))
		if res.Dead != (attempt == 3) {
			t.Fatalf("attempt %d: dead %v", attempt, res.Dead)
		}
		r.c.add(time.Second) // past the backoff and the "lost" lease
	}
	r.c.add(time.Second)
	if got := r.pull(10, 0); len(got) != 0 { // "lost" ran out on its 3rd lease: dead too
		t.Fatalf("after the last attempts: %v", got)
	}
	s := r.stats()
	if s.Dead != 2 || s.DeadLettered != 2 || s.Ready+s.Inflight != 0 {
		t.Fatalf("stats: %v", s)
	}
	p, err := r.e.Peek(context.Background(), req(&queuev1.PeekRequest{Queue: r.q, State: queuev1.State_STATE_DEAD}))
	if err != nil {
		t.Fatal(err)
	}
	errs := map[string]string{}
	for _, m := range p.Msg.Messages {
		errs[string(m.Body)] = m.LastError
	}
	if errs["poison"] != "failure 3" || !strings.Contains(errs["lost"], "visibility timeout") {
		t.Fatalf("last errors: %v", errs)
	}
	r.counted()
}

// The nack backoff doubles from the base up to the cap.
func TestBackoff(t *testing.T) {
	for _, c := range []struct {
		att  int
		want time.Duration
	}{{1, time.Second}, {2, 2 * time.Second}, {3, 4 * time.Second}, {10, time.Minute}, {500, time.Minute}} {
		if got := Backoff(time.Second, time.Minute, c.att); got != c.want {
			t.Errorf("Backoff(%d) = %s, want %s", c.att, got, c.want)
		}
	}
}

// Edge case 5: one message of a batch is too large: nothing is published.
func TestBatchAtomic(t *testing.T) {
	r := newRig(t, &queuev1.Settings{MaxBodyBytes: 8}, nil)
	_, err := r.e.Publish(context.Background(), req(&queuev1.PublishRequest{Queue: r.q, Messages: []*queuev1.OutMessage{out("ok"), out("ok"), out("too long!")}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "message 2") {
		t.Fatalf("publish: %v", err)
	}
	if s := r.stats(); s.Published != 0 || s.Ready != 0 {
		t.Fatalf("part of the batch was kept: %v", s)
	}
}

// Edge case 6: the same deduplication id inside and after the window.
func TestDedupWindow(t *testing.T) {
	r := newRig(t, &queuev1.Settings{DedupWindowMs: 60_000}, nil)
	a := r.pub(&queuev1.OutMessage{Body: []byte("1"), DedupId: "d"})
	b := r.pub(&queuev1.OutMessage{Body: []byte("2"), DedupId: "d"}, &queuev1.OutMessage{Body: []byte("3"), DedupId: "d"})
	if a[0] != b[0] || b[0] != b[1] {
		t.Fatalf("inside the window: %v %v", a, b)
	}
	r.c.add(60 * time.Second)
	c := r.pub(&queuev1.OutMessage{Body: []byte("4"), DedupId: "d"})
	if c[0] == a[0] {
		t.Fatalf("after the window the id was still deduplicated")
	}
	if s := r.stats(); s.Published != 2 {
		t.Fatalf("published %d, want 2", s.Published)
	}
	// The first message being acked does not reopen the window.
	r.c.add(-30 * time.Second)
	m := r.pull(1, 0)
	r.ack(m[0].Receipt)
	if d := r.pub(&queuev1.OutMessage{Body: []byte("5"), DedupId: "d"}); d[0] != c[0] {
		t.Fatalf("an ack reopened the window: %v vs %v", d, c)
	}
}

// Ordering: one message of a group in flight, in publish order.
func TestOrderedGroup(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 1000}, nil)
	r.pub(gout("a1", "a"), gout("a2", "a"), gout("b1", "b"), out("x"), gout("a3", "a"))
	var order []string
	for range 10 {
		ms := r.pull(10, 0)
		for _, m := range ms {
			order = append(order, string(m.Body))
		}
		groups := map[string]int{}
		for _, m := range ms {
			if m.Group != "" {
				groups[m.Group]++
				if groups[m.Group] > 1 {
					t.Fatalf("two messages of group %s in flight: %v", m.Group, ms)
				}
			}
		}
		for _, m := range ms {
			r.ack(m.Receipt)
		}
		if len(ms) == 0 {
			break
		}
	}
	got := strings.Join(order, ",")
	if !strings.Contains(got, "a1") || strings.Index(got, "a1") > strings.Index(got, "a2") || strings.Index(got, "a2") > strings.Index(got, "a3") || len(order) != 5 {
		t.Fatalf("order: %s", got)
	}
	// A retried head blocks its group until it is delivered again (order kept).
	r.pub(gout("c1", "c"), gout("c2", "c"))
	h := r.pull(10, 0)
	if len(h) != 1 || string(h[0].Body) != "c1" {
		t.Fatalf("group c: %v", h)
	}
	r.nack(h[0].Receipt, 500, "later")
	if got := r.pull(10, 0); len(got) != 0 {
		t.Fatalf("c2 overtook a retried c1: %v", got)
	}
	r.c.add(500 * time.Millisecond)
	if got := r.pull(10, 0); len(got) != 1 || string(got[0].Body) != "c1" {
		t.Fatalf("after the retry delay: %v", got)
	}
	r.counted()
}

// Edge case 7: a dead message at the head of an ordered group: the group continues.
func TestOrderedGroupAfterDead(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 1000, MaxAttempts: 1}, nil)
	r.pub(gout("g1", "g"), gout("g2", "g"), gout("g3", "g"))
	h := r.pull(5, 0)
	if len(h) != 1 || string(h[0].Body) != "g1" {
		t.Fatalf("first: %v", h)
	}
	if res := r.nack(h[0].Receipt, -1, "poison"); !res.Dead {
		t.Fatalf("not dead after its only attempt")
	}
	n := r.pull(5, 0)
	if len(n) != 1 || string(n[0].Body) != "g2" {
		t.Fatalf("after the dead head: %v", n)
	}
	// A head whose lease runs out on its last attempt is dead-lettered and the group goes on.
	r.c.add(2 * time.Second)
	n = r.pull(5, 0)
	if len(n) != 1 || string(n[0].Body) != "g3" {
		t.Fatalf("after the expired head: %v", n)
	}
	// Requeued dead messages take their place again, in order.
	if _, err := r.e.Requeue(context.Background(), req(&queuev1.RequeueRequest{Queue: r.q})); err != nil {
		t.Fatal(err)
	}
	r.ack(n[0].Receipt)
	n = r.pull(5, 0)
	if len(n) != 1 || string(n[0].Body) != "g1" {
		t.Fatalf("after requeue: %v", n)
	}
	r.counted()
}

// Edge case 8: the clock jumps forward or back: a message may come early or
// late, none is lost.
func TestClockJumpNoLoss(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 10_000}, nil)
	r.pub(out("1"), out("2"), &queuev1.OutMessage{Body: []byte("3"), DelayMs: 60_000})
	held := r.pull(2, 0)
	r.c.add(-time.Hour) // back: leases and the delay end an hour later
	if got := r.pull(10, 0); len(got) != 0 {
		t.Fatalf("after a jump back: %v", got)
	}
	if st := r.ack(held[0].Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_ACKED {
		t.Fatalf("ack after the jump: %v", st)
	}
	r.c.add(2 * time.Hour) // forward: the other lease ends early, the delay too
	seen := map[string]bool{}
	for _, m := range r.pull(10, 0) {
		seen[string(m.Body)] = true
		r.ack(m.Receipt)
	}
	if !seen["2"] || !seen["3"] {
		t.Fatalf("lost a message across clock jumps: %v", seen)
	}
	if s := r.stats(); s.Ready+s.Inflight+s.Dead != 0 || s.Acked != 3 {
		t.Fatalf("stats: %v", s)
	}
}

// Edge case 9: a restart with messages in flight: they become visible after their timeout.
func TestRestartInFlight(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 5000}, nil)
	r.pub(out("a"), out("b"))
	held := r.pull(2, 0)
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	r.open()
	if got := r.pull(2, 0); len(got) != 0 {
		t.Fatalf("leases were lost in the restart: %v", got)
	}
	if st := r.ack(held[0].Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_ACKED {
		t.Fatalf("a receipt from before the restart: %v", st)
	}
	r.c.add(5 * time.Second)
	got := r.pull(2, 0)
	if len(got) != 1 || string(got[0].Body) != string(held[1].Body) {
		t.Fatalf("after the timeout: %v", got)
	}
	r.counted()
}

// Edge case 10: the file reaches its quota: publish is refused with the
// setting to raise, while acks and purges still work.
func TestQueueFull(t *testing.T) {
	r := newRig(t, nil, map[string]any{"queue.file.max_bytes": 1 << 20})
	big := bytes.Repeat([]byte("x"), 60_000)
	var full error
	for i := 0; i < 100 && full == nil; i++ {
		_, full = r.e.Publish(context.Background(), req(&queuev1.PublishRequest{Queue: r.q, Messages: []*queuev1.OutMessage{{Body: big}}}))
	}
	if connect.CodeOf(full) != connect.CodeResourceExhausted || !strings.Contains(full.Error(), "queue.file.max_bytes") {
		t.Fatalf("publish into a full file: %v", full)
	}
	ms := r.pull(5, 0)
	if len(ms) == 0 {
		t.Fatal("nothing to pull from a full queue")
	}
	for _, m := range ms {
		if st := r.ack(m.Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_ACKED {
			t.Fatalf("ack in a full queue: %v", st)
		}
	}
	if _, err := r.e.Purge(context.Background(), req(&queuev1.PurgeRequest{Queue: r.q})); err != nil {
		t.Fatalf("purge a full queue: %v", err)
	}
	if _, err := r.e.Publish(context.Background(), req(&queuev1.PublishRequest{Queue: r.q, Messages: []*queuev1.OutMessage{{Body: big}}})); err != nil {
		t.Fatalf("publish after the purge: %v", err)
	}
}

// Edge case 11: purge while consumers hold receipts: their acks do nothing.
func TestPurgeWithReceipts(t *testing.T) {
	r := newRig(t, nil, map[string]any{"queue.builtin.purge_batch": 100})
	msgs := make([]*queuev1.OutMessage, 250)
	for i := range msgs {
		msgs[i] = gout(fmt.Sprint(i), fmt.Sprint(i%3))
	}
	for i := 0; i < len(msgs); i += 100 {
		r.pub(msgs[i:min(i+100, len(msgs))]...)
	}
	held := r.pull(10, 0)
	res, err := r.e.Purge(context.Background(), req(&queuev1.PurgeRequest{Queue: r.q}))
	if err != nil || res.Msg.Deleted != 250 {
		t.Fatalf("purge: %v %v", res, err)
	}
	for _, m := range held {
		if st := r.ack(m.Receipt); st[0] != queuev1.AckStatus_ACK_STATUS_GONE {
			t.Fatalf("ack after purge: %v", st)
		}
		if n := r.nack(m.Receipt, -1, ""); !n.Gone {
			t.Fatalf("nack after purge: %v", n)
		}
	}
	r.counted()
	r.pub(gout("new", "0"))
	if got := r.pull(5, 0); len(got) != 1 {
		t.Fatalf("a group was left blocked by the purge: %v", got)
	}
}

// Edge case 13 (store side): a long poll returns when a message arrives, and
// a client that leaves cancels it without leasing anything.
func TestLongPoll(t *testing.T) {
	r := newRig(t, nil, map[string]any{"queue.builtin.poll": 5000})
	r.e.Now = nil // real time for waiting
	done := make(chan []*queuev1.Message, 1)
	go func() {
		res, err := r.e.Pull(context.Background(), req(&queuev1.PullRequest{Queue: r.q, Max: 1, WaitMs: 10_000}))
		if err != nil {
			t.Error(err)
		}
		done <- res.Msg.GetMessages()
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	r.pub(out("wake"))
	select {
	case got := <-done:
		if len(got) != 1 || time.Since(start) > 2*time.Second {
			t.Fatalf("long poll: %v after %s", got, time.Since(start))
		}
	case <-time.After(4 * time.Second):
		t.Fatal("a publish did not wake the waiting pull")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	_, err := r.e.Pull(ctx, req(&queuev1.PullRequest{Queue: r.q, Max: 1, WaitMs: 10_000}))
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("a pull whose client left: %v", err)
	}
	if s := r.stats(); s.Inflight != 1 { // only the first pull's message
		t.Fatalf("stats: %v", s)
	}
}

// Edge case 16: stats are counters, kept right through every operation, and
// the oldest-message query reads one index entry.
func TestStatsCounters(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 100, MaxAttempts: 2}, nil)
	for i := range 20 {
		batch := make([]*queuev1.OutMessage, 100)
		for j := range batch {
			batch[j] = gout(fmt.Sprint(i*100+j), map[bool]string{true: "", false: fmt.Sprint(j % 7)}[j%2 == 0])
		}
		r.pub(batch...)
	}
	for round := range 6 {
		ms := r.pull(300, 0)
		for i, m := range ms {
			switch (i + round) % 4 {
			case 0:
				r.ack(m.Receipt)
			case 1:
				r.nack(m.Receipt, 0, "again")
			case 2: // left to run out
			case 3:
				if _, err := r.e.Kill(context.Background(), req(&queuev1.KillRequest{Queue: r.q, Ids: []string{m.Id}})); err != nil {
					t.Fatal(err)
				}
			}
		}
		r.c.add(200 * time.Millisecond)
		r.counted()
	}
	if _, err := r.e.Requeue(context.Background(), req(&queuev1.RequeueRequest{Queue: r.q})); err != nil {
		t.Fatal(err)
	}
	r.counted()
	var plan string
	err := r.db.Read(context.Background(), "prj_test", FileName("res_01jabcdefghjkmnpqrstvwxyz0"), func(q projdb.Querier) error {
		rows, err := q.QueryContext(context.Background(), `EXPLAIN QUERY PLAN SELECT created_at FROM messages WHERE state = 1 ORDER BY seq LIMIT 1`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a, b, c int
			var d string
			if err := rows.Scan(&a, &b, &c, &d); err != nil {
				return err
			}
			plan += d + ";"
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "messages_state") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("the oldest-message query scans or sorts: %s", plan)
	}
	// Peek pages by sequence.
	seen, after := 0, uint64(0)
	for {
		p, err := r.e.Peek(context.Background(), req(&queuev1.PeekRequest{Queue: r.q, AfterSeq: after, Limit: 333}))
		if err != nil {
			t.Fatal(err)
		}
		seen += len(p.Msg.Messages)
		if p.Msg.NextSeq == 0 {
			break
		}
		after = p.Msg.NextSeq
	}
	s := r.stats()
	if uint64(seen) != s.Ready+s.Inflight+s.Dead { //nolint:gosec // small
		t.Fatalf("peek saw %d, stats %v", seen, s)
	}
}

// Edge case 17: a binary body.
func TestBinaryBody(t *testing.T) {
	r := newRig(t, nil, nil)
	body := []byte{0, 1, 0xff, 0xc3, 0x28, 0}
	r.pub(&queuev1.OutMessage{Body: body, ContentType: "application/octet-stream"}, &queuev1.OutMessage{})
	got := r.pull(2, 0)
	if len(got) != 2 || !bytes.Equal(got[0].Body, body) || got[1].Body == nil || len(got[1].Body) != 0 {
		t.Fatalf("bodies: %v", got)
	}
}

// Edge case 18 (store side): a backup taken with messages in flight restores
// them as visible once their lease ends.
func TestBackupRestore(t *testing.T) {
	r := newRig(t, &queuev1.Settings{VisibilityMs: 1000}, nil)
	r.pub(out("a"), out("b"))
	r.pull(1, 0)
	dest := filepath.Join(t.TempDir(), "q.db")
	if err := r.db.Backup(context.Background(), "prj_test", FileName("res_01jabcdefghjkmnpqrstvwxyz0"), dest); err != nil {
		t.Fatal(err)
	}
	r2 := newRig(t, nil, nil)
	r2.c = r.c
	r2.e.Now = r.c.now
	if err := r2.db.Delete(context.Background(), "prj_test", FileName("res_01jabcdefghjkmnpqrstvwxyz0")); err != nil {
		t.Fatal(err)
	}
	p, _ := r2.db.Path("prj_test", FileName("res_01jabcdefghjkmnpqrstvwxyz0"))
	if err := copyFile(dest, p); err != nil {
		t.Fatal(err)
	}
	r2.open()
	r2.e.Now = r.c.now
	r.c.add(time.Second)
	if got := r2.pull(5, 0); len(got) != 2 {
		t.Fatalf("restored: %v", got)
	}
}

// Group commit: concurrent publishes all land, each with its own ids.
func TestConcurrentPublish(t *testing.T) {
	r := newRig(t, nil, nil)
	var wg sync.WaitGroup
	ids := make([][]string, 40)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := r.e.Publish(context.Background(), req(&queuev1.PublishRequest{Queue: r.q, Messages: []*queuev1.OutMessage{out("a"), out("b")}}))
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = res.Msg.Ids
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, l := range ids {
		for _, id := range l {
			if seen[id] {
				t.Fatalf("id %s twice", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 80 || r.stats().Ready != 80 {
		t.Fatalf("published %d", len(seen))
	}
}

func TestMissingQueue(t *testing.T) {
	r := newRig(t, nil, nil)
	_, err := r.e.Publish(context.Background(), req(&queuev1.PublishRequest{Queue: "prj_test/res_01other", Messages: []*queuev1.OutMessage{out("x")}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("publish to a queue never ensured: %v", err)
	}
	if _, err := r.e.Delete(context.Background(), req(&queuev1.DeleteRequest{Queue: r.q})); err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.Stats(context.Background(), req(&queuev1.StatsRequest{Queue: r.q})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("stats of a deleted queue: %v", err)
	}
}

func copyFile(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	return os.WriteFile(to, b, 0o600)
}
