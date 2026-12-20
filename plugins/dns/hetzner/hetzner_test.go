package hetzner_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	"github.com/lu2000luk/kild/plugins/dns/hetzner"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator stands in for the Hetzner Cloud API's zones and RRSets with the
// shapes of its OpenAPI document (docs.hetzner.cloud/cloud.spec.json, read
// 2026-12-20): {"rrsets": […], "meta": {"pagination": {"next_page": null}}},
// actions answered 201, errors as {"error": {"code", "message"}}. TXT values
// must be quoted, as the API asks. No real account is used.
type emulator struct {
	mu       sync.Mutex
	sets     map[string]map[string]any // "name/TYPE" → rrset
	readOnly bool
}

func (e *emulator) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errBody(code, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": msg}}
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test-token" {
		e.write(w, 401, errBody("unauthorized", "unable to authenticate"))
		return
	}
	if e.readOnly && r.Method != http.MethodGet {
		e.write(w, 403, errBody("forbidden", "insufficient permissions for this request"))
		return
	}
	p := strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/")
	for i := range p {
		p[i], _ = url.PathUnescape(p[i])
	}
	meta := map[string]any{"pagination": map[string]any{"page": 1, "next_page": nil}}
	if len(p) == 1 && p[0] == "zones" {
		e.write(w, 200, map[string]any{"zones": []any{map[string]any{"id": 42, "name": "example.com", "mode": "primary"}}, "meta": meta})
		return
	}
	if len(p) < 3 || p[1] != "example.com" && p[1] != "42" {
		e.write(w, 404, errBody("not_found", "zone not found"))
		return
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	quoted := func(typ string, recs any) bool {
		list, _ := recs.([]any)
		for _, x := range list {
			if v := x.(map[string]any)["value"].(string); typ == "TXT" && !strings.HasPrefix(v, `"`) {
				return false
			}
		}
		return true
	}
	switch {
	case len(p) == 3 && r.Method == http.MethodGet:
		out := []any{}
		for _, s := range e.sets {
			out = append(out, s)
		}
		e.write(w, 200, map[string]any{"rrsets": out, "meta": meta})
	case len(p) == 3 && r.Method == http.MethodPost:
		key := body["name"].(string) + "/" + body["type"].(string)
		if _, dup := e.sets[key]; dup {
			e.write(w, 409, errBody("uniqueness_error", "rrset already exists"))
			return
		}
		if !quoted(body["type"].(string), body["records"]) {
			e.write(w, 422, errBody("invalid_input", "TXT values must be quoted"))
			return
		}
		e.sets[key] = body
		e.write(w, 201, map[string]any{"rrset": body, "action": map[string]any{"id": 1, "status": "success"}})
	case len(p) >= 5:
		key := p[3] + "/" + p[4]
		s, ok := e.sets[key]
		if !ok {
			e.write(w, 404, errBody("not_found", "rrset not found"))
			return
		}
		switch {
		case len(p) == 5 && r.Method == http.MethodDelete:
			delete(e.sets, key)
		case len(p) == 7 && p[6] == "set_records":
			if !quoted(p[4], body["records"]) {
				e.write(w, 422, errBody("invalid_input", "TXT values must be quoted"))
				return
			}
			s["records"] = body["records"]
		case len(p) == 7 && p[6] == "change_ttl":
			s["ttl"] = body["ttl"]
		case len(p) == 7 && p[6] == "remove_records":
			var keep []any
			for _, x := range s["records"].([]any) {
				drop := false
				for _, y := range body["records"].([]any) {
					drop = drop || x.(map[string]any)["value"] == y.(map[string]any)["value"]
				}
				if !drop {
					keep = append(keep, x)
				}
			}
			s["records"] = keep
		}
		e.write(w, 201, map[string]any{"action": map[string]any{"id": 2, "status": "success"}})
	default:
		e.write(w, 404, errBody("not_found", "not found"))
	}
}

func TestConformance(t *testing.T) {
	srv := httptest.NewServer(&emulator{sets: map[string]map[string]any{}})
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"token": "test-token", "apiUrl": srv.URL})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "dns", Config: cfg,
		Definition: component.Definition{ID: hetzner.ID, Mode: component.ModeInProc, Factory: hetzner.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestReadOnlyToken(t *testing.T) {
	srv := httptest.NewServer(&emulator{sets: map[string]map[string]any{}, readOnly: true})
	defer srv.Close()
	p, _ := hetzner.New(nil)
	raw, _ := json.Marshal(map[string]any{"token": "test-token", "apiUrl": srv.URL})
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	cs := httptest.NewServer(mux)
	defer cs.Close()
	_, err := dnsv1connect.NewDNSServiceClient(cs.Client(), cs.URL).UpsertRecords(context.Background(), connect.NewRequest(&dnsv1.UpsertRecordsRequest{Zone: "example.com",
		Records: []*dnsv1.Record{{Name: "www", Type: "A", Data: "192.0.2.1", TtlSeconds: 300}}}))
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodePermissionDenied || !strings.Contains(ce.Message(), "Read & Write") {
		t.Fatalf("error %v, want PermissionDenied naming Read & Write", err)
	}
}
