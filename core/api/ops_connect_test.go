package api_test

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/config"
	kconnect "github.com/lu2000luk/kild/core/connect"
)

// Every kild connect route (D211): the switch, both modes, the device list,
// heartbeat and revoke, and the exit check: ports mode through the
// in-process SSH gateway to a service (here a TCP echo on a private address).
func TestConnectAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("lab")
	env := p.Environment.ID
	web, _ := owner.stageService(env, "web")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(env, web, func(s statusOut) bool { return s.State == "active" })

	sess := "/v1/environments/" + env + "/connect/sessions"
	body := map[string]any{"device": "laptop", "system": "linux/amd64"}
	owner.fails(409, "connect_off", "POST", sess, body) // off per environment by default
	owner.ok("PUT", "/v1/config/environment/connect.environment.enabled?id="+env, map[string]any{"value": true}, nil)
	owner.fails(409, "gateway_off", "POST", sess, body) // edge case 5: the error names the setting
	if pr := owner.fails(409, "gateway_off", "POST", sess, body); !strings.Contains(pr.Detail, "sshgw") && !strings.Contains(pr.Title, "SSH gateway") {
		t.Fatalf("gateway off: %+v", pr)
	}
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sshgw.listen", "127.0.0.1:0", ""); err != nil {
		t.Fatal(err)
	}
	h.api.StartSSH(context.Background())

	// Edge case 17: a public destination is refused by the gateway's own rule.
	owner.fails(403, "forward_refused", "POST", sess, map[string]any{"device": "laptop", "destinations": []string{"example.com:80"}})

	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	var s struct {
		Peer      struct{ ID, Device, Mode string }
		Token     string
		ExpiresAt time.Time
		Gateway   struct {
			Host, User, HostKey string
			Port                int
		}
		Forwards []struct {
			Service, Host, State string
			Port, LocalPort      int
		}
		HeartbeatSeconds int
	}
	owner.ok("POST", sess, map[string]any{"device": "laptop", "services": []string{"web"}, "destinations": []string{echo.Addr().String()}}, &s)
	if s.Token == "" || s.Gateway.User == "" || s.Gateway.HostKey == "" || len(s.Forwards) != 2 || s.Forwards[0].Host != "web.internal" || s.Forwards[0].State != "running" || s.HeartbeatSeconds != 30 {
		t.Fatalf("session %+v", s)
	}
	hk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(s.Gateway.HostKey))
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Gateway.Port))
	cl, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{User: s.Gateway.User, Auth: []ssh.AuthMethod{ssh.Password(s.Token)}, HostKeyCallback: ssh.FixedHostKey(hk), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("ssh with the session token: %v", err)
	}
	c, err := cl.Dial("tcp", echo.Addr().String())
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	_, _ = c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through the gateway: %q %v", buf, err)
	}
	_ = c.Close()
	_ = cl.Close()

	// The session token reaches nothing but this environment.
	other := owner.project("other")
	if res := h.bearer(s.Token).do("GET", "/v1/environments/"+other.Environment.ID+"/view", nil, nil); res.StatusCode < 400 {
		t.Fatalf("the session token read another project's environment: %d", res.StatusCode)
	}

	var list []struct {
		ID, Device, Mode string
		Mine             bool
	}
	owner.ok("GET", "/v1/environments/"+env+"/connect/peers", nil, &list)
	if len(list) != 1 || !list[0].Mine || list[0].Mode != "ports" {
		t.Fatalf("devices %+v", list)
	}
	var info struct {
		Enabled, CanManage bool
		Command            string
		Devices            []struct{ ID string }
	}
	owner.ok("GET", "/v1/environments/"+env+"/connect", nil, &info)
	if !info.Enabled || !info.CanManage || !strings.HasPrefix(info.Command, "kild connect ") || len(info.Devices) != 1 {
		t.Fatalf("info %+v", info)
	}
	owner.ok("POST", "/v1/connect/peers/"+s.Peer.ID+"/heartbeat", map[string]any{"rxBytes": 4, "txBytes": 4}, nil)

	// Tunnel mode on the fake network component (off by default since http mode, D312).
	owner.ok("PUT", "/v1/config/environment/connect.environment.modes?id="+env, map[string]any{"value": "all"}, nil)
	pub := wgPub(t)
	var tun struct {
		Address, PublicKey, Endpoint, DNS, Domain string
		AllowedIps                                []string
	}
	owner.ok("POST", "/v1/environments/"+env+"/connect/peers", map[string]any{"device": "laptop", "publicKey": pub}, &tun)
	if !strings.HasPrefix(tun.Address, "10.249.") || tun.PublicKey == "" || !strings.HasSuffix(tun.Endpoint, ":51820") || tun.Domain != "internal" || len(tun.AllowedIps) == 0 {
		t.Fatalf("tunnel %+v", tun)
	}

	// Revoke: confirm first; then the heartbeat says so and the token is gone.
	owner.fails(428, "confirmation_required", "DELETE", "/v1/connect/peers/"+s.Peer.ID, nil)
	owner.ok("DELETE", "/v1/connect/peers/"+s.Peer.ID+"?confirm=true", nil, nil)
	owner.fails(410, "peer_revoked", "POST", "/v1/connect/peers/"+s.Peer.ID+"/heartbeat", map[string]any{})
	if _, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{User: s.Gateway.User, Auth: []ssh.AuthMethod{ssh.Password(s.Token)}, HostKeyCallback: ssh.FixedHostKey(hk), Timeout: 10 * time.Second}); err == nil {
		t.Fatal("a revoked device's token still signs in")
	}

	// Modes: tunnel only refuses ports, naming the setting.
	owner.ok("PUT", "/v1/config/environment/connect.environment.modes?id="+env, map[string]any{"value": "tunnel"}, nil)
	if pr := owner.fails(409, "mode_off", "POST", sess, body); !strings.Contains(pr.Detail, "connect.environment.modes") {
		t.Fatalf("mode off: %+v", pr)
	}
}

func wgPub(t *testing.T) string {
	t.Helper()
	_, pub, err := kconnect.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// Edge case 5: with the SSH gateway off or not running, ports mode says so
// and names the setting that turns it on.
func TestGatewayOff(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	env := owner.project("lab").Environment.ID
	sess := "/v1/environments/" + env + "/connect/sessions"
	owner.ok("PUT", "/v1/config/environment/connect.environment.enabled?id="+env, map[string]any{"value": true}, nil)
	if pr := owner.fails(409, "gateway_off", "POST", sess, map[string]any{"device": "laptop"}); !strings.Contains(pr.Title, "not running") {
		t.Fatalf("not started: %+v", pr)
	}
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sshgw.enabled", false, ""); err != nil {
		t.Fatal(err)
	}
	if pr := owner.fails(409, "gateway_off", "POST", sess, map[string]any{"device": "laptop"}); !strings.Contains(pr.Detail, "kild config set sshgw.enabled true") {
		t.Fatalf("turned off: %+v", pr)
	}
}
