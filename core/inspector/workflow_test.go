package inspector

import (
	"net/http"
	"strings"
	"testing"
)

// Requests that are recorded reach the app through this proxy and not through the rule that closes the path
// where only Kild asks an app for its workflows (D380).
func TestWorkflowPathClosed(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	url, _ := r.service(func(_ http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/.kild/other" {
			t.Errorf("the app got %s", req.URL.Path)
		}
	}, CaptureRule{Path: "/*"})
	for path, want := range map[string]int{"/.kild/workflows": 404, "//.kild//Workflows/": 404, "/%2ekild/workflows/x": 404, "/.kild/other": 200} {
		if res := post(t, url+path, strings.NewReader("{}")); res.StatusCode != want {
			t.Errorf("%s: %s, want %d", path, res.Status, want)
		}
	}
}
