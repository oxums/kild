// Package cftest is a fake of the slice of Cloudflare's API n/cf uses, plus
// the edge, for n/cf's own tests and the parity suite (D88). Tokens other
// than Token are refused the way Cloudflare refuses a token without the
// right permissions, or one it cannot read (code 6003).
package cftest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// Token is the API token with every permission n/cf uses.
const Token = "good-token"

// TunnelToken has only Account → Cloudflare Tunnel → Edit (DNS-free mode,
// D137): account endpoints work; it sees no zone, and zone endpoints refuse it.
const TunnelToken = "tunnel-only-token"

// tokenForm is the characters of a Cloudflare token. The real API looks at the length too.
var tokenForm = regexp.MustCompile(`^Bearer [A-Za-z0-9_-]+$`)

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

// IngressRule is one rule of a tunnel's remotely managed configuration.
type IngressRule struct {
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
	config  map[string][]IngressRule // tunnel id → rules
	records map[string]Record
	seq     int
	calls   int

	tokenStatus  string // what tokens/verify says: active (default), disabled, expired
	accountOwned bool   // the token is account-owned: /user/tokens/verify refuses it
	packs        []CertPack
	packsStatus  int // non-zero: certificate_packs answers this HTTP status
	quota        int // non-zero: creating a record past this many fails like Cloudflare's quota
	puts         int
	ops          []string
	dnsStatus    int      // non-zero: listing DNS records answers this HTTP status (403: no DNS Read)
	accounts     []string // what GET /accounts lists (ids); default the one account a1
}

// CertPack is an edge certificate pack in the fake zone.
type CertPack struct {
	ID     string   `json:"id"`
	Type   string   `json:"type"`
	Hosts  []string `json:"hosts"`
	Status string   `json:"status"`
}

// SetToken makes tokens/verify answer status; accountOwned makes
// /user/tokens/verify refuse it, as Cloudflare does for account-owned tokens.
func (f *Fake) SetToken(status string, accountOwned bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenStatus, f.accountOwned = status, accountOwned
}

// SetPacks sets the zone's certificate packs; a non-zero status makes the
// list answer that HTTP status instead (403: the token can't read them).
func (f *Fake) SetPacks(status int, packs ...CertPack) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.packsStatus, f.packs = status, packs
}

// SetDNSRead makes listing the zone's DNS records answer status (403: the
// token has no Zone → DNS → Read); 0 answers normally.
func (f *Fake) SetDNSRead(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dnsStatus = status
}

// SetAccounts sets the account ids GET /accounts lists.
func (f *Fake) SetAccounts(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = ids
}

// SetQuota refuses new records once the zone holds n.
func (f *Fake) SetQuota(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quota = n
}

// Rules is the ingress configuration of the tunnel id.
func (f *Fake) Rules(id string) []IngressRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]IngressRule(nil), f.config[id]...)
}

// Puts counts configuration PUTs.
func (f *Fake) Puts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts
}

// Ops lists the DNS writes in order: "create NAME", "update NAME", "delete NAME".
func (f *Fake) Ops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

// Calls counts API requests.
func (f *Fake) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *Fake) fail(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []apiError{{Code: code, Message: msg}}, "result": nil})
}

