package api

import (
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/fneditor"
)

// TestServeEditorWebview: the same-origin webview host (D144).
func TestServeEditorWebview(t *testing.T) {
	dir := t.TempDir()
	pre := filepath.Join(dir, "editor", "vscode", "k1", filepath.FromSlash(fneditor.WebviewPre))
	if err := os.MkdirAll(pre, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "\nconst disableServiceWorker = searchParams.has('disableServiceWorker');\nif (!crypto.subtle) {\n}\n"
	h := sha256.Sum256([]byte(script))
	page := `<meta http-equiv="Content-Security-Policy" content="script-src 'sha256-` + base64.StdEncoding.EncodeToString(h[:]) + `'"><script async type="module">` + script + "</script>"
	for name, body := range map[string]string{"index.html": page, "index-no-csp.html": "<p>not a host page</p>", "fake.html": "<title>Fake</title>", "service-worker.js": "self.x = 1;"} {
		if err := os.WriteFile(filepath.Join(pre, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "editor", "vscode", "k1", ".ok"), []byte("1"), 0o644); err != nil { // an installed build
		t.Fatal(err)
	}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	s := &Server{cfg: cfg, dataDir: dir, log: slog.New(slog.DiscardHandler)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /editor/webview/{key}/{file}", s.serveEditorWebview)
	get := func(host, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = host
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	rec := get("10.0.0.5:7780", "/editor/webview/k1/index.html?id=1&extensionId=kild.kild-functions&parentOrigin=http%3A%2F%2F10.0.0.5%3A7780")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "|| !areServiceWorkersEnabled()") || rec.Header().Get("Content-Security-Policy") != "frame-ancestors 'self'" {
		t.Fatalf("Kild's view: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if rec := get("10.0.0.5:7780", "/editor/webview/k1/index.html?extensionId=someone.else"); rec.Code != 200 {
		t.Fatalf("another extension's view with the default (all): %d", rec.Code)
	}
	if rec := get("10.0.0.5:7780", "/editor/webview/k1/fake.html"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Fake") {
		t.Fatalf("fake.html: %d", rec.Code)
	}
	if rec := get("10.0.0.5:7780", "/editor/webview/k1/service-worker.js"); rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("service-worker.js: %d %v", rec.Code, rec.Header())
	}
	for _, path := range []string{"/editor/webview/k1/workbench.html", "/editor/webview/nope/index.html", "/editor/webview/k1/.ok"} {
		if rec := get("10.0.0.5:7780", path); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if rec := get(strings.Repeat("0", 52)+".kild.example.com", "/editor/webview/k1/index.html"); rec.Code != http.StatusNotFound {
		t.Errorf("served on a webview origin: %d", rec.Code)
	}
	if rec := get("kild.lan", "/editor/webview/k1/index-no-csp.html?extensionId=kild.kild-functions"); rec.Code != http.StatusInternalServerError ||
		!strings.Contains(rec.Body.String(), "functions.editor.vscode.url") {
		t.Errorf("an unrecognised host page: %d %s", rec.Code, rec.Body)
	}

	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, fneditor.SetSameOrigin.Key, "kild.kild-functions", ""); err != nil {
		t.Fatal(err)
	}
	if rec := get("10.0.0.5:7780", "/editor/webview/k1/index.html?extensionId=kild.kild-functions"); rec.Code != 200 {
		t.Fatalf("Kild's view, listed: %d", rec.Code)
	}
	rec = get("10.0.0.5:7780", "/editor/webview/k1/index.html?extensionId=someone.else")
	if b := rec.Body.String(); rec.Code != http.StatusForbidden || !strings.Contains(b, "someone.else") || !strings.Contains(b, "ssh -L 7780:localhost:7780") || strings.Contains(b, "Back to Kild") {
		t.Fatalf("an unlisted extension's view: %d %s", rec.Code, b)
	}
}
