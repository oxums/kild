package api_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/config"
)

// sandboxSocket opens a sandbox's terminal socket with the client's cookies.
func (c *client) sandboxSocket(id string) *websocket.Conn {
	c.h.t.Helper()
	u, _ := url.Parse(c.h.srv.URL)
	hdr := http.Header{}
	for _, ck := range c.hc.Jar.Cookies(u) {
		hdr.Add("Cookie", ck.Name+"="+ck.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.h.srv.URL, "http")+"/v1/sandboxes/"+id+"/terminal?cols=80&rows=24", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		c.h.t.Fatal(err)
	}
	c.h.t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// The terminal runs the image's login shell (root's in /etc/passwd: zsh on
// the fake's *zsh* images), sandbox.shell overrides it, and exec keeps /bin/sh -c.
func TestSandboxTerminalDetectsShell(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shells")
	var sb struct{ ID, State string }
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "z", "image": "example/dev:zsh"}, &sb)
	if sb.State != "running" {
		t.Fatalf("sandbox: %+v", sb)
	}
	msgs, _ := readUntil(t, owner.sandboxSocket(sb.ID), ":/app# ")
	if len(msgs) == 0 || msgs[0].Type != "session" || msgs[0].Shell != "/bin/zsh" {
		t.Fatalf("session %+v, want /bin/zsh (root's login shell)", msgs)
	}
	// Cached for the container: the next session needs no detection and gets the same.
	msgs, _ = readUntil(t, owner.sandboxSocket(sb.ID), ":/app# ")
	if msgs[0].Shell != "/bin/zsh" {
		t.Fatalf("second session %+v", msgs)
	}
	owner.ok("PUT", "/v1/config/environment/sandbox.shell?id="+p.Environment.ID, map[string]any{"value": "/bin/ash"}, nil)
	msgs, _ = readUntil(t, owner.sandboxSocket(sb.ID), ":/app# ")
	if msgs[0].Shell != "/bin/ash" {
		t.Fatalf("with sandbox.shell: %+v", msgs)
	}
	var run struct {
		ExitCode int
		Stdout   string
	}
	owner.ok("POST", "/v1/sandboxes/"+sb.ID+"/exec", map[string]any{"command": "echo via-sh"}, &run)
	if run.ExitCode != 0 || run.Stdout != "via-sh\n" {
		t.Fatalf("exec: %+v", run)
	}
}

// ssh <sandbox-id>@host: shell, exec, SFTP and -L through the sandbox's
// backend; paused and deleted sandboxes say what happened and what to do.
func TestSandboxSSH(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sshgw.listen", "127.0.0.1:0", ""); err != nil {
		t.Fatal(err)
	}
	h.api.StartSSH(context.Background())
	owner := h.setupOwner()
	p := owner.project("boxes")
	var sb struct{ ID, State string }
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "dev", "image": "example/dev:zsh"}, &sb)

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	owner.ok("PUT", "/v1/me/ssh-keys", map[string]string{"keys": string(ssh.MarshalAuthorizedKey(signer.PublicKey()))}, nil)
	var info struct{ Address, User, Command string }
	owner.ok("GET", "/v1/ssh?resourceId="+sb.ID, nil, &info)
	if info.User != sb.ID || !strings.HasPrefix(info.Command, "ssh "+sb.ID+"@") || info.Address == "" {
		t.Fatalf("GET /v1/ssh for a sandbox: %+v", info)
	}
	dial := func(user string) *ssh.Client {
		t.Helper()
		cl, err := ssh.Dial("tcp", info.Address, &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}) //nolint:gosec // a test gateway
		if err != nil {
			t.Fatalf("ssh %s: %v", user, err)
		}
		t.Cleanup(func() { _ = cl.Close() })
		return cl
	}
	run := func(cl *ssh.Client, cmd string) string {
		t.Helper()
		s, err := cl.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		out, _ := s.CombinedOutput(cmd)
		return string(out)
	}
	cl := dial(sb.ID)
	if out := run(cl, "echo from-ssh"); !strings.Contains(out, "from-ssh") {
		t.Fatalf("ssh exec: %q", out)
	}

	// An interactive shell (no pty): the detected one answers.
	s, _ := cl.NewSession()
	stdin, _ := s.StdinPipe()
	var buf strings.Builder
	s.Stdout, s.Stderr = &buf, &buf
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(stdin, "echo in-shell\nexit\n")
	_ = s.Wait()
	if !strings.Contains(buf.String(), "in-shell") {
		t.Fatalf("ssh shell: %q", buf.String())
	}

	// SFTP into the sandbox's files.
	sc, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatal(err)
	}
	f, err := sc.Create("/app/over-ssh.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("hello"))
	_ = f.Close()
	if st, err := sc.Stat("/app/over-ssh.txt"); err != nil || st.Size() != 5 {
		t.Fatalf("sftp stat: %v %v", st, err)
	}
	_ = sc.Close()

	// ssh -L: a port reached from inside the sandbox.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_, _ = c.Write([]byte("pong"))
			_ = c.Close()
		}
	}()
	fc, err := cl.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("ssh -L: %v", err)
	}
	if b, _ := io.ReadAll(fc); string(b) != "pong" {
		t.Fatalf("forwarded: %q", b)
	}

	// Paused: how to resume. Deleted: not found, and why.
	owner.ok("POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, nil)
	if out := run(dial(sb.ID), "echo x"); !strings.Contains(out, "paused") || !strings.Contains(out, "/resume") {
		t.Fatalf("paused: %q", out)
	}
	owner.ok("DELETE", "/v1/sandboxes/"+sb.ID, nil, nil)
	if out := run(dial(sb.ID), "echo x"); !strings.Contains(out, "No such sandbox") || !strings.Contains(out, "deleted") {
		t.Fatalf("deleted: %q", out)
	}
}

// A sandbox's workload is collected like a service's: its live stats show
// on GET /v1/sandboxes/{id}/metrics (and env.<id>.metrics).
func TestSandboxMetrics(t *testing.T) {
	h := newHarness(t)
	for k, v := range map[string]any{"telemetry.collect.discover_interval": 500, "telemetry.collect.stats_interval": 200} {
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("metrics")
	var sb struct{ ID string }
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "m", "memoryBytes": 512 << 20}, &sb)
	var m struct {
		T        []int64
		Live     bool
		MemLimit uint64
		Reason   string
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		owner.ok("GET", "/v1/sandboxes/"+sb.ID+"/metrics?range=5m", nil, &m)
		if m.Live || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !m.Live || m.MemLimit == 0 || m.T == nil {
		t.Fatalf("metrics never went live: %+v", m)
	}
	owner.fails(404, "", "GET", "/v1/sandboxes/sandbox_nope/metrics", nil)
}
