// Package github is g/github: the GitHub source provider. One GitHub App per
// instance (created with GitHub's manifest flow, see Manifest and
// ConvertManifest, or by hand for GitHub Enterprise Server). It turns GitHub
// webhooks into common events, polls branch heads with conditional requests,
// lists changed files, issues single-repository read-only clone tokens, reads
// check runs and commit statuses, and reports commit statuses, deployments and
// one edited-in-place PR comment back to GitHub.
//
// GitHub docs used:
//   - https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-json-web-token-jwt-for-a-github-app
//   - https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app
//   - https://docs.github.com/en/rest/apps/apps (installations, access tokens, manifest conversions)
//   - https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest
//   - https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries
//   - https://docs.github.com/en/webhooks/webhook-events-and-payloads
//   - https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
//   - https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api (conditional requests)
//   - https://docs.github.com/en/rest/using-the-rest-api/using-pagination-in-the-rest-api
//   - https://docs.github.com/en/rest/commits/commits#compare-two-commits
//   - https://docs.github.com/en/rest/checks/runs, https://docs.github.com/en/rest/commits/statuses
//   - https://docs.github.com/en/rest/deployments/deployments, https://docs.github.com/en/rest/deployments/statuses
//   - https://docs.github.com/en/rest/issues/comments, https://docs.github.com/en/rest/git/refs
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

const ID = "g/github"

func init() { sdk.Register(ID, New) }

// Config is the instance config. Zero values never reach the code: decode
// starts from the schema defaults.
type Config struct {
	APIURL                    string `json:"apiUrl"`
	WebURL                    string `json:"webUrl"`
	AppID                     string `json:"appId"`
	AppSlug                   string `json:"appSlug"`
	ClientID                  string `json:"clientId"`
	ClientSecret              string `json:"clientSecret"`
	PrivateKey                string `json:"privateKey"`
	WebhookSecret             string `json:"webhookSecret"`
	RequestTimeoutSeconds     int    `json:"requestTimeoutSeconds"`
	MaxChangedFiles           int    `json:"maxChangedFiles"`
	TokenRefreshMarginSeconds int    `json:"tokenRefreshMarginSeconds"`
	PerPage                   int    `json:"perPage"`
	MaxPages                  int    `json:"maxPages"`
	MaxResponseMegabytes      int    `json:"maxResponseMegabytes"`
	StatusContext             string `json:"statusContext"`
	ActionsAppSlug            string `json:"actionsAppSlug"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "GitHub",
  "properties": {
    "apiUrl": {"type": "string", "default": "https://api.github.com", "pattern": "^https?://", "title": "API URL",
      "description": "GitHub Enterprise Server: https://HOST/api/v3", "x-ui": {"group": "GitHub", "order": 1, "widget": "url"}},
    "webUrl": {"type": "string", "default": "https://github.com", "pattern": "^https?://", "title": "Web URL",
      "description": "Where people open GitHub in a browser. GitHub Enterprise Server: https://HOST", "x-ui": {"group": "GitHub", "order": 2, "widget": "url"}},
    "appId": {"type": "string", "default": "", "pattern": "^[0-9]*$", "title": "App ID",
      "description": "On the App's settings page, under About.", "x-ui": {"group": "GitHub App", "order": 10}},
    "appSlug": {"type": "string", "default": "", "pattern": "^[A-Za-z0-9._-]*$", "title": "App slug",
      "description": "The App's URL name (github.com/apps/<slug>). Used for install links and to find Kild's own PR comment.", "x-ui": {"group": "GitHub App", "order": 11}},
    "clientId": {"type": "string", "default": "", "title": "Client ID",
      "description": "Preferred over the App ID to sign App tokens; also used for Sign in with GitHub.", "x-ui": {"group": "GitHub App", "order": 12}},
    "clientSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Client secret",
      "x-ui": {"group": "GitHub App", "order": 13, "widget": "password"}},
    "privateKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Private key",
      "description": "The whole .pem file GitHub generated, including the BEGIN and END lines.", "x-ui": {"group": "GitHub App", "order": 14, "widget": "textarea"}},
    "webhookSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Webhook secret",
      "description": "The same secret as in the App's webhook settings. Without it webhooks are refused (polling still works).", "x-ui": {"group": "GitHub App", "order": 15, "widget": "password"}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout",
      "x-ui": {"group": "Behaviour", "order": 20, "unit": "s", "advanced": true}},
    "maxChangedFiles": {"type": "integer", "default": 300, "minimum": 1, "maximum": 100000, "title": "Changed files cap",
      "description": "Longer diffs count as \"everything changed\". GitHub itself lists at most 300 files.", "x-ui": {"group": "Behaviour", "order": 21, "advanced": true}},
    "tokenRefreshMarginSeconds": {"type": "integer", "default": 300, "minimum": 0, "maximum": 3000, "title": "Token refresh margin",
      "description": "Installation tokens are renewed this long before they expire.", "x-ui": {"group": "Behaviour", "order": 22, "unit": "s", "advanced": true}},
    "perPage": {"type": "integer", "default": 100, "minimum": 1, "maximum": 100, "title": "Page size",
      "x-ui": {"group": "Behaviour", "order": 23, "advanced": true}},
    "maxPages": {"type": "integer", "default": 50, "minimum": 1, "maximum": 1000, "title": "Page limit",
      "description": "Most pages read from one list (repositories, check runs, comments).", "x-ui": {"group": "Behaviour", "order": 24, "advanced": true}},
    "maxResponseMegabytes": {"type": "integer", "default": 32, "minimum": 1, "maximum": 1024, "title": "Largest response",
      "x-ui": {"group": "Behaviour", "order": 25, "unit": "MB", "advanced": true}},
    "statusContext": {"type": "string", "default": "kild", "minLength": 1, "maxLength": 100, "title": "Status context prefix",
      "description": "Commit statuses are posted as <prefix>/<environment>; statuses with this prefix never count as CI.", "x-ui": {"group": "Behaviour", "order": 26, "advanced": true}},
    "actionsAppSlug": {"type": "string", "default": "github-actions", "minLength": 1, "title": "Actions app slug",
      "description": "Which check runs \"GitHub Actions only\" keeps.", "x-ui": {"group": "Behaviour", "order": 27, "advanced": true}}
  }
}`)

