package queue_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

func TestBackoffDoublesAndCaps(t *testing.T) {
	for _, c := range []struct {
		n    int
		want time.Duration
	}{{0, time.Second}, {1, time.Second}, {2, 2 * time.Second}, {4, 8 * time.Second}, {30, time.Minute}} {
		if got := queue.Backoff(time.Second, time.Minute, c.n); got != c.want {
			t.Errorf("attempt %d: %s, want %s", c.n, got, c.want)
		}
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"orders", "email.send", "a-b_c9"} {
		if err := queue.ValidName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Orders", "-x", "a/b", "a b"} {
		if queue.ValidName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTableSendReceiveAckNackAndWake(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	q := &queue.Table{Store: st}
	name := queue.Scoped("env_x", "jobs")
	woke := q.Wait(name)
	if _, err := q.Send(ctx, name, []string{"a", "b"}, 2, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-woke:
	case <-time.After(time.Second):
		t.Fatal("a send wakes the queue's waiters")
	}
	if _, err := q.Send(ctx, "env_x/Bad Name", []string{"a"}, 0, 0); err == nil {
		t.Fatal("bad names are refused")
	}
	got, err := q.Receive(ctx, name, 10, time.Minute)
	if err != nil || len(got) != 2 {
		t.Fatalf("receive: %v %+v", err, got)
	}
	if err := q.Ack(ctx, name, got[0]); err != nil {
		t.Fatal(err)
	}
	if err := q.Nack(ctx, name, got[1], 0, "try again"); err != nil {
		t.Fatal(err)
	}
	again, err := q.Receive(ctx, name, 10, time.Minute)
	if err != nil || len(again) != 1 || again[0].Attempts != 2 || again[0].LastError != "try again" {
		t.Fatalf("redelivery: %v %+v", err, again)
	}
	if err := q.Nack(ctx, name, again[0], 0, "still failing"); err != nil {
		t.Fatal(err)
	}
	if none, _ := q.Receive(ctx, name, 10, time.Minute); len(none) != 0 {
		t.Fatalf("out of attempts: dead, not delivered: %+v", none)
	}
	if err := q.Ack(ctx, name, again[0]); !queue.IsLost(err) {
		t.Fatalf("ack after nack: %v", err)
	}
}
