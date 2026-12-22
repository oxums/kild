// Command go is the Go SDK's component for test/sdkcheck. What it does is written down in sdk/BEHAVIOUR.md
// ("The component the test drives"): the other SDKs have the same one.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const schema = `{"type": "object", "additionalProperties": false, "required": ["name"], "properties": {
  "name": {"type": "string", "minLength": 2, "maxLength": 20, "default": "check"},
  "port": {"type": "integer", "minimum": 1, "maximum": 65535, "default": 1},
  "mode": {"type": "string", "enum": ["a", "b"], "default": "a"},
  "tags": {"type": "array", "maxItems": 2, "items": {"type": "string"}, "default": []},
  "sub": {"type": "object", "required": ["q"], "properties": {"q": {"type": "string", "default": ""}}}}}`

type config struct {
	Name string
	Port int
}

func main() {
	switch os.Getenv("SDK_CHECK_NOISE") {
	case "line":
		fmt.Println("hello from the component")
	case "partial":
		fmt.Print("hello")
	}
	sdk.Main(func(env *sdk.Env) (*sdk.Plugin, error) {
		contract := os.Getenv("SDK_CHECK_CONTRACT")
		if contract == "" {
			contract = "1.0"
		}
		var cfg sdk.Config[config]
		return &sdk.Plugin{
			Info: sdk.Info{ID: "e/sdk-check", Kind: "egress", Version: "0.1.0", DisplayName: "SDK check", ConfigVersion: 2, LiveReload: true,
				Contracts: map[string][]string{"egress": {contract}}, InstanceSchema: []byte(schema)},
			Configure: func(_ context.Context, raw json.RawMessage) error {
				env.Logger.Debug("configuring")
				c, err := sdk.Decode[config](raw)
				if err != nil {
					return err
				}
				if c.Name == "reject" {
					return errors.New("the name reject is reserved")
				}
				_, err = cfg.Set(raw)
				env.Logger.Info("configured", "name", c.Name)
				return err
			},
			Validate: func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
				if c, _ := sdk.Decode[config](raw); c.Name == "taken" {
					return &componentv1.Diagnostics{Errors: []*componentv1.FieldError{{Path: "/name", Message: "is taken", Code: "unavailable"}}}
				}
				return nil
			},
			Test: func(_ context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
				ok, msg := true, "reached"
				if c, _ := sdk.Decode[config](raw); c.Name == "offline" {
					ok, msg = false, "cannot reach it"
				}
				return &componentv1.TestConfigResponse{Ok: ok, Message: msg, Steps: []*componentv1.TestStep{{Name: "Reach it", Ok: ok, Message: msg}}}
			},
			ResolveOptions: func(_ context.Context, r *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
				return []*componentv1.Option{{Value: r.Query, Label: r.Query}}, nil
			},
			Migrate: func(context.Context, uint32, json.RawMessage) (json.RawMessage, []string, error) {
				return json.RawMessage(`{"name":"migrated"}`), []string{"renamed"}, nil
			},
			Reconcile: func(_ context.Context, desired json.RawMessage) ([]string, error) {
				return []string{fmt.Sprintf("saw %d bytes", len(desired))}, nil
			},
			Health: func(context.Context) error {
				if cfg.Get().Port == 13 {
					return errors.New("port 13 is unlucky")
				}
				return nil
			},
			Close: func() {
				env.Logger.Info("closing")
				_ = os.WriteFile(filepath.Join(env.StateDir, "closed"), nil, 0o600)
				if os.Getenv("SDK_CHECK_CLOSE") == "hang" {
					time.Sleep(time.Minute)
				}
			},
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(egressv1connect.NewEgressServiceHandler(egress{cfg: &cfg}, opts...))
				mux.Handle(buildcachev1connect.NewBuildCacheServiceHandler(cache{}, opts...))
				mux.Handle(functionv1connect.NewFunctionServiceHandler(function{}, opts...))
			},
		}, nil
	})
}

type egress struct {
	egressv1connect.UnimplementedEgressServiceHandler
	cfg *sdk.Config[config]
}

func (e egress) Ensure(ctx context.Context, r *connect.Request[egressv1.EnsureRequest]) (*connect.Response[egressv1.EnsureResponse], error) {
	id := r.Msg.ProjectId
	what, arg, _ := strings.Cut(id, ":")
	n, _ := strconv.Atoi(arg)
	answer := strconv.Itoa(len(id))
	switch what {
	case "panic":
		panic("the handler crashed on purpose")
	case "missing":
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such project"))
	case "block": // a goroutine that sleeps blocks nothing in Go
		time.Sleep(time.Duration(n) * time.Millisecond)
	case "wait":
		select {
		case <-time.After(time.Duration(n) * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case "print":
		fmt.Println("noise from a handler")
	case "size":
		answer = strings.Repeat("x", n)
	case "name":
		answer = e.cfg.Get().Name
	}
	return connect.NewResponse(&egressv1.EnsureResponse{PublicAddress: answer}), nil
}

type cache struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
}

func (cache) BlobGet(ctx context.Context, r *connect.Request[buildcachev1.BlobGetRequest], s *connect.ServerStream[buildcachev1.BlobGetResponse]) error {
	if err := s.Send(&buildcachev1.BlobGetResponse{Part: &buildcachev1.BlobGetResponse_Info{Info: &buildcachev1.BlobInfo{}}}); err != nil {
		return err
	}
	chunk := func(b string) error {
		return s.Send(&buildcachev1.BlobGetResponse{Part: &buildcachev1.BlobGetResponse_Chunk{Chunk: []byte(b)}})
	}
	switch key := r.Msg.GetKey().GetKey(); key {
	case "panic":
		panic("the stream crashed on purpose")
	case "endless":
		for ctx.Err() == nil {
			if err := chunk("x"); err != nil {
				return err
			}
			time.Sleep(50 * time.Millisecond)
		}
		return ctx.Err()
	default:
		n, _ := strconv.Atoi(key)
		for i := range n {
			if err := chunk(strconv.Itoa(i)); err != nil {
				return err
			}
		}
		return nil
	}
}

func (cache) BlobPut(_ context.Context, s *connect.ClientStream[buildcachev1.BlobPutRequest]) (*connect.Response[buildcachev1.BlobPutResponse], error) {
	var sum uint64
	for s.Receive() {
		sum += uint64(len(s.Msg().GetChunk()))
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	return connect.NewResponse(&buildcachev1.BlobPutResponse{Info: &buildcachev1.BlobInfo{Size: sum}}), nil
}

type function struct {
	functionv1connect.UnimplementedFunctionServiceHandler
}

func (function) Socket(_ context.Context, s *connect.BidiStream[functionv1.SocketRequest, functionv1.SocketResponse]) error {
	for {
		m, err := s.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if f := m.GetFrame(); f != nil {
			if err := s.Send(&functionv1.SocketResponse{Msg: &functionv1.SocketResponse_Frame{Frame: f}}); err != nil {
				return err
			}
		}
	}
}