// NewFake serves one zone (id z1, account a1).
func NewFake(zone string) *Fake {
	return &Fake{zone: zone, tunnels: map[string]string{}, config: map[string][]IngressRule{}, records: map[string]Record{}, accounts: []string{"a1"}}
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
			switch r.Header.Get("Authorization") {
			case "Bearer " + Token:
			case "Bearer " + TunnelToken:
				if r.URL.Path == "/zones" { // a token with no zone permission lists no zones
					f.reply(w, 200, []zone{})
					return
				}
				if !strings.HasPrefix(r.URL.Path, "/accounts") {
					f.fail(w, http.StatusForbidden, 9109, "Unauthorized to access requested resource")
					return
				}
			default:
				if !tokenForm.MatchString(r.Header.Get("Authorization")) {
					f.fail(w, http.StatusBadRequest, 6003, "Invalid request headers")
					return
				}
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
	verify := func(w http.ResponseWriter, _ *http.Request) {
		f.reply(w, 200, map[string]string{"id": "tok1", "status": map[bool]string{true: f.tokenStatus, false: "active"}[f.tokenStatus != ""]})
	}
	mux.HandleFunc("GET /user/tokens/verify", auth(func(w http.ResponseWriter, r *http.Request) {
		if f.accountOwned {
			f.fail(w, 401, 1000, "Invalid API Token")
			return
		}
		verify(w, r)
	}))
	mux.HandleFunc("GET /accounts/a1/tokens/verify", auth(verify))
	mux.HandleFunc("GET /accounts", auth(func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]string{}
		for _, id := range f.accounts {
			out = append(out, map[string]string{"id": id, "name": "Account " + id})
		}
		f.reply(w, 200, out)
	}))
	mux.HandleFunc("GET /accounts/a1/cfd_tunnel", auth(func(w http.ResponseWriter, r *http.Request) {
		out := []tunnel{}
		for id, name := range f.tunnels {
			out = append(out, tunnel{ID: id, Name: name, Status: "healthy"})
		}
		f.reply(w, 200, out)
	}))
	mux.HandleFunc("GET /zones/z1/ssl/certificate_packs", auth(func(w http.ResponseWriter, r *http.Request) {
		if f.packsStatus != 0 {
			f.fail(w, f.packsStatus, 9109, "Unauthorized to access requested resource")
			return
		}
		f.reply(w, 200, append([]CertPack{}, f.packs...))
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
				Ingress []IngressRule `json:"ingress"`
			} `json:"config"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rules := body.Config.Ingress
		if len(rules) == 0 || rules[len(rules)-1].Hostname != "" { // Cloudflare requires the catch-all last
			f.reply(w, 400, nil)
			return
		}
		f.config[r.PathValue("id")] = rules
		f.puts++
		f.reply(w, 200, map[string]any{})
	}))
	mux.HandleFunc("GET /zones/z1/dns_records", auth(func(w http.ResponseWriter, r *http.Request) {
		if f.dnsStatus != 0 {
			f.fail(w, f.dnsStatus, 9109, "Unauthorized to access requested resource")
			return
		}
		out := []Record{}
		for _, rec := range f.records {
			out = append(out, rec)
		}
		f.reply(w, 200, out)
	}))
	mux.HandleFunc("POST /zones/z1/dns_records", auth(func(w http.ResponseWriter, r *http.Request) {
		var rec Record
		_ = json.NewDecoder(r.Body).Decode(&rec)
		if f.quota > 0 && len(f.records) >= f.quota {
			f.fail(w, 400, 81045, "Record quota exceeded.") // shortcut: the code is a guess; Cloudflare documents none for it
			return
		}
		f.seq++
		rec.ID = fmt.Sprintf("rec-%d", f.seq)
		f.records[rec.ID] = rec
		f.ops = append(f.ops, "create "+rec.Name)
		f.reply(w, 200, rec)
	}))
	mux.HandleFunc("PATCH /zones/z1/dns_records/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		var rec Record
		_ = json.NewDecoder(r.Body).Decode(&rec)
		rec.ID = r.PathValue("id")
		f.records[rec.ID] = rec
		f.ops = append(f.ops, "update "+rec.Name)
		f.reply(w, 200, rec)
	}))
	mux.HandleFunc("DELETE /zones/z1/dns_records/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		f.ops = append(f.ops, "delete "+f.records[r.PathValue("id")].Name)
		delete(f.records, r.PathValue("id"))
		f.reply(w, 200, map[string]string{"id": r.PathValue("id")})
	}))
	return mux
}

// tunnelFor is the tunnel a proxied CNAME at name points at; exact: name has
// any record at all. Callers hold f.mu.
func (f *Fake) tunnelFor(name string) (tun string, exact bool) {
	for _, rec := range f.records {
		if rec.Name == name {
			exact = true
			if rec.Type == "CNAME" && rec.Proxied {
				tun = strings.TrimSuffix(rec.Content, ".cfargotunnel.com")
			}
		}
	}
	return tun, exact
}

// Edge serves a request the way Cloudflare's edge does for a proxied CNAME
// to a tunnel: find the record, then the tunnel's first matching rule.
func (f *Fake) Edge(host, path string) (int, string) {
	f.mu.Lock()
	tun, exact := f.tunnelFor(host)
	if !exact {
		if _, parent, ok := strings.Cut(host, "."); ok {
			tun, _ = f.tunnelFor("*." + parent) // an exact record of any type wins over the wildcard
		}
	}
	rules := f.config[tun]
	f.mu.Unlock()
	if tun == "" {
		return 530, "no DNS record" // Cloudflare's "origin DNS error"
	}
	for _, r := range rules {
		if r.Hostname != "" && r.Hostname != host && (!strings.HasPrefix(r.Hostname, "*.") || !strings.HasSuffix(host, r.Hostname[1:])) {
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
			pr.Out.Host = host // cloudflared keeps the visitor's Host unless httpHostHeader says otherwise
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