// decode reads a config over the schema defaults.
func decode(raw json.RawMessage) (Config, error) {
	var c Config
	sch, err := schema.Compile(instanceSchema)
	if err != nil {
		return c, err
	}
	def, _ := json.Marshal(sch.Defaults())
	if err := json.Unmarshal(def, &c); err != nil {
		return c, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return c, fmt.Errorf("decode config: %w", err)
		}
	}
	c.APIURL = strings.TrimRight(strings.TrimSpace(c.APIURL), "/")
	c.WebURL = strings.TrimRight(strings.TrimSpace(c.WebURL), "/")
	c.AppID, c.ClientID, c.AppSlug = strings.TrimSpace(c.AppID), strings.TrimSpace(c.ClientID), strings.TrimSpace(c.AppSlug)
	return c, nil
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	s, err := newSource(env)
	if err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "source", Version: "0.1.0", DisplayName: "GitHub", Icon: "github",
			Description:    "GitHub and GitHub Enterprise Server through a GitHub App: webhooks or polling, wait for CI, statuses, deployments and PR comments.",
			Contracts:      map[string][]string{"source": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { return s.configure(raw) },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(sourcev1connect.NewSourceServiceHandler(s, opts...))
			s.mountHTTP(mux) // http.go: App status, repository picker, user sign-in
		},
		Validate: func(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
			if binding {
				return nil
			}
			return validateConfig(raw)
		},
		Test: s.test,
	}, nil
}

type source struct {
	sourcev1connect.UnimplementedSourceServiceHandler
	env   *sdk.Env
	cur   atomic.Pointer[state]
	locks sync.Map // report key → *sync.Mutex, so concurrent reports do not create duplicates
}

func newSource(env *sdk.Env) (*source, error) {
	s := &source{env: env}
	if err := s.configure(nil); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *source) configure(raw json.RawMessage) error {
	c, err := decode(raw)
	if err != nil {
		return err
	}
	st, err := newState(c, s.env.Logger)
	if err != nil {
		return err
	}
	s.cur.Store(st)
	return nil
}

