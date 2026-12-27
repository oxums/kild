package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

// Helpers for GitHub's App manifest flow
// (https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest):
// the core posts Manifest to NewAppURL from the browser, GitHub redirects back
// with a code, and ConvertManifest turns the code into credentials whose
// Config() is this component's instance config.

// ManifestOptions are the URLs the core serves for the new App.
type ManifestOptions struct {
	Name         string   // App name on GitHub (unique, at most 34 characters)
	HomepageURL  string   // the Kild instance
	WebhookURL   string   // public /webhooks/... URL; empty: no webhooks, polling only
	RedirectURL  string   // where GitHub sends the code after the App is created
	SetupURL     string   // where GitHub sends people after installing the App; optional
	CallbackURLs []string // user sign-in (user-to-server OAuth) callbacks, at most 10 (GitHub's limit); optional
	Public       bool     // installable by other accounts
}

// Permissions the App asks for (docs/07-build-and-source.md).
var manifestPermissions = map[string]string{
	"contents": "write", "metadata": "read", "pull_requests": "write", "statuses": "write", // contents write: coding tasks commit their branch (propose.go); clones still mint read-only tokens
	"deployments": "write", "checks": "write", // write: approval check runs (approvals.go)
	"actions":  "read",
	"packages": "read", // images on ghcr.io, for the day GitHub's registry takes an App's token (rpc.go IssueRegistryCredentials)
	// No email_addresses: it is an account permission, and GitHub refuses a manifest whose default_permissions
	// holds one ("Default permission records resource is not included in the list"). SSO falls back to the
	// public profile email (core/sso/github.go); an admin can add Email addresses in the App's settings.
}

var manifestEvents = []string{"push", "pull_request", "check_suite", "check_run", "status", "workflow_run"}

// Events are the webhook events a new App subscribes to.
func Events() []string { return append([]string{}, manifestEvents...) }

// Manifest builds the App manifest JSON.
func Manifest(o ManifestOptions) ([]byte, error) {
	if strings.TrimSpace(o.Name) == "" {
		return nil, errors.New("the GitHub App needs a name")
	}
	if len([]rune(o.Name)) > 34 {
		return nil, fmt.Errorf("the GitHub App name %q is longer than GitHub's 34 characters; shorten it", o.Name)
	}
	for field, u := range map[string]string{"homepage URL": o.HomepageURL, "redirect URL": o.RedirectURL} {
		if !isHTTPURL(u) {
			return nil, fmt.Errorf("the %s %q must be an absolute http(s) URL; set the instance's public URL in Kild's settings", field, u)
		}
	}
	m := map[string]any{
		"name": o.Name, "url": o.HomepageURL, "redirect_url": o.RedirectURL, "public": o.Public,
		"description":         "Deploys with Kild",
		"default_permissions": manifestPermissions,
	}
	if o.SetupURL != "" {
		m["setup_url"] = o.SetupURL
		m["setup_on_update"] = true
	}
	if len(o.CallbackURLs) > 10 {
		return nil, fmt.Errorf("GitHub takes at most 10 callback URLs, not %d", len(o.CallbackURLs))
	}
	for _, u := range o.CallbackURLs {
		if !isHTTPURL(u) {
			return nil, fmt.Errorf("the callback URL %q must be an absolute http(s) URL", u)
		}
	}
	if len(o.CallbackURLs) > 0 {
		m["callback_urls"] = o.CallbackURLs
	}
	if o.WebhookURL != "" {
		if !isHTTPURL(o.WebhookURL) {
			return nil, fmt.Errorf("the webhook URL %q must be an absolute http(s) URL", o.WebhookURL)
		}
		// Events can only be subscribed with an active webhook; without one Kild polls.
		m["hook_attributes"] = map[string]any{"url": o.WebhookURL, "active": true}
		m["default_events"] = manifestEvents
	}
	return json.Marshal(m)
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// NewAppURL is where the browser posts the manifest: the personal account's
// page, or an organization's when org is set.
func NewAppURL(webURL, org, state string) string {
	base := strings.TrimRight(webURL, "/")
	if org != "" {
		base += "/organizations/" + url.PathEscape(org)
	}
	return base + "/settings/apps/new?state=" + url.QueryEscape(state)
}

// AppCredentials is what GitHub returns for a converted manifest.
type AppCredentials struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	Name          string `json:"name"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	WebhookSecret string `json:"webhook_secret"`
	PEM           string `json:"pem"`
	HTMLURL       string `json:"html_url"`
	Owner         string `json:"-"` // owner.login
	APIURL        string `json:"-"` // the API the App was converted on
}

// ConvertManifest exchanges the code GitHub redirected with for the App's
// credentials. Codes expire after an hour and work once. client nil uses
// http.DefaultClient; bound it with ctx.
func ConvertManifest(ctx context.Context, client *http.Client, apiURL, code string) (*AppCredentials, error) {
	if client == nil {
		client = http.DefaultClient
	}
	apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if code == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("GitHub returned no code; start the GitHub App setup again"))
	}
	r := call{method: http.MethodPost, path: "/app-manifests/" + url.PathEscape(code) + "/conversions", what: "finish creating the GitHub App"}
	hr, err := http.NewRequestWithContext(ctx, r.method, apiURL+r.path, nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad API URL %q: %w", apiURL, err))
	}
	setHeaders(hr.Header, "")
	res, err := client.Do(hr)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach %s to finish creating the GitHub App (%v). Check this machine's internet access and retry", apiURL, err))
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("reading GitHub's answer failed: %w; retry", err))
	}
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnprocessableEntity {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"GitHub no longer accepts this setup code (%d). Why: codes work once and expire after an hour. Fix: start the GitHub App setup again; if the App was created anyway, delete it under Settings → Developer settings → GitHub Apps first",
			res.StatusCode))
	}
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		return nil, apiError(r, res.StatusCode, res.Header, data, Config{WebURL: webFromAPI(apiURL)}, time.Now())
	}
	var c struct {
		AppCredentials
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("GitHub's answer for the new App is not readable JSON: %w", err))
	}
	out := c.AppCredentials
	out.Owner, out.APIURL = c.Owner.Login, apiURL
	return &out, nil
}

// webFromAPI guesses the web URL: api.github.com → github.com, HOST/api/v3 → HOST.
func webFromAPI(api string) string {
	u, err := url.Parse(api)
	if err != nil || u.Host == "" {
		return "https://github.com"
	}
	if u.Host == "api.github.com" {
		return "https://github.com"
	}
	if strings.HasPrefix(u.Host, "api.") && strings.HasSuffix(u.Host, ".ghe.com") { // GitHub Enterprise Cloud with data residency
		return u.Scheme + "://" + strings.TrimPrefix(u.Host, "api.")
	}
	return u.Scheme + "://" + u.Host
}

// Config is the g/github instance config for these credentials.
func (c *AppCredentials) Config() json.RawMessage {
	api := c.APIURL
	if api == "" {
		api = "https://api.github.com"
	}
	web := webFromAPI(api)
	if u, err := url.Parse(c.HTMLURL); err == nil && u.Host != "" {
		web = u.Scheme + "://" + u.Host
	}
	b, _ := json.Marshal(map[string]string{
		"apiUrl": api, "webUrl": web, "appId": strconv.FormatInt(c.ID, 10), "appSlug": c.Slug, "clientId": c.ClientID,
		"clientSecret": c.ClientSecret, "privateKey": c.PEM, "webhookSecret": c.WebhookSecret,
	})
	return b
}
