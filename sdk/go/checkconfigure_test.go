package sdk

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
)

// CheckOnConfigure: a Test that fails makes Configure fail with Unavailable (the
// host retries), the component stays not serving, and a passing Test configures it.
func TestCheckOnConfigure(t *testing.T) {
	factory := func(*Env) (*Plugin, error) {
		return &Plugin{
			Info: Info{ID: "x/check", Kind: "chat", Version: "1.0.0", DisplayName: "Check", ConfigVersion: 1,
				InstanceSchema: []byte(`{"type":"object","properties":{"token":{"type":"string"}}}`)},
			Configure: func(context.Context, json.RawMessage) error { return nil },
			Mount:     func(*http.ServeMux, ...connect.HandlerOption) {},
			Test: func(_ context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
				if strings.Contains(string(raw), "good") {
					return &componentv1.TestConfigResponse{Ok: true}
				}
				return &componentv1.TestConfigResponse{Message: "401 Unauthorized: the bot token is wrong"}
			},
			CheckOnConfigure: true,
		}, nil
	}
	srv, err := NewServer(factory, &Env{Logger: NewLogger(&discard{}, "error")}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Kill()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	url, ctx := "http://"+ln.Addr().String(), context.Background()
	cc := componentv1connect.NewComponentServiceClient(http.DefaultClient, url)
	health := grpchealth.NewClient(http.DefaultClient, url)

	_, err = cc.Configure(ctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(`{"token":"bad"}`)}))
	if connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "the bot token is wrong") {
		t.Fatalf("failing check: %v", err)
	}
	if r, err := health.Check(ctx, &grpchealth.CheckRequest{}); err != nil || r.Status != grpchealth.StatusNotServing {
		t.Fatalf("after a failed check it serves: %v, %v", r, err)
	}
	if _, err := cc.Configure(ctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(`{"token":"good"}`)})); err != nil {
		t.Fatalf("passing check: %v", err)
	}
	if r, err := health.Check(ctx, &grpchealth.CheckRequest{}); err != nil || r.Status != grpchealth.StatusServing {
		t.Fatalf("after a passing check: %v, %v", r, err)
	}
}
