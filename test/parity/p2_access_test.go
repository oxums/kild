package parity

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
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
)

// P2 access (OXU-642): the web terminal (Shell tab) and the SSH gateway with
// port forwarding and file copy, against dev's fake container backend.

// accessShellDial opens a resource's terminal socket with the client's cookie or token.
func accessShellDial(c *client, resID, query string) (*websocket.Conn, *http.Response, error) {
	hdr := http.Header{}
	if u, err := url.Parse(c.base); err == nil && c.hc.Jar != nil {
		for _, ck := range c.hc.Jar.Cookies(u) {
			hdr.Add("Cookie", ck.Name+"="+ck.Value)
		}
	}
	if c.token != "" {
		hdr.Set("Authorization", "Bearer "+c.token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.base, "http")+"/v1/resources/"+resID+"/shell?"+query, &websocket.DialOptions{HTTPHeader: hdr})
}

type shellMsg struct {
	Type, ID, Shell, ErrorCode, Detail, Reason string
	Offset                                     int64
	Resumed                                    bool
}

// accessShellRefused tries to open a shell and returns why it was refused, or "" when it opened.
func accessShellRefused(t *testing.T, c *client, resID string) string {
	t.Helper()
	conn, res, err := accessShellDial(c, resID, "")
	if err != nil {
		if res != nil {
			return fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		return err.Error()
	}
	defer func() { _ = conn.CloseNow() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			return "socket closed: " + err.Error()
		}
		if typ != websocket.MessageText {
			return "" // terminal output: the shell opened
		}
		var m shellMsg
		_ = json.Unmarshal(b, &m)
		switch m.Type {
		case "error":
			return string(b)
		case "session":
			return ""
		}
	}
}

// shellRead reads frames until the terminal output contains want.
func shellRead(t *testing.T, conn *websocket.Conn, want string) ([]shellMsg, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	var msgs []shellMsg
	var out strings.Builder
	for !strings.Contains(out.String(), want) {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q in the terminal (output so far %q, control messages %+v): %v", want, out.String(), msgs, err)
		}
		if typ == websocket.MessageBinary {
			out.Write(b)
			continue
		}
		var m shellMsg
		_ = json.Unmarshal(b, &m)
		msgs = append(msgs, m)
		if m.Type == "error" {
			t.Fatalf("the terminal socket sent an error: %s", b)
		}
	}
	return msgs, out.String()
}

type replicasView struct {
	Replicas []struct {
		Index  int
		Handle string
	}
	Shell, Files, PortForward bool
	ShellReason               string
}

// shellReady deploys a service and waits until its replica takes shells.
func shellReady(t *testing.T, p project, name string) string {
	t.Helper()
	id := p.service(t, name, nil, nil)
	p.deployOne(t, id)
	var r replicasView
	eventually(t, func() string { return fmt.Sprintf("%s never offered a shell: %+v", name, r) }, func() bool {
		p.c.ok(t, "GET", "/v1/resources/"+id+"/replicas", nil, &r)
		return len(r.Replicas) > 0 && r.Shell && r.Files && r.PortForward
	})
	return id
}

// ---- web terminal ----

