package ts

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
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/tailscale"
)

// api is the slice of the Tailscale API n/ts uses to define Tailscale
// Services (D126). Shapes are from the published OpenAPI spec
// (https://api.tailscale.com/api/v2?outputOpenapiSchema=true, tag "Services"
// and "PolicyFile"; tailscale.com/kb/1552/tailscale-services):
//
//	GET    /tailnet/{t}/services                            services:read  → {"vipServices":[VIPServiceInfo]}
//	PUT    /tailnet/{t}/services/{svc}                      services       create or update a VIPServiceInfo
//	DELETE /tailnet/{t}/services/{svc}                      services
//	GET    /tailnet/{t}/services/{svc}/device/{id}/approved services, devices:core → {"approved","autoApproved"}
//	GET    /tailnet/{t}/acl  (Accept: application/json)     policy_file:read
//
// Auth: an API access token (tskey-api-…) as a Bearer token, or an OAuth
// client exchanged at /api/v2/oauth/token with the client credentials grant
// for a one-hour token (tailscale.com/kb/1215/oauth-clients). No secret ever
// reaches an error or a log: every message passes through redact.
type api struct {
	base, tailnet   string
	key, id, secret string
	hc              *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// service is VIPServiceInfo, the fields Kild reads and writes.
type service struct {
	Name    string   `json:"name"`
	Addrs   []string `json:"addrs,omitempty"`
	Comment string   `json:"comment,omitempty"`
	Ports   []string `json:"ports,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

// errNotFound is an API 404.
var errNotFound = errors.New("not found")

// scopeHelp says which credentials to make, for every credentials error.
const scopeHelp = "In the Tailscale admin console › Settings › Trust credentials (https://login.tailscale.com/admin/settings/trust-credentials), " +
	"create an OAuth client with the scope services (write), and optionally policy_file:read (Kild checks autoApprovers) and devices:core (Kild checks this host's approval; pick the service tag when it asks for tags), " +
	"then paste its client ID and secret into the n/ts settings"

func (a *api) redact(s string) string {
	for _, v := range []string{a.key, a.secret, a.token} {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

// auth is the Authorization header: the API key, or an OAuth token fetched
// (and cached until a minute before it expires) with the client's secret.
func (a *api) auth(ctx context.Context) (string, error) {
	if a.id == "" {
		return "Bearer " + a.key, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Now().Before(a.expires) {
		return "Bearer " + a.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {a.id}, "client_secret": {a.secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := a.hc.Do(req)
	if err != nil {
		return "", a.unreachable(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if res.StatusCode >= 300 || json.Unmarshal(data, &tok) != nil || tok.AccessToken == "" {
		return "", &tailscale.Problem{Code: "credentials", What: "Tailscale refused Kild's OAuth client",
			Why: fmt.Sprintf("the token exchange answered HTTP %d (%s): the client ID or secret is wrong, or the client was deleted", res.StatusCode, a.redact(apiMessage(data))),
			Fix: scopeHelp}
	}
	a.token = tok.AccessToken
	a.expires = time.Now().Add(time.Duration(max(120, tok.ExpiresIn)-60) * time.Second)
	return "Bearer " + a.token, nil
}

func (a *api) unreachable(err error) error {
	return &tailscale.Problem{Code: "api", What: "Kild could not reach the Tailscale API at " + a.base,
		Why: a.redact(err.Error()), Fix: "Check this host's internet access and DNS, or the \"Tailscale API address\" setting", Command: "curl -sI " + a.base}
}

func apiMessage(data []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &m) == nil && m.Message != "" {
		return m.Message
	}
	return strings.TrimSpace(fmt.Sprintf("%.200s", data))
}

func (a *api) do(ctx context.Context, method, path string, body, out any) error {
	auth, err := a.auth(ctx)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	path = "/tailnet/" + url.PathEscape(a.tailnet) + path
	req, err := http.NewRequestWithContext(ctx, method, a.base+"/api/v2"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json") // the policy file as JSON, not HuJSON
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.hc.Do(req)
	if err != nil {
		return a.unreachable(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	switch {
	case res.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s %s: %w", method, path, errNotFound)
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		a.mu.Lock()
		a.token = "" // fetch a fresh one next time
		a.mu.Unlock()
		return &tailscale.Problem{Code: "credentials", What: "the Tailscale API refused " + method + " " + path,
			Why: fmt.Sprintf("HTTP %d (%s): the API access token expired (they last 1 to 90 days) or the credentials lack a scope", res.StatusCode, a.redact(apiMessage(data))),
			Fix: scopeHelp}
	case res.StatusCode >= 300:
		return &tailscale.Problem{Code: "api", What: "the Tailscale API refused " + method + " " + path,
			Why: fmt.Sprintf("HTTP %d: %s", res.StatusCode, a.redact(apiMessage(data))),
			Fix: "Read the message above; a tag must be in the policy file's tagOwners before a Service can carry it"}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("read the Tailscale API's answer to %s %s: %w", method, path, err)
		}
	}
	return nil
}

func (a *api) services(ctx context.Context) (map[string]service, error) {
	var res struct {
		VIPServices []service `json:"vipServices"`
	}
	if err := a.do(ctx, http.MethodGet, "/services", nil, &res); err != nil {
		return nil, err
	}
	out := make(map[string]service, len(res.VIPServices))
	for _, s := range res.VIPServices {
		out[s.Name] = s
	}
	return out, nil
}

func (a *api) put(ctx context.Context, s service) error {
	return a.do(ctx, http.MethodPut, "/services/"+url.PathEscape(s.Name), s, nil)
}

func (a *api) delete(ctx context.Context, name string) error {
	err := a.do(ctx, http.MethodDelete, "/services/"+url.PathEscape(name), nil, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// approved reports whether device may serve the Service.
func (a *api) approved(ctx context.Context, name, device string) (bool, error) {
	var res struct {
		Approved bool `json:"approved"`
	}
	err := a.do(ctx, http.MethodGet, "/services/"+url.PathEscape(name)+"/device/"+url.PathEscape(device)+"/approved", nil, &res)
	return res.Approved, err
}

// autoApprovers reads the policy file's autoApprovers.services: a Service
// name (svc:x) or service tag → the tags, users and groups that approve hosts
// for it (tailscale.com/kb/1552/tailscale-services, "autoApprovers").
func (a *api) autoApprovers(ctx context.Context) (map[string][]string, error) {
	var res struct {
		AutoApprovers struct {
			Services map[string][]string `json:"services"`
		} `json:"autoApprovers"`
	}
	if err := a.do(ctx, http.MethodGet, "/acl", nil, &res); err != nil {
		return nil, err
	}
	return res.AutoApprovers.Services, nil
}
