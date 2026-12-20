package parity

import (
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// P3b kild connect (D211, D263 to D266) through the public API on the dev
// instance: connect is off per environment until switched on, a ports-mode
// session answers the gateway, its host key and a token for this
// environment only, a connection through the SSH gateway with that token
// reaches a port inside, the device is listed, and revoking it (asked
// first) ends the token's sign-ins and the heartbeat. Tunnel mode needs
// root and WireGuard on the node: plugins/network/bridge tests its commands
// against a fake dataplane.
func TestConnectPorts(t *testing.T) {
	c := item(t, "connect.ports")
	p := newProject(t, c)
	shellReady(t, p, "web")
	sess := "/v1/environments/" + p.Env + "/connect/sessions"
	c.fails(t, 409, "connect_off", "POST", sess, map[string]any{"device": "parity"})
	c.ok(t, "PUT", "/v1/config/environment/connect.environment.enabled?id="+p.Env, map[string]any{"value": true}, nil)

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
	var s struct {
		Peer    struct{ ID string }
		Token   string
		Gateway struct {
			Host, User, HostKey string
			Port                int
		}
		Forwards []struct{ Service, Host string }
	}
	c.ok(t, "POST", sess, map[string]any{"device": "parity", "system": "linux/amd64", "services": []string{"web"}, "destinations": []string{ln.Addr().String()}}, &s)
	if s.Token == "" || len(s.Forwards) < 2 || s.Forwards[0].Host != "web.internal" {
		t.Fatalf("session: %s", toJSON(s))
	}
	hk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(s.Gateway.HostKey))
	if err != nil {
		t.Fatal(err)
	}
	dial := func() (*ssh.Client, error) {
		return ssh.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Gateway.Port)),
			&ssh.ClientConfig{User: s.Gateway.User, Auth: []ssh.AuthMethod{ssh.Password(s.Token)}, HostKeyCallback: ssh.FixedHostKey(hk), Timeout: 10 * time.Second})
	}
	cl, err := dial()
	if err != nil {
		t.Fatalf("ssh with the session token: %v", err)
	}
	fwd, err := cl.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("forward to %s: %v", ln.Addr(), err)
	}
	_ = fwd.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = fwd.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(fwd, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through the gateway: %q %v", buf, err)
	}
	_ = fwd.Close()
	_ = cl.Close()

	var list []struct {
		ID, Device string
		Mine       bool
	}
	c.ok(t, "GET", "/v1/environments/"+p.Env+"/connect/peers", nil, &list)
	if len(list) != 1 || list[0].ID != s.Peer.ID || !list[0].Mine {
		t.Fatalf("devices: %s", toJSON(list))
	}
	c.fails(t, 428, "", "DELETE", "/v1/connect/peers/"+s.Peer.ID, nil)
	c.ok(t, "DELETE", "/v1/connect/peers/"+s.Peer.ID+"?confirm=true", nil, nil)
	if pr := c.fails(t, 410, "peer_revoked", "POST", "/v1/connect/peers/"+s.Peer.ID+"/heartbeat", map[string]any{}); !strings.Contains(pr.Detail, "revoked") {
		t.Fatalf("heartbeat after revoke: %+v", pr)
	}
	if cl, err := dial(); err == nil {
		_ = cl.Close()
		t.Fatal("the revoked device's token still signs in")
	}
}
