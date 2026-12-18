package api_test

import (
	"strings"
	"testing"
)

// TestSandboxPortsThroughAPI: expose a sandbox port on the fake router and
// get its URL at once, list it, read what listens, remove it.
func TestSandboxPortsThroughAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("agents")

	var sb struct{ ID, State string }
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "web"}, &sb)
	if sb.State != "running" {
		t.Fatalf("sandbox: %+v", sb)
	}
	type port struct {
		Port                                                    int
		Host, URL, State, Message, Router, AccessToken, OpenURL string
		Public                                                  bool
	}
	var got port
	owner.ok("POST", "/v1/sandboxes/"+sb.ID+"/ports", map[string]any{"port": 3000}, &got)
	if got.State != "ready" || got.Public || got.AccessToken == "" || !strings.HasPrefix(got.URL, "https://3000-sandbox-") || !strings.Contains(got.OpenURL, "kild_token="+got.AccessToken) {
		t.Fatalf("exposed: %+v", got)
	}

	var list struct {
		Items       []port
		AccessToken string
		Max         int
	}
	owner.ok("GET", "/v1/sandboxes/"+sb.ID+"/ports", nil, &list)
	if len(list.Items) != 1 || list.AccessToken != got.AccessToken || list.Max != 10 {
		t.Fatalf("list: %+v", list)
	}
	var view struct{ Ports []port }
	owner.ok("GET", "/v1/sandboxes/"+sb.ID, nil, &view)
	if len(view.Ports) != 1 || view.Ports[0].AccessToken != "" {
		t.Fatalf("the sandbox view carries the ports, never the token: %+v", view.Ports)
	}
	owner.ok("GET", "/v1/sandboxes/"+sb.ID+"/ports/listening", nil, nil)

	owner.fails(422, "", "POST", "/v1/sandboxes/"+sb.ID+"/ports", map[string]any{"port": 3001, "domain": "not a domain"})
	owner.ok("DELETE", "/v1/sandboxes/"+sb.ID+"/ports/3000", nil, nil)
	owner.fails(404, "not_found", "DELETE", "/v1/sandboxes/"+sb.ID+"/ports/3000", nil)
}
