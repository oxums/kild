// Package nativeshim is the native-library shim host (D99): it loads a
// component built as a .so/.dll/.dylib exporting the Kild C ABI
// (sdk/native/kild_component.h) and serves it as an ordinary process-mode
// component, so the server and agent never dlopen anything. A segfault or
// abort in the library ends the kild-shim process, which the component host
// supervises like any crashed component: restarted with backoff, Degraded in
// a crash loop, the platform untouched.
//
// The ABI is a handful of named, versioned C exports exchanging Protobuf
// buffers (Envoy's dynamic modules use the same shape: plain C exports, an ABI
// version check at load, ownership of every buffer spelt out):
//
//	uint32_t kild_abi_version(void);                     // must return 1
//	int32_t  kild_v1_call(const char *method, const uint8_t *req, size_t req_len,
//	                      uint8_t **resp, size_t *resp_len); // 0 or a gRPC status code
//	void     kild_v1_free(uint8_t *buf, size_t len);      // frees what call returned
//	int32_t  kild_v1_init(const uint8_t *env_json, size_t len);  // optional
//	uint32_t kild_v1_flags(void);                         // optional; bit 0: call is thread-safe
//	void     kild_v1_shutdown(void);                      // optional
//
// method is the gRPC path ("/kild.component.v1.ComponentService/GetInfo",
// "/kild.egress.v1.EgressService/Ensure"). Calls are unary: streaming RPCs
// need process mode.
package nativeshim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ABIVersion is the C ABI this shim speaks.
const ABIVersion = 1

// HealthMethod is the optional health call; a library answering Unimplemented counts as healthy.
const HealthMethod = "/kild.native.v1.Native/Health"

// Library is a loaded native component. The real one is Open's; tests use Go stand-ins.
type Library interface {
	// Call runs one unary method. A non-nil error is a *connect.Error.
	Call(ctx context.Context, method string, req []byte) ([]byte, error)
	Close()
}

// Env is what the library's kild_v1_init receives, as JSON.
type Env struct {
	InstanceID string `json:"instanceId"`
	StateDir   string `json:"stateDir"`
	LogLevel   string `json:"logLevel"`
}

// Main runs the shim for the library at path, in process mode. It never returns.
func Main(path string, logLevel string) {
	sdk.Main(func(env *sdk.Env) (*sdk.Plugin, error) {
		lib, err := Open(path, Env{InstanceID: env.InstanceID, StateDir: env.StateDir, LogLevel: logLevel})
		if err != nil {
			return nil, err
		}
		return NewPlugin(context.Background(), lib)
	})
}

func method(name string) string { return "/" + componentv1connect.ComponentServiceName + "/" + name }

func callProto(ctx context.Context, lib Library, name string, req, resp proto.Message) error {
	in, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	out, err := lib.Call(ctx, method(name), in)
	if err != nil {
		return err
	}
	if err := proto.Unmarshal(out, resp); err != nil {
		return fmt.Errorf("the library's %s answer is not a valid %T: %w", name, resp, err)
	}
	return nil
}

func unimplemented(err error) bool { return connect.CodeOf(err) == connect.CodeUnimplemented }

