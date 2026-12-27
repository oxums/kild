package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The indexes in testdata/platforms were recorded from Docker Hub on 2026-12-23.
func recorded(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "platforms", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// tagServer is a registry with one image whose manifest, or answer, a test changes.
type tagServer struct {
	body        atomic.Pointer[[]byte]
	status      atomic.Int32
	heads, gets atomic.Int32
	srv         *httptest.Server
}

func newTagServer(t *testing.T, body []byte) (*tagServer, *Registry) {
	f := &tagServer{}
	f.body.Store(&body)
	f.status.Store(200)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if st := int(f.status.Load()); st != 200 {
			f.gets.Add(1)
			w.WriteHeader(st)
			return
		}
		b := *f.body.Load()
		w.Header().Set("Docker-Content-Digest", digestOf(b))
		w.Header().Set("Content-Type", mtOCIIndex)
		if req.Method == http.MethodHead {
			f.heads.Add(1)
			return
		}
		f.gets.Add(1)
		_, _ = w.Write(b)
	}))
	t.Cleanup(f.srv.Close)
	r, _ := open(t, t.TempDir(), map[string]any{"registry.mirror.upstreams": []any{map[string]any{"name": "docker.io", "url": f.srv.URL, "enabled": true}}})
	return f, r
}

func TestPlatformsFromIndex(t *testing.T) {
	for name, riscv := range map[string]bool{
		"node_24": false, "mariadb_11": false, "mysql_8.4": false, "mongo_8": false,
		"postgres_17": true, "redis_8": true, "python_3.13": true, "golang_1.26": true,
	} {
		_, r := newTagServer(t, recorded(t, name))
		p, err := r.Platforms(context.Background(), strings.Replace(name, "_", ":", 1), "riscv64")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !p.Has("amd64") || !p.Has("arm64") || p.Has("riscv64") != riscv {
			t.Errorf("%s: %v, want riscv64 %v", name, p.Platforms, riscv)
		}
	}

	// One manifest and no index: the image's config says what it is for.
	up := newUpstream(t)
	pushImage(t, up.plain, "library/single", "1", []byte("layer"))
	r, _ := mirrorReg(t, up, nil)
	p, err := r.Platforms(context.Background(), "single:1", "riscv64")
	if err != nil || !slices.Equal(p.Platforms, []string{"linux/amd64"}) || !p.Lone {
		t.Fatalf("a single manifest: %+v, %v", p, err)
	}
}

// Has agrees with the pull (platforms.Only in core/image), which also takes 32-bit builds of the same family.
func TestPlatformsMatchThePull(t *testing.T) {
	for _, c := range []struct {
		has, arch string
		want      bool
	}{
		{"linux/386", "amd64", true}, {"linux/arm", "arm64", true}, {"linux/arm64", "arm64", true}, {"linux/riscv64", "riscv64", true},
		{"linux/386", "arm64", false}, {"linux/arm", "amd64", false}, {"linux/amd64", "riscv64", false}, {"windows/amd64", "amd64", false},
	} {
		if got := (Platforms{Platforms: []string{c.has}}).Has(c.arch); got != c.want {
			t.Errorf("%s for %s: %v", c.has, c.arch, got)
		}
	}
}

func TestPlatformsSkipAttestations(t *testing.T) {
	raw := recorded(t, "node_24")
	if !strings.Contains(string(raw), `"unknown"`) {
		t.Fatal("the recorded index has no attestations: record one that does")
	}
	list, _, err := platformsOf(raw)
	if err != nil || slices.ContainsFunc(list, func(p string) bool { return strings.Contains(p, "unknown") }) {
		t.Fatalf("%v, %v", list, err)
	}
	if _, _, err := platformsOf([]byte(`{"manifests":[{"platform":{"os":"unknown","architecture":"unknown"}}]}`)); err == nil {
		t.Fatal("an index that names no platform must be unknown, not an image without builds")
	}
	if _, _, err := platformsOf([]byte(`{"manifests":[{"platform":{"os":"linux","architecture":"amd64"}},{}]}`)); err == nil {
		t.Fatal("a build without a platform may be the wanted one: unknown, not missing")
	}
}