func TestAccessWebTerminal(t *testing.T) {
	c := item(t, "access.web-terminal")
	p := newProject(t, c)
	web := shellReady(t, p, "web")

	conn, _, err := accessShellDial(c, web, "cols=100&rows=30")
	if err != nil {
		t.Fatalf("opening the Shell tab's socket: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()
	msgs, _ := shellRead(t, conn, "# ")
	if len(msgs) == 0 || msgs[0].Type != "session" || msgs[0].ID == "" || msgs[0].Shell == "" {
		t.Fatalf("the first control message must be the session: %+v", msgs)
	}
	sid := msgs[0].ID
	ctx := context.Background()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`)); err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("echo kild-parity-shell\r")); err != nil {
		t.Fatal(err)
	}
	shellRead(t, conn, "kild-parity-shell\r\n")

	var sessions []struct{ ID, Source, ResourceID string }
	c.ok(t, "GET", "/v1/me/shell-sessions", nil, &sessions)
	found := false
	for _, s := range sessions {
		found = found || (s.ID == sid && s.Source == "web" && s.ResourceID == web)
	}
	if !found {
		t.Fatalf("open shell sessions %+v do not include %s", sessions, sid)
	}

	// A dropped connection resumes the same shell and replays its output.
	_ = conn.CloseNow()
	again, _, err := accessShellDial(c, web, "session="+sid+"&offset=0")
	if err != nil {
		t.Fatalf("resuming session %s: %v", sid, err)
	}
	defer func() { _ = again.CloseNow() }()
	msgs, _ = shellRead(t, again, "kild-parity-shell")
	if msgs[0].Type != "session" || !msgs[0].Resumed || msgs[0].ID != sid {
		t.Fatalf("resuming answered %+v, want the same session marked resumed", msgs[0])
	}

	// Ending it from the API closes the shell, and the socket says why.
	c.ok(t, "DELETE", "/v1/me/shell-sessions/"+sid, nil, nil)
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ended := false
	for !ended {
		typ, b, err := again.Read(rctx)
		if err != nil {
			break
		}
		ended = typ == websocket.MessageText && (strings.Contains(string(b), `"exit"`) || strings.Contains(string(b), `"detached"`))
	}
	if !ended {
		t.Fatal("ending the session sent no exit message to the terminal")
	}

	// Who may: editing rights. Viewers and deployers look, they get no shell.
	for _, role := range []string{"viewer", "deployer"} {
		u := newTeamsUser(t, c, "shell-"+role)
		c.ok(t, "PUT", "/v1/projects/"+p.ID+"/members/"+u.ID, map[string]string{"role": role}, nil)
		if accessShellRefused(t, u.c, web) == "" {
			t.Fatalf("a project %s opened a shell", role)
		}
	}

	// terminal.enabled off: refused, and the replica picker says why.
	c.ok(t, "PUT", "/v1/config/project/terminal.enabled?id="+p.ID, map[string]any{"value": false}, nil)
	var r replicasView
	c.ok(t, "GET", "/v1/resources/"+web+"/replicas", nil, &r)
	if r.Shell || r.ShellReason == "" {
		t.Fatalf("with terminal.enabled off the replicas view says shell=%v reason %q", r.Shell, r.ShellReason)
	}
	if accessShellRefused(t, c, web) == "" {
		t.Fatal("a shell opened with terminal.enabled off")
	}
}

// ---- SSH gateway ----

type sshInfo struct {
	Enabled, Listening                                             bool
	Address, Error, Fingerprint, PublicKey, KnownHosts, Host, User string
	Command                                                        string
	Port                                                           int
	Keys                                                           []struct{ Type, Fingerprint, Line, Comment string }
}

func TestAccessSsh(t *testing.T) {
	c := item(t, "access.ssh")
	var info sshInfo
	c.ok(t, "GET", "/v1/ssh", nil, &info)
	if !info.Enabled || !info.Listening || info.Address == "" {
		t.Fatalf("the SSH gateway is not listening: %+v (the parity harness sets KILD_SSHGW_LISTEN inside KILD_PARITY_PORTS)", info)
	}
	if !strings.HasPrefix(info.Fingerprint, "SHA256:") || !strings.Contains(info.KnownHosts, info.PublicKey) {
		t.Fatalf("host key fingerprint %q / known_hosts %q / public key %q", info.Fingerprint, info.KnownHosts, info.PublicKey)
	}

	// Register a key.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " parity@laptop"
	var keys []struct{ Type, Fingerprint, Comment string }
	c.ok(t, "PUT", "/v1/me/ssh-keys", map[string]string{"keys": line}, &keys)
	if len(keys) != 1 || keys[0].Fingerprint != ssh.FingerprintSHA256(signer.PublicKey()) || keys[0].Comment != "parity@laptop" {
		t.Fatalf("registered keys %+v, want fingerprint %s", keys, ssh.FingerprintSHA256(signer.PublicKey()))
	}
	c.fails(t, 422, "", "PUT", "/v1/me/ssh-keys", map[string]string{"keys": "ssh-ed25519 not-a-key"})

	p := newProject(t, c)
	web := shellReady(t, p, "web")
	c.ok(t, "GET", "/v1/ssh?resourceId="+web, nil, &info)
	if info.User == "" || !strings.Contains(info.Command, info.User) || len(info.Keys) != 1 {
		t.Fatalf("GET /v1/ssh?resourceId: user %q, command %q, keys %d", info.User, info.Command, len(info.Keys))
	}
	hostKey := func(_ string, _ net.Addr, k ssh.PublicKey) error {
		if fp := ssh.FingerprintSHA256(k); fp != info.Fingerprint {
			return fmt.Errorf("host key %s is not the one GET /v1/ssh announced (%s)", fp, info.Fingerprint)
		}
		return nil
	}
	dial := func(auth ssh.AuthMethod) (*ssh.Client, error) {
		return ssh.Dial("tcp", info.Address, &ssh.ClientConfig{User: info.User, Auth: []ssh.AuthMethod{auth}, HostKeyCallback: hostKey, Timeout: 10 * time.Second})
	}
	cl, err := dial(ssh.PublicKeys(signer))
	if err != nil {
		t.Fatalf("ssh %s@%s with the registered key: %v", info.User, info.Address, err)
	}
	defer func() { _ = cl.Close() }()

	// A command.
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.CombinedOutput("echo kild-parity-ssh")
	_ = sess.Close()
	if err != nil || !strings.Contains(string(out), "kild-parity-ssh") {
		t.Errorf("ssh %s 'echo kild-parity-ssh' answered %q, %v (want the echoed text)", info.User, out, err)
	}

	// Port forwarding (ssh -L): reach a port from inside the service.
	ln := listenParity(t)
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = conn.Close() }(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	fwd, err := cl.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("ssh -L to %s: %v", ln.Addr(), err)
	}
	_ = fwd.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fwd.Write([]byte("ping through kild\n")); err != nil {
		t.Fatal(err)
	}
	if got, err := bufio.NewReader(fwd).ReadString('\n'); err != nil || got != "ping through kild\n" {
		t.Fatalf("the forwarded connection echoed %q, %v", got, err)
	}
	_ = fwd.Close()
	if _, err := cl.Dial("tcp", "203.0.113.7:80"); err == nil {
		t.Fatal("ssh -L to a public address was allowed with sshgw.forward.public off")
	}

	// File copy (SFTP, which scp uses): what lands is what the file browser sees.
	sc, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatalf("starting SFTP: %v", err)
	}
	defer func() { _ = sc.Close() }()
	f, err := sc.Create("/app/parity-ssh.txt")
	if err != nil {
		t.Fatalf("sftp create: %v", err)
	}
	if _, err := f.Write([]byte("copied over ssh")); err != nil {
		t.Fatalf("sftp write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("sftp close: %v", err)
	}
	code, _, body, err := c.raw("GET", "/v1/resources/"+web+"/fs/download?path=/app/parity-ssh.txt", nil, "Accept: */*")
	if err != nil || code != 200 || string(body) != "copied over ssh" {
		t.Fatalf("the file copied over SFTP reads back through the file browser as %d %q %v", code, body, err)
	}
	r, err := sc.Open("/app/parity-ssh.txt")
	if err != nil {
		t.Fatal(err)
	}
	back, _ := io.ReadAll(r)
	_ = r.Close()
	if string(back) != "copied over ssh" {
		t.Fatalf("sftp read back %q", back)
	}

	// A Kild token works as the password; an unknown key does not.
	var tok struct{ Secret string }
	c.ok(t, "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "ssh", "expiresAt": time.Now().Add(time.Hour)}, &tok)
	if tc, err := dial(ssh.Password(tok.Secret)); err != nil {
		t.Fatalf("ssh with a personal token as the password: %v", err)
	} else {
		_ = tc.Close()
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	stranger, _ := ssh.NewSignerFromKey(other)
	if sc2, err := dial(ssh.PublicKeys(stranger)); err == nil {
		_ = sc2.Close()
		t.Fatal("an unregistered key signed in to the SSH gateway")
	}

	// Rotating the host key is confirmed, and changes the fingerprint everyone sees.
	if code, _, _, _ := c.raw("POST", "/v1/admin/ssh/rotate-host-key", nil); code < 400 {
		t.Fatalf("rotating the host key without confirm=true answered %d", code)
	}
	var rotated sshInfo
	c.ok(t, "POST", "/v1/admin/ssh/rotate-host-key?confirm=true", nil, &rotated)
	if rotated.Fingerprint == "" || rotated.Fingerprint == info.Fingerprint {
		t.Fatalf("after rotation the fingerprint is %q (was %q)", rotated.Fingerprint, info.Fingerprint)
	}
}
