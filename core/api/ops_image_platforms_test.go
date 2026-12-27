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

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/doctor"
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

type imageWarning struct{ Code, ResourceID, Name, Image, Architecture, Instead, Message string }

// The missing build is said for the staged service, in the plan of a file and in the answer of the deploy; an
// image nobody can look up is never spoken of and deploys.
func TestImageWarnings(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	fakeHub(t, h, map[string][]string{"library/mariadb": {"amd64", "arm64"}, "library/node": {"amd64"}, "library/postgres": {"amd64", "arm64", "riscv64"}})
	owner := h.setupOwner()
	p := owner.project("boards")
	env := "/v1/environments/" + p.Environment.ID

	var one struct {
		Known     bool
		Reason    string
		Platforms []string
	}
	owner.ok("GET", "/v1/images/platforms?ref=postgres:17", nil, &one)
	if !one.Known || strings.Join(one.Platforms, " ") != "linux/amd64 linux/arm64 linux/riscv64" {
		t.Fatalf("%+v", one)
	}
	owner.ok("GET", "/v1/images/platforms?ref=acme/private:1", nil, &one)
	if one.Known || !strings.Contains(one.Reason, "login") || strings.Contains(one.Reason, "127.0.0.1") {
		t.Fatalf("a private image: %+v", one)
	}
	h.client().fails(401, "", "GET", "/v1/images/platforms?ref=postgres:17", nil)

	add := func(name, image, arch string) {
		t.Helper()
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": name, "kind": "service",
			"source": map[string]string{"image": image}, "config": map[string]any{"architecture": arch}, "position": map[string]float64{"x": 1, "y": 2}}}, nil)
	}
	add("db", "mariadb:11", "riscv64")
	add("web", "node:24", "riscv64")
	add("pg", "postgres:17", "riscv64")
	add("secret", "acme/private:1", "riscv64")
	add("old", "mariadb:11", "arm64")

	var here struct {
		Architectures []struct{ Architecture, Runs, Detail string }
		Warnings      []imageWarning
	}
	owner.ok("GET", env+"/images/platforms", nil, &here)
	if len(here.Architectures) != 3 || len(here.Warnings) != 2 {
		t.Fatalf("%+v", here)
	}
	const dbSays = "`mariadb:11` has no riscv64 build. Use `postgres:17`, which has one, or run it on x86-64 or ARM64."
	if w := here.Warnings[0]; w.Name != "db" || w.Code != "image_platform_missing" || w.Instead != "postgres:17" || w.Message != dbSays {
		t.Errorf("%+v", w)
	}
	if w := here.Warnings[1]; w.Message != "`node:24` has no riscv64 build. Use an image that has one, or run it on x86-64." {
		t.Errorf("%+v", w)
	}

	var plan struct {
		Environments []struct{ Warnings []string }
	}
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/iac/plan", map[string]any{"content": "version: 1\nresources:\n  db:\n    kind: service\n    spec:\n      source: { image: \"mariadb:11\" }\n      config: { architecture: riscv64 }\nenvironments: { production: {} }\n"}, &plan)
	if len(plan.Environments) != 1 || !strings.Contains(strings.Join(plan.Environments[0].Warnings, "\n"), "db: "+dbSays) {
		t.Errorf("the plan: %+v", plan)
	}

	var applied struct{ Warnings []imageWarning }
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, &applied)
	if len(applied.Warnings) != 2 || applied.Warnings[0].Message != dbSays {
		t.Errorf("the deploy: %+v", applied)
	}

	// Automatic updates and sandboxes refuse what cannot run, but only what is known, and not with the warnings off.
	if why := h.api.CannotRun(t.Context(), "mariadb:11", "riscv64"); why != dbSays {
		t.Errorf("refused with %q", why)
	}
	for image, arch := range map[string]string{"mariadb:11": "arm64", "acme/private:1": "riscv64"} {
		if why := h.api.CannotRun(t.Context(), image, arch); why != "" {
			t.Errorf("%s on %s: %q", image, arch, why)
		}
	}
	set(t, h, "images.platforms.warn", false)
	if why := h.api.CannotRun(t.Context(), "mariadb:11", "riscv64"); why != "" {
		t.Errorf("refused although it is switched off: %q", why)
	}
	owner.ok("GET", env+"/images/platforms", nil, &here)
	if len(here.Warnings) != 0 {
		t.Errorf("switched off: %+v", here.Warnings)
	}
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

// A lone image is pulled whatever CPU it names. So an update to one that names the wrong CPU is made when what runs
// now names the wrong one too, and refused when the pull would find nothing.
func TestUpdateToAnImageForAnotherCPU(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	fakeHub(t, h, map[string][]string{"acme/index": {"amd64"}, "acme/lone": {"lone", "amd64"}, "acme/good": {"amd64", "riscv64"}})
	owner := h.setupOwner()
	p := owner.project("boards")
	env := "/v1/environments/" + p.Environment.ID
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "web", "kind": "service",
		"source": map[string]string{"image": "acme/good:1"}, "config": map[string]any{"architecture": "riscv64"}, "position": map[string]float64{"x": 1, "y": 2}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	for _, c := range []struct {
		next, running string
		ok            bool
	}{
		{"acme/good:2", "acme/good:1", true},
		{"acme/lone:2", "acme/lone:1", true},
		{"acme/lone:2", "acme/good:1", false},
		{"acme/index:2", "acme/lone:1", false},
		{"acme/index:2", "acme/good:1", false},
	} {
		if err := h.api.UpdateRuns(t.Context(), p.Project.ID, p.Environment.ID, c.next, c.running); (err == nil) != c.ok {
			t.Errorf("%s after %s: %v", c.next, c.running, err)
		}
	}
}

// Sandboxes ask the registry on riscv64, and on ARM64 only about Kild's own images: no other sandbox waits there.
func TestSandboxImageForAnotherCPU(t *testing.T) {
	h := newHarness(t)
	fakeHub(t, h, map[string][]string{"library/tool": {"amd64"}, "lu2000luk/boxes": {"amd64"}, "library/debian": {"amd64", "arm64", "riscv64"}})
	const own = "cr.hf.co/lu2000luk/boxes:base-alpine"
	for _, c := range []struct {
		image, arch string
		refused     bool
	}{
		{"tool:1", "riscv64", true}, {own, "riscv64", true}, {"debian:trixie", "riscv64", false},
		{own, "arm64", true}, {"tool:1", "arm64", false}, {own, "amd64", false}, {own, "", false},
	} {
		if err := h.api.SandboxRuns(t.Context(), c.image, c.arch); (err != nil) != c.refused {
			t.Errorf("%s on %s: %v", c.image, c.arch, err)
		}
	}
}

// On riscv64 the route refuses gVisor before anything is stored, and says what to use instead.
func TestGvisorRefusedThroughTheAPI(t *testing.T) {
	p := doctor.Default()
	p.GOOS, p.GOARCH = "linux", "riscv64"
	t.Cleanup(api.SetDoctorProbe(p))
	ag := &fakeAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	owner.fails(422, "not_on_this_machine", "POST", "/v1/components", map[string]any{"component": "c/gvisor"})
	if len(ag.added) != 0 {
		t.Fatalf("created all the same: %+v", ag.added)
	}
}
