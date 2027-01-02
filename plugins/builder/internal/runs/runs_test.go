package runs

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Kild asks again with the same id when the builder went away under a build. What
// a stop of the builder or a pause without listeners cut off is built anew then,
// and what somebody cancelled stays cancelled.
func TestCutOffIsBuiltAnew(t *testing.T) {
	o := Options{Dir: t.TempDir(), DetachGrace: 10 * time.Millisecond}
	m := New(o)
	started := make(chan struct{})
	waits := func(ctx context.Context, _ func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ended := map[string]chan error{}
	start := func(ctx context.Context, id string) {
		ended[id] = make(chan error, 1)
		go func() { ended[id] <- m.Build(ctx, id, waits, func(*builderv1.BuildResponse) error { return nil }) }()
		<-started
	}
	again := func(id string) (ran bool, err error) {
		err = m.Build(t.Context(), id, func(context.Context, func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
			ran = true
			return &builderv1.BuildResult{ImageRef: id}, nil
		}, func(*builderv1.BuildResponse) error { return nil })
		return ran, err
	}

	gone, leave := context.WithCancel(t.Context())
	start(gone, "unwatched")
	leave()
	if err := <-ended["unwatched"]; connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("who left hears %v", err)
	}
	for end := time.Now().Add(10 * time.Second); m.Running() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a build that nobody watches goes on")
		}
	}
	if ran, err := again("unwatched"); !ran || err != nil {
		t.Errorf("one that nobody watched, asked for again: built %t, %v", ran, err)
	}

	start(t.Context(), "cancelled")
	start(t.Context(), "stopped")
	m.Cancel("cancelled")
	if err := <-ended["cancelled"]; connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("cancelled: %v", err)
	}
	m.Close()
	if err := <-ended["stopped"]; connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("the builder stopped, and its caller hears %v, which it does not try again", err)
	}
	m = New(o)
	if ran, err := again("stopped"); !ran || err != nil {
		t.Errorf("after a restart of the builder: built %t, %v", ran, err)
	}
	if ran, err := again("cancelled"); ran || connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("a cancelled one after a restart: built %t, %v", ran, err)
	}
}
