// Package cloudflare is dns/cloudflare: zones on Cloudflare through its REST
// API (https://developers.cloudflare.com/api/resources/dns/), writes batched
// through POST /zones/{id}/dns_records/batch, which runs its deletes, then
// patches, then posts, in one transaction.
package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/plugins/dns/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "dns/cloudflare"

// Perm is what the token needs.
const Perm = "an API token with Zone → DNS → Edit and Zone → Zone → Read on the zones Kild may manage"

// Config is the instance config.
type Config struct {
	APIToken string `json:"apiToken"`
	APIURL   string `json:"apiUrl"`
	// MaxBatch is how many changes go in one batch call (Cloudflare's plan limit).
	MaxBatch int `json:"maxBatch"`
	Timeout  int `json:"timeoutSeconds"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Cloudflare DNS",
  "required": ["apiToken"],
  "properties": {
    "apiToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API token", "x-action": "test",
      "description": "Make one in the Cloudflare dashboard › My Profile › API Tokens › Create Token, with Zone → DNS → Edit and Zone → Zone → Read, limited to the zones Kild may manage. Stored sealed, never shown again.",
      "x-ui": {"group": "Account", "order": 1}},
    "maxBatch": {"type": "integer", "default": 200, "minimum": 1, "maximum": 3500, "title": "Changes per batch",
      "description": "How many record changes go in one batch call. Cloudflare allows 200 on most plans and 3,500 on Enterprise.", "x-ui": {"group": "Advanced", "advanced": true, "order": 10}},
    "timeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "x-ui": {"group": "Advanced", "advanced": true, "order": 11, "unit": "s"}},
    "apiUrl": {"type": "string", "default": "https://api.cloudflare.com/client/v4", "title": "API address",
      "description": "Only change it for a proxy in front of the API.", "x-ui": {"group": "Advanced", "advanced": true, "order": 12}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Cloudflare DNS", Icon: "cloud",
		Description: "Records in your Cloudflare zones: custom domains set up for you, wildcard certificates through DNS-01.",
		Schema:      schema, New: build}))
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

func build(raw json.RawMessage) (kit.Provider, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.APIToken) == "" {
		return nil, errors.New("no API token: make one in the Cloudflare dashboard › My Profile › API Tokens with Zone → DNS → Edit and Zone → Zone → Read, and paste it here")
	}
	if c.APIURL == "" {
		c.APIURL = "https://api.cloudflare.com/client/v4"
	}
	if c.MaxBatch <= 0 {
		c.MaxBatch = 200
	}
	if c.Timeout <= 0 {
		c.Timeout = 30
	}
	token := strings.TrimSpace(c.APIToken)
	return &provider{batch: c.MaxBatch, ids: map[string]string{}, api: &kit.API{Name: "Cloudflare", Base: strings.TrimRight(c.APIURL, "/"),
		Client: &http.Client{Timeout: time.Duration(c.Timeout) * time.Second}, Perm: Perm, Where: "the Cloudflare dashboard › My Profile › API Tokens",
		Auth:   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) },
		Detail: detail, Code: code}}, nil
}

type cfError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []cfError       `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

func detail(_ int, b []byte) string {
	var e envelope
	if json.Unmarshal(b, &e) != nil || len(e.Errors) == 0 {
		return ""
	}
	var parts []string
	for _, x := range e.Errors {
		parts = append(parts, fmt.Sprintf("%s (code %d)", x.Message, x.Code))
	}
	return strings.Join(parts, "; ")
}

// code: 9109 and 6003 are a token Cloudflare does not know or cannot parse,
// sent with 400 or 403; 10000 is a known token without the permission.
func code(status int, b []byte) connect.Code {
	var e envelope
	_ = json.Unmarshal(b, &e)
	for _, x := range e.Errors {
		switch x.Code {
		case 9109, 6003, 6111:
			return connect.CodeUnauthenticated
		case 10000:
			return connect.CodePermissionDenied
		case 7003, 1001:
			return connect.CodeNotFound
		}
	}
	return 0
}

type provider struct {
	api   *kit.API
	batch int
	mu    sync.Mutex
	ids   map[string]string // zone name → id
}

func (p *provider) Caps() *dnsv1.Capabilities {
	return &dnsv1.Capabilities{Provider: "cloudflare", RecordTypes: []string{"A", "AAAA", "CNAME", "TXT", "CAA"}, ApexAliasType: "CNAME", Proxied: true,
		MinTtlSeconds: 60, MaxBatch: uint32(p.batch), ListZones: true, AtomicBatch: true, Permissions: "Zone → DNS → Edit and Zone → Zone → Read"} //nolint:gosec // bounded by the schema
}

// pages walks a paginated list.
func (p *provider) pages(ctx context.Context, path string, each func(json.RawMessage) error) error {
	for page := 1; ; page++ {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		var e envelope
		if err := p.api.Do(ctx, http.MethodGet, path+sep+"page="+strconv.Itoa(page), nil, &e); err != nil {
			return err
		}
		if err := each(e.Result); err != nil {
			return err
		}
		if e.ResultInfo.TotalPages <= page {
			return nil
		}
	}
}

type cfZone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (p *provider) Zones(ctx context.Context) ([]*dnsv1.Zone, error) {
	var out []*dnsv1.Zone
	err := p.pages(ctx, "/zones?per_page=50", func(raw json.RawMessage) error {
		var zs []cfZone
		if err := json.Unmarshal(raw, &zs); err != nil {
			return err
		}
		p.mu.Lock()
		for _, z := range zs {
			n := kit.ZoneName(z.Name)
			p.ids[n] = z.ID
			out = append(out, &dnsv1.Zone{Name: n, Id: z.ID})
		}
		p.mu.Unlock()
		return nil
	})
	return out, err
}

func (p *provider) zoneID(ctx context.Context, zone string) (string, error) {
	p.mu.Lock()
	id := p.ids[zone]
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	var e envelope
	if err := p.api.Do(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(zone), nil, &e); err != nil {
		return "", err
	}
	var zs []cfZone
	_ = json.Unmarshal(e.Result, &zs)
	if len(zs) == 0 {
		return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("Cloudflare has no zone %s that this token can see: add the zone to the token's Zone Resources, or add the zone to Cloudflare", zone))
	}
	p.mu.Lock()
	p.ids[zone] = zs[0].ID
	p.mu.Unlock()
	return zs[0].ID, nil
}

