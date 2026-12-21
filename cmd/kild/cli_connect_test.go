package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeListen refuses ports in taken and listens on a free loopback port otherwise.
func fakeListen(taken map[int]bool, asked *[]int) func(string) (net.Listener, error) {
	return func(addr string) (net.Listener, error) {
		_, p, _ := net.SplitHostPort(addr)
		n, _ := strconv.Atoi(p)
		*asked = append(*asked, n)
		if taken[n] {
			return nil, fmt.Errorf("listen tcp %s: bind: address already in use", addr)
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
}

// Edge case 1: a taken port moves to the next free one; below 1024 moves up
// by 10000; a port asked for that is taken is an error naming the next free
// one and the flag.
func TestLocalPortChoice(t *testing.T) {
	var asked []int
	used := map[int]bool{}
	listen := fakeListen(map[int]bool{5432: true, 5433: true, 10080: true}, &asked)
	db := connectForward{Service: "db", Port: 5432, LocalPort: 5432}
	ln, err := listenLocal("127.0.0.1", &db, used, listen)
	if err != nil || db.LocalPort != 5434 {
		t.Fatalf("taken: %d %v", db.LocalPort, err)
	}
	_ = ln.Close()
	web := connectForward{Service: "web", Port: 80, LocalPort: 80}
	if ln, err = listenLocal("127.0.0.1", &web, used, listen); err != nil || web.LocalPort != 10081 {
		t.Fatalf("below 1024: %d %v", web.LocalPort, err)
	}
	_ = ln.Close()
	twin := connectForward{Service: "db2", Port: 5434, LocalPort: 5434} // our own first forward holds 5434
	if ln, err = listenLocal("127.0.0.1", &twin, used, listen); err != nil || twin.LocalPort != 5435 {
		t.Fatalf("two forwards on one port: %d %v", twin.LocalPort, err)
	}
	_ = ln.Close()
	asks := connectForward{Service: "db", Port: 5432, LocalPort: 5433, explicit: true}
	_, err = listenLocal("127.0.0.1", &asks, used, listen)
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "port_in_use" || !strings.Contains(ce.Fix, "5436") || ce.Cmd != "-s db:5436:5432" {
		t.Fatalf("asked-for port taken: %+v", err)
	}
	if !addrInUse(errors.New("bind: Only one usage of each socket address (protocol/network address/port) is normally permitted.")) {
		t.Fatal("the Windows text is not recognised")
	}
	for in, want := range map[string]connectSpec{"db": {name: "db"}, "db:5432": {name: "db", remote: 5432}, "db:15432:5432": {name: "db", local: 15432, remote: 5432}} {
		if got, err := parseConnectSpec(in); err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "db:x", "db:0", "db:1:2:3", ":80"} {
		if _, err := parseConnectSpec(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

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

// Edge case 3: every local connection is a new channel dialled by the
// .internal name, so after a redeploy new connections reach the new one.
func TestDialByNameEachTime(t *testing.T) {
	var v atomic.Value
	v.Store("deployment 1")
	cl := newFakeSSH(&v)
	r, _ := testRun(t, session())
	r.dial = func(context.Context, *connectSession) (tunnelClient, error) { return cl, nil }
	go func() { _ = r.keep() }()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go r.serve(ln, connectForward{Service: "web", Host: "web.internal", Port: 8080})
	if got := fetch(t, ln.Addr().String()); got != "deployment 1" {
		t.Fatalf("first: %q", got)
	}
	v.Store("deployment 2") // a redeploy, no reconnect
	if got := fetch(t, ln.Addr().String()); got != "deployment 2" {
		t.Fatalf("after the redeploy: %q", got)
	}
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if len(cl.dialled) != 2 || cl.dialled[0] != "web.internal:8080" || cl.dialled[1] != "web.internal:8080" {
		t.Fatalf("dialled %v", cl.dialled)
	}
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

// Edge case 14: --as points .internal addresses at the local ports and
// never has a sealed value to put anywhere.
func TestAsRespectsSealed(t *testing.T) {
	var rv resolvedVars
	_ = json.Unmarshal([]byte(`{"variables":[
		{"name":"DATABASE_URL","value":"postgres://app:pw@db.internal:5432/app"},
		{"name":"API","value":"http://api.internal:80/v1"},
		{"name":"STRIPE_KEY","secret":true}]}`), &rv)
	rewriteForAs(&rv, []connectForward{{Host: "db.internal", Port: 5432, LocalPort: 15432}, {Host: "api.internal", Port: 80, LocalPort: 10080}}, "127.0.0.1")
	got := map[string]string{}
	for _, v := range rv.Variables {
		got[v.Name] = v.Value
		if v.Name == "STRIPE_KEY" && (!v.Secret || v.Value != "") {
			t.Fatal("a sealed variable got a value")
		}
	}
	if got["DATABASE_URL"] != "postgres://app:pw@127.0.0.1:15432/app" || got["API"] != "http://127.0.0.1:10080/v1" {
		t.Fatalf("rewritten %v", got)
	}
}

// Edge case 13: Windows asks for tunnel mode and is offered ports mode.
func TestWindowsTunnel(t *testing.T) {
	err := tunnelSupported("windows", func(string) (string, error) { return "", nil })
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "tunnel_unsupported" || !strings.Contains(ce.Fix, "Ports mode") || !strings.HasPrefix(ce.Cmd, "kild connect") {
		t.Fatalf("windows: %+v", err)
	}
}

// Edge case 9 (laptop side): missing WireGuard tools name the install
// command per system and offer ports mode. The node side (kernel module,
// port in use) is TestTunnelRequirements in plugins/network/bridge.
func TestTunnelRequirements(t *testing.T) {
	missing := func(name string) (string, error) {
		if name == "wg-quick" {
			return "", errors.New("not found")
		}
		return "/usr/bin/" + name, nil
	}
	for goos, fix := range map[string]string{"linux": "apt install wireguard-tools", "darwin": "brew install wireguard-tools"} {
		err := tunnelSupported(goos, missing)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Code != "tunnel_requirements" || !strings.Contains(ce.Cmd, fix) || !strings.Contains(ce.Fix, "ports mode") {
			t.Fatalf("%s: %+v", goos, err)
		}
	}
	if err := tunnelSupported("linux", func(n string) (string, error) { return "/usr/bin/" + n, nil }); err != nil {
		t.Fatal(err)
	}
}

// Edge case 12: a laptop network overlapping what the tunnel routes is
// found before any route is added.
func TestSubnetOverlap(t *testing.T) {
	local := map[string][]netip.Prefix{"lo": {netip.MustParsePrefix("127.0.0.0/8")}, "eth0": {netip.MustParsePrefix("10.89.3.0/24")}}
	err := subnetOverlap(local, []string{"10.249.3.7/32", "10.89.0.0/16"})
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "subnet_overlap" || !strings.Contains(ce.Why, "eth0") || !strings.Contains(ce.Why, "10.89.0.0/16") {
		t.Fatalf("overlap: %+v", err)
	}
	if err := subnetOverlap(local, []string{"10.249.3.7/32", "10.90.0.0/24"}); err != nil {
		t.Fatal(err)
	}
}

// Edge case 10: no handshake within the timeout (UDP blocked) suggests ports mode.
func TestHandshakeTimeout(t *testing.T) {
	never := func(context.Context, string, ...string) (string, error) { return "pubkey=\t0\n", nil }
	if err := waitHandshake(context.Background(), never, "kildabc", 50*time.Millisecond, 10*time.Millisecond); !errors.Is(err, errHandshake) {
		t.Fatalf("never answered: %v", err)
	}
	var ce *cliError
	if err := handshakeError("node.example.com:51820", "production", 15*time.Second); !errors.As(err, &ce) || ce.Code != "handshake_timeout" || ce.Cmd != "kild connect production" || !strings.Contains(ce.Why, "UDP") {
		t.Fatalf("message %+v", err)
	}
	answered := func(context.Context, string, ...string) (string, error) { return "pubkey=\t1800000000\n", nil }
	if err := waitHandshake(context.Background(), answered, "kildabc", time.Second, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Ctrl-C mid-handshake
	if err := waitHandshake(ctx, never, "kildabc", time.Minute, 10*time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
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

// The wg-quick file: split DNS per system, only the environment routed, a
// valid interface name.
func TestWGQuickConf(t *testing.T) {
	cfg := &connectTunnelCfg{Peer: connectPeer{ID: "cpr_1", Device: "laptop"}, Address: "10.249.3.7/32", PublicKey: "NODE=", Endpoint: "node.example.com:51820",
		AllowedIPs: []string{"10.89.3.0/24", "10.249.3.1/32"}, DNS: "10.89.3.1", Domain: "internal"}
	linux := wgQuickConf("linux", "PRIV=", cfg, true)
	mac := wgQuickConf("darwin", "PRIV=", cfg, false)
	for _, want := range []string{"PrivateKey = PRIV=", "Address = 10.249.3.7/32", "AllowedIPs = 10.89.3.0/24, 10.249.3.1/32", "Endpoint = node.example.com:51820"} {
		if !strings.Contains(linux, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(linux, "resolvectl domain %i ~internal") || strings.Contains(linux, "\nDNS =") {
		t.Fatalf("linux split DNS:\n%s", linux)
	}
	if !strings.Contains(mac, "/etc/resolver/internal") || !strings.Contains(mac, "PostDown = rm -f /etc/resolver/internal") {
		t.Fatalf("macOS split DNS:\n%s", mac)
	}
	if n := ifaceName("env_01jabcdefghijklmnop"); len(n) > 15 || !strings.HasPrefix(n, "kild") {
		t.Fatalf("interface name %q", n)
	}
}
