package ts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// The test binary doubles as the tailscale CLI (tailscaletest).
func TestMain(m *testing.M) {
	tailscaletest.Main()
	// Set once, before any proxy goroutine: a test swaps testDst, never origDst.
	origDst = func(c net.Conn) (netip.AddrPort, error) {
		if f := testDst.Load(); f != nil {
			return (*f)(c)
		}
		return originalDst(c)
	}
	os.Exit(m.Run())
}

// testDst replaces the original destination lookup while a test runs.
var testDst atomic.Pointer[func(net.Conn) (netip.AddrPort, error)]

// usingExit is a host whose Tailscale sends its traffic through "exit".
func usingExit() tailscaletest.State {
	st := tailscaletest.Running()
	st.Status.Peer["nodekey:exit"].ExitNode = true
	return st
}

func cfg(cli, exit string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"cliPath":%q,"exitNode":%q,"listenAddress":"127.0.0.1","portCount":50,"portBase":%d,"refreshSeconds":1}`, cli, exit, 20000+freeish()))
}

// freeish picks a port range offset unlikely to collide between runs.
func freeish() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port % 20000
}

func TestConformance(t *testing.T) {
	f := tailscaletest.New(t, usingExit())
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "egress", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg(f.CLI, "100.64.0.9")})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func serveEgress(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	p, err := New(&sdk.Env{InstanceID: "ts1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// A redirected connection to the internet is dialled from the host, which
// uses the configured exit node; a direct one is refused.
func TestProxiesRedirectedConnections(t *testing.T) {
	f := tailscaletest.New(t, usingExit())
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, "far side") }))
	defer target.Close()
	var direct atomic.Bool // read by the proxy's goroutines
	dst := func(c net.Conn) (netip.AddrPort, error) {
		if direct.Load() {
			return netip.ParseAddrPort(c.LocalAddr().String())
		}
		return netip.ParseAddrPort(strings.TrimPrefix(target.URL, "http://"))
	}
	testDst.Store(&dst)
	defer testDst.Store(nil)
	base := serveEgress(t, cfg(f.CLI, "exit"))
	res, err := ensure(base, "p1")
	if err != nil {
		t.Fatal(err)
	}
	port := res.Path.RedirectTcpPort
	got, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if string(body) != "far side" {
		t.Fatalf("got %q", body)
	}
	direct.Store(true)
	fresh := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}} // not the proxied connection kept alive above
	if _, err := fresh.Get(fmt.Sprintf("http://127.0.0.1:%d/", port)); err == nil {
		t.Error("a connection that was not redirected was proxied")
	}
	for _, c := range f.Get(t).Calls {
		if strings.HasPrefix(c, "set") {
			t.Errorf("e/ts changed the host's Tailscale: %q", c)
		}
	}
}

// By default Kild never sets the host's exit node: Ensure refuses with the command,
// and without an exit node internet destinations are refused (fail closed).
func TestRefusesWithoutHostExitNode(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	_, err := ensure(serveEgress(t, cfg(f.CLI, "exit")), "p1")
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "--exit-node=exit --exit-node-allow-lan-access=true") {
		t.Fatalf("got %v", err)
	}
	if len(f.Get(t).Set) != 0 {
		t.Error("the host's exit node was changed")
	}
	f.Edit(t, func(s *tailscaletest.State) { s.Down = true })
	if _, err := ensure(serveEgress(t, cfg(f.CLI, "")), "p2"); !strings.Contains(fmt.Sprint(err), "tailscaled is not running") {
		t.Fatalf("tailscaled down: %v", err)
	}
}

// With "Set the host's exit node" on, Kild sets it (LAN access kept) and
// Ensure succeeds; without the operator right it explains the fix.
func TestSetsHostExitNodeWhenAllowed(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	raw := json.RawMessage(strings.Replace(string(cfg(f.CLI, "exit")), "{", `{"manageExitNode":true,`, 1))
	if _, err := ensure(serveEgress(t, raw), "p1"); err != nil {
		t.Fatal(err)
	}
	if got := f.Get(t).Set; got["exit-node"] != "exit" || got["exit-node-allow-lan-access"] != "true" {
		t.Fatalf("set %v", got)
	}
	denied := tailscaletest.Running()
	denied.Deny = true
	f.Put(t, denied)
	if _, err := ensure(serveEgress(t, raw), "p2"); !strings.Contains(fmt.Sprint(err), "--operator=") {
		t.Fatalf("not the operator: %v", err)
	}
}

// The proxy is on the server's own machine: a node is refused, with what to do instead.
func TestRefusesOtherNodes(t *testing.T) {
	f := tailscaletest.New(t, usingExit())
	c := egressv1connect.NewEgressServiceClient(http.DefaultClient, serveEgress(t, cfg(f.CLI, "exit")))
	_, err := c.Ensure(context.Background(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: "p1", NodeId: "nd_a"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "nd_a") || !strings.Contains(err.Error(), "e/gateway") {
		t.Fatalf("got %v", err)
	}
}

func TestExitCheck(t *testing.T) {
	st := usingExit().Status
	for _, name := range []string{"exit", "100.64.0.9", "exit.tail1234.ts.net"} {
		if err := exitCheck(&st, name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if tailscale.Code(exitCheck(&st, "other")) != "exit-node" {
		t.Error("unknown exit node accepted")
	}
	st.Peer["nodekey:exit"].Online = false
	if err := exitCheck(&st, "exit"); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("offline: %v", err)
	}
	if !onTailnet(netip.MustParseAddr("100.101.1.2")) || onTailnet(netip.MustParseAddr("1.1.1.1")) {
		t.Error("tailnet ranges")
	}
}

func ensure(base, project string) (*egressv1.EnsureResponse, error) {
	c := egressv1connect.NewEgressServiceClient(http.DefaultClient, base)
	r, err := c.Ensure(context.Background(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: project}))
	if err != nil {
		return nil, err
	}
	return r.Msg, nil
}
