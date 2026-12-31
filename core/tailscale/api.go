package tailscale

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Credentials are an exposure's (n/ts) for the Tailscale API, as its config has them.
type Credentials struct {
	APIKey            string `json:"apiKey"`
	OAuthClientID     string `json:"oauthClientId"`
	OAuthClientSecret string `json:"oauthClientSecret"`
	Tailnet           string `json:"tailnet"`
	APIBase           string `json:"apiBase"`
	APISeconds        int    `json:"apiTimeoutSeconds"`
}

// Set reports whether there are any.
func (c *Credentials) Set() bool {
	return c.APIKey != "" || c.OAuthClientID != "" && c.OAuthClientSecret != ""
}

// API is the client for them, nil without any. help says which credentials to make, for
// every error about them.
func (c *Credentials) API(help string) *API {
	if !c.Set() {
		return nil
	}
	a := &API{Base: strings.TrimSuffix(cmp.Or(strings.TrimSpace(c.APIBase), DefaultAPIBase), "/"), Tailnet: cmp.Or(c.Tailnet, "-"), Help: help,
		HTTP: &http.Client{Timeout: time.Duration(cmp.Or(c.APISeconds, 15)) * time.Second}}
	if c.OAuthClientID != "" { // preferred: an OAuth client doesn't expire
		a.ID, a.Secret = c.OAuthClientID, c.OAuthClientSecret
	} else {
		a.Key = c.APIKey
	}
	return a
}

// DefaultAPIBase is Tailscale's own.
const DefaultAPIBase = "https://api.tailscale.com"

