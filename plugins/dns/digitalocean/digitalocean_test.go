package digitalocean_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/dns/digitalocean"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator stands in for DigitalOcean's domain records API with the shapes
// its reference shows ({"domain_records": […], "links": {"pages": {}}},
// errors as {"id", "message"}). It refuses a second record at a CNAME's
// name, as DNS does. No real account is used.
type emulator struct {
	mu      sync.Mutex
	recs    map[int64]map[string]any
	next    int64
	limited bool
}

func (e *emulator) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test-token" {
		e.write(w, 401, map[string]any{"id": "unauthorized", "message": "Unable to authenticate you"})
		return
	}
	if e.limited {
		w.Header().Set("ratelimit-reset", strconv.FormatInt(time.Now().Add(42*time.Second).Unix(), 10))
		e.write(w, 429, map[string]any{"id": "too_many_requests", "message": "API rate limit exceeded."})
		return
	}
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v2"), "/"), "/")
	switch {
	case len(p) == 1 && p[0] == "domains":
		e.write(w, 200, map[string]any{"domains": []any{map[string]any{"name": "example.com", "ttl": 1800}}, "links": map[string]any{}, "meta": map[string]any{"total": 1}})
	case len(p) >= 3 && p[1] != "example.com":
		e.write(w, 404, map[string]any{"id": "not_found", "message": "The resource you were accessing could not be found."})
	case len(p) == 3 && r.Method == http.MethodGet:
		out := []any{}
		for _, rec := range e.recs {
			out = append(out, rec)
		}
		e.write(w, 200, map[string]any{"domain_records": out, "links": map[string]any{}, "meta": map[string]any{"total": len(out)}})
	case len(p) == 3 && r.Method == http.MethodPost:
		var rec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rec)
		for _, h := range e.recs {
			if h["name"] == rec["name"] && (h["type"] == "CNAME" || rec["type"] == "CNAME") {
				e.write(w, 422, map[string]any{"id": "unprocessable_entity", "message": "Records with type CNAME cannot share a name with other records"})
				return
			}
		}
		e.next++
		rec["id"] = e.next
		e.recs[e.next] = rec
		e.write(w, 201, map[string]any{"domain_record": rec})
	case len(p) == 4:
		id, _ := strconv.ParseInt(p[3], 10, 64)
		if _, ok := e.recs[id]; !ok {
			e.write(w, 404, map[string]any{"id": "not_found", "message": "not found"})
			return
		}
		if r.Method == http.MethodDelete {
			delete(e.recs, id)
			w.WriteHeader(204)
			return
		}
		var rec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rec)
		rec["id"] = id
		e.recs[id] = rec
		e.write(w, 200, map[string]any{"domain_record": rec})
	default:
		e.write(w, 404, map[string]any{"id": "not_found", "message": "not found"})
	}
}

func TestConformance(t *testing.T) {
	srv := httptest.NewServer(&emulator{recs: map[int64]map[string]any{}})
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"token": "test-token", "apiUrl": srv.URL})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "dns", Config: cfg,
		Definition: component.Definition{ID: digitalocean.ID, Mode: component.ModeInProc, Factory: digitalocean.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
