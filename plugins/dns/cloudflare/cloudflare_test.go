package cloudflare_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	"github.com/lu2000luk/kild/plugins/dns/cloudflare"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator stands in for Cloudflare's API with the shapes its documentation
// shows (the success envelope, result_info pages, the batch endpoint). No
// real account is used.
type emulator struct {
	mu       sync.Mutex
	recs     map[string]map[string]map[string]any // zone id → record id → record
	next     int
	readOnly bool // the token has Zone → DNS → Read only
	limited  bool // answer 429
	batches  int
}

func newEmulator() *emulator {
	return &emulator{recs: map[string]map[string]map[string]any{"z1": {}}}
}

func (e *emulator) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test-token" {
		e.write(w, 400, map[string]any{"success": false, "errors": []any{map[string]any{"code": 9109, "message": "Invalid access token"}}})
		return
	}
	if e.limited {
		w.Header().Set("Retry-After", "7")
		e.write(w, 429, map[string]any{"success": false, "errors": []any{map[string]any{"code": 971, "message": "Please wait and consider throttling your request speed"}}})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "zones":
		zs := []any{}
		if n := r.URL.Query().Get("name"); n == "" || n == "example.com" {
			zs = append(zs, map[string]any{"id": "z1", "name": "example.com"})
		}
		e.write(w, 200, map[string]any{"success": true, "result": zs, "result_info": map[string]any{"page": 1, "total_pages": 1}})
	case len(parts) == 3 && parts[2] == "dns_records" && r.Method == http.MethodGet:
		z, ok := e.recs[parts[1]]
		if !ok {
			e.write(w, 404, map[string]any{"success": false, "errors": []any{map[string]any{"code": 7003, "message": "Could not route to /zones/x/dns_records"}}})
			return
		}
		out := []any{}
		for _, rec := range z {
			out = append(out, rec)
		}
		e.write(w, 200, map[string]any{"success": true, "result": out, "result_info": map[string]any{"page": 1, "total_pages": 1}})
	case len(parts) == 4 && parts[3] == "batch" && r.Method == http.MethodPost:
		if e.readOnly {
			e.write(w, 403, map[string]any{"success": false, "errors": []any{map[string]any{"code": 10000, "message": "Authentication error"}}})
			return
		}
		e.batches++
		var b struct{ Deletes, Patches, Posts []map[string]any }
		_ = json.NewDecoder(r.Body).Decode(&b)
		z := e.recs[parts[1]]
		for _, d := range b.Deletes {
			delete(z, d["id"].(string))
		}
		for _, p := range b.Patches {
			rec := z[p["id"].(string)]
			for k, v := range p {
				rec[k] = v
			}
		}
		for _, p := range b.Posts {
			if p["type"] == "TXT" && !strings.HasPrefix(p["content"].(string), `"`) {
				e.write(w, 400, map[string]any{"success": false, "errors": []any{map[string]any{"code": 9000, "message": "TXT content must be quoted"}}})
				return
			}
			e.next++
			p["id"] = fmt.Sprintf("r%d", e.next)
			z[p["id"].(string)] = p
		}
		e.write(w, 200, map[string]any{"success": true, "result": map[string]any{}})
	default:
		e.write(w, 404, map[string]any{"success": false, "errors": []any{map[string]any{"code": 7003, "message": "No route for the URI"}}})
	}
}

func start(t *testing.T, e *emulator, token string) dnsv1connect.DNSServiceClient {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	p, err := cloudflare.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"apiToken": token, "apiUrl": srv.URL})
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	cs := httptest.NewServer(mux)
	t.Cleanup(cs.Close)
	return dnsv1connect.NewDNSServiceClient(cs.Client(), cs.URL)
}

func TestConformance(t *testing.T) {
	srv := httptest.NewServer(newEmulator())
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"apiToken": "test-token", "apiUrl": srv.URL})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "dns", Config: cfg,
		Definition: component.Definition{ID: cloudflare.ID, Mode: component.ModeInProc, Factory: cloudflare.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// TestTokenPermission (edge case 17): a token that may read but not edit DNS
// fails with the permission named.
func TestTokenPermission(t *testing.T) {
	e := newEmulator()
	e.readOnly = true
	c := start(t, e, "test-token")
	_, err := c.UpsertRecords(context.Background(), connect.NewRequest(&dnsv1.UpsertRecordsRequest{Zone: "example.com",
		Records: []*dnsv1.Record{{Name: "www", Type: "CNAME", Data: "app.example.net.", TtlSeconds: 300}}}))
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodePermissionDenied || !strings.Contains(ce.Message(), "Zone → DNS → Edit") {
		t.Fatalf("error %v, want PermissionDenied naming Zone → DNS → Edit", err)
	}
	_, err = start(t, newEmulator(), "wrong").ListZones(context.Background(), connect.NewRequest(&dnsv1.ListZonesRequest{}))
	if !errors.As(err, &ce) || ce.Code() != connect.CodeUnauthenticated || !strings.Contains(ce.Message(), "API Tokens") {
		t.Fatalf("error %v, want Unauthenticated saying where to make a token", err)
	}
}

func TestRateLimitRetryAfter(t *testing.T) {
	e := newEmulator()
	e.limited = true
	_, err := start(t, e, "test-token").ListZones(context.Background(), connect.NewRequest(&dnsv1.ListZonesRequest{}))
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted || ce.Meta().Get("Retry-After") != "7" {
		t.Fatalf("error %v (meta %v), want ResourceExhausted with Retry-After 7", err, ce.Meta())
	}
}

// TestOneBatchPerSet: replacing a record set is one batch call (deletes, then posts).
func TestOneBatchPerSet(t *testing.T) {
	e := newEmulator()
	c := start(t, e, "test-token")
	for _, data := range []string{"192.0.2.1", "192.0.2.2"} {
		if _, err := c.UpsertRecords(context.Background(), connect.NewRequest(&dnsv1.UpsertRecordsRequest{Zone: "example.com",
			Records: []*dnsv1.Record{{Name: "@", Type: "A", Data: data, TtlSeconds: 300}, {Name: "_kild", Type: "TXT", Data: "owner=" + data, TtlSeconds: 300}}})); err != nil {
			t.Fatal(err)
		}
	}
	if e.batches != 2 || len(e.recs["z1"]) != 2 {
		t.Fatalf("%d batches, %d records; want 2 batches and 2 records", e.batches, len(e.recs["z1"]))
	}
}
