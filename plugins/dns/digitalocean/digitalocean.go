// Package digitalocean is dns/digitalocean: domains on DigitalOcean through
// its API (https://docs.digitalocean.com/reference/api/reference/domain-records/).
// The API writes one record per call, so a set is a few calls, never atomic:
// a failure part way is converged by the next reconcile.
package digitalocean

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/plugins/dns/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "dns/digitalocean"

// Perm is what the token needs.
const Perm = "a personal access token with the domain scopes read, create, update and delete (or full write access)"

// Config is the instance config.
type Config struct {
	Token   string `json:"token"`
	APIURL  string `json:"apiUrl"`
	Timeout int    `json:"timeoutSeconds"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "DigitalOcean DNS",
  "required": ["token"],
  "properties": {
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Personal access token", "x-action": "test",
      "description": "Make one in the DigitalOcean control panel › API › Tokens › Generate New Token, with Custom Scopes: domain (read, create, update, delete). Stored sealed, never shown again.",
      "x-ui": {"group": "Account", "order": 1}},
    "timeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "x-ui": {"group": "Advanced", "advanced": true, "order": 10, "unit": "s"}},
    "apiUrl": {"type": "string", "default": "https://api.digitalocean.com", "title": "API address",
      "description": "Only change it for a proxy in front of the API.", "x-ui": {"group": "Advanced", "advanced": true, "order": 11}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "DigitalOcean DNS", Icon: "droplet",
		Description: "Records in your DigitalOcean domains: custom domains set up for you, wildcard certificates through DNS-01.",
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
		return nil, errors.New("no token: make one in the DigitalOcean control panel › API › Tokens with the domain scopes, and paste it here")
	}
	if c.APIURL == "" {
		c.APIURL = "https://api.digitalocean.com"
	}
	if c.Timeout <= 0 {
		c.Timeout = 30
	}
	return &provider{api: &kit.API{Name: "DigitalOcean", Base: strings.TrimRight(c.APIURL, "/") + "/v2",
		Client: &http.Client{Timeout: time.Duration(c.Timeout) * time.Second}, Perm: Perm, Where: "the DigitalOcean control panel › API › Tokens",
		Auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }, Detail: detail}}, nil
}

func detail(_ int, b []byte) string {
	var e struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &e) != nil || e.Message == "" {
		return ""
	}
	return e.Message + " (" + e.ID + ")"
}

type provider struct{ api *kit.API }

func (p *provider) Caps() *dnsv1.Capabilities {
	return &dnsv1.Capabilities{Provider: "digitalocean", RecordTypes: []string{"A", "AAAA", "CNAME", "TXT", "CAA"}, MinTtlSeconds: 30,
		ListZones: true, Permissions: "the domain scopes read, create, update and delete"}
}

type links struct {
	Pages struct {
		Next string `json:"next"`
	} `json:"pages"`
}

func (p *provider) Zones(ctx context.Context) ([]*dnsv1.Zone, error) {
	var out []*dnsv1.Zone
	for page := 1; ; page++ {
		var res struct {
			Domains []struct {
				Name string `json:"name"`
			} `json:"domains"`
			Links links `json:"links"`
		}
		if err := p.api.Do(ctx, http.MethodGet, "/domains?per_page=200&page="+strconv.Itoa(page), nil, &res); err != nil {
			return nil, err
		}
		for _, d := range res.Domains {
			out = append(out, &dnsv1.Zone{Name: kit.ZoneName(d.Name), Id: kit.ZoneName(d.Name)})
		}
		if res.Links.Pages.Next == "" || len(res.Domains) == 0 {
			return out, nil
		}
	}
}

type doRecord struct {
	ID   int64  `json:"id,omitempty"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  uint32 `json:"ttl,omitempty"`
}

func (p *provider) list(ctx context.Context, zone string) ([]doRecord, error) {
	var out []doRecord
	for page := 1; ; page++ {
		var res struct {
			Records []doRecord `json:"domain_records"`
			Links   links      `json:"links"`
		}
		if err := p.api.Do(ctx, http.MethodGet, "/domains/"+url.PathEscape(zone)+"/records?per_page=200&page="+strconv.Itoa(page), nil, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Records...)
		if res.Links.Pages.Next == "" || len(res.Records) == 0 {
			return out, nil
		}
	}
}

func toRecord(r doRecord, zone string) *dnsv1.Record {
	data := r.Data
	if r.Type == "CNAME" {
		switch {
		case data == "@":
			data = zone + "."
		case !strings.HasSuffix(data, "."):
			data += "."
		}
	}
	return &dnsv1.Record{Name: strings.ToLower(r.Name), Type: r.Type, Data: data, TtlSeconds: r.TTL}
}

func (p *provider) Records(ctx context.Context, zone string) ([]*dnsv1.Record, error) {
	rs, err := p.list(ctx, zone)
	if err != nil {
		return nil, err
	}
	out := make([]*dnsv1.Record, 0, len(rs))
	for _, r := range rs {
		out = append(out, toRecord(r, zone))
	}
	return out, nil
}

func (p *provider) path(zone string, id int64) string {
	s := "/domains/" + url.PathEscape(zone) + "/records"
	if id != 0 {
		s += "/" + strconv.FormatInt(id, 10)
	}
	return s
}

func (p *provider) Set(ctx context.Context, zone string, recs []*dnsv1.Record) error {
	have, err := p.list(ctx, zone)
	if err != nil {
		return err
	}
	keys, want := kit.Group(recs)
	for _, k := range keys {
		w := want[k]
		used := make([]bool, len(w))
		var stale []doRecord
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
				stale = append(stale, h)
				continue
			}
			used[match] = true
			if t := w[match].TtlSeconds; t != 0 && t != h.TTL {
				h.TTL = t
				if err := p.api.Do(ctx, http.MethodPut, p.path(zone, h.ID), h, nil); err != nil {
					return err
				}
			}
		}
		// Create before deleting, so a name is never left without an answer;
		// a CNAME is alone at its name, so the old one goes first.
		if k.Type == "CNAME" {
			if err := p.drop(ctx, zone, stale); err != nil {
				return err
			}
			stale = nil
		}
		for i, x := range w {
			if !used[i] {
				if err := p.api.Do(ctx, http.MethodPost, p.path(zone, 0), doRecord{Type: x.Type, Name: x.Name, Data: x.Data, TTL: x.TtlSeconds}, nil); err != nil {
					return err
				}
			}
		}
		if err := p.drop(ctx, zone, stale); err != nil {
			return err
		}
	}
	return nil
}

func (p *provider) drop(ctx context.Context, zone string, recs []doRecord) error {
	for _, h := range recs {
		if err := p.api.Do(ctx, http.MethodDelete, p.path(zone, h.ID), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func (p *provider) Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error) {
	have, err := p.list(ctx, zone)
	if err != nil {
		return nil, err
	}
	var deleted []*dnsv1.Record
	for _, h := range have {
		hr := toRecord(h, zone)
		for _, f := range recs {
			if kit.Matches(f, hr) {
				if err := p.api.Do(ctx, http.MethodDelete, p.path(zone, h.ID), nil, nil); err != nil {
					return deleted, err
				}
				deleted = append(deleted, hr)
				break
			}
		}
	}
	return deleted, nil
}
