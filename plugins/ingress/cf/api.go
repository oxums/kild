package cf

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// api is the slice of the Cloudflare v4 API n/cf uses: zones, DNS records
// and remotely managed tunnels (developers.cloudflare.com/api).
type api struct {
	base, token string
	hc          *http.Client
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []apiError      `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo *struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// errPermission explains what the token needs.
const tokenHelp = "create an API token at dash.cloudflare.com → My Profile → API Tokens with Zone → Zone → Read, Zone → DNS → Edit (for this zone) and Account → Cloudflare Tunnel → Edit, and paste it into the n/cf settings"

func (a *api) do(ctx context.Context, method, path string, body, out any) (*envelope, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(a.base, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := a.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach the Cloudflare API (%w): check this host's internet access and DNS", err)
	}
	defer func() { _ = res.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("the Cloudflare API answered %s %s with HTTP %d and no JSON: %.200s", method, path, res.StatusCode, data)
	}
	if !env.Success || res.StatusCode >= 300 {
		var msgs []string
		for _, e := range env.Errors {
			msgs = append(msgs, fmt.Sprintf("%s (code %d)", e.Message, e.Code))
		}
		msg := fmt.Sprintf("Cloudflare refused %s %s (HTTP %d): %s", method, path, res.StatusCode, strings.Join(msgs, "; "))
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			msg += ". The API token is wrong or lacks a permission: " + tokenHelp
		}
		return &env, fmt.Errorf("%s", msg)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return &env, fmt.Errorf("read Cloudflare's answer to %s %s: %w", method, path, err)
		}
	}
	return &env, nil
}

type zone struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Account struct {
		ID string `json:"id"`
	} `json:"account"`
}

func (a *api) zone(ctx context.Context, name string) (zone, error) {
	var zs []zone
	if _, err := a.do(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(name), nil, &zs); err != nil {
		return zone{}, err
	}
	if len(zs) == 0 {
		return zone{}, fmt.Errorf("the API token cannot see the zone %q: add the domain to Cloudflare, or give the token Zone → Zone → Read on it", name)
	}
	return zs[0], nil
}

type tunnel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // inactive, degraded, healthy, down
}

func (a *api) createTunnel(ctx context.Context, account, name string) (tunnel, error) {
	var t tunnel
	_, err := a.do(ctx, http.MethodPost, "/accounts/"+account+"/cfd_tunnel", map[string]any{"name": name, "config_src": "cloudflare"}, &t)
	return t, err
}

func (a *api) getTunnel(ctx context.Context, account, id string) (tunnel, error) {
	var t tunnel
	_, err := a.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+id, nil, &t)
	return t, err
}

func (a *api) tunnelToken(ctx context.Context, account, id string) (string, error) {
	var tok string
	_, err := a.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+id+"/token", nil, &tok)
	return tok, err
}

// ingressRule is one rule of a tunnel's remotely managed configuration.
type ingressRule struct {
	Hostname      string         `json:"hostname,omitempty"`
	Service       string         `json:"service"`
	OriginRequest map[string]any `json:"originRequest,omitempty"`
}

// putConfig replaces the tunnel's whole configuration.
func (a *api) putConfig(ctx context.Context, account, id string, rules []ingressRule) error {
	_, err := a.do(ctx, http.MethodPut, "/accounts/"+account+"/cfd_tunnel/"+id+"/configurations",
		map[string]any{"config": map[string]any{"ingress": rules}}, nil)
	return err
}

type record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
	TTL     int    `json:"ttl,omitempty"`
}

func (a *api) records(ctx context.Context, zoneID string) ([]record, error) {
	var all []record
	for page := 1; ; page++ {
		var rs []record
		env, err := a.do(ctx, http.MethodGet, fmt.Sprintf("/zones/%s/dns_records?per_page=1000&page=%d", zoneID, page), nil, &rs)
		if err != nil {
			return nil, err
		}
		all = append(all, rs...)
		if env.ResultInfo == nil || page >= env.ResultInfo.TotalPages || len(rs) == 0 {
			return all, nil
		}
	}
}

func (a *api) createRecord(ctx context.Context, zoneID string, r record) error {
	_, err := a.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", r, nil)
	return err
}

func (a *api) updateRecord(ctx context.Context, zoneID string, r record) error {
	_, err := a.do(ctx, http.MethodPatch, "/zones/"+zoneID+"/dns_records/"+r.ID, r, nil)
	return err
}

func (a *api) deleteRecord(ctx context.Context, zoneID, id string) error {
	_, err := a.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+id, nil, nil)
	return err
}

func newAPI(base, token string, timeout time.Duration) *api {
	return &api{base: base, token: token, hc: &http.Client{Timeout: timeout}}
}
