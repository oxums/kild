package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/registry"
)

// fakeHub is Docker Hub with an index per image: repository to the architectures it has.
func fakeHub(t *testing.T, h *harness, images map[string][]string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
		archs, ok := images[repo]
		if !ok {
			w.WriteHeader(http.StatusForbidden) // private, and nobody logged in
			return
		}
		var ms []string
		for _, a := range archs {
			ms = append(ms, `{"digest":"sha256:00","platform":{"os":"linux","architecture":"`+a+`"}}`)
		}
		body := `{"schemaVersion":2,"manifests":[` + strings.Join(ms, ",") + `]}`
		sum := sha256.Sum256([]byte(body))
		w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:"+hex.EncodeToString(sum[:]))
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	set(t, h, "registry.mirror.upstreams", []any{map[string]any{"name": "docker.io", "url": srv.URL, "enabled": true}})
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
	const dbSays = "`mariadb:11` has no riscv64 build. Use `postgres:17`, which has one, or run this service on x86-64 or ARM64."
	if w := here.Warnings[0]; w.Name != "db" || w.Code != "image_platform_missing" || w.Instead != "postgres:17" || w.Message != dbSays {
		t.Errorf("%+v", w)
	}
	if w := here.Warnings[1]; w.Message != "`node:24` has no riscv64 build. Use an image that has one, or run this service on x86-64." {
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
