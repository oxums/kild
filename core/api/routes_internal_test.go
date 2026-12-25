package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

// TestDashboardIsNotFramed: another site can't show the dashboard in a frame, where a click meant for
// something else would land on Approve.
func TestDashboardIsNotFramed(t *testing.T) {
	s := &Server{mux: http.NewServeMux(), web: fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}}}
	s.registerWeb()
	for _, path := range []string{"/", "/cli/authorize?code=WDJB-MJHT", "/index.html"} {
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if got := w.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
			t.Errorf("%s: %d %q", path, w.Code, got)
		}
	}
}
