package fake_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	"github.com/lu2000luk/kild/plugins/network/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

var fast = json.RawMessage(`{"minIntervalMillis":10}`)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "network", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}, Config: fast})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestSetConnect(t *testing.T) {
	ctx := context.Background()
	p, err := fake.New(&sdk.Env{Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(ctx, json.RawMessage(`{"ipv4Pool":"10.89.0.0/16","ipv6Prefix":"fd6b:696c:6400::/48"}`)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := networkv1connect.NewNetworkServiceClient(srv.Client(), srv.URL)
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	if _, err := c.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}})); err != nil {
		t.Fatal(err)
	}
	req := &networkv1.SetConnectRequest{NetworkId: "env-a", PrivateKey: key(1), Address: "10.249.3.1/24", ListenPort: 51820,
		Peers: []*networkv1.ConnectPeer{{PublicKey: key(2), Address: "10.249.3.7/32"}}}
	res, err := c.SetConnect(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Device == "" || len(res.Msg.Peers) != 1 || res.Msg.Peers[0].LastHandshakeUnix != 0 {
		t.Errorf("response %v", res.Msg)
	}
	req.Peers[0].Address = "10.249.4.7/32"
	if _, err := c.SetConnect(ctx, connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("peer outside the pool: %v", err)
	}
	if _, err := c.SetConnect(ctx, connect.NewRequest(&networkv1.SetConnectRequest{NetworkId: "nope", PrivateKey: key(1), Address: "10.249.3.1/24", ListenPort: 51820})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("unknown network: %v", err)
	}
	res, err = c.SetConnect(ctx, connect.NewRequest(&networkv1.SetConnectRequest{NetworkId: "env-a"}))
	if err != nil || res.Msg.Device != "" {
		t.Errorf("removal: %v %v", res, err)
	}
	caps, _ := c.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
	if !caps.Msg.Capabilities.Connect {
		t.Error("capability connect is off")
	}
}
