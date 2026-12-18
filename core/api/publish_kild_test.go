package api_test

import (
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

// TestPublishingKildAPI (D138): the operations are for admins, list nothing
// with no n/cf or n/ts, and refuse a bad name or an unknown exposure with a
// code before anything is saved.
func TestPublishingKildAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var v struct {
		Items        []struct{ Via string }
		ExposureOnly bool
	}
	owner.ok("GET", "/v1/publishing/kild", nil, &v)
	if len(v.Items) != 0 || !v.ExposureOnly {
		t.Fatalf("serving %+v, want no exposures and the guard on", v)
	}
	owner.fails(409, "host_invalid", "PUT", "/v1/publishing/kild", map[string]any{"via": "x", "host": "not a name", "dryRun": true})
	owner.fails(409, "host_wildcard", "PUT", "/v1/publishing/kild", map[string]any{"via": "x", "host": "*.example.com", "confirm": true})
	owner.fails(409, "publish_via_missing", "PUT", "/v1/publishing/kild", map[string]any{"via": "cmp_gone", "host": "kild.example.com", "confirm": true})
	if got := h.cfg.Resolve("net.publish.kild.hosts", config.Instance).Value; got != "" {
		t.Fatalf("a refused name was saved: %v", got)
	}
	// Turning off what is already off changes nothing and needs no confirm.
	owner.ok("PUT", "/v1/publishing/kild", map[string]any{"via": "cmp_gone", "host": ""}, nil)

	dev := h.user(owner, "dev@example.com", "user")
	dev.fails(403, "", "GET", "/v1/publishing/kild", nil)
	dev.fails(403, "", "PUT", "/v1/publishing/kild", map[string]any{"via": "x", "host": "kild.example.com", "dryRun": true})
}
