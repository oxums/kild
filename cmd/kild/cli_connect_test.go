package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSSH is an SSH client whose channels reach whatever "deployment" is
// current: each Dial is a new channel, as the real gateway's are.
type fakeSSH struct {
	mu      sync.Mutex
	version *atomic.Value
	dialled []string
	closed  chan struct{}
	once    sync.Once
}

func newFakeSSH(v *atomic.Value) *fakeSSH { return &fakeSSH{version: v, closed: make(chan struct{})} }

func (f *fakeSSH) Dial(_, addr string) (net.Conn, error) {
	select {
	case <-f.closed: // like ssh.Client: a closed client opens no channels
		return nil, io.EOF
	default:
	}
	f.mu.Lock()
	f.dialled = append(f.dialled, addr)
	f.mu.Unlock()
	a, b := net.Pipe()
	v := f.version.Load().(string)
	go func() { _, _ = io.WriteString(b, v); _ = b.Close() }()
	return a, nil
}
func (f *fakeSSH) Close() error { f.once.Do(func() { close(f.closed) }); return nil }
func (f *fakeSSH) Wait() error  { <-f.closed; return nil }

func testRun(t *testing.T, sess *connectSession) (*portsRun, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := newPortsRun(ctx, sess)
	r.start = func(context.Context) (*connectSession, error) { return sess, nil }
	return r, cancel
}

func session() *connectSession {
	return &connectSession{ExpiresAt: time.Now().Add(time.Hour), connectClientCfg: connectClientCfg{Bind: "127.0.0.1", MaxBackoffSecs: 1, HeartbeatSeconds: 5}}
}

func fetch(t *testing.T, addr string) string {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(c)
	return string(b)
}

// Edge case 7: after the connection drops (sleep, a network change) kild
// dials again with jittered, capped backoff, and a connection made
// meanwhile waits for it instead of failing.
func TestReconnect(t *testing.T) {
	var v atomic.Value
	v.Store("back")
	var attempts atomic.Int32
	first := newFakeSSH(&v)
	s := session()
	s.MaxBackoffSecs = 3 // a local connection waits this long for the reconnect; the two backoffs take at most 1.5 s
	r, _ := testRun(t, s)
	r.dial = func(context.Context, *connectSession) (tunnelClient, error) {
		switch attempts.Add(1) {
		case 1:
			return first, nil
		case 2, 3:
			return nil, errors.New("network is unreachable")
		}
		return newFakeSSH(&v), nil
	}
	var said []string
	var mu sync.Mutex
	dropped := make(chan struct{})
	var once sync.Once
	r.say = func(_ glyph, s string) {
		mu.Lock()
		said = append(said, s)
		mu.Unlock()
		if strings.HasPrefix(s, "The connection dropped") {
			once.Do(func() { close(dropped) })
		}
	}
	go func() { _ = r.keep() }()
	if _, _, err := r.client(time.Second); err != nil {
		t.Fatal(err)
	}
	_ = first.Close() // the laptop slept
	// Wait until keep() has noticed the drop: before that the dead client is
	// still current, and a connection made in that window is the gateway's
	// error to report, not a wait for the reconnect.
	select {
	case <-dropped:
	case <-time.After(5 * time.Second):
		t.Fatal("the drop went unnoticed")
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = ln.Close() }()
	go r.serve(ln, connectForward{Service: "web", Host: "web.internal", Port: 80})
	if got := fetch(t, ln.Addr().String()); got != "back" {
		t.Fatalf("through the new connection: %q", got)
	}
	if attempts.Load() < 4 {
		t.Fatalf("dial attempts %d", attempts.Load())
	}
	mu.Lock()
	joined := strings.Join(said, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "Reconnecting") || !strings.Contains(joined, "Connected again") {
		t.Fatalf("said %q", joined)
	}
	for i := range 40 {
		if d := backoff(i, 30*time.Second); d <= 0 || d > 30*time.Second {
			t.Fatalf("backoff(%d) = %s", i, d)
		}
	}
}

// Edge case 6: a token about to expire is renewed before dialling; a
// refused sign-in renews once; when renewing fails (the CLI's own sign-in
// is gone) the run ends with that reason.
func TestTokenExpiry(t *testing.T) {
	s := session()
	s.ExpiresAt = time.Now().Add(10 * time.Second)
	r, cancel := testRun(t, s)
	var renewed atomic.Int32
	r.start = func(context.Context) (*connectSession, error) {
		renewed.Add(1)
		ns := session()
		ns.Token = "fresh"
		return ns, nil
	}
	var v atomic.Value
	v.Store("x")
	var token atomic.Value
	r.dial = func(_ context.Context, s *connectSession) (tunnelClient, error) {
		token.Store(s.Token)
		return newFakeSSH(&v), nil
	}
	go func() { _ = r.keep() }()
	if _, _, err := r.client(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	if renewed.Load() != 1 || token.Load() != "fresh" {
		t.Fatalf("renewed %d, dialled with %v", renewed.Load(), token.Load())
	}
	cancel()

	r2, _ := testRun(t, session())
	r2.dial = func(context.Context, *connectSession) (tunnelClient, error) {
		return nil, &cliError{What: "The gateway refused the session's token", Code: "auth_refused"}
	}
	signedOut := &cliError{What: "Your saved token was refused", Code: "unauthenticated"}
	r2.start = func(context.Context) (*connectSession, error) { return nil, signedOut }
	done := make(chan error, 1)
	go func() { done <- r2.keep() }()
	select {
	case err := <-done:
		if !errors.Is(err, signedOut) {
			t.Fatalf("ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("kept retrying with a dead sign-in")
	}
}

// Edge case 8 (CLI side): a heartbeat answered peer_revoked ends the run with the server's reason.
func TestHeartbeatRevoked(t *testing.T) {
	r, _ := testRun(t, session()) // 5 s: the shortest interval heartbeat allows
	revoked := &cliError{What: "Device revoked", Why: "Grace revoked laptop at 10:00.", Code: "peer_revoked"}
	r.beat = func(context.Context, string, int64, int64) error { return revoked }
	done := make(chan error, 1)
	go func() { done <- r.heartbeat() }()
	select {
	case err := <-done:
		if !errors.Is(err, revoked) {
			t.Fatalf("heartbeat ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a revoked device kept running")
	}
}

// Edge case 15 (CLI side): --cleanup brings a killed session's tunnel
// down, revokes its device and removes its files.
func TestConnectCleanupFiles(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "kildabc.conf")
	_ = os.WriteFile(conf, []byte("[Interface]\n"), 0o600)
	b, _ := json.Marshal(connectState{PeerID: "cpr_1", Mode: "tunnel", Conf: conf, Iface: "kildabc"})
	_ = os.WriteFile(filepath.Join(dir, "cpr_1.json"), b, 0o600)
	b, _ = json.Marshal(connectState{PeerID: "cpr_2", Mode: "ports"})
	_ = os.WriteFile(filepath.Join(dir, "cpr_2.json"), b, 0o600)
	var ran []string
	run := func(_ context.Context, name string, args ...string) (string, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return "", nil
	}
	var revoked []string
	n := cleanupLeftovers(context.Background(), dir, run, func(id string) error { revoked = append(revoked, id); return nil })
	if n != 2 || len(ran) != 1 || ran[0] != "wg-quick down "+conf || strings.Join(revoked, ",") != "cpr_1,cpr_2" {
		t.Fatalf("n %d ran %v revoked %v", n, ran, revoked)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
