// Package hetzner is dns/hetzner: zones in the Hetzner Console through the
// Hetzner Cloud API's zones and RRSets (https://docs.hetzner.cloud/reference/cloud#zones).
// The older DNS Console API at dns.hetzner.com was shut down in May 2026 and
// its tokens do not work here. Writes go per RRSet: set_records replaces an
// RRSet's values in one call.
package hetzner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/plugins/dns/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "dns/hetzner"

// Perm is what the token needs.
const Perm = "an API token with Read & Write permission in the Hetzner Console project that holds the zones"

// Config is the instance config.
type Config struct {
	Token   string `json:"token"`
	APIURL  string `json:"apiUrl"`
	Timeout int    `json:"timeoutSeconds"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Hetzner DNS",
  "required": ["token"],
  "properties": {
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API token", "x-action": "test",
      "description": "Make one in the Hetzner Console › your project › Security › API Tokens, with Read & Write. Tokens from the old DNS Console (dns.hetzner.com) no longer work. Stored sealed, never shown again.",
      "x-ui": {"group": "Account", "order": 1}},
    "timeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "x-ui": {"group": "Advanced", "advanced": true, "order": 10, "unit": "s"}},
    "apiUrl": {"type": "string", "default": "https://api.hetzner.cloud/v1", "title": "API address",
      "description": "Only change it for a proxy in front of the API.", "x-ui": {"group": "Advanced", "advanced": true, "order": 11}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Hetzner DNS", Icon: "server",
		Description: "Records in your Hetzner Console zones: custom domains set up for you, wildcard certificates through DNS-01.",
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
	token := strings.TrimSpace(c.Token)
	if token == "" {
		return nil, errors.New("no API token: make one in the Hetzner Console › your project › Security › API Tokens with Read & Write, and paste it here")
	}
	if c.APIURL == "" {
		c.APIURL = "https://api.hetzner.cloud/v1"
	}
	if c.Timeout <= 0 {
		c.Timeout = 30
	}
	return &provider{api: &kit.API{Name: "Hetzner", Base: strings.TrimRight(c.APIURL, "/"),
		Client: &http.Client{Timeout: time.Duration(c.Timeout) * time.Second}, Perm: Perm, Where: "the Hetzner Console › Security › API Tokens",
		Auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }, Detail: detail, Code: code}}, nil
}

type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func detail(_ int, b []byte) string {
	var e apiError
	if json.Unmarshal(b, &e) != nil || e.Error.Message == "" {
		return ""
	}
	return e.Error.Message + " (" + e.Error.Code + ")"
}

// code: conflict and locked mean another change is running on the zone;
// retrying later works.
func code(status int, b []byte) connect.Code {
	var e apiError
	_ = json.Unmarshal(b, &e)
	switch e.Error.Code {
	case "conflict", "locked", "maintenance", "timeout":
		return connect.CodeUnavailable
	case "rate_limit_exceeded":
		return connect.CodeResourceExhausted
	case "forbidden":
		return connect.CodePermissionDenied
	}
	return 0
}

type provider struct{ api *kit.API }

func (p *provider) Caps() *dnsv1.Capabilities {
	return &dnsv1.Capabilities{Provider: "hetzner", RecordTypes: []string{"A", "AAAA", "CNAME", "TXT", "CAA"}, MinTtlSeconds: 60,
		ListZones: true, Permissions: "Read & Write on the project's API token"}
}

type pagination struct {
	Pagination struct {
		NextPage *int `json:"next_page"`
	} `json:"pagination"`
}

func (p *provider) Zones(ctx context.Context) ([]*dnsv1.Zone, error) {
	var out []*dnsv1.Zone
	for page := 1; ; page++ {
		var res struct {
			Zones []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
				Mode string `json:"mode"`
			} `json:"zones"`
			Meta pagination `json:"meta"`
		}
		if err := p.api.Do(ctx, http.MethodGet, "/zones?per_page=50&page="+strconv.Itoa(page), nil, &res); err != nil {
			return nil, err
		}
		for _, z := range res.Zones {
			if z.Mode == "secondary" {
				continue // read only: its primary elsewhere holds the records
			}
			out = append(out, &dnsv1.Zone{Name: kit.ZoneName(z.Name), Id: strconv.FormatInt(z.ID, 10)})
		}
		if res.Meta.Pagination.NextPage == nil {
			return out, nil
		}
	}
}

type value struct {
	Value string `json:"value"`
}

type rrset struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	TTL     *uint32 `json:"ttl,omitempty"`
	Records []value `json:"records"`
}

func (p *provider) sets(ctx context.Context, zone string) ([]rrset, error) {
	var out []rrset
	for page := 1; ; page++ {
		var res struct {
			RRSets []rrset    `json:"rrsets"`
			Meta   pagination `json:"meta"`
		}
		if err := p.api.Do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone)+"/rrsets?per_page=100&page="+strconv.Itoa(page), nil, &res); err != nil {
			return nil, err
		}
		out = append(out, res.RRSets...)
		if res.Meta.Pagination.NextPage == nil {
			return out, nil
		}
	}
}

func decode(typ, v string) string {
	if typ == "TXT" {
		return kit.Unquote(v)
	}
	return v
}

func encode(typ, v string) string {
	if typ == "TXT" {
		return kit.Quote(v)
	}
	return v
}

func (p *provider) Records(ctx context.Context, zone string) ([]*dnsv1.Record, error) {
	sets, err := p.sets(ctx, zone)
	if err != nil {
		return nil, err
	}
	var out []*dnsv1.Record
	for _, s := range sets {
		ttl := uint32(0)
		if s.TTL != nil {
			ttl = *s.TTL
		}
		for _, v := range s.Records {
			out = append(out, &dnsv1.Record{Name: strings.ToLower(s.Name), Type: s.Type, Data: decode(s.Type, v.Value), TtlSeconds: ttl})
		}
	}
	return out, nil
}

func (p *provider) setPath(zone string, k kit.Key) string {
	return "/zones/" + url.PathEscape(zone) + "/rrsets/" + url.PathEscape(k.Name) + "/" + k.Type
}

func (p *provider) Set(ctx context.Context, zone string, recs []*dnsv1.Record) error {
	sets, err := p.sets(ctx, zone)
	if err != nil {
		return err
	}
	have := map[kit.Key]rrset{}
	for _, s := range sets {
		have[kit.Key{Name: strings.ToLower(s.Name), Type: s.Type}] = s
	}
	keys, want := kit.Group(recs)
	for _, k := range keys {
		vals := make([]value, 0, len(want[k]))
		for _, r := range want[k] {
			vals = append(vals, value{encode(k.Type, r.Data)})
		}
		var ttl *uint32
		if t := want[k][0].TtlSeconds; t != 0 {
			ttl = &t
		}
		cur, exists := have[k]
		if !exists {
			if err := p.api.Do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zone)+"/rrsets", rrset{Name: k.Name, Type: k.Type, TTL: ttl, Records: vals}, nil); err != nil {
				return err
			}
			continue
		}
		if !sameValues(k.Type, cur.Records, vals) {
			if err := p.api.Do(ctx, http.MethodPost, p.setPath(zone, k)+"/actions/set_records", map[string]any{"records": vals}, nil); err != nil {
				return err
			}
		}
		if ttl != nil && (cur.TTL == nil || *cur.TTL != *ttl) {
			if err := p.api.Do(ctx, http.MethodPost, p.setPath(zone, k)+"/actions/change_ttl", map[string]any{"ttl": *ttl}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func sameValues(typ string, a, b []value) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			if kit.SameData(typ, decode(typ, x.Value), decode(typ, y.Value)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (p *provider) Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error) {
	sets, err := p.sets(ctx, zone)
	if err != nil {
		return nil, err
	}
	var deleted []*dnsv1.Record
	for _, s := range sets {
		k := kit.Key{Name: strings.ToLower(s.Name), Type: s.Type}
		ttl := uint32(0)
		if s.TTL != nil {
			ttl = *s.TTL
		}
		var gone []value
		for _, v := range s.Records {
			r := &dnsv1.Record{Name: k.Name, Type: k.Type, Data: decode(k.Type, v.Value), TtlSeconds: ttl}
			for _, f := range recs {
				if kit.Matches(f, r) {
					gone = append(gone, v)
					deleted = append(deleted, r)
					break
				}
			}
		}
		switch {
		case len(gone) == 0:
		case len(gone) == len(s.Records):
			err = p.api.Do(ctx, http.MethodDelete, p.setPath(zone, k), nil, nil)
		default:
			err = p.api.Do(ctx, http.MethodPost, p.setPath(zone, k)+"/actions/remove_records", map[string]any{"records": gone}, nil)
		}
		if err != nil {
			return deleted, err
		}
	}
	return deleted, nil
}