type cfRecord struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Type    string `json:"type,omitempty"`
	Content string `json:"content,omitempty"`
	TTL     uint32 `json:"ttl,omitempty"`
	Proxied *bool  `json:"proxied,omitempty"`
}

func (p *provider) list(ctx context.Context, zoneID, zone string) ([]cfRecord, error) {
	var out []cfRecord
	err := p.pages(ctx, "/zones/"+zoneID+"/dns_records?per_page=500", func(raw json.RawMessage) error {
		var rs []cfRecord
		if err := json.Unmarshal(raw, &rs); err != nil {
			return err
		}
		out = append(out, rs...)
		return nil
	})
	return out, err
}

func toRecord(r cfRecord, zone string) *dnsv1.Record {
	data := r.Content
	switch r.Type {
	case "TXT":
		data = kit.Unquote(data)
	case "CNAME":
		data = strings.TrimSuffix(data, ".") + "."
	}
	ttl := r.TTL
	if ttl == 1 { // "automatic"
		ttl = 0
	}
	return &dnsv1.Record{Name: kit.Relative(r.Name, zone), Type: r.Type, Data: data, TtlSeconds: ttl, Proxied: r.Proxied != nil && *r.Proxied}
}

func fromRecord(r *dnsv1.Record, zone string) cfRecord {
	data := r.Data
	switch r.Type {
	case "TXT":
		data = kit.Quote(data)
	case "CNAME":
		data = strings.TrimSuffix(data, ".")
	}
	ttl := r.TtlSeconds
	if ttl == 0 {
		ttl = 1
	}
	var proxied *bool
	if r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME" {
		v := r.Proxied
		proxied = &v
	}
	return cfRecord{Name: kit.FQDN(r.Name, zone), Type: r.Type, Content: data, TTL: ttl, Proxied: proxied}
}

func (p *provider) Records(ctx context.Context, zone string) ([]*dnsv1.Record, error) {
	id, err := p.zoneID(ctx, zone)
	if err != nil {
		return nil, err
	}
	rs, err := p.list(ctx, id, zone)
	if err != nil {
		return nil, err
	}
	out := make([]*dnsv1.Record, 0, len(rs))
	for _, r := range rs {
		out = append(out, toRecord(r, zone))
	}
	return out, nil
}

type batch struct {
	Deletes []cfRecord `json:"deletes,omitempty"`
	Patches []cfRecord `json:"patches,omitempty"`
	Posts   []cfRecord `json:"posts,omitempty"`
}

func (b *batch) size() int { return len(b.Deletes) + len(b.Patches) + len(b.Posts) }

// send writes the batch in chunks of at most p.batch changes, deletes first.
func (p *provider) send(ctx context.Context, zoneID string, b batch) error {
	for b.size() > 0 {
		var c batch
		n := p.batch
		take := func(from *[]cfRecord) []cfRecord {
			k := min(n, len(*from))
			out := (*from)[:k]
			*from = (*from)[k:]
			n -= k
			return out
		}
		c.Deletes, c.Patches, c.Posts = take(&b.Deletes), take(&b.Patches), take(&b.Posts)
		if err := p.api.Do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records/batch", c, nil); err != nil {
			return err
		}
	}
	return nil
}

func (p *provider) Set(ctx context.Context, zone string, recs []*dnsv1.Record) error {
	id, err := p.zoneID(ctx, zone)
	if err != nil {
		return err
	}
	have, err := p.list(ctx, id, zone)
	if err != nil {
		return err
	}
	keys, want := kit.Group(recs)
	var b batch
	for _, k := range keys {
		w := want[k]
		used := make([]bool, len(w))
		for _, h := range have {
			hr := toRecord(h, zone)
			if kit.KeyOf(hr) != k {
				continue
			}
			match := -1
			for i, x := range w {
				if !used[i] && kit.SameData(k.Type, x.Data, hr.Data) {
					match = i
					break
				}
			}
			if match < 0 {
				b.Deletes = append(b.Deletes, cfRecord{ID: h.ID})
				continue
			}
			used[match] = true
			if hr.TtlSeconds != w[match].TtlSeconds || hr.Proxied != w[match].Proxied {
				up := fromRecord(w[match], zone)
				b.Patches = append(b.Patches, cfRecord{ID: h.ID, TTL: up.TTL, Proxied: up.Proxied})
			}
		}
		for i, x := range w {
			if !used[i] {
				b.Posts = append(b.Posts, fromRecord(x, zone))
			}
		}
	}
	return p.send(ctx, id, b)
}

func (p *provider) Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error) {
	id, err := p.zoneID(ctx, zone)
	if err != nil {
		return nil, err
	}
	have, err := p.list(ctx, id, zone)
	if err != nil {
		return nil, err
	}
	var b batch
	var deleted []*dnsv1.Record
	for _, h := range have {
		hr := toRecord(h, zone)
		for _, f := range recs {
			if kit.Matches(f, hr) {
				b.Deletes = append(b.Deletes, cfRecord{ID: h.ID})
				deleted = append(deleted, hr)
				break
			}
		}
	}
	return deleted, p.send(ctx, id, b)
}
