package api_test

// The upload endpoints of functions that are WebAssembly components, with
// Kild's own registry and a runner that takes components. What is pinned:
//
//   - a new function has the starter; an upload replaces it in a new revision; both can be downloaded
//   - what others save while an upload runs stays; a source set meanwhile refuses it
//   - not a component, a source that fetches, a runner of files: refused with the fix, and nothing changes
//   - runner= checks an upload for the runner the function moves to
//   - uploads need the right to edit; no sign-in, no upload

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	_ "github.com/lu2000luk/kild/plugins/function/fake"
	"github.com/lu2000luk/kild/sdk/go"
)

type partsRunner struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	mu  sync.Mutex
	fns map[string]*functionv1.Deployment
}

func (r *partsRunner) GetCapabilities(context.Context, *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&functionv1.GetCapabilitiesResponse{Capabilities: &functionv1.Capabilities{
		Tier: functionv1.Tier_TIER_ISOLATE, Available: true, Artifacts: true, Interfaces: []string{"wasi-http@0.2"}, MaxBundleBytes: 64 << 10}}), nil
}

func (r *partsRunner) Validate(context.Context, *connect.Request[functionv1.ValidateRequest]) (*connect.Response[functionv1.ValidateResponse], error) {
	return connect.NewResponse(&functionv1.ValidateResponse{}), nil
}

func (r *partsRunner) Deploy(_ context.Context, req *connect.Request[functionv1.DeployRequest]) (*connect.Response[functionv1.DeployResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := req.Msg.Manifest
	r.fns[m.FunctionId] = &functionv1.Deployment{FunctionId: m.FunctionId, Version: m.Version, State: "running"}
	return connect.NewResponse(&functionv1.DeployResponse{Deployment: r.fns[m.FunctionId]}), nil
}

func (r *partsRunner) List(context.Context, *connect.Request[functionv1.ListRequest]) (*connect.Response[functionv1.ListResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := &functionv1.ListResponse{}
	for _, d := range r.fns {
		res.Deployments = append(res.Deployments, d)
	}
	return connect.NewResponse(res), nil
}

type partsFn struct {
	Function struct {
		ID, Runner string
		Revision   int64
		Spec       struct {
			Artifact struct{ Digest, Manifest, Name string }
			Limits   struct{ TimeoutMs int }
		}
	}
	Deployment *struct{ ID string }
}

// wasmPart is a component with nothing in it but a name.
func wasmPart(name string) []byte {
	return append([]byte("\x00asm\x0d\x00\x01\x00\x00"), append([]byte{byte(len(name) + 1), byte(len(name))}, name...)...)
}

// artifactHarness is a server with its registry, f/parts and f/fake; runner has their ids.
func artifactHarness(t *testing.T) (h *harness, runner map[string]string) {
	t.Helper()
	h = newHarness(t, func(o *api.Options) {
		o.Host.Register(component.Definition{ID: "f/parts", Mode: component.ModeInProc, Factory: func(*sdk.Env) (*sdk.Plugin, error) {
			r := &partsRunner{fns: map[string]*functionv1.Deployment{}}
			return &sdk.Plugin{Info: sdk.Info{ID: "f/parts", Kind: "function", Version: "0.1.0", DisplayName: "Parts", Contracts: map[string][]string{"function": {"1.0"}}},
				Configure: func(context.Context, json.RawMessage) error { return nil },
				Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
					mux.Handle(functionv1connect.NewFunctionServiceHandler(r, opts...))
				}}, nil
		}})
	})
	h.fakes()
	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)
	runner = map[string]string{}
	for _, comp := range []string{"f/parts", "f/fake"} {
		snap, err := h.host.Create(store.WithActor(context.Background(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: comp, Name: comp})
		if err != nil {
			t.Fatal(err)
		}
		runner[comp] = snap.ID
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if s, err := h.host.Get(snap.ID); err == nil && s.State == component.StateServing {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("%s does not serve: %+v %v", comp, s, err)
			}
		}
	}
	return h, runner
}

