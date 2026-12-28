package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// A picture is whole or not there: a broken line leaves the old one alone.
func TestVMScreenshot(t *testing.T) {
	quietly(t)
	broken, path := false, ""
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "image/png")
		if broken {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = w.Write([]byte("\x89PNG picture"))
	})
	r := &envResource{c: c, id: "res_vm", name: "box"}
	to := filepath.Join(t.TempDir(), "screen.png")
	if n, err := saveScreenshot(t.Context(), r, to); err != nil || n != 12 || path != "/v1/vms/res_vm/screenshot" {
		t.Fatal(n, err, path)
	}
	broken = true
	if _, err := saveScreenshot(t.Context(), r, to); err == nil {
		t.Error("half a picture counts as one")
	}
	if raw, _ := os.ReadFile(to); string(raw) != "\x89PNG picture" {
		t.Errorf("%q", raw)
	}
	broken = false
	if _, err := saveScreenshot(t.Context(), r, filepath.Join(to, "no", "x.png")); errCode(err) != "write_failed" {
		t.Error(err)
	}
}
