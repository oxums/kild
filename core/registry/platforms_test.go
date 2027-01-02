package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		if ports, err := r.ImagePorts(context.Background(), ref); err == nil || !strings.Contains(UnknownWhy(err), "registry.mirror.upstreams") {
			t.Errorf("the ports of %s: %v, %v", ref, ports, err)
		}
	}
	if n := f.gets.Load() + f.heads.Load(); n != 0 {
		t.Errorf("%d requests went to a private address", n)
	}
}
