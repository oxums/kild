package events_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

var ctx = context.Background()

func setup(t *testing.T, file map[string]any) (store.Store, *events.Bus) {
	t.Helper()
	cfg := config.NewResolver(nil, file)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bus, err := events.New(ctx, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bus.Close)
	return st, bus
}

func ev(topic string, n int) domain.Event {
	return store.NewEvent(ctx, topic, "test.n", fmt.Sprint(n), n)
}

func recv(t *testing.T, sub *events.Subscription) domain.Event {
	t.Helper()
	select {
	case e, ok := <-sub.C:
		if !ok {
			t.Fatalf("closed early; resync %+v", sub.Resync())
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
	return domain.Event{}
}

func TestLiveTopicsAndEphemeral(t *testing.T) {
	st, bus := setup(t, nil)
	sub, err := bus.Subscribe(ctx, []string{"env.a", "env.a.metrics"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Publish(ctx, ev("env.b", 1), ev("env.a", 2)); err != nil {
		t.Fatal(err)
	}
	if e := recv(t, sub); e.Topic != "env.a" || e.Seq == 0 || e.Seq != bus.HeadSeq() {
		t.Fatalf("got %+v head %d", e, bus.HeadSeq())
	}
	bus.PublishEphemeral(domain.Event{Topic: "env.a.metrics", Kind: "metrics", Data: "sample"})
	if e := recv(t, sub); e.Seq != 0 || e.Data != "sample" {
		t.Fatalf("ephemeral %+v", e)
	}
	stored, _ := st.EventsAfter(ctx, 0, []string{"env.a.metrics"}, 0)
	if len(stored) != 0 {
		t.Fatal("ephemeral event was stored")
	}
	sub.Close()
	if _, ok := <-sub.C; ok {
		t.Fatal("channel open after Close")
	}
	if sub.Resync() != nil {
		t.Fatal("Close should not ask for a resync")
	}
}

// Events committed during a replay arrive exactly once, in order.
func TestReplayThenLiveWithoutGapsOrDuplicates(t *testing.T) {
	_, bus := setup(t, map[string]any{"events.replay.page_size": 10})
	for i := range 35 {
		if err := bus.Publish(ctx, ev("env.a", i)); err != nil {
			t.Fatal(err)
		}
	}
	start := bus.HeadSeq() - 30 // resume after the 5th event
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 35; i < 60; i++ {
			_ = bus.Publish(ctx, ev("env.a", i))
		}
	}()
	sub, err := bus.Subscribe(ctx, []string{"env.a"}, start)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	<-done
	want := start + 1
	for want <= bus.HeadSeq() {
		e := recv(t, sub)
		if e.Seq != want {
			t.Fatalf("want seq %d, got %d", want, e.Seq)
		}
		want++
	}
	// And it is live now.
	_ = bus.Publish(ctx, ev("env.a", 99))
	if e := recv(t, sub); e.Seq != want {
		t.Fatalf("live: want %d got %d", want, e.Seq)
	}
}

func TestSlowConsumerGetsResync(t *testing.T) {
	_, bus := setup(t, map[string]any{"events.subscriber.buffer": 16})
	sub, _ := bus.Subscribe(ctx, []string{"env.a"}, 0)
	for i := range 20 { // never read: the 17th event overflows
		if err := bus.Publish(ctx, ev("env.a", i)); err != nil {
			t.Fatal(err) // a slow subscriber must never block or fail a writer
		}
	}
	n := 0
	for range sub.C {
		n++
	}
	r := sub.Resync()
	if n != 16 || r == nil || r.Reason != events.ReasonSlowConsumer || r.HeadSeq < 17 || r.Topics[0] != "env.a" {
		t.Fatalf("drained %d, resync %+v", n, r)
	}
}

func TestResumeFromPrunedSeqIsAGap(t *testing.T) {
	st, bus := setup(t, map[string]any{"events.retention.keep": 2, "events.retention.age": 60_000})
	for i := range 5 {
		_ = bus.Publish(ctx, ev("env.a", i))
	}
	if _, err := st.PruneEvents(ctx, time.Now().Add(time.Hour), 2); err != nil {
		t.Fatal(err)
	}
	sub, _ := bus.Subscribe(ctx, []string{"env.a"}, 1)
	for range sub.C {
		t.Fatal("no events expected before the resync")
	}
	if r := sub.Resync(); r == nil || r.Reason != events.ReasonGap {
		t.Fatalf("resync %+v", r)
	}
	// Resuming from within the kept window works.
	ok, _ := bus.Subscribe(ctx, []string{"env.a"}, bus.HeadSeq()-2)
	defer ok.Close()
	if e := recv(t, ok); e.Seq != bus.HeadSeq()-1 {
		t.Fatalf("got %d", e.Seq)
	}
	ahead, _ := bus.Subscribe(ctx, []string{"env.a"}, bus.HeadSeq()+100)
	for range ahead.C {
	}
	if r := ahead.Resync(); r == nil || r.Reason != events.ReasonAhead {
		t.Fatalf("ahead: %+v", r)
	}
}

func TestStoreWritesReachTheBus(t *testing.T) {
	st, bus := setup(t, nil)
	ws := &domain.Workspace{Name: "Acme"}
	sub, _ := bus.Subscribe(ctx, []string{domain.TopicWorkspace("ws_pending")}, 0)
	defer sub.Close()
	ws.ID = "ws_pending"
	if err := st.CreateWorkspace(store.WithActor(ctx, "usr_1"), ws, ""); err != nil {
		t.Fatal(err)
	}
	if e := recv(t, sub); e.Kind != "workspace.created" || e.ActorID != "usr_1" {
		t.Fatalf("got %+v", e)
	}
	bus.Close()
	for range sub.C {
	}
	if r := sub.Resync(); r == nil || r.Reason != events.ReasonShutdown {
		t.Fatalf("shutdown resync %+v", r)
	}
}
