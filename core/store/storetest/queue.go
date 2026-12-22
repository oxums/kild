package storetest

import (
	"errors"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// testQueue covers the table-backed queue: send, receive with a visibility
// timeout, ack, nack with retry delay, dead-lettering (by nack and by an
// expired last lease), lost leases, stats by prefix, redrive and purge.
func testQueue(t *testing.T, s store.Store) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	q, other := "env_a/orders", "env_b/orders"
	msgs := []*store.QueueMessage{{Queue: q, Body: `{"n":1}`, MaxAttempts: 2}, {Queue: q, Body: `{"n":2}`, MaxAttempts: 1}, {Queue: other, Body: "x", MaxAttempts: 3}}
	must(t, s.SendQueueMessages(ctx, msgs))
	if msgs[0].ID == "" || msgs[0].State != store.QueueReady {
		t.Fatalf("send fills id and state: %+v", msgs[0])
	}

	got, err := s.ReceiveQueueMessages(ctx, q, "r1", 10, at.Add(time.Second), time.Minute)
	must(t, err)
	if len(got) != 2 || got[0].ID != msgs[0].ID || got[0].Attempts != 1 || got[0].State != store.QueueInflight {
		t.Fatalf("receive leases both, oldest first: %+v", got)
	}
	if again, _ := s.ReceiveQueueMessages(ctx, q, "r2", 10, at.Add(2*time.Second), time.Minute); len(again) != 0 {
		t.Fatalf("leased messages are hidden: %+v", again)
	}
	// Wrong receipt: the lease is someone else's.
	if err := s.AckQueueMessage(ctx, got[0].ID, "nope"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("ack with a foreign receipt: %v", err)
	}
	// Nack the first: ready again after its delay; nack the second (out of attempts): dead.
	must(t, s.NackQueueMessage(ctx, got[0].ID, "r1", at.Add(10*time.Second), "boom"))
	must(t, s.NackQueueMessage(ctx, got[1].ID, "r1", at.Add(10*time.Second), "boom"))
	if early, _ := s.ReceiveQueueMessages(ctx, q, "r3", 10, at.Add(5*time.Second), time.Minute); len(early) != 0 {
		t.Fatalf("a nacked message waits for its retry delay: %+v", early)
	}
	st, err := s.QueueStats(ctx, "env_a/", at.Add(5*time.Second))
	must(t, err)
	if len(st) != 1 || st[0].Queue != q || st[0].Delayed != 1 || st[0].Dead != 1 || st[0].Ready != 0 || st[0].OldestReadyAt == nil {
		t.Fatalf("stats by prefix: %+v", st)
	}
	// Second attempt, then the lease expires on the last attempt: dead at the next receive.
	got, err = s.ReceiveQueueMessages(ctx, q, "r4", 10, at.Add(11*time.Second), time.Second)
	must(t, err)
	if len(got) != 1 || got[0].Attempts != 2 || got[0].LastError != "boom" {
		t.Fatalf("retry after the delay: %+v", got)
	}
	if none, _ := s.ReceiveQueueMessages(ctx, q, "r5", 10, at.Add(13*time.Second), time.Minute); len(none) != 0 {
		t.Fatalf("an expired lease out of attempts is not delivered again: %+v", none)
	}
	dead, err := s.ListQueueMessages(ctx, q, store.QueueDead, store.Page{})
	must(t, err)
	if len(dead.Items) != 2 {
		t.Fatalf("both dead: %+v", dead.Items)
	}
	n, err := s.RedriveQueueMessages(ctx, q, []string{dead.Items[0].ID})
	must(t, err)
	if n != 1 {
		t.Fatalf("redrive one: %d", n)
	}
	got, err = s.ReceiveQueueMessages(ctx, q, "r6", 10, time.Now().Add(time.Second), time.Minute)
	must(t, err)
	if len(got) != 1 || got[0].Attempts != 1 {
		t.Fatalf("a redriven message starts its attempts over: %+v", got)
	}
	must(t, s.AckQueueMessage(ctx, got[0].ID, "r6"))
	if err := s.AckQueueMessage(ctx, got[0].ID, "r6"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second ack: %v", err)
	}
	// A longer lease keeps a message hidden; only the one who holds it can ask.
	held := []*store.QueueMessage{{Queue: q, Body: "long", MaxAttempts: 3}, {Queue: q, Body: "long too", MaxAttempts: 3}}
	must(t, s.SendQueueMessages(ctx, held))
	late := time.Now().Add(time.Second)
	got, err = s.ReceiveQueueMessages(ctx, q, "r9", 10, late, time.Minute)
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("two to hold: %+v", got)
	}
	ids := []string{got[0].ID, got[1].ID}
	if n, err := s.ExtendQueueMessages(ctx, ids, "r9", late.Add(20*time.Minute)); err != nil || n != 2 {
		t.Fatalf("extend: %d %v", n, err)
	}
	if n, err := s.ExtendQueueMessages(ctx, ids, "r1", late.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("extend with another receipt: %d %v", n, err)
	}
	if again, _ := s.ReceiveQueueMessages(ctx, q, "r10", 10, late.Add(19*time.Minute), time.Minute); len(again) != 0 {
		t.Fatalf("delivered twice: %+v", again)
	}
	must(t, s.AckQueueMessage(ctx, ids[0], "r9"))
	if n, err := s.ExtendQueueMessages(ctx, ids, "r9", late.Add(20*time.Minute)); err != nil || n != 1 {
		t.Fatalf("extend after an ack: %d %v", n, err)
	}
	must(t, s.AckQueueMessage(ctx, ids[1], "r9"))
	// An expired lease with attempts left is delivered again (at least once).
	got, err = s.ReceiveQueueMessages(ctx, other, "r7", 1, at.Add(time.Second), time.Second)
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("other queue: %+v", got)
	}
	again, err := s.ReceiveQueueMessages(ctx, other, "r8", 1, at.Add(3*time.Second), time.Second)
	must(t, err)
	if len(again) != 1 || again[0].Attempts != 2 {
		t.Fatalf("redelivery after the visibility timeout: %+v", again)
	}
	if err := s.AckQueueMessage(ctx, got[0].ID, "r7"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the first consumer's lease is gone: %v", err)
	}
	n, err = s.PurgeQueueMessages(ctx, q, "")
	must(t, err)
	if n != 1 {
		t.Fatalf("purge removes the dead one left: %d", n)
	}
}
