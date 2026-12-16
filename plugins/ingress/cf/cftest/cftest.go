// Package cftest is a fake of the slice of Cloudflare's API n/cf uses, plus
// the edge, for n/cf's own tests and the parity suite (D88). Tokens other
// than Token are refused the way Cloudflare refuses a token without the
// right permissions.
package cftest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
)

// Token is the only API token the fake accepts.
const Token = "good-token"

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type zone struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Account struct {
		ID string `json:"id"`
	} `json:"account"`
}

type tunnel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type ingressRule struct {
	Hostname      string         `json:"hostname,omitempty"`
	Service       string         `json:"service"`
	OriginRequest map[string]any `json:"originRequest,omitempty"`
}

// Record is a DNS record in the fake zone.
type Record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
	TTL     int    `json:"ttl,omitempty"`
}

// Put adds or replaces a record, e.g. one Kild did not make.
func (f *Fake) Put(r Record) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records[r.ID] = r
}

// Records returns a copy of the zone's records by id.
func (f *Fake) Records() map[string]Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]Record, len(f.records))
	for k, v := range f.records {
		out[k] = v
	}
	return out
}

// Fake is the slice of Cloudflare's API n/cf uses, plus the edge: a
// request for a published host is forwarded the way the tunnel would,
// following the remotely managed ingress rules.
type Fake struct {
	mu      sync.Mutex
	zone    string
	tunnels map[string]string        // id → name
	config  map[string][]ingressRule // tunnel id → rules
	records map[string]Record
	seq     int
	calls   int
}

// NewFake serves one zone (id z1, account a1).
func NewFake(zone string) *Fake {
	return &Fake{zone: zone, tunnels: map[string]string{}, config: map[string][]ingressRule{}, records: map[string]Record{}}
}

func (f *Fake) reply(w http.ResponseWriter, status int, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, _ := json.Marshal(result)
	ok := status < 300
	_ = json.NewEncoder(w).Encode(map[string]any{"success": ok, "errors": map[bool][]apiError{false: {{Code: 1000 + status, Message: http.StatusText(status)}}, true: {}}[ok],
		"result": json.RawMessage(raw), "result_info": map[string]int{"page": 1, "total_pages": 1}})
}

// Handler serves the API; point n/cf's apiBase at it.
func (f *Fake) Handler() http.Handler {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls++
			if r.Header.Get("Authorization") != "Bearer "+Token {
				f.reply(w, http.StatusForbidden, nil)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /zones", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != f.zone {
			f.reply(w, 200, []zone{})
			return
		}
		z := zone{ID: "z1", Name: f.zone}
		z.Account.ID = "a1"
		f.reply(w, 200, []zone{z})
	}))
	mux.HandleFunc("POST /accounts/a1/cfd_tunnel", auth(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name, ConfigSrc string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.seq++
		id := fmt.Sprintf("tun-%d", f.seq)
		f.tunnels[id] = body.Name
		f.reply(w, 200, tunnel{ID: id, Name: body.Name, Status: "inactive"})
	}))
	mux.HandleFunc("GET /accounts/a1/cfd_tunnel/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		name, ok := f.tunnels[r.PathValue("id")]
		if !ok {
			f.reply(w, 404, nil)
			return
		}
		f.reply(w, 200, tunnel{ID: r.PathValue("id"), Name: name, Status: "healthy"})
	}))
	mux.HandleFunc("GET /accounts/a1/cfd_tunnel/{id}/token", auth(func(w http.ResponseWriter, r *http.Request) {
		f.reply(w, 200, "token-for-"+r.PathValue("id"))
	}))
	mux.HandleFunc("PUT /accounts/a1/cfd_tunnel/{id}/configurations", auth(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Config struct {
				Ingress []ingressRule `json:"ingress"`
			} `json:"config"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rules := body.Config.Ingress
		if len(rules) == 0 || rules[len(rules)-1].Hostname != "" { // Cloudflare requires the catch-all last
			f.reply(w, 400, nil)
			return
		}
		f.config[r.PathValue("id")] = rules
		f.reply(w, 200, map[string]any{})
	}))
	mux.HandleFunc("GET /zones/z1/dns_records", auth(func(w http.ResponseWriter, r *http.Request) {
		out := []Record{}
		for _, rec := range f.records {
			out = append(out, rec)
		}
		f.reply(w, 200, out)
	}))
	mux.HandleFunc("POST /zones/z1/dns_records", auth(func(w http.ResponseWriter, r *http.Request) {
		var rec Record
		_ = json.NewDecoder(r.Body).Decode(&rec)
		f.seq++
		rec.ID = fmt.Sprintf("rec-%d", f.seq)
		f.records[rec.ID] = rec
		f.reply(w, 200, rec)
	}))
	mux.HandleFunc("PATCH /zones/z1/dns_records/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		var rec Record
		_ = json.NewDecoder(r.Body).Decode(&rec)
		rec.ID = r.PathValue("id")
		f.records[rec.ID] = rec
		f.reply(w, 200, rec)
	}))
	mux.HandleFunc("DELETE /zones/z1/dns_records/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		delete(f.records, r.PathValue("id"))
		f.reply(w, 200, map[string]string{"id": r.PathValue("id")})
	}))
	return mux
}

// Edge serves a request the way Cloudflare's edge does for a proxied CNAME
// to a tunnel: find the record, then the tunnel's first matching rule.
func (f *Fake) Edge(host, path string) (int, string) {
	f.mu.Lock()
	var tun string
	for _, rec := range f.records {
		if rec.Name == host && rec.Type == "CNAME" && rec.Proxied {
			tun = strings.TrimSuffix(rec.Content, ".cfargotunnel.com")
		}
	}
	rules := f.config[tun]
	f.mu.Unlock()
	if tun == "" {
		return 530, "no DNS record" // Cloudflare's "origin DNS error"
	}
	for _, r := range rules {
		if r.Hostname != "" && r.Hostname != host {
			continue
		}
		if strings.HasPrefix(r.Service, "http_status:") {
			return 404, ""
		}
		u, _ := url.Parse(r.Service)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
		p := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			if h, _ := r.OriginRequest["httpHostHeader"].(string); h != "" {
				pr.Out.Host = h
			}
		}}
		p.ServeHTTP(rec, req)
		body, _ := io.ReadAll(rec.Result().Body)
		return rec.Code, string(body)
	}
	return 404, ""
}
