package gateway

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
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
	g := &gateway{env: &sdk.Env{InstanceID: "gw1"}, st: persisted{Projects: map[string]bool{}}}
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
	g := &gateway{env: &sdk.Env{InstanceID: "gw1"}, st: persisted{PrivateKey: b64(k.Bytes()), PresharedKey: b64(make([]byte, 32))}}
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
	if strings.Contains(s, g.st.PrivateKey) {
		t.Error("setup script leaks this side's private key")
	}
	if g.publicAddress() != "" {
		t.Errorf("a named endpoint has no known address, got %q", g.publicAddress())
	}
}

func TestValidate(t *testing.T) {
	d := validate(json.RawMessage(`{"endpoint":"203.0.113.9","peerPublicKey":"nope","tunnelAddress":"10.9.0.2/32","gatewayAddress":"10.73.0.1/24"}`))
	got := map[string]bool{}
	for _, e := range d.Errors {
		got[e.Path] = true
	}
	for _, want := range []string{"/endpoint", "/peerPublicKey", "/tunnelAddress"} {
		if !got[want] {
			t.Errorf("no error for %s in %v", want, d.Errors)
		}
	}
}