func (s *source) st() *state { return s.cur.Load() }

func (s *source) lock(key string) func() {
	m, _ := s.locks.LoadOrStore(key, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func validateConfig(raw json.RawMessage) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	c, err := decode(raw)
	if err != nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Message: err.Error(), Code: "type"})
		return d
	}
	if c.PrivateKey != "" {
		if _, err := parseKey(c.PrivateKey); err != nil {
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/privateKey", Code: "format", Message: keyHelp(err, c)})
		}
		if c.AppID == "" && c.ClientID == "" {
			d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/appId", Code: "missing",
				Message: "A private key without an App ID or client ID cannot sign in. Copy the App ID from " + appSettings(c) + "."})
		}
	}
	return d
}

func keyHelp(err error, c Config) string {
	return fmt.Sprintf("The private key cannot be read (%v). Paste the whole .pem file GitHub downloaded, including the -----BEGIN and -----END lines. "+
		"Generate a new one at %s under \"Private keys\".", err, appSettings(c))
}

// test backs "Test connection": sign a JWT, read the App, list installations.
func (s *source) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	res := &componentv1.TestConfigResponse{Ok: true}
	step := func(name string, run func() (string, error)) bool {
		start := time.Now()
		msg, err := run()
		ts := &componentv1.TestStep{Name: name, Ok: err == nil, Message: msg, DurationMs: time.Since(start).Milliseconds()}
		if err != nil {
			ts.Message = connectMessage(err)
			res.Ok, res.Message = false, name+": "+ts.Message
		}
		res.Steps = append(res.Steps, ts)
		return err == nil
	}
	c, err := decode(raw)
	var st *state
	if !step("Read the App credentials", func() (string, error) {
		if err != nil {
			return "", err
		}
		if c.AppID == "" && c.ClientID == "" {
			return "", fmt.Errorf("neither appId nor clientId is set. Copy the App ID (or client ID) from %s, or create the App with the one-click setup", appSettings(c))
		}
		if c.PrivateKey == "" {
			return "", fmt.Errorf("privateKey is empty. Generate a private key at %s under \"Private keys\" and paste the .pem file", appSettings(c))
		}
		if st, err = newState(c, s.env.Logger); err != nil {
			return "", err
		}
		return "The private key is a valid RSA key.", nil
	}) {
		return res
	}
	if !step("Sign in as the GitHub App", func() (string, error) {
		app, err := st.app(ctx)
		if err != nil {
			return "", err
		}
		msg := fmt.Sprintf("Signed in as %q (%s).", app.Name, app.HTMLURL)
		if c.AppSlug != "" && !strings.EqualFold(c.AppSlug, app.Slug) {
			msg += fmt.Sprintf(" Warning: appSlug is %q but the App's slug is %q; set appSlug to %q so install links and PR comments work.", c.AppSlug, app.Slug, app.Slug)
		}
		return msg, nil
	}) {
		return res
	}
	step("List installations", func() (string, error) {
		insts, err := st.installations(ctx)
		if err != nil {
			return "", err
		}
		if len(insts) == 0 {
			return "", fmt.Errorf("the App is not installed on any account, so Kild cannot see a repository. Install it at %s", installURL(c))
		}
		names := make([]string, 0, len(insts))
		for _, in := range insts {
			n := in.Account.Login
			if in.SuspendedAt != nil {
				n += " (suspended)"
			}
			names = append(names, n)
		}
		return fmt.Sprintf("Installed on %d account(s): %s.", len(insts), strings.Join(names, ", ")), nil
	})
	if res.Ok {
		step("Webhook secret", func() (string, error) {
			if c.WebhookSecret == "" {
				return "Not set: webhook deliveries will be refused and Kild relies on polling. Set the App's webhook secret at " + appSettings(c) + " and paste it here.", nil
			}
			return "Set: deliveries are verified with HMAC-SHA256.", nil
		})
		res.Message = "Connected to GitHub."
	}
	return res
}

// connectMessage is an error's text without connect's "code: " prefix.
func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
