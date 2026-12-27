package cf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
const tokenHelp = "create an API token at dash.cloudflare.com → My Profile → API Tokens with Zone → Zone → Read, Zone → DNS → Edit (for this zone) and Account → Cloudflare Tunnel → Edit (plus Zone → SSL and Certificates → Read to check a wildcard's certificate), and paste it into the n/cf settings. " +
	"In DNS-free mode (\"I made the * record myself\") Account → Cloudflare Tunnel → Edit is all it needs; Zone → Zone → Read and Zone → DNS → Read let Kild check the * record"

// tokenForm explains the codes 6003 and 6111: Cloudflare could not even read the token, so permissions are not the problem.
const tokenForm = "The API token does not have the form of one, so Cloudflare did not look at its permissions: it was copied only in part or with something extra, or it is a Global API Key. " +
	"Paste the whole token again (a saved tunnel: Settings › Components › n/cf). Cloudflare shows a token only once: without a copy, roll it or create a new one at dash.cloudflare.com → My Profile → API Tokens"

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
		badForm := false
		for _, e := range env.Errors {
			badForm = badForm || e.Code == 6003 || e.Code == 6111
			msgs = append(msgs, fmt.Sprintf("%s (code %d)", e.Message, e.Code))
		}
		msg := fmt.Sprintf("Cloudflare refused %s %s (HTTP %d): %s", method, path, res.StatusCode, strings.Join(msgs, "; "))
		if badForm {
			msg += ". " + tokenForm
		} else if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			msg += ". The API token is wrong or lacks a permission: " + tokenHelp
		}
		return &env, &cfError{status: res.StatusCode, msg: msg}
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
		return zone{}, &zoneHiddenError{fmt.Sprintf("the API token cannot see the zone %q: add the domain to Cloudflare, or give the token Zone → Zone → Read on it", name)}
	}
	return zs[0], nil
}

type account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// accounts lists the accounts the token can reach (DNS-free mode finds the
// tunnel's account this way when the token can't read the zone).
func (a *api) accounts(ctx context.Context) ([]account, error) {
	var out []account
	_, err := a.do(ctx, http.MethodGet, "/accounts?per_page=50", nil, &out)
	return out, err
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

// cfError is a refusal from Cloudflare; status is the HTTP status.
type cfError struct {
	status int
	msg    string
}

func (e *cfError) Error() string { return e.msg }

// httpStatus is the HTTP status of a Cloudflare refusal, 0 for other errors.
func httpStatus(err error) int {
	var e *cfError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

// denied: the token lacks a permission (or is not valid at all).
func denied(err error) bool {
	s := httpStatus(err)
	return s == http.StatusUnauthorized || s == http.StatusForbidden
}

// overQuota: Cloudflare refused a new record because the zone (or account)
// is at its DNS record quota. shortcut: matched on the message, because
// Cloudflare documents no error code for it; pin the code once seen live.
func overQuota(err error) bool {
	return httpStatus(err) != 0 && strings.Contains(strings.ToLower(err.Error()), "quota")
}

type tokenStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"` // active, disabled, expired
}

// verifyToken asks Cloudflare whether the token is valid: path is
// /user/tokens/verify for user tokens, /accounts/{id}/tokens/verify for
// account-owned ones.
func (a *api) verifyToken(ctx context.Context, path string) (tokenStatus, error) {
	var t tokenStatus
	_, err := a.do(ctx, http.MethodGet, path, nil, &t)
	return t, err
}

// listTunnels proves the token may read the account's tunnels.
func (a *api) listTunnels(ctx context.Context, account string) error {
	_, err := a.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel?per_page=1&is_deleted=false", nil, nil)
	return err
}

type certPack struct {
	ID     string   `json:"id"`
	Type   string   `json:"type"` // universal, advanced, total_tls, sni_custom…
	Hosts  []string `json:"hosts"`
	Status string   `json:"status"` // active, pending_validation…
}

// certPacks lists the zone's edge certificate packs, every status
// (needs Zone → SSL and Certificates → Read).
func (a *api) certPacks(ctx context.Context, zoneID string) ([]certPack, error) {
	var all []certPack
	for page := 1; ; page++ {
		var ps []certPack
		env, err := a.do(ctx, http.MethodGet, fmt.Sprintf("/zones/%s/ssl/certificate_packs?status=all&per_page=50&page=%d", zoneID, page), nil, &ps)
		if err != nil {
			return nil, err
		}
		all = append(all, ps...)
		if env.ResultInfo == nil || page >= env.ResultInfo.TotalPages || len(ps) == 0 {
			return all, nil
		}
	}
}

func newAPI(base, token string, timeout time.Duration) *api {
	return &api{base: base, token: token, hc: &http.Client{Timeout: timeout}}
}
