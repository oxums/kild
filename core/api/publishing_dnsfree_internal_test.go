package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// TestDNSFreeConfirm (D137): turning DNS-free on answers 428 listing the
// names outside the wildcard until confirm; off, already on, confirmed, or a
// tunnel whose names all sit under the wildcard pass.
func TestDNSFreeConfirm(t *testing.T) {
	routes := []ExposureRouteView{
		{RouteID: "res_api:80:x:cf", PublicURLs: []string{"https://api.example.com", "https://web.apps.example.com"}},
		{RouteID: "kild:x:cf", PublicURLs: []string{"https://kild.apps.example.com/", "https://API.example.com"}},
	}
	err := dnsFreeProblem("Cloudflare", "*.apps.example.com", routes, `"confirm": true`)
	var p *Problem
	if !errors.As(err, &p) || p.Status != http.StatusPreconditionRequired || p.Code != "confirmation_required" {
		t.Fatalf("got %v, want 428 confirmation_required", err)
	}
	if len(p.Errors) != 1 || p.Errors[0].Value != "api.example.com" || !strings.Contains(p.Detail, "api.example.com") || !strings.Contains(p.Detail, `"confirm": true`) {
		t.Errorf("problem %+v: want api.example.com listed once and how to confirm", p)
	}
	if err := dnsFreeProblem("Cloudflare", "*.apps.example.com", routes[1:2], "x"); err == nil {
		t.Errorf("API.example.com is outside the wildcard too")
	}
	if err := dnsFreeProblem("Cloudflare", "*.apps.example.com", []ExposureRouteView{{PublicURLs: []string{"https://web.apps.example.com"}}}, "x"); err != nil {
		t.Errorf("every name under the wildcard: %v, want no confirmation", err)
	}

	s, _ := newInternal(t)
	ctx := context.Background()
	cf := func(on bool) *domain.ComponentInstance {
		raw, _ := json.Marshal(map[string]any{"dnsFree": on, "wildcard": "*.apps.example.com"})
		return &domain.ComponentInstance{ID: "cf", Component: "n/cf", Name: "Cloudflare", Config: raw}
	}
	on, off := json.RawMessage(`{"dnsFree":true,"wildcard":"*.apps.example.com"}`), json.RawMessage(`{"dnsFree":false}`)
	for name, c := range map[string]struct {
		ci      *domain.ComponentInstance
		next    json.RawMessage
		confirm bool
	}{
		"turning it off":  {cf(true), off, false},
		"already on":      {cf(true), on, false},
		"confirmed":       {cf(false), on, true},
		"not a tunnel":    {&domain.ComponentInstance{ID: "x", Component: "n/ts"}, on, false},
		"tunnel not up":   {cf(false), on, false}, // no routes reported: nothing stops
		"unreadable next": {cf(false), json.RawMessage(`x`), false},
	} {
		if err := s.dnsFreeConfirm(ctx, c.ci, c.next, c.confirm, "x"); err != nil {
			t.Errorf("%s: %v, want no confirmation", name, err)
		}
	}
}
