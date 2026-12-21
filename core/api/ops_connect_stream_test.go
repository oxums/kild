package api_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/config"
)

// kild connect http mode (D312): the SSH connection inside a WebSocket on
// the API's own address. Pins: it works with the gateway's TCP listener
// off; refusals before the upgrade are explained problems (no token,
// another token, revoked, mode off); many streams share one socket; a
// target that does not answer is a per-stream refusal, not a hang; the
// per-connection cap names its setting; revoking closes the socket at once.
func TestConnectHTTPMode(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("lab")
	env := p.Environment.ID
	web, _ := owner.stageService(env, "web")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(env, web, func(s statusOut) bool { return s.State == "active" })
	owner.ok("PUT", "/v1/config/environment/connect.environment.enabled?id="+env, map[string]any{"value": true}, nil)

	sess := "/v1/environments/" + env + "/connect/sessions"
	httpBody := map[string]any{"device": "laptop", "mode": "http"}
	owner.fails(409, "gateway_off", "POST", sess, httpBody) // the gateway is not running at all
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sshgw.enabled", false, ""); err != nil {
		t.Fatal(err)
	}
	h.api.StartSSH(context.Background()) // made, but no TCP listener
	owner.fails(409, "gateway_off", "POST", sess, map[string]any{"device": "laptop"})

	echo := echoServer(t)
	var s struct {
		Peer             struct{ ID, Mode string }
		Token, Stream    string
		Gateway          struct{ User, HostKey string }
		KeepaliveSeconds int
		ProxyPort        int
	}
	owner.ok("POST", sess, map[string]any{"device": "laptop", "mode": "http", "destinations": []string{echo}}, &s)
	if s.Peer.Mode != "http" || s.Stream != "/v1/connect/peers/"+s.Peer.ID+"/stream" || s.KeepaliveSeconds != 20 || s.ProxyPort != 1080 {
		t.Fatalf("session %+v", s)
	}

	// Refusals before the upgrade.
	if res, _ := http.Get(h.srv.URL + s.Stream); res == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %v", res)
	}
	owner.fails(403, "wrong_token", "GET", s.Stream, nil)

	cl := wsSSH(t, h.srv.URL+s.Stream, s.Token, s.Gateway.User, s.Gateway.HostKey)
	var wg sync.WaitGroup
	for i := range 20 { // a browser opening many connections at once, all on one socket
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := cl.Dial("tcp", echo)
			if err != nil {
				t.Errorf("stream %d: %v", i, err)
				return
			}
			defer func() { _ = c.Close() }()
			msg := []byte(strings.Repeat("x", 100_000)) // more than one SSH window's packet
			go func() { _, _ = c.Write(msg) }()
			got := make([]byte, len(msg))
			if _, err := io.ReadFull(c, got); err != nil || string(got) != string(msg) {
				t.Errorf("stream %d echo: %v", i, err)
			}
		}()
	}
	wg.Wait()

	// A target with nothing listening: refused at once, with the reason.
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	_ = dead.Close()
	start := time.Now()
	if _, err := cl.Dial("tcp", deadAddr); err == nil || !strings.Contains(err.Error(), "nothing answers") || time.Since(start) > 10*time.Second {
		t.Fatalf("dead target: %v after %s", err, time.Since(start))
	}
	// A public destination is refused by the gateway's rule: no open proxy.
	if _, err := cl.Dial("tcp", "example.com:80"); err == nil || !strings.Contains(err.Error(), "outside the environment") {
		t.Fatalf("public destination: %v", err)
	}

	// The cap on streams per connection names its setting.
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sshgw.forward.max_open", 1, ""); err != nil {
		t.Fatal(err)
	}
	// The echo streams above close asynchronously on the gateway's side: wait for their slots to free.
	var (
		held net.Conn
		err  error
	)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if held, err = cl.Dial("tcp", echo); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	if _, err := cl.Dial("tcp", echo); err == nil || !strings.Contains(err.Error(), "sshgw.forward.max_open") {
		t.Fatalf("over the cap: %v", err)
	}
	_ = held.Close()

	// Revoking closes the socket at once, and it cannot be opened again.
	closed := make(chan struct{})
	go func() { _ = cl.Wait(); close(closed) }()
	owner.ok("DELETE", "/v1/connect/peers/"+s.Peer.ID+"?confirm=true", nil, nil)
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the revoked device's socket stayed open")
	}
	_, res, err := websocket.Dial(context.Background(), h.srv.URL+s.Stream, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + s.Token}}})
	if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized { // its token went with it; the heartbeat then says peer_revoked
		t.Fatalf("revoked device reopened its stream: %v %v", res, err)
	}
	owner.fails(410, "peer_revoked", "POST", "/v1/connect/peers/"+s.Peer.ID+"/heartbeat", map[string]any{})

	// Modes: ports only refuses http, naming the setting and the value that allows both.
	owner.ok("PUT", "/v1/config/environment/connect.environment.modes?id="+env, map[string]any{"value": "ports"}, nil)
	if pr := owner.fails(409, "mode_off", "POST", sess, httpBody); !strings.Contains(pr.Detail, "connect.environment.modes ports+http") {
		t.Fatalf("mode off: %+v", pr)
	}
}

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// wsSSH signs in to the gateway through the stream, as the CLI does.
func wsSSH(t *testing.T, url, token, user, hostKey string) *ssh.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	hk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKey))
	if err != nil {
		t.Fatal(err)
	}
	nc := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	conn, chans, reqs, err := ssh.NewClientConn(nc, "kild", &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.Password(token)}, HostKeyCallback: ssh.FixedHostKey(hk), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("ssh over the stream: %v", err)
	}
	cl := ssh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}