// API is a client of the Tailscale API
// (https://api.tailscale.com/api/v2?outputOpenapiSchema=true).
//
// Auth: an API access token (tskey-api-…) as a Bearer token, or an OAuth
// client exchanged at /api/v2/oauth/token with the client credentials grant
// for a one-hour token (tailscale.com/kb/1215/oauth-clients). No secret ever
// reaches an error or a log: every message passes through redact.
type API struct {
	Base, Tailnet   string
	Key, ID, Secret string
	Help            string
	HTTP            *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// ErrNotFound is an API 404.
var ErrNotFound = errors.New("not found")

func (a *API) redact(s string) string {
	for _, v := range []string{a.Key, a.Secret, a.token} {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

// auth is the Authorization header: the API key, or an OAuth token fetched
// (and cached until a minute before it expires) with the client's secret.
func (a *API) auth(ctx context.Context) (string, error) {
	if a.ID == "" {
		return "Bearer " + a.Key, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Now().Before(a.expires) {
		return "Bearer " + a.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {a.ID}, "client_secret": {a.Secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Base+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := a.HTTP.Do(req)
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
		return "", &Problem{Code: "credentials", What: "Tailscale refused Kild's OAuth client",
			Why: fmt.Sprintf("the token exchange answered HTTP %d (%s): the client ID or secret is wrong, or the client was deleted", res.StatusCode, a.redact(apiMessage(data))),
			Fix: a.Help}
	}
	a.token = tok.AccessToken
	a.expires = time.Now().Add(time.Duration(max(120, tok.ExpiresIn)-60) * time.Second)
	return "Bearer " + a.token, nil
}

func (a *API) unreachable(err error) error {
	return &Problem{Code: "unreachable", What: "Kild could not reach the Tailscale API at " + a.Base,
		Why: a.redact(err.Error()), Fix: "Check this host's internet access and DNS, or the \"Tailscale API address\" setting", Command: "curl -sI " + a.Base}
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

// Do calls path below the tailnet, with body and into out as JSON.
func (a *API) Do(ctx context.Context, method, path string, body, out any) error {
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
	path = "/tailnet/" + url.PathEscape(a.Tailnet) + path
	req, err := http.NewRequestWithContext(ctx, method, a.Base+"/api/v2"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json") // the policy file as JSON, not HuJSON
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.HTTP.Do(req)
	if err != nil {
		return a.unreachable(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	switch {
	case res.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		a.mu.Lock()
		a.token = "" // fetch a fresh one next time
		a.mu.Unlock()
		return &Problem{Code: "credentials", What: "the Tailscale API refused " + method + " " + path,
			Why: fmt.Sprintf("HTTP %d (%s): the API access token expired (they last 1 to 90 days) or the credentials lack a scope", res.StatusCode, a.redact(apiMessage(data))),
			Fix: a.Help}
	case res.StatusCode >= 300:
		return &Problem{Code: "api", What: "the Tailscale API refused " + method + " " + path,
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

// AuthKey signs one machine in to the tailnet. Key is a secret: it is in nothing but the
// command it was made for.
type AuthKey struct {
	ID      string
	Key     string
	Expires time.Time
}

// authKey is what such a key looks like. It ends up in a command for a root shell, so
// nothing else is taken from an answer.
var authKey = regexp.MustCompile(`^tskey-auth-[A-Za-z0-9-]{8,200}$`)

// NewKey makes a key that signs in one machine, once, within life: approved already and
// with these tags, so the machine belongs to the tailnet and not to a person, and its
// sign-in never ends (tailscale.com/docs/features/access-control/auth-keys). note is
// what the admin console shows beside it: letters, digits, hyphens and spaces, 50 at most.
func (a *API) NewKey(ctx context.Context, tags []string, life time.Duration, note string) (*AuthKey, error) {
	type create struct {
		Reusable      bool     `json:"reusable"`
		Ephemeral     bool     `json:"ephemeral"`
		Preauthorized bool     `json:"preauthorized"`
		Tags          []string `json:"tags"`
	}
	var in struct {
		Capabilities struct {
			Devices struct {
				Create create `json:"create"`
			} `json:"devices"`
		} `json:"capabilities"`
		ExpirySeconds int    `json:"expirySeconds"`
		Description   string `json:"description"`
	}
	in.Capabilities.Devices.Create = create{Preauthorized: true, Tags: tags}
	in.ExpirySeconds, in.Description = int(life/time.Second), note
	if in.ExpirySeconds < 1 || len(tags) == 0 {
		return nil, errors.New("a key needs a tag and a time") // without a time Tailscale gives it 90 days
	}
	var out struct {
		ID           string    `json:"id"`
		Key          string    `json:"key"`
		Created      time.Time `json:"created"`
		Expires      time.Time `json:"expires"`
		Capabilities struct {
			Devices struct {
				Create create `json:"create"`
			} `json:"devices"`
		} `json:"capabilities"`
	}
	asked := time.Now()
	var raw json.RawMessage
	if err := a.Do(ctx, http.MethodPost, "/keys", in, &raw); err != nil {
		return nil, err
	}
	unread := json.Unmarshal(raw, &out)
	if unread != nil { // what it made ends all the same
		var only struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &only)
		out.ID = only.ID
	}
	if out.Created.IsZero() { // their clock, where it says so: this machine's may be off
		out.Created = asked
	}
	why, got := "", out.Capabilities.Devices.Create
	slices.Sort(got.Tags)
	switch {
	case unread != nil:
		why = "its answer cannot be read"
	case out.ID == "": // it could not be revoked with its command
		why = "its answer does not name it"
	case !slices.Equal(got.Tags, slices.Sorted(slices.Values(tags))):
		why = "it is for other tags"
	case !authKey.MatchString(out.Key):
		why = "its answer holds no key"
	case out.Expires.IsZero() || out.Expires.Sub(out.Created) > life+time.Minute:
		why = "it works longer than was asked for"
	case got.Reusable:
		why = "it works more than once"
	}
	if why == "" {
		return &AuthKey{ID: out.ID, Key: out.Key, Expires: out.Expires}, nil
	}
	p := &Problem{Code: "key", What: "Tailscale made another key than Kild asked for", Why: why, Fix: "Nobody was given it, and Kild revoked it"}
	if err := a.RevokeKey(context.WithoutCancel(ctx), out.ID); err != nil {
		p.Fix = "Nobody was given it. Revoke it in the Tailscale admin console: https://login.tailscale.com/admin/settings/keys"
	}
	return nil, p
}

// RevokeKey ends a key. A machine that signed in with it stays signed in.
func (a *API) RevokeKey(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("no key named")
	}
	err := a.Do(ctx, http.MethodDelete, "/keys/"+url.PathEscape(id), nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
