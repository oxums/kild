package nativeshim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/nativeshim"
	"github.com/lu2000luk/kild/core/component/nativeshim/nativetest"
	"github.com/lu2000luk/kild/core/config"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

const id = "e/native-hello"

// info is what the test library answers to GetInfo.
func info() []byte {
	b, _ := proto.Marshal(&componentv1.GetInfoResponse{Id: id, Kind: "egress", Version: "0.1.0", DisplayName: "Native hello",
		Contracts:      []*componentv1.ContractVersion{{Name: "component", Versions: []string{"1.0"}}, {Name: "egress", Versions: []string{"1.0"}}},
		InstanceSchema: []byte(`{"type":"object","properties":{"crash":{"type":"boolean","default":false,"title":"Crash on test"}}}`),
		ConfigVersion:  1, Stability: "experimental"})
	return b
}

// standin is the Go stand-in for a native library: the same calls, no C.
type standin struct{}

func (*standin) Call(_ context.Context, method string, req []byte) ([]byte, error) {
	switch method {
	case "/kild.component.v1.ComponentService/GetInfo":
		return info(), nil
	case "/kild.component.v1.ComponentService/Configure":
		return nil, nil
	case "/kild.egress.v1.EgressService/GetCapabilities":
		return proto.Marshal(&egressv1.GetCapabilitiesResponse{Capabilities: &egressv1.Capabilities{StableIp: true}})
	case "/kild.egress.v1.EgressService/Ensure":
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no gateway"))
	}
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New(method))
}

func (*standin) Close() {}

func settings(t *testing.T) *config.Resolver {
	t.Helper()
	r := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range map[string]any{"component.supervisor.backoff.base": 10, "component.supervisor.backoff.max": 50,
		"component.health.interval": 50, "component.handshake.timeout": 30_000} {
		if err := r.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func newHost(t *testing.T) *component.Host {
	t.Helper()
	h := component.New(component.Options{Config: settings(t), StateDir: t.TempDir()})
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Close(ctx)
	})
	return h
}

func waitFor(t *testing.T, h *component.Host, iid, what string, cond func(component.Snapshot) bool) component.Snapshot {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		s, err := h.Get(iid)
		if err != nil {
			t.Fatal(err)
		}
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			logs, _ := h.Logs(iid)
			t.Fatalf("timed out waiting for %s; snapshot %+v\nlogs: %+v", what, s, logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func serving(s component.Snapshot) bool { return s.State == component.StateServing }

// The shim's mapping, with a Go stand-in in process: component.v1 through the
// SDK hooks, the kind's service forwarded as raw bytes, errors keep their code.
func TestShimProtocolWithAGoStandIn(t *testing.T) {
	factory := func(env *sdk.Env) (*sdk.Plugin, error) { return nativeshim.NewPlugin(context.Background(), &standin{}) }
	h := newHost(t)
	h.Register(component.Definition{ID: id, Mode: component.ModeInProc, Factory: factory})
	ci, err := h.Describe(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ci.Kind != "egress" || ci.Tier != component.TierExperimental || ci.Stability != "experimental" {
		t.Errorf("info %+v", ci)
	}
	s, err := h.Create(context.Background(), component.CreateRequest{Component: id})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, s.ID, "serving", serving)
	conn, _ := h.Conn(s.ID)
	eg := egressv1connect.NewEgressServiceClient(conn.HTTPClient, conn.BaseURL)
	caps, err := eg.GetCapabilities(context.Background(), connect.NewRequest(&egressv1.GetCapabilitiesRequest{}))
	if err != nil || !caps.Msg.GetCapabilities().GetStableIp() {
		t.Fatalf("forwarded GetCapabilities: %v %v", caps, err)
	}
	_, err = eg.Ensure(context.Background(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: "p"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "no gateway") {
		t.Errorf("error code lost: %v", err)
	}
	_, err = eg.Release(context.Background(), connect.NewRequest(&egressv1.ReleaseRequest{}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("unimplemented: %v", err)
	}
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "egress", Filter: "^component/",
		Definition: component.Definition{ID: id, Mode: component.ModeInProc, Factory: factory}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// ---- the real thing: a C library built here, loaded by a built kild-shim ----

// buildNative compiles the C library and kild-shim; it skips when no C compiler exists.
func buildNative(t *testing.T) (lib, shim string) {
	t.Helper()
	return nativetest.Build(t, info())
}

// The exit criterion's second half: a native library loads through the shim
// host (here as a drop-in package), passes the component conformance suite,
// and a segfault inside it, or a kill of the shim, leaves the host serving and
// the component restarted.
func TestNativeLibraryThroughTheShim(t *testing.T) {
	lib, shim := buildNative(t)
	data, err := os.ReadFile(lib)
	if err != nil {
		t.Fatal(err)
	}

	r := settings(t)
	for k, v := range map[string]any{"component.shim.binary": shim, "component.packages.allow_unsigned": true} {
		if err := r.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	h := component.New(component.Options{Config: r, StateDir: t.TempDir()})
	h.Register(component.Definition{ID: "e/bystander", Mode: component.ModeInProc,
		Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
			p, err := nativeshim.NewPlugin(context.Background(), &standin{})
			if p != nil {
				p.Info.ID = "e/bystander"
			}
			return p, err
		}})
	m := component.PackageManifest{ID: id, Kind: "egress", Version: "0.1.0", Contracts: map[string]string{"egress": "1"}}
	m.Run.Mode = component.ModeNative
	m.Run.Binaries = map[string]string{component.Platform(): "lib/" + filepath.Base(lib)}
	var pkg bytes.Buffer
	if err := component.Pack(&pkg, m, []component.PackFile{{Path: "lib/" + filepath.Base(lib), Data: data}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.PackagesDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.PackagesDir(), "native-hello.kpkg"), pkg.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	st := h.LoadPackages(context.Background())
	if len(st) != 1 || st[0].State != component.PackageLoaded || st[0].Mode != component.ModeNative {
		t.Fatalf("native package not loaded: %+v", st)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Close(ctx)
	})
	by, err := h.Create(context.Background(), component.CreateRequest{Component: "e/bystander"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.Create(context.Background(), component.CreateRequest{Component: id})
	if err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "serving through the shim", serving)
	if s.Mode != component.ModeNative || s.PID == 0 {
		t.Errorf("mode %s pid %d", s.Mode, s.PID)
	}

	// A segfault in the library: the call fails, the shim dies, the host restarts it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, err = h.TestConfig(ctx, id, s.ID, json.RawMessage(`{"crash":true}`))
	cancel()
	if err == nil {
		t.Error("the crashing call answered")
	}
	s = waitFor(t, h, s.ID, "restarted after the segfault", func(s component.Snapshot) bool { return serving(s) && s.Restarts >= 1 })
	if !strings.Contains(s.LastError, "native library") || !strings.Contains(s.LastError, "native-hello.kpkg") {
		t.Errorf("crash reason does not explain: %q", s.LastError)
	}
	// A kill of the shim process.
	if err := h.Kill(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, s.ID, "restarted after the kill", func(s component.Snapshot) bool { return serving(s) && s.Restarts >= 2 })
	if b, _ := h.Get(by.ID); !serving(b) || b.Restarts != 0 {
		t.Errorf("the bystander was disturbed: %+v", b)
	}

	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "egress", Filter: "^component/", Settings: r,
		Definition: component.Definition{ID: id, Mode: component.ModeNative, Binary: shim, Args: []string{"--library", lib}}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
