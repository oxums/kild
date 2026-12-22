package gateway

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

var peer = base64.StdEncoding.EncodeToString(make([]byte, 32))

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "egress", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New},
		Config: json.RawMessage(`{"endpoint":"203.0.113.9:51820","peerPublicKey":"` + peer + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestEnsureNeedsSetup(t *testing.T) {
	g := &gateway{env: &sdk.Env{InstanceID: "gw1"}, st: persisted{tunnel: tunnel{Projects: map[string]bool{}}}}
	if _, err := g.cfg.Set(json.RawMessage(`{"endpoint":"203.0.113.9:51820"}`)); err != nil {
		t.Fatal(err)
	}
	_, err := g.Ensure(context.Background(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: "p1"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "setup script") {
		t.Fatalf("Ensure before setup: %v, want FailedPrecondition naming the setup script", err)
	}
}

// The script names this side's public key (derived from the kept private
// key), never the private key, and the VPS's own key stays on the VPS.
func TestSetupScript(t *testing.T) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{env: &sdk.Env{InstanceID: "gw1"}, st: persisted{tunnel: tunnel{PrivateKey: b64(k.Bytes()), PresharedKey: b64(make([]byte, 32))}}}
	if _, err := g.cfg.Set(json.RawMessage(`{"endpoint":"gw.example.com:51999","tunnelAddress":"10.73.0.2/32","gatewayAddress":"10.73.0.1/24","interfaceName":"kild"}`)); err != nil {
		t.Fatal(err)
	}
	s, err := g.setupScript()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PublicKey = " + b64(k.PublicKey().Bytes()), "ListenPort = 51999", "AllowedIPs = 10.73.0.2/32", "ip saddr 10.73.0.0/24", "wg-quick@kild"} {
		if !strings.Contains(s, want) {
			t.Errorf("setup script lacks %q:\n%s", want, s)
		}
	}
	_, conf, _ := strings.Cut(s, "kild.conf <<KILD\n")
	conf, _, _ = strings.Cut(conf, "\nKILD\n")
	for line := range strings.SplitSeq(conf, "\n") { // wg-quick takes one setting per line and refuses the rest
		if !regexp.MustCompile(`^($|#|\[(Interface|Peer)\]$|[A-Za-z]+ = \S)`).MatchString(line) {
			t.Errorf("wg-quick cannot read %q", line)
		}
	}
	if strings.Contains(s, g.st.PrivateKey) {
		t.Error("setup script leaks this side's private key")
	}
	if g.publicAddress() != "" {
		t.Errorf("a named endpoint has no known address, got %q", g.publicAddress())
	}
}

func TestValidate(t *testing.T) {
	d := validate(json.RawMessage(`{"endpoint":"203.0.113.9","peerPublicKey":"nope","nodeKeys":["nd_a ` + peer + `","` + peer + `","nd_b nope",""],"tunnelAddress":"10.9.0.2/32","gatewayAddress":"10.73.0.1/24"}`))
	got := map[string]bool{}
	for _, e := range d.Errors {
		got[e.Path] = true
	}
	for _, want := range []string{"/endpoint", "/peerPublicKey", "/tunnelAddress", "/nodeKeys/2", "/nodeKeys/3"} {
		if !got[want] {
			t.Errorf("no error for %s in %v", want, d.Errors)
		}
	}
	if len(got) != 5 {
		t.Errorf("a good line was refused: %v", d.Errors)
	}
}

// live is a gateway as the core runs it, on a state directory.
type live struct {
	t *testing.T
	p *sdk.Plugin
	c egressv1connect.EgressServiceClient
}