func TestPlatformsUnknownIsSilent(t *testing.T) {
	f, r := newTagServer(t, recorded(t, "mariadb_11"))
	for ref, why := range map[string]string{"nginx:${{TAG}}": "not the name of an image", "Nginx": "not the name of an image"} {
		if _, err := r.Platforms(context.Background(), ref, ""); err == nil || !strings.Contains(UnknownWhy(err), why) {
			t.Errorf("%s: %v", ref, err)
		}
	}
	chart := []byte(`{"manifests":[{"platform":{"os":"unknown","architecture":"unknown"}}]}`)
	f.body.Store(&chart)
	if _, err := r.Platforms(context.Background(), "chart:1", ""); err == nil || !strings.Contains(UnknownWhy(err), "which CPU") {
		t.Errorf("an artifact: %v", err)
	}
	for status, why := range map[int32]string{
		404: "no such image", 429: "limit", 403: "login", 500: "did not answer",
	} {
		f.status.Store(status)
		ref := "private:" + why[:2]
		if _, err := r.Platforms(context.Background(), ref, "riscv64"); err == nil {
			t.Fatalf("HTTP %d must be an error: nobody knows the platforms", status)
		} else if got := UnknownWhy(err); !strings.Contains(got, why) || strings.Contains(got, "127.0.0.1") {
			t.Errorf("HTTP %d: %q", status, got)
		}
	}
	// A registry that does not answer is left alone for a while.
	n := f.gets.Load()
	_, _ = r.Platforms(context.Background(), "private:di", "riscv64")
	if f.gets.Load() != n {
		t.Fatal("asked again right after a failure")
	}
}

func TestPlatformsCacheByDigest(t *testing.T) {
	f, r := newTagServer(t, recorded(t, "mariadb_11"))
	ctx := context.Background()
	ask := func(arch string, want bool, gets, heads int32) {
		t.Helper()
		p, err := r.Platforms(ctx, "mariadb:11", arch)
		if err != nil || p.Has(arch) != want {
			t.Fatalf("%s: %v, %v", arch, p.Platforms, err)
		}
		if f.gets.Load() != gets || f.heads.Load() != heads {
			t.Fatalf("%s: %d GET and %d HEAD, want %d and %d", arch, f.gets.Load(), f.heads.Load(), gets, heads)
		}
	}
	ask("amd64", true, 1, 0)
	ask("amd64", true, 1, 0)
	ask("riscv64", false, 1, 1) // missing: is the tag still the same?
	// The registry stops answering (the failed HEAD and GET both count as GET above): what is known stays, and it is left alone for a while.
	f.status.Store(500)
	ask("riscv64", false, 3, 1)
	ask("riscv64", false, 3, 1)
	if _, err := r.KnownPlatforms(t.Context(), "mariadb:11"); err != nil {
		t.Fatalf("forgotten: %v", err)
	}
	f.status.Store(200)
	e, _ := r.platforms.get("|mariadb:11")
	e.failed = time.Time{}
	stale := e
	stale.at = e.at.Add(-25 * time.Hour)
	if r.platforms.put("|mariadb:11", stale, 10); !errors.Is(second(r.KnownPlatforms(t.Context(), "mariadb:11")), errNotAsked) {
		t.Fatal("an answer older than images.platforms.cache_ttl is no answer")
	}
	r.platforms.put("|mariadb:11", e, 10)
	// The tag gets a riscv64 build.
	b := recorded(t, "postgres_17")
	f.body.Store(&b)
	ask("riscv64", true, 4, 2)
	ask("riscv64", true, 4, 2)
}

func second[T any](_ T, err error) error { return err }

// The reference comes from a project member: neither Kild's own registry nor a private address is asked.
func TestPlatformsRefusesPrivate(t *testing.T) {
	f, r := newTagServer(t, recorded(t, "mariadb_11"))
	for _, ref := range []string{
		"127.0.0.1:9/acme/app:1", "169.254.169.254/latest/meta-data:1", "10.0.0.7:5000/app:1", RefHost(r.cfg) + "/acme/app:1",
	} {
		_, err := r.Platforms(context.Background(), ref, "riscv64")
		if err == nil || !strings.Contains(UnknownWhy(err), "registry.mirror.upstreams") {
			t.Errorf("%s: %v", ref, err)
		}
	}
	if n := f.gets.Load() + f.heads.Load(); n != 0 {
		t.Errorf("%d requests went to a private address", n)
	}
}
