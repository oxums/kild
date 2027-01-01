package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/caddy"
)

// node is an agent on a machine whose component host is real and runs the
// router in this process.
func node(t *testing.T, state string, log *lockedBuffer) (*Agent, func()) {
	t.Helper()
	cfg := config.NewResolver(nil, map[string]any{"agent.state.dir": state, "agent.require_root": false})
	st, err := newFileStore(filepath.Join(state, "components.json"))
	ok(t, err)
	l := slog.New(slog.NewTextHandler(log, nil))
	h := component.New(component.Options{Store: st, Config: cfg, Logger: l, StateDir: filepath.Join(state, "components")})
	h.Register(component.Definition{ID: caddy.ID, Mode: component.ModeInProc, Factory: caddy.New})
	ok(t, h.Start(t.Context()))
	stop := func() { _ = h.Close(context.Background()) }
	t.Cleanup(stop)
	return &Agent{cfg: cfg, log: l, host: h}, stop
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	ok(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// The router the server puts on a node keeps its certificates in the agent's
// directory, and they are gone with it: deleted by the server, by a machine
// that leaves or was removed, and by kild agent leave while the agent is stopped.
func TestRouterOnANode(t *testing.T) {
	ctx, state, log := t.Context(), t.TempDir(), &lockedBuffer{}
	a, stop := node(t, state, log)
	settings := map[string]any{"httpPort": freePort(t), "httpsPort": freePort(t), "bindHost": "127.0.0.1"}
	put := func() (component.Snapshot, error) {
		raw, _ := json.Marshal(settings)
		return a.put(ctx, "router", "n/caddy", raw)
	}

	// Another program has the port: which one, and what to change.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	ok(t, err)
	free := settings["httpPort"]
	settings["httpPort"] = taken.Addr().(*net.TCPAddr).Port
	if _, err := put(); err == nil || !strings.Contains(err.Error(), "port "+strconv.Itoa(taken.Addr().(*net.TCPAddr).Port)) || !strings.Contains(err.Error(), "httpPort") {
		t.Errorf("on a taken port: %v", err)
	}
	settings["httpPort"] = free
	settings["storageDir"] = "/srv/certs"
	if _, err := put(); err == nil || !strings.Contains(err.Error(), "/storageDir") {
		t.Errorf("keys outside the agent's directory: %v", err)
	}
	delete(settings, "storageDir")
	if n := len(a.host.List()); n != 0 {
		t.Fatalf("a refused router is there: %d", n)
	}

	dir := filepath.Join(state, "components", "agent-router")
	const secret = "MIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgdGhpcyBpcyBubyBr"
	api := httptest.NewServer(http.HandlerFunc(a.proxy)) // the way the server reaches it
	defer api.Close()
	router := ingressv1connect.NewIngressServiceClient(api.Client(), api.URL+"/components/router")
	// up puts the router and gives it a table with a key.
	up := func() {
		t.Helper()
		eventually(t, "the router starts", func() bool { _, err := put(); return err == nil }) // on Windows its ports are free again a moment after it stopped
		eventually(t, "the router answers", func() bool {
			_, err := router.ApplyRoutes(ctx, connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{
				Generation: 1, ChallengeUpstream: "127.0.0.1:1", Certificates: []*ingressv1.HostCertificate{{Hosts: []string{"a.example.com"}, PrivateKeyPem: secret}},
				HttpRoutes: []*ingressv1.HttpRoute{{Id: "web", Hosts: []string{"web.localhost"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}}}}}))
			return err == nil
		})
		if b, err := os.ReadFile(filepath.Join(dir, "routes.json")); err != nil || !strings.Contains(string(b), secret) {
			t.Fatalf("the last table is not where it is looked for: %v", err)
		}
	}
	gone := func(when string) {
		t.Helper()
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the certificates are still there (%v)", when, err)
		}
	}
	up()
	rc, err := a.host.Config(ctx, a.host.List()[0].ID)
	ok(t, err)
	var c struct {
		DNSCheck     int  `json:"dnsCheckSeconds"`
		InstallTrust bool `json:"installTrust"`
	}
	ok(t, json.Unmarshal(rc.Config, &c))
	if c.DNSCheck != 0 || c.InstallTrust {
		t.Errorf("a node's defaults: %+v", c)
	}
	up() // the same once more: its own ports are not in its way
	for _, f := range a.routerFound(ctx, "n/caddy") {
		if !f.Met {
			t.Errorf("%s: %s", f.Name, f.Problem)
		}
	}

	// Status and access logs, as from the router beside the server.
	st, err := router.GetStatus(ctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
	ok(t, err)
	if len(st.Msg.Statuses) != 1 || st.Msg.AppliedGeneration != 1 {
		t.Errorf("status %v", st.Msg)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(settings["httpPort"].(int))+"/seen", nil)
	req.Host = "web.localhost"
	res, err := http.DefaultClient.Do(req)
	ok(t, err)
	_ = res.Body.Close()
	lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	logs, err := router.AccessLogs(lctx, connect.NewRequest(&ingressv1.AccessLogsRequest{Follow: true}))
	ok(t, err)
	if !logs.Receive() || len(logs.Msg().Entries) == 0 || logs.Msg().Entries[0].Path != "/seen" || logs.Msg().Entries[0].RouteId != "web" {
		t.Errorf("access logs: %v %v", logs.Msg(), logs.Err())
	}
	cancel()
	_ = logs.Close()

	ok(t, a.del(ctx, "router"))
	gone("deleted by the server")
	up()
	if !a.leaveServer(ctx) {
		t.Error("nothing is starting, and it is to be tried again")
	}
	gone("left, or another server")
	up()
	a.dropRouters(ctx)
	gone("removed on the server")
	if n := len(a.host.List()); n != 0 {
		t.Errorf("%d instances left", n)
	}
	up()
	stop()
	ok(t, Forget(a.cfg))
	gone("left while the agent was stopped")
	if strings.Contains(log.String(), secret) {
		t.Error("the key is in the log")
	}
}