func TestFunctionArtifactAPI(t *testing.T) {
	h, runner := artifactHarness(t)
	owner := h.setupOwner()
	env := "/v1/environments/" + owner.project("shop").Environment.ID
	send := func(c *client, method, path string, body io.Reader) (int, partsFn, string) {
		t.Helper()
		res, raw := c.raw(method, path, body)
		var out partsFn
		_ = json.Unmarshal(raw, &out)
		return res.StatusCode, out, string(raw)
	}

	// The starter, then an upload.
	var made partsFn
	owner.ok("POST", env+"/functions", map[string]any{"name": "app", "runner": runner["f/parts"]}, &made)
	id := made.Function.ID
	base := "/v1/functions/" + id
	if made.Function.Spec.Artifact.Name != "starter.wasm" || made.Deployment == nil {
		t.Fatalf("a new function: %+v", made)
	}
	code, one, raw := send(owner, "PUT", base+"/artifact?name=app.wasm", bytes.NewReader(wasmPart("one")))
	if code != 200 || one.Function.Spec.Artifact.Name != "app.wasm" || one.Function.Revision <= made.Function.Revision || one.Deployment == nil {
		t.Fatalf("upload: %d %s", code, raw)
	}
	for path, want := range map[string][]byte{"": wasmPart("one"), "?deployment=" + one.Deployment.ID: wasmPart("one")} {
		res, got := owner.raw("GET", base+"/artifact"+path, nil)
		if res.StatusCode != 200 || !bytes.Equal(got, want) || res.Header.Get("Docker-Content-Digest") != one.Function.Spec.Artifact.Digest || res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("download %s: %d %v %q", path, res.StatusCode, res.Header, got)
		}
	}
	if res, got := owner.raw("GET", base+"/artifact?deployment="+made.Deployment.ID, nil); res.StatusCode != 200 || res.Header.Get("Docker-Content-Digest") != made.Function.Spec.Artifact.Digest {
		t.Errorf("the first deployment's component: %d %.80s", res.StatusCode, got)
	}

	// Refused, and nothing changes.
	for name, body := range map[string][]byte{
		"a core module": []byte("\x00asm\x01\x00\x00\x00"), "a precompiled one": []byte("\x7fELF\x02\x01\x01\x00\x00\x00"), "nothing": {},
		"too large": append(wasmPart("big"), make([]byte, 70<<10)...),
	} {
		if code, _, raw := send(owner, "PUT", base+"/artifact", bytes.NewReader(body)); code < 400 || code >= 500 || strings.Contains(raw, "internal") {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	if code, _, raw := send(owner, "PUT", base+"/artifact?deploy=perhaps", bytes.NewReader(wasmPart("x"))); code != 400 {
		t.Errorf("deploy=perhaps: %d %s", code, raw)
	}
	if code, _, _ := send(h.client(), "PUT", base+"/artifact", bytes.NewReader(wasmPart("x"))); code != 401 {
		t.Errorf("without signing in: %d", code)
	}

	// save changes the function while the upload runs.
	save := func(edit func(spec map[string]any)) {
		t.Helper()
		var v struct{ Spec map[string]any }
		owner.ok("GET", base, nil, &v)
		edit(v.Spec)
		owner.ok("PUT", base, map[string]any{"spec": v.Spec, "deploy": false}, nil)
	}
	during := func(name string, change func()) (int, partsFn, string) {
		t.Helper()
		type answer struct {
			code int
			fn   partsFn
			raw  string
		}
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		done := make(chan answer, 1)
		go func() {
			code, fn, raw := send(owner, "PUT", base+"/artifact?deploy=false", pr)
			done <- answer{code, fn, raw}
		}()
		part := wasmPart(name)
		_, _ = pw.Write(part[:9]) // returns once the request is on its way
		time.Sleep(100 * time.Millisecond)
		change()
		_, _ = pw.Write(part[9:])
		_ = pw.Close()
		a := <-done
		return a.code, a.fn, a.raw
	}
	code, two, raw := during("two", func() {
		save(func(sp map[string]any) { sp["limits"] = map[string]any{"timeoutMs": 1234} })
	})
	if code != 200 || two.Function.Spec.Limits.TimeoutMs != 1234 || two.Function.Spec.Artifact.Digest == one.Function.Spec.Artifact.Digest || two.Deployment != nil {
		t.Errorf("an upload during a save: %d %s", code, raw)
	}
	git := func() {
		save(func(sp map[string]any) {
			sp["source"] = map[string]any{"kind": "git", "repo": "github.com/acme/app", "path": "app.wasm"}
		})
	}
	if code, _, raw := during("three", git); code != 409 || !strings.Contains(raw, "source_not_manual") {
		t.Errorf("a source set during the upload: %d %s", code, raw)
	}

	// A function of files moves to the runner: the upload names it.
	var files partsFn
	owner.ok("POST", env+"/functions", map[string]any{"name": "files", "runner": runner["f/fake"]}, &files)
	other := "/v1/functions/" + files.Function.ID
	if code, _, raw := send(owner, "POST", other+"/artifacts", bytes.NewReader(wasmPart("moved"))); code != 409 || !strings.Contains(raw, "runner_takes_files") {
		t.Errorf("a component for a runner of files: %d %s", code, raw)
	}
	res, body := owner.raw("POST", other+"/artifacts?name=moved.wasm&runner="+runner["f/parts"], bytes.NewReader(wasmPart("moved")))
	var a map[string]any
	if err := json.Unmarshal(body, &a); err != nil || res.StatusCode != 201 {
		t.Fatalf("a component for the next runner: %d %s", res.StatusCode, body)
	}
	var moved partsFn
	owner.ok("PUT", other, map[string]any{"spec": map[string]any{"artifact": a}, "runner": runner["f/parts"]}, &moved)
	if moved.Function.Runner != runner["f/parts"] || moved.Function.Spec.Artifact.Digest != a["digest"] {
		t.Errorf("moved: %+v", moved)
	}
}
