package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// fakeHub is Docker Hub, and cr.hf.co, with an index per image: repository to the architectures it has.
// "lone" and one architecture: a single manifest without an index.
func fakeHub(t *testing.T, h *harness, images map[string][]string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
		repo, _, blob := strings.Cut(repo, "/blobs/")
		if name, list := strings.CutSuffix(repo, "/tags/list"); list && images[name] != nil {
			_, _ = w.Write([]byte(`{"tags":["2","1-bookworm","sha256-00.sig","1"]}`))
			return
		}
		archs, ok := images[repo]
		if !ok {
			w.WriteHeader(http.StatusForbidden) // private, and nobody logged in
			return
		}
		if blob {
			_, _ = w.Write([]byte(`{"os":"linux","architecture":"` + archs[1] + `"}`))
			return
		}
		var ms []string
		for _, a := range archs {
			ms = append(ms, `{"digest":"sha256:00","platform":{"os":"linux","architecture":"`+a+`"}}`)
		}
		body := `{"schemaVersion":2,"manifests":[` + strings.Join(ms, ",") + `]}`
		if archs[0] == "lone" {
			body = `{"schemaVersion":2,"config":{"digest":"sha256:00"}}`
		}
		sum := sha256.Sum256([]byte(body))
		w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:"+hex.EncodeToString(sum[:]))
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	set(t, h, "registry.mirror.upstreams", []any{map[string]any{"name": "docker.io", "url": srv.URL, "enabled": true}, map[string]any{"name": "cr.hf.co", "url": srv.URL, "enabled": true}})
	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)
}

// A pull takes a lone image whatever CPU it names, so one for a CPU that the server emulates runs. From an
// index it takes only the service's own, emulation or not.
func TestCannotRunUnderEmulation(t *testing.T) {
	h := newHarness(t)
	fakeHub(t, h, map[string][]string{"library/index": {"amd64"}, "library/lone": {"lone", "amd64"}})
	refused := func(image string) bool { return h.api.CannotRun(t.Context(), image, "riscv64") != "" }
	if !refused("index:1") || !refused("lone:1") {
		t.Fatal("neither can run without emulation")
	}

	h.host.Register(component.Definition{ID: "c/emulates", Mode: component.ModeInProc, Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := cfake.New(env)
		if err != nil {
			return nil, err
		}
		mount := p.Mount
		p.Info.ID = "c/emulates"
		p.Mount = func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mount(mux, opts...)
			at := containerv1connect.ContainerServiceGetCapabilitiesProcedure
			mux.Handle(at, connect.NewUnaryHandler(at, func(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
				return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: &containerv1.Capabilities{
					EmulatedArchitectures: []containerv1.Architecture{containerv1.Architecture_ARCHITECTURE_AMD64, containerv1.Architecture_ARCHITECTURE_RISCV64}}}), nil
			}, opts...))
		}
		return p, nil
	}})
	ctx := store.WithActor(t.Context(), "system")
	if _, err := h.host.Create(ctx, component.CreateRequest{ID: "emulates", Component: "c/emulates", Name: "emulates"}); err != nil {
		t.Fatal(err)
	}
	if err := h.st.SetDefaultComponentInstance(ctx, "c", "emulates"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); refused("lone:1"); time.Sleep(20 * time.Millisecond) { // it starts in the background
		if time.Now().After(end) {
			t.Fatal("a lone image that the server emulates is refused")
		}
	}
	if !refused("index:1") {
		t.Error("the pull finds no riscv64 build in the index, and nothing said so before it")
	}

	var view struct {
		Architectures []struct{ Architecture, Runs string }
	}
	owner := h.setupOwner()
	owner.ok("GET", "/v1/environments/"+owner.project("boards").Environment.ID+"/images/platforms", nil, &view)
	for _, a := range view.Architectures {
		if want := map[bool]string{true: "native", false: "emulated"}[a.Architecture == runtime.GOARCH]; a.Architecture != "arm64" && a.Runs != want {
			t.Errorf("the picker says %s for %s, want %s", a.Runs, a.Architecture, want)
		}
	}
}