func start(t *testing.T, dir, network string, nodeKeys ...string) *live {
	t.Helper()
	p, err := New(&sdk.Env{InstanceID: "gw1", StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	l := &live{t: t, p: p, c: egressv1connect.NewEgressServiceClient(srv.Client(), srv.URL)}
	l.configure(network, nodeKeys...)
	return l
}

func (l *live) configure(network string, nodeKeys ...string) {
	l.t.Helper()
	raw, _ := json.Marshal(map[string]any{"endpoint": "203.0.113.9:51820", "peerPublicKey": peer, "tunnelAddress": "10.73.0.2/32", "gatewayAddress": network, "interfaceName": "kild", "nodeKeys": nodeKeys})
	if err := l.p.Configure(context.Background(), raw); err != nil {
		l.t.Fatal(err)
	}
}

func (l *live) ensure(project, node string) (*networkv1.EgressPath, error) {
	res, err := l.c.Ensure(context.Background(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: project, NodeId: node}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Path, nil
}

func (l *live) path(project, node string) *networkv1.EgressPath {
	l.t.Helper()
	p, err := l.ensure(project, node)
	if err != nil {
		l.t.Fatalf("%s on %q: %v", project, node, err)
	}
	return p
}

func (l *live) status() *egressv1.GetStatusResponse {
	l.t.Helper()
	res, err := l.c.GetStatus(context.Background(), connect.NewRequest(&egressv1.GetStatusRequest{}))
	if err != nil {
		l.t.Fatal(err)
	}
	return res.Msg
}

// lines are what the setup script prints for nodes.
func (l *live) lines() (out []string) {
	for _, m := range regexp.MustCompile(`(?m)^echo "(nd_\S+ \S+)"$`).FindAllStringSubmatch(l.status().SetupScript, -1) {
		out = append(out, m[1])
	}
	return out
}

const lan = "10.73.0.1/24"

// A gateway from before there were nodes keeps its key, address and path id. A
// node gets its own, which works once the admin has put it on the VPS.
func TestNodeTunnels(t *testing.T) {
	dir := t.TempDir()
	key := b64(append(make([]byte, 31), 7))
	if err := os.WriteFile(filepath.Join(dir, "gateway.json"), []byte(`{"privateKey":"`+key+`","presharedKey":"`+peer+`","projects":{"p1":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l := start(t, dir, lan)
	server := l.path("p1", "")
	if wg := server.Wireguard; server.Id != "gw-gw1" || wg.PrivateKey != key || wg.PresharedKey != peer || wg.Address != "10.73.0.2/32" {
		t.Fatalf("the server's own path changed: %v", server)
	}
	before := l.status()
	if n := strings.Count(before.SetupScript, "[Peer]"); n != 1 || strings.Contains(before.SetupScript+before.SetupHelp, "Nodes on the gateway") {
		t.Fatalf("%d peers without a node:\n%s", n, before.SetupScript)
	}

	// Refused until its key is on the VPS, with everything the admin needs.
	_, err := l.ensure("p1", "nd_a")
	lines := l.lines()
	if len(lines) != 1 {
		t.Fatalf("lines %q", lines)
	}
	pub := keyOf(lines[0])
	for _, want := range []string{"nd_a", pub, "10.73.0.3/32", "setup script", "Nodes on the gateway"} {
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
			t.Fatalf("%v lacks %q", err, want)
		}
	}
	st := l.status()
	if !strings.Contains(st.SetupScript, "[Peer]\n# node nd_a\nPublicKey = "+pub+"\n") || !strings.Contains(st.SetupScript, "AllowedIPs = 10.73.0.3/32") || !strings.Contains(st.SetupHelp, pub) {
		t.Fatalf("%s\n%s", st.SetupHelp, st.SetupScript)
	}
	if len(st.Paths) != 2 || !st.Paths[0].Ready || st.Paths[1].Ready || st.Paths[1].PathId != "gw-gw1-nd_a" || !strings.Contains(st.Paths[1].Message, pub) {
		t.Fatalf("%v", st.Paths)
	}
	_, _ = l.ensure("p1", "nd_b")
	l.configure(lan, l.lines()...)
	a, b := l.path("p1", "nd_a"), l.path("p1", "nd_b")
	if a.Wireguard.PrivateKey == b.Wireguard.PrivateKey || a.Wireguard.PrivateKey == key || a.Wireguard.PresharedKey == b.Wireguard.PresharedKey ||
		a.Wireguard.Address != "10.73.0.3/32" || b.Wireguard.Address != "10.73.0.4/32" || a.Id == b.Id {
		t.Fatalf("%v\n%v", a, b)
	}
	if !proto.Equal(l.path("p2", "nd_a"), a) {
		t.Fatal("another project has another tunnel on the same node")
	}

	// The same after a restart, and when a project left and came back.
	l = start(t, dir, lan, l.lines()...)
	if _, err := l.c.Release(context.Background(), connect.NewRequest(&egressv1.ReleaseRequest{ProjectId: "p1"})); err != nil {
		t.Fatal(err)
	}
	for _, p := range l.status().Paths {
		if p.ProjectId == "p1" {
			t.Fatalf("still there after Release: %v", p)
		}
	}
	for node, was := range map[string]*networkv1.EgressPath{"": server, "nd_a": a, "nd_b": b} {
		if now := l.path("p1", node); !proto.Equal(now, was) {
			t.Fatalf("%q: %v then %v", node, was, now)
		}
	}

	// A removed node: its line goes, and with it its key, here and in the script.
	l.configure(lan, l.lines()[1])
	if s := l.status().SetupScript; strings.Contains(s, pub) || !strings.Contains(s, "node nd_b") {
		t.Fatal("the script still lets the removed node in")
	}
	if _, err := l.ensure("p1", "nd_a"); connect.CodeOf(err) != connect.CodeFailedPrecondition || strings.Contains(err.Error(), pub) {
		t.Fatalf("its old key came back: %v", err)
	}
	if !proto.Equal(l.path("p1", "nd_b"), b) || !proto.Equal(l.path("p1", ""), server) {
		t.Fatal("the others changed")
	}
}

func TestNodeAddressesRunOut(t *testing.T) {
	l := start(t, t.TempDir(), "10.73.0.1/29") // 1 the VPS, 2 the server, 3 to 6 nodes, 7 broadcast
	for i := range 4 {
		if _, err := l.ensure("p1", fmt.Sprintf("nd_%d", i)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatal(err)
		}
	}
	_, err := l.ensure("p1", "nd_4")
	if connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "larger network") {
		t.Fatalf("%v", err)
	}
	if s := l.status().SetupScript; !strings.Contains(s, "10.73.0.6/32") || strings.Contains(s, "nd_4") || strings.Contains(s, "10.73.0.7/32") {
		t.Fatal(s)
	}
	if l.path("p1", "").Wireguard.Address != "10.73.0.2/32" {
		t.Fatal("the server lost its tunnel")
	}
	if _, err := l.ensure("p1", "$(reboot)"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a node id that would run on the VPS: %v", err)
	}
}

func TestNodesAtOnce(t *testing.T) {
	l := start(t, t.TempDir(), lan)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() { _, _ = l.ensure(fmt.Sprintf("p%d", i%5), fmt.Sprintf("nd_%d", i%4)) })
	}
	wg.Wait()
	lines := l.lines()
	l.configure(lan, lines...)
	keys, addrs := map[string]bool{}, map[string]bool{}
	for i := range 4 {
		p := l.path("p0", fmt.Sprintf("nd_%d", i)).Wireguard
		keys[p.PrivateKey], addrs[p.Address] = true, true
	}
	if len(lines) != 4 || len(keys) != 4 || len(addrs) != 4 {
		t.Fatalf("%d lines, %d keys, %d addresses", len(lines), len(keys), len(addrs))
	}
}