// NewPlugin asks the library for its info and maps the SDK's hooks onto its calls.
func NewPlugin(ctx context.Context, lib Library) (*sdk.Plugin, error) {
	info := &componentv1.GetInfoResponse{}
	if err := callProto(ctx, lib, "GetInfo", &componentv1.GetInfoRequest{}, info); err != nil {
		lib.Close()
		return nil, fmt.Errorf("the library's GetInfo failed: %w", err)
	}
	contracts := map[string][]string{}
	for _, c := range info.Contracts {
		if c.Name != "component" { // the SDK adds its own
			contracts[c.Name] = c.Versions
		}
	}
	p := &sdk.Plugin{
		Info: sdk.Info{ID: info.Id, Kind: info.Kind, Role: info.Role, Version: info.Version, DisplayName: info.DisplayName,
			Description: info.Description, Icon: info.Icon, DocsURL: info.DocsUrl, Contracts: contracts,
			InstanceSchema: info.InstanceSchema, BindingSchema: info.BindingSchema, ConfigVersion: info.ConfigVersion,
			LiveReload: info.ConfigReload == componentv1.ConfigReload_CONFIG_RELOAD_LIVE, Provides: info.Provides, Stability: info.Stability},
		Close: lib.Close,
	}
	p.Configure = func(ctx context.Context, cfg json.RawMessage) error {
		return callProto(ctx, lib, "Configure", &componentv1.ConfigureRequest{Config: cfg, ConfigVersion: info.ConfigVersion}, &componentv1.ConfigureResponse{})
	}
	p.Validate = func(ctx context.Context, cfg json.RawMessage, binding bool) *componentv1.Diagnostics {
		res := &componentv1.ValidateConfigResponse{}
		err := callProto(ctx, lib, "ValidateConfig", &componentv1.ValidateConfigRequest{Config: cfg, ConfigVersion: info.ConfigVersion, Binding: binding}, res)
		switch {
		case unimplemented(err):
			return nil
		case err != nil:
			return &componentv1.Diagnostics{Errors: []*componentv1.FieldError{{Message: err.Error(), Code: "component"}}}
		}
		return res.Diagnostics
	}
	p.Test = func(ctx context.Context, cfg json.RawMessage) *componentv1.TestConfigResponse {
		res := &componentv1.TestConfigResponse{}
		err := callProto(ctx, lib, "TestConfig", &componentv1.TestConfigRequest{Config: cfg}, res)
		switch {
		case unimplemented(err):
			return &componentv1.TestConfigResponse{Ok: true, Message: "Config is valid"}
		case err != nil:
			return &componentv1.TestConfigResponse{Ok: false, Message: err.Error()}
		}
		return res
	}
	p.ResolveOptions = func(ctx context.Context, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
		res := &componentv1.ResolveOptionsResponse{}
		if err := callProto(ctx, lib, "ResolveOptions", req, res); err != nil {
			return nil, err
		}
		return res.Options, nil
	}
	p.Migrate = func(ctx context.Context, from uint32, cfg json.RawMessage) (json.RawMessage, []string, error) {
		res := &componentv1.MigrateConfigResponse{}
		if err := callProto(ctx, lib, "MigrateConfig", &componentv1.MigrateConfigRequest{Config: cfg, FromVersion: from}, res); err != nil {
			return nil, nil, err
		}
		return res.Config, res.Notes, nil
	}
	p.Reconcile = func(ctx context.Context, desired json.RawMessage) ([]string, error) {
		res := &componentv1.ReconcileResponse{}
		if err := callProto(ctx, lib, "Reconcile", &componentv1.ReconcileRequest{Desired: desired}, res); err != nil && !unimplemented(err) {
			return nil, err
		}
		return res.Actions, nil
	}
	p.Health = func(ctx context.Context) error {
		if _, err := lib.Call(ctx, HealthMethod, nil); err != nil && !unimplemented(err) {
			return err
		}
		return nil
	}
	p.Mount = func(mux *http.ServeMux, opts ...connect.HandlerOption) {
		mux.Handle("/", &forwarder{lib: lib, opts: append(opts, connect.WithCodec(rawCodec{}))})
	}
	return p, nil
}

// forwarder serves every other unary method (the kind's service) by handing
// the request bytes to the library: Connect, gRPC and gRPC-Web, binary only.
type forwarder struct {
	lib      Library
	opts     []connect.HandlerOption
	handlers sync.Map // path → http.Handler
}

func (f *forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.Count(path, "/") != 2 || !strings.HasPrefix(path, "/") {
		http.NotFound(w, r)
		return
	}
	h, ok := f.handlers.Load(path)
	if !ok {
		h, _ = f.handlers.LoadOrStore(path, connect.NewUnaryHandler(path, func(ctx context.Context, req *connect.Request[raw]) (*connect.Response[raw], error) {
			out, err := f.lib.Call(ctx, path, *req.Msg)
			if err != nil {
				return nil, err
			}
			res := raw(out)
			return connect.NewResponse(&res), nil
		}, f.opts...))
	}
	h.(http.Handler).ServeHTTP(w, r)
}

// raw is an undecoded Protobuf message; rawCodec passes it through as is.
type raw []byte

type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(v any) ([]byte, error) {
	m, ok := v.(*raw)
	if !ok {
		return nil, fmt.Errorf("nativeshim: cannot marshal %T", v)
	}
	return *m, nil
}

func (rawCodec) Unmarshal(b []byte, v any) error {
	m, ok := v.(*raw)
	if !ok {
		return fmt.Errorf("nativeshim: cannot unmarshal into %T", v)
	}
	*m = append((*m)[:0], b...)
	return nil
}

// statusError turns a library's return code and message into a connect error.
func statusError(code int32, msg []byte) error {
	text := strings.TrimSpace(string(msg))
	if text == "" {
		text = fmt.Sprintf("the native library returned code %d", code)
	}
	if code < 1 || code > 16 {
		return connect.NewError(connect.CodeUnknown, errors.New(text))
	}
	return connect.NewError(connect.Code(code), errors.New(text))
}
