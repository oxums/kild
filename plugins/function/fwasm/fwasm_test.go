package fwasm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	t.Setenv("KILD_HELPERS_F_WASM_URL", srv.URL)
	t.Setenv("KILD_HELPERS_F_WASM_VERSION", "9.0.0")
	t.Setenv("KILD_HELPERS_F_WASM_SHA256", hex.EncodeToString(sum[:]))
	if use("plan9/mips"); !Downloads() {
		t.Error("a build that the settings name for this system is not downloaded")
	}
	for _, k := range []string{"URL", "VERSION", "SHA256"} {
		t.Setenv("KILD_HELPERS_F_WASM_"+k, "")
	}
	m := use(old.Platform())
	if _, err := Find(); err == nil || !strings.Contains(err.Error(), "by itself") {
		t.Errorf("before the download: %v", err)
	}
	if _, err := Get(t.Context()); err == nil || !strings.Contains(err.Error(), "kild helpers fetch f-wasm") {
		t.Errorf("a failed download: %v", err)
	}

	// An older one serves while the new one is on its way.
	install := func(version string) string {
		p := filepath.Join(m.Dir(), name, version, strings.ReplaceAll(m.Platform(), "/", "-"), fileName())
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, blob, 0o755); err != nil { //nolint:gosec // a program
			t.Fatal(err)
		}
		return p
	}
	before := install("0.1.0")
	if p, err := Find(); err == nil {
		t.Errorf("a download that never finished is used: %q", p)
	}
	stamp := func(p, version string) {
		s := fmt.Sprintf(`{"name":%q,"version":%q,"files":[{"name":%q,"size":%d}]}`, name, version, fileName(), len(blob))
		if err := os.WriteFile(filepath.Join(filepath.Dir(p), ".kild-helper.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stamp(before, "0.1.0")
	broken = false
	if p, err := Get(t.Context()); err != nil || p != before { // the last download failed: nobody waits for this one
		t.Errorf("while it downloads: %q, %v, want %q", p, err, before)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	getting.Lock()
	getting.err = nil
	getting.Unlock()
	if p, err := Get(ctx); err != nil || p != before {
		t.Errorf("a caller with little time: %q, %v, want %q", p, err, before)
	}
	close(open)
	p, err := Get(t.Context())
	if err != nil || !strings.Contains(p, "0.2.0") {
		t.Fatalf("after the download: %q, %v", p, err)
	}
	// Left by a newer Kild, before a rollback: this one's own release runs.
	stamp(install("0.3.0"), "0.3.0")
	if q, err := Find(); err != nil || q != p {
		t.Errorf("next to a newer one: %q, %v, want %q", q, err, p)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != string(blob) {
		t.Errorf("the file has %q, %v", b, err)
	}
}
