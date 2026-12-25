package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

// A lower "how much to keep" is refused with what it deletes until that is
// confirmed: for a setting, for taking its override away, and for one thing's
// own number. One that deletes nothing is saved at once.
func TestLowerNumberAsks(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	base := "/v1/environments/" + p.Environment.ID
	var u captureURLView
	owner.ok("POST", base+"/capture-urls", map[string]any{"name": "stripe"}, &u)
	path := u.Address[strings.Index(u.Address, "/v1/capture/"):]
	send := func(n int) {
		t.Helper()
		for range n {
			res, err := http.Post(h.srv.URL+path, "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
		}
	}
	left := func(want int) {
		t.Helper()
		var page capturePage
		owner.ok("GET", base+"/capture-urls/"+u.ID+"/captures", nil, &page)
		if len(page.Items) != want {
			t.Fatalf("%d are left, want %d", len(page.Items), want)
		}
	}
	asks := func(says, method, path string, body any) {
		t.Helper()
		if pr := owner.fails(http.StatusPreconditionRequired, "confirmation_required", method, path, body); !strings.Contains(pr.Detail, says) || !strings.Contains(pr.Detail, "stripe in shop / ") {
			t.Fatalf("it does not say %q: %s", says, pr.Detail)
		}
	}
	send(5)
	one := base + "/capture-urls/" + u.ID
	owner.ok("PUT", one, map[string]any{"name": "stripe", "keepCount": 5}, nil)
	asks("deletes 1 stored request of", "PUT", one, map[string]any{"name": "stripe", "keepCount": 4})
	left(5)
	owner.ok("PUT", one, map[string]any{"name": "stripe", "keepCount": 4, "confirmDelete": true}, nil)
	left(4)
	owner.ok("PUT", one, map[string]any{"name": "stripe"}, nil) // back to the setting, which is more

	set := "/v1/config/project/inspector.keep.count?id=" + p.Project.ID
	asks("deletes 2 stored requests of", "PUT", set, map[string]any{"value": 2})
	left(4)
	owner.ok("PUT", set, map[string]any{"value": 100}, nil)
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "inspector.keep.count", 3, ""); err != nil {
		t.Fatal(err)
	}
	asks("deletes 1 stored request of", "DELETE", set, nil)
	left(4)
	owner.ok("DELETE", set+"&confirm=true", nil, nil)
	left(3)
}
