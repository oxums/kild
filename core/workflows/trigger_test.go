package workflows

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oxums/kild/core/queue"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/store/sqlite"
)

// dying is the queue of a Kild that is killed at one of its writes. To look and find no message is no write.
type dying struct {
	queue.Queue
	k *killer
}

func (q dying) Receive(ctx context.Context, name string, n int, hidden time.Duration) ([]queue.Message, error) {
	if q.k.isDead() {
		return nil, errKilled
	}
	l, err := q.Queue.Receive(ctx, name, n, hidden)
	if len(l) > 0 && err == nil {
		err = q.k.do(func() error { return nil }) // the queue has given them away, whether or not Kild hears it
	}
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (q dying) Ack(ctx context.Context, name string, m queue.Message) error {
	return q.k.do(func() error { return q.Queue.Ack(ctx, name, m) })
}

func (q dying) Nack(ctx context.Context, name string, m queue.Message, after time.Duration, why string) error {
	return q.k.do(func() error { return q.Queue.Nack(ctx, name, m, after, why) })
}

func (q dying) Extend(ctx context.Context, name string, l []queue.Message, hidden time.Duration) (held int, err error) {
	err = q.k.do(func() error { held, err = q.Queue.Extend(ctx, name, l, hidden); return err })
	return held, err
}

func openStore(t *testing.T) store.Store {
	t.Helper()
	st, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// inQueue is how many messages of a queue wait, are being worked on and are dead.
func inQueue(t *testing.T, st store.Store, name string) (ready, held, dead int) {
	t.Helper()
	l, err := st.QueueStats(context.Background(), env+"/", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range l {
		if x.Queue == queue.Scoped(env, name) {
			return int(x.Ready + x.Delayed), int(x.Inflight), int(x.Dead)
		}
	}
	return 0, 0, 0
}

// Wherever Kild is killed between taking messages from a queue, storing their runs and giving the messages back, each
// one starts one run of both workflows that read the queue. One that no run can be made of holds up none of the others.
func TestKillLosesNoMessage(t *testing.T) {
	t.Parallel()
	st := openStore(t)
	play := func(at int, after bool) (writes int) {
		w := newWorld(t, 0, map[string]any{"queue.poll.interval": 10, "queue.retry.base": 0, "workflows.step.max_result": 1024})
		name := fmt.Sprintf("orders-%d", at)
		var later atomic.Int64
		q := &queue.Table{Store: st, Config: w.cfg, Now: func() time.Time { return time.Now().Add(time.Duration(later.Load())) }}
		for _, flow := range []string{"bill", "ship"} {
			w.flow(flow, func(c *C) (any, error) { return c.Run("a", says(1)) }, Trigger{Queue: name})
		}
		k := &killer{at: at, after: after}
		w.wrap = func(db DB) DB { k.DB = db; return k }
		w.queue = dying{q, k}
		ids, err := q.Send(t.Context(), queue.Scoped(env, name), []string{`{"order":1}`, `"` + strings.Repeat("x", 2000) + `"`, "no JSON"}, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		w.up()
		_ = w.e.Refresh(prj, env, svc)
		settled := func() bool {
			ready, held, _ := inQueue(t, st, name)
			return ready+held == 0
		}
		w.until("the messages to be gone", func() bool { return k.isDead() || settled() })
		if k.spare() {
			w.stop()
			later.Store(int64(time.Hour)) // what it had taken is there again
			w.wrap, w.queue = nil, q
			w.up().describe()
			w.until("the messages to be gone after the kill", settled)
		}
		w.quiet()
		w.check()
		for _, flow := range []string{"bill", "ship"} {
			for _, id := range []string{ids[0], ids[2]} {
				if n := w.count(`SELECT count(*) FROM runs WHERE name = ? AND key LIKE '%' || ?`, flow, id); n != 1 {
					t.Errorf("killed at %d (after %v): %d runs of %s for one message, want 1", at, after, n, flow)
				}
			}
		}
		if n := w.count(`SELECT count(*) FROM runs`); n != 4 {
			t.Errorf("killed at %d (after %v): %d runs, want 4", at, after, n)
		}
		if _, _, dead := inQueue(t, st, name); dead != 1 {
			t.Errorf("killed at %d (after %v): %d dead messages, want the one that is too large", at, after, dead)
		}
		w.stop()
		return k.writes()
	}
	n := play(0, false)
	for at := 1; at <= n; at++ {
		play(at, true) // what is stored then is the same as before the next one
	}
}

// These messages are delivered once and never again. While the disk fails, and while the line of their workflow is
// full, none of them is lost: what was taken stays hidden for as long as it takes, and the others are left alone.
func TestMessagesWaitForRoom(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0, map[string]any{"queue.poll.interval": 10, "queue.default.visibility_timeout": 1000, "workflows.limit.max_waiting": 2})
	st, gate := openStore(t), make(chan struct{})
	q := &queue.Table{Store: st, Config: w.cfg}
	w.queue = q
	w.limited("pack", rules{Limit: &WorkflowLimit{AtOnce: 1}}, func(c *C) (any, error) {
		return c.Run("a", func() (any, error) { <-gate; return nil, nil })
	}, Trigger{Queue: "orders"})
	var broken atomic.Bool
	var failed atomic.Int32
	w.wrap = func(db DB) DB {
		return &sick{DB: db, bad: func(_ string, write bool) error {
			if write && broken.Load() {
				failed.Add(1)
				return errDisk
			}
			return nil
		}}
	}
	w.up().describe()
	w.quiet()
	broken.Store(true)
	if _, err := q.Send(t.Context(), queue.Scoped(env, "orders"), []string{"1", "2", "3", "4", "5"}, 1, 0); err != nil {
		t.Fatal(err)
	}
	w.until("the disk to fail for longer than a message stays hidden", func() bool { return failed.Load() >= 6 })
	if ready, held, dead := inQueue(t, st, "orders"); ready != 3 || held != 2 || dead != 0 {
		t.Fatalf("while the disk fails %d messages wait, %d are held and %d are lost, want 3, 2 and 0", ready, held, dead)
	}
	broken.Store(false)
	w.until("one run to have the place and two to wait", func() bool { return w.count(`SELECT count(*) FROM turns`) == 3 })
	for range 3 { // it looks again each second
		time.Sleep(time.Second)
		if ready, held, dead := inQueue(t, st, "orders"); ready != 2 || held != 0 || dead != 0 {
			t.Fatalf("while the line is full %d messages wait, %d are held and %d are lost, want 2, 0 and 0", ready, held, dead)
		}
	}
	close(gate)
	w.until("the end of all", func() bool { return w.done() == 5 })
	if ready, held, dead := inQueue(t, st, "orders"); ready+held+dead != 0 {
		t.Errorf("at the end %d messages wait, %d are held and %d are lost", ready, held, dead)
	}
	w.quiet()
	w.check()
}

// The example in GitHub's own documentation. Everything about a call that GitHub does not sign may be another one when
// somebody sends it again, and it stays the same call.
func TestCallOfGitHub(t *testing.T) {
	check := func(body string, h http.Header) (string, error) {
		return CheckHook(HookGitHub, []string{"It's a Secret to Everybody"}, h, []byte(body), time.Minute, time.Now())
	}
	h := http.Header{"X-Hub-Signature-256": {"sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"}}
	key, err := check("Hello, World!", h)
	if err != nil || key == "" {
		t.Fatalf("GitHub's example: %q %v", key, err)
	}
	h.Set("X-Hub-Signature-256", strings.ToUpper(h.Get("X-Hub-Signature-256"))[7:])
	h.Set("X-Hub-Signature-256", "sha256="+h.Get("X-Hub-Signature-256"))
	for _, name := range []string{"X-GitHub-Delivery", "Webhook-Id", "Idempotency-Key"} {
		h.Set(name, "another one")
	}
	if again, err := check("Hello, World!", h); err != nil || again != key {
		t.Errorf("sent again it is %q and not %q: %v", again, key, err)
	}
	if _, err := check("Hello, World?", h); err == nil {
		t.Error("another body has the same signature")
	}
}
