package fwasm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// Kild gets the program by itself, a slow download goes on after the caller
// left, and a failed one says how to do without internet.
func TestGet(t *testing.T) {
	for _, k := range []string{"PATH", "HOME", "USERPROFILE"} {
		t.Setenv(k, t.TempDir())
	}
	blob, open := []byte("the program"), make(chan struct{})
	broken := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if broken {
			http.NotFound(w, nil)
			return
		}
		<-open
		_, _ = w.Write(blob)
	}))
	defer srv.Close()
	sum := sha256.Sum256(blob)
	old := helpers.Default()
	defer helpers.SetDefault(old)
	use := func(platform string) *helpers.Manager {
		m := helpers.New(helpers.Options{DataDir: t.TempDir(), Manifest: &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{{Name: name, Version: "0.2.0",
			Platforms: map[string]helpers.Artifact{platform: {URL: srv.URL, SHA256: hex.EncodeToString(sum[:]), Archive: helpers.Raw, Files: []string{fileName()}}}}}}})
		helpers.SetDefault(m)
		return m
	}

	use("plan9/mips")
	if _, err := Get(t.Context()); err == nil || !strings.Contains(err.Error(), "cargo build --release") {
		t.Errorf("a system without a release: %v, want how to build it", err)
	}
	m := use(old.Platform())
	if _, err := Find(); err == nil || !strings.Contains(err.Error(), "by itself") {
		t.Errorf("before the download: %v", err)
	}
	if _, err := Get(t.Context()); err == nil || !strings.Contains(err.Error(), "kild helpers fetch f-wasm") {
		t.Errorf("a failed download: %v", err)
	}

	// An older one serves while the new one is on its way.
	before := filepath.Join(m.Dir(), name, "0.1.0", strings.ReplaceAll(m.Platform(), "/", "-"), fileName())
	if err := os.MkdirAll(filepath.Dir(before), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(before, blob, 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	broken = false
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if p, err := Get(ctx); err != nil || p != before {
		t.Errorf("while it downloads: %q, %v, want %q", p, err, before)
	}
	close(open)
	p, err := Get(t.Context())
	if err != nil || !strings.Contains(p, "0.2.0") {
		t.Fatalf("after the download: %q, %v", p, err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != string(blob) {
		t.Errorf("the file has %q, %v", b, err)
	}
}
