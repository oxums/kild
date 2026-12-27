package terminal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// guestSession is a guest's session of a minute, with a client attached and no shell behind it.
func guestSession(t *testing.T) (*Session, *attachment) {
	t.Helper()
	m := NewManager(Options{Config: config.NewResolver(config.NewMemStore(), nil)})
	t.Cleanup(m.Close)
	now := time.Now()
	s := &Session{ID: "sh_1", Owner: "guest:1", m: m, Started: now, lastInput: now, detachedAt: now, until: now.Add(time.Minute),
		cancel: func() {}, sending: make(chan struct{}, 1), notify: make(chan struct{}), done: make(chan struct{}),
		hooks: &GuestHooks{Changed: func() {}, Ended: func(context.Context, string, string, int32) {}, Describe: func(string, string) (string, string) { return "", "" }}}
	a, err := s.attach("guest:1")
	if err != nil {
		t.Fatal(err)
	}
	return s, a
}

func soon[T any](t *testing.T, what string, f func() T) (v T) {
	t.Helper()
	got := make(chan T, 1)
	go func() { got <- f() }()
	select {
	case v = <-got:
	case <-time.After(2 * time.Second):
		t.Fatal(what)
	}
	return v
}

// What a guest sent waits for its turn when the shell is slow to read. After a hand-over it
// is thrown away, and so is their goodbye: the shell is somebody else's.
func TestLateGuest(t *testing.T) {
	s, a := guestSession(t)
	s.sending <- struct{}{} // the message before it
	got := make(chan error, 1)
	go func() { got <- s.input(t.Context(), a, []byte("rm -rf /\r")) }()
	time.Sleep(50 * time.Millisecond)
	if !s.HandOver(t.Context(), "usr_ana", "Ana") {
		t.Fatal("refused")
	}
	<-s.sending
	if err := <-got; !errors.Is(err, errTakenOver) {
		t.Errorf("a guest typed into Ana's shell: %v", err)
	}
	if s.leave(a); s.reasonSet() {
		t.Error("a guest's goodbye ended Ana's shell")
	}
}

// A program that does not read what is typed keeps a message on its way for ever. Nobody waits for that:
// not the connections of a guest who comes back again and again, and no end, or the checks of everybody's sessions would hang on it.
func TestStuckInput(t *testing.T) {
	s, a := guestSession(t)
	freed := false
	s.cancel = func() { freed = true }
	s.sending <- struct{}{}
	ctx, gone := context.WithCancel(t.Context())
	gone()
	if err := soon(t, "a client that left still waits with its message", func() error { return s.input(ctx, a, make([]byte, 1<<20)) }); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if !soon(t, "the end waits for the input", func() bool { return s.EndGuest(t.Context(), "revoked", "Ana") }) || !freed {
		t.Error("not ended")
	}
}

// The end of a guest's session is a time on the clock: a machine that slept gives no more of
// it. Whoever takes the shell over has no such end.
func TestGuestTimeByTheClock(t *testing.T) {
	s, _ := guestSession(t)
	later := s.Started.Round(0).Add(61 * time.Second) // Round takes the reading of the timer's clock away
	if why := s.expired(later); why != "time_up" {
		t.Errorf("%q", why)
	}
	s.HandOver(t.Context(), "usr_ana", "Ana")
	if why := s.expired(later); why != "" {
		t.Errorf("Ana's shell ends: %q", why)
	}
}
