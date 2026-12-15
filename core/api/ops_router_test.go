package api

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestBypassLink(t *testing.T) {
	spec, _ := json.Marshal(map[string]any{"config": map[string]any{"domains": []map[string]any{
		{"kind": "tcp", "host": "tcp.example.com"}, {"kind": "generated", "host": "web.kild.app"}, {"kind": "custom", "host": "shop.example.com"}}}})
	if got := serviceURL(&domain.Resource{Spec: spec}); got != "https://shop.example.com" {
		t.Errorf("serviceURL: %q (custom domains first)", got)
	}
	if got := serviceURL(&domain.Resource{}); got != "" {
		t.Errorf("serviceURL without domains: %q", got)
	}
	got, err := bypassURL("https://shop.example.com/ignored", "/admin?tab=users#top", "s3cr3t")
	if err != nil || got != "https://shop.example.com/admin?kild_bypass=s3cr3t&tab=users#top" {
		t.Errorf("bypassURL: %q %v", got, err)
	}
	for _, p := range []string{"admin", "https://evil.example/", "//evil.example/x"} {
		if _, err := bypassURL("https://shop.example.com", p, "s"); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
}
