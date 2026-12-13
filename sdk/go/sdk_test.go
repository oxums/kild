package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
)

func TestHandshakeRoundTrip(t *testing.T) {
	h := Handshake{Protocol: 1, Network: "unix", Address: `C:\Temp\kild-x.sock`}
	got, err := ParseHandshake(h.String() + "\r\n")
	if err != nil || got != h {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, bad := range []string{"", "hello", "kild|x|unix|/a", "kild|1|udp|/a", "kild|1|unix"} {
		if _, err := ParseHandshake(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestConfigHolder(t *testing.T) {
	type C struct{ N int }
	var c Config[C]
	if c.Get().N != 0 {
		t.Fatal("zero value before Set")
	}
	if _, err := c.Set(json.RawMessage(`{"N":3}`)); err != nil || c.Get().N != 3 {
		t.Fatalf("got %v, %v", c.Get(), err)
	}
}

func testFactory(env *Env) (*Plugin, error) {
	return &Plugin{
		Info: Info{ID: "x/test", Kind: "container", Version: "1.0.0", DisplayName: "Test", ConfigVersion: 1,
			InstanceSchema: []byte(`{"type":"object","properties":{"crash":{"type":"boolean","default":false}}}`)},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			var c struct{ Crash bool }
			_ = json.Unmarshal(raw, &c)
			if c.Crash {
				env.Crash("asked to")
			}
			return nil
		},
		Mount: func(*http.ServeMux, ...connect.HandlerOption) {},
	}, nil
}

func serve(t *testing.T, token string) (*Server, string, chan error) {
	t.Helper()
	srv, err := NewServer(testFactory, &Env{Logger: NewLogger(&discard{}, "error")}, token)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	return srv, "http://" + ln.Addr().String(), done
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestTokenRequired(t *testing.T) {
	srv, url, _ := serve(t, "s3cret")
	defer srv.Kill()
	ctx := context.Background()
	_, err := componentv1connect.NewComponentServiceClient(http.DefaultClient, url).GetInfo(ctx, connect.NewRequest(&componentv1.GetInfoRequest{}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("no token: %v", err)
	}
	authed := &http.Client{Transport: bearer{"s3cret"}}
	res, err := componentv1connect.NewComponentServiceClient(authed, url).GetInfo(ctx, connect.NewRequest(&componentv1.GetInfoRequest{}))
	if err != nil || res.Msg.Id != "x/test" {
		t.Fatalf("with token: %v, %v", res, err)
	}
}

func TestHealthFollowsConfigureAndCrashEndsServe(t *testing.T) {
	srv, url, done := serve(t, "")
	ctx := context.Background()
	health := grpchealth.NewClient(http.DefaultClient, url)
	if r, err := health.Check(ctx, &grpchealth.CheckRequest{}); err != nil || r.Status != grpchealth.StatusNotServing {
		t.Fatalf("before configure: %v, %v", r, err)
	}
	cc := componentv1connect.NewComponentServiceClient(http.DefaultClient, url)
	if _, err := cc.Configure(ctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(`{}`)})); err != nil {
		t.Fatal(err)
	}
	if r, err := health.Check(ctx, &grpchealth.CheckRequest{}); err != nil || r.Status != grpchealth.StatusServing {
		t.Fatalf("after configure: %v, %v", r, err)
	}
	if _, err := cc.Configure(ctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(`{"crash":"yes"}`)})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid config: %v", err)
	}
	_, _ = cc.Configure(ctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(`{"crash":true}`)}))
	select {
	case err := <-done:
		var crash *CrashError
		if !errors.As(err, &crash) {
			t.Fatalf("serve returned %v, want a crash", err)
		}
	case <-time.After(5 * time.Second):
		srv.Kill()
		t.Fatal("crash did not end Serve")
	}
}
