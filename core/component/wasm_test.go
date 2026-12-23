package component_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/wasmhost"
	"github.com/lu2000luk/kild/core/component/wasmhost/wasmtest"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
)

func TestMain(m *testing.M) {
	wasmtest.Main()
	os.Exit(m.Run())
}

// aComponent is how a WebAssembly component starts. The stand-in for f-wasm reads no further, and Kild itself never does.
var aComponent = []byte("\x00asm\x0d\x00\x01\x00")

func wasmManifest() component.PackageManifest {
	m := component.PackageManifest{ID: wasmtest.ID, Kind: "egress", Version: "1.0.0", Publisher: "Tests",
		Contracts: map[string]string{"component": "1", "egress": ">=1.0 <2"}}
	m.Run.Mode, m.Run.Binaries = component.ModeWasm, map[string]string{component.WasmPlatform: "bin/hello.wasm"}
	return m
}

func packWasm(t *testing.T, m component.PackageManifest, file []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := component.Pack(&b, m, []component.PackFile{{Path: "bin/hello.wasm", Data: file, Mode: 0o644}}, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// wasmHost is a server whose f-wasm is the stand-in, which starts as *how says.
func wasmHost(t *testing.T, over map[string]any) (h *component.Host, how *atomic.Value) {
	t.Helper()
	return wasmHostIn(t, t.TempDir(), over)
}

func wasmHostIn(t *testing.T, dir string, over map[string]any) (h *component.Host, how *atomic.Value) {
	t.Helper()
	how = &atomic.Value{}
	how.Store("")
	settings := map[string]any{"component.packages.allow_unsigned": true, "component.wasm.call_timeout": 300, "component.health.interval": 200}
	for k, v := range over {
		settings[k] = v
	}
	h = component.New(component.Options{Store: component.NewMemStore(), Config: fastSettings(t, settings), StateDir: dir, Wasm: &component.WasmRunner{
		Find:  func(context.Context) (string, error) { return os.Args[0], nil },
		Env:   func() []string { return wasmtest.Env(how.Load().(string)) },
		Rules: func() (wasmhost.Node, error) { return wasmhost.Node{Deny: []string{"10.0.0.0/8"}}, nil },
	}})
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return h, how
}

// serveWasm installs the component and starts one of it.
func serveWasm(t *testing.T, h *component.Host, m component.PackageManifest) (id string, ensure func(project string) error) {
	t.Helper()
	drop(t, h, "hello.kpkg", packWasm(t, m, aComponent))
	if st := h.LoadPackages(context.Background()); len(st) != 1 || st[0].State != component.PackageLoaded {
		t.Fatalf("not loaded: %+v", st)
	}
	s, err := h.Create(context.Background(), component.CreateRequest{Component: m.ID, Name: "Hello"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "serving", serving)
	if s.Mode != component.ModeWasm || s.PID == 0 || s.PID == os.Getpid() {
		t.Errorf("mode %s, pid %d: it has a process of its own", s.Mode, s.PID)
	}
	conn, err := h.Conn(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	client := egressv1connect.NewEgressServiceClient(conn.HTTPClient, conn.BaseURL)
	return s.ID, func(project string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := client.Ensure(ctx, connect.NewRequest(&egressv1.EnsureRequest{ProjectId: project}))
		if err == nil && res.Msg.PublicAddress != project {
			err = errors.New("the answer is " + res.Msg.PublicAddress)
		}
		return err
	}
}

// A call that loops is stopped at the limit, the instance starts again with backoff, and one that never comes up ends degraded.
func TestWasmComponentTimeout(t *testing.T) {
	h, how := wasmHost(t, nil)
	id, ensure := serveWasm(t, h, wasmManifest())
	if err := ensure("fine"); err != nil {
		t.Fatal(err)
	}
	if err := ensure("loop"); connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "component.wasm.call_timeout") {
		t.Errorf("the call says %v", err)
	}
	s := waitFor(t, h, id, "a restart", func(s component.Snapshot) bool { return serving(s) && s.Restarts >= 1 })
	if !strings.Contains(s.LastError, "component.wasm.call_timeout") || !strings.Contains(s.LastError, "Only e/wasm-hello stopped") {
		t.Errorf("the reason names no setting, or not what stopped: %q", s.LastError)
	}
	if err := ensure("fine"); err != nil {
		t.Errorf("after the restart: %v", err)
	}

	how.Store("exit")
	if err := h.Kill(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, id, "degraded", func(s component.Snapshot) bool { return s.State == component.StateDegraded })
	if !strings.Contains(s.Reason+s.LastError, "memory allocation of 64 bytes failed") {
		t.Errorf("the program's own words are missing: %q %q", s.Reason, s.LastError)
	}
}

func TestWasmComponentMemory(t *testing.T) {
	h, _ := wasmHost(t, nil)
	id, ensure := serveWasm(t, h, wasmManifest())
	if err := ensure("memory"); connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "component.wasm.memory") {
		t.Errorf("the call says %v", err)
	}
	waitFor(t, h, id, "a restart", func(s component.Snapshot) bool {
		return serving(s) && s.Restarts >= 1 && strings.Contains(s.LastError, "component.wasm.memory")
	})
}

// A component that dies or talks nonsense takes nothing with it: its instance starts again.
func TestWasmComponentHostileChild(t *testing.T) {
	h, _ := wasmHost(t, map[string]any{"component.supervisor.crashloop.restarts": 10})
	id, ensure := serveWasm(t, h, wasmManifest())
	for i, project := range []string{"die", "noise", "huge"} {
		if err := ensure(project); err == nil {
			t.Errorf("%s: no error", project)
		}
		waitFor(t, h, id, "a restart after "+project, func(s component.Snapshot) bool { return serving(s) && s.Restarts > i })
		if err := ensure("fine"); err != nil {
			t.Errorf("after %s: %v", project, err)
		}
	}
}

// Every kind Kild knows is in the table, and those a component in WebAssembly cannot be are refused at install, each with its reason.
func TestWasmComponentKind(t *testing.T) {
	h, _ := wasmHost(t, nil)
	refused := 0
	for kind := range component.Supported {
		if kind == "component" {
			continue
		}
		m := wasmManifest()
		m.ID, m.Kind, m.Contracts = "x/"+kind, kind, map[string]string{kind: "1"}
		data := packWasm(t, m, aComponent)
		if slices.Contains([]string{"chat", "dns", "egress"}, kind) {
			if !slices.Contains(component.WasmKinds(), kind) {
				t.Errorf("%s is not allowed", kind)
			}
			continue
		}
		refused++
		drop(t, h, kind+".kpkg", data)
	}
	st := h.LoadPackages(context.Background())
	if len(st) != refused {
		t.Errorf("%d packages, want %d", len(st), refused)
	}
	for _, p := range st {
		kind := strings.TrimSuffix(p.File, ".kpkg")
		if p.State != component.PackageRejected || !strings.Contains(p.Error, "a component of kind "+kind+" cannot be WebAssembly: ") ||
			!strings.Contains(p.Error, "chat, dns, egress") || !strings.Contains(p.Error, "run.mode: process") || strings.Contains(p.Error, "not looked at it yet") {
			t.Errorf("%s: %s %q", kind, p.State, p.Error)
		}
	}
}

// What a manifest or a file may not be is refused at install, before anything of it runs.
func TestWasmComponentRefusals(t *testing.T) {
	h, _ := wasmHost(t, nil)
	with := func(change func(*component.PackageManifest)) []byte {
		m := wasmManifest()
		change(&m)
		return packWasm(t, m, aComponent)
	}
	allow := func(name string, values ...string) []byte {
		return with(func(m *component.PackageManifest) {
			m.Permissions = []component.Permission{{Name: name, Values: values}}
		})
	}
	cases := map[string]struct {
		data []byte
		want string
	}{
		"root":     {allow("root"), "without any rights"},
		"files":    {allow("files", "/etc"), "sees no files"},
		"programs": {allow("programs", "git"), "starts no programs"},
		"network":  {allow("network"), "permission network: "},
		"devices":  {allow("devices", "/dev/kvm"), "sees no devices"},
		"listen":   {allow("listen", "8080"), "opens no ports"},
		"host":     {allow("internet", "https://api.example.com/"), "is no host"},
		"args":     {with(func(m *component.PackageManifest) { m.Run.Args = []string{"-v"} }), "run.args needs run.mode process"},
		"platform": {with(func(m *component.PackageManifest) {
			m.Run.Binaries = map[string]string{"linux/amd64": "bin/hello.wasm"}
		}), "binaries: { wasm: "},
		"mode":   {with(func(m *component.PackageManifest) { m.Run.Mode = component.ModeProcess }), "needs run.mode: wasm"},
		"module": {packWasm(t, wasmManifest(), []byte("\x00asm\x01\x00\x00\x00")), "not a component"},
		"cwasm":  {packWasm(t, wasmManifest(), []byte("\x7fELF\x02\x01\x01\x00")), "native code"},
		"exe":    {packWasm(t, wasmManifest(), []byte("MZ\x90\x00\x03\x00\x00\x00")), "native code"},
		"macho":  {packWasm(t, wasmManifest(), []byte("\xcf\xfa\xed\xfe\x07\x00\x00\x01")), "native code"},
		"text":   {packWasm(t, wasmManifest(), []byte("#!/bin/sh\n")), "is not WebAssembly"},
	}
	for name, c := range cases {
		drop(t, h, name+".kpkg", c.data)
	}
	st := h.LoadPackages(context.Background())
	if len(st) != len(cases) {
		t.Errorf("%d packages, want %d", len(st), len(cases))
	}
	for _, p := range st {
		if want := cases[strings.TrimSuffix(p.File, ".kpkg")].want; p.State != component.PackageRejected || !strings.Contains(p.Error, want) {
			t.Errorf("%s: %s %q, want %q", p.File, p.State, p.Error, want)
		}
	}
}

// f-wasm gets the hosts the manifest declares, and what it says about an import that is not declared is what the install says.
func TestWasmComponentPermissions(t *testing.T) {
	for _, x := range []struct {
		perms []component.Permission
		want  string // what f-wasm gets
	}{
		{nil, `"internet":null`},
		{[]component.Permission{{Name: "internet"}}, `"internet":[]`},
		{[]component.Permission{{Name: "internet", Values: []string{"api.example.com", "*.example.org"}}}, `"internet":["api.example.com","*.example.org"]`},
	} {
		h, _ := wasmHost(t, map[string]any{"component.wasm.allow_cidrs": "192.168.1.10, 10.1.0.0/16"})
		m := wasmManifest()
		m.Permissions = x.perms
		id, _ := serveWasm(t, h, m)
		if p := h.Packages()[0]; p.Sandbox == nil || p.Sandbox.Internet != (len(x.perms) > 0) || p.Sandbox.CallTimeoutMs != 300 {
			t.Errorf("what the dashboard says about it: %+v", p.Sandbox)
		}
		logs, err := h.Logs(id)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, l := range logs {
			if s, ok := l.Attrs["settings"].(string); ok {
				got = s
			}
		}
		for _, want := range []string{x.want, `"deny":["10.0.0.0/8"],"allow":["192.168.1.10/32","10.1.0.0/16"]`, `"sandbox":"strict"`, `"callTimeoutMs":300,`} {
			if !strings.Contains(got, want) {
				t.Errorf("the settings lack %s: %s", want, got)
			}
		}
	}

	h, how := wasmHost(t, nil)
	how.Store("refuse")
	drop(t, h, "hello.kpkg", packWasm(t, wasmManifest(), aComponent))
	if st := h.LoadPackages(context.Background()); st[0].State != component.PackageRejected || !strings.Contains(st[0].Error, "wasi:http/types") {
		t.Errorf("an import that is not declared: %+v", st[0])
	}
}

// A package that was checked once is not compiled again when the server starts, but its files are looked at.
func TestWasmComponentCheckIsKept(t *testing.T) {
	dir := t.TempDir()
	h, _ := wasmHostIn(t, dir, nil)
	drop(t, h, "hello.kpkg", packWasm(t, wasmManifest(), aComponent))
	first := h.LoadPackages(context.Background())
	if len(first) != 1 || first[0].State != component.PackageLoaded {
		t.Fatalf("not loaded: %+v", first)
	}
	h.PruneUnpacked(wasmtest.ID, first[0].SHA256)
	kept, _ := filepath.Glob(filepath.Join(dir, "packages", "*", "*.info"))
	if len(kept) != 1 {
		t.Fatalf("what is kept: %v", kept)
	}

	restart := func() component.PackageStatus {
		t.Helper()
		h, how := wasmHostIn(t, dir, nil)
		how.Store("refuse") // what a start would say now
		st := h.LoadPackages(context.Background())
		if len(st) != 1 {
			t.Fatalf("%+v", st)
		}
		if st[0].State == component.PackageLoaded {
			info, err := h.Describe(context.Background(), wasmtest.ID)
			if err != nil || info.DisplayName != "Wasm hello" || info.Sandbox == nil {
				t.Errorf("what is known about it: %+v %v", info, err)
			}
		}
		return st[0]
	}
	if st := restart(); st.State != component.PackageLoaded || st.Tier != first[0].Tier {
		t.Errorf("it was started again: %+v", st)
	}
	if err := os.WriteFile(kept[0], []byte("kild-info-v1 of another Kild\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := restart(); st.State != component.PackageRejected || !strings.Contains(st.Error, "wasi:http/types") {
		t.Errorf("an answer to other contracts was used: %+v", st)
	}
}

func TestWasmComponentWithoutRunner(t *testing.T) {
	h := component.New(component.Options{Store: component.NewMemStore(), Config: fastSettings(t, map[string]any{"component.packages.allow_unsigned": true}), StateDir: t.TempDir(),
		Wasm: &component.WasmRunner{Find: func(context.Context) (string, error) { return "", errors.New("f-wasm was not found: download it") }}})
	drop(t, h, "hello.kpkg", packWasm(t, wasmManifest(), aComponent))
	if st := h.LoadPackages(context.Background()); st[0].State != component.PackageRejected || !strings.Contains(st[0].Error, "f-wasm was not found: download it") {
		t.Errorf("%+v", st[0])
	}
}
