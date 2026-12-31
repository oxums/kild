// Package gitlab is g/gitlab: GitLab.com and self-managed GitLab through an
// access token (personal, group or project, scope api) or an OAuth
// application. It turns GitLab webhooks (push, tag push, merge request,
// pipeline) into common events, polls branch heads, lists changed files,
// reads pipelines and commit statuses, and reports commit statuses,
// deployments and one edited-in-place merge-request note back to GitLab.
//
// GitLab docs used:
//   - https://docs.gitlab.com/user/project/integrations/webhooks/ (X-Gitlab-Token, signing tokens, auto-disable)
//   - https://docs.gitlab.com/user/project/integrations/webhook_events/
//   - https://docs.gitlab.com/api/commits/ (statuses, POST /statuses/:sha)
//   - https://docs.gitlab.com/api/repositories/ (compare), https://docs.gitlab.com/api/branches/
//   - https://docs.gitlab.com/api/deployments/, https://docs.gitlab.com/api/notes/
//   - https://docs.gitlab.com/api/oauth2/ (authorization code flow, rotating refresh tokens)
//   - https://docs.gitlab.com/user/profile/personal_access_tokens/
package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "g/gitlab"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	URL                   string `json:"url"`
	Token                 string `json:"token"`
	CloneToken            string `json:"cloneToken"`
	OAuthClientID         string `json:"oauthClientId"`
	OAuthClientSecret     string `json:"oauthClientSecret"`
	WebhookSecret         string `json:"webhookSecret"`
	SigningToken          string `json:"signingToken"`
	RequestTimeoutSeconds int    `json:"requestTimeoutSeconds"`
	MaxChangedFiles       int    `json:"maxChangedFiles"`
	PerPage               int    `json:"perPage"`
	MaxPages              int    `json:"maxPages"`
	MaxResponseMegabytes  int    `json:"maxResponseMegabytes"`
	StatusContext         string `json:"statusContext"`
	CloneTokenTTLSeconds  int    `json:"cloneTokenTTLSeconds"`
	RefreshMarginSeconds  int    `json:"refreshMarginSeconds"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "GitLab",
  "properties": {
    "url": {"type": "string", "default": "https://gitlab.com", "pattern": "^https?://", "title": "GitLab URL",
      "description": "gitlab.com, or your self-managed GitLab (https://gitlab.example.com).", "x-ui": {"group": "GitLab", "order": 1, "widget": "url"}},
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Access token",
      "description": "A personal, group or project access token with the api scope (User settings → Access tokens). Leave empty to sign in with OAuth instead.",
      "x-ui": {"group": "GitLab", "order": 2, "widget": "password"}},
    "cloneToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Read-only token for checkouts",
      "description": "Optional: a second token with only read_repository scope. Builds, dev boxes and coding sandboxes then check out with it and never see the access token, which can write.",
      "x-ui": {"group": "GitLab", "order": 3, "widget": "password"}},
    "oauthClientId": {"type": "string", "default": "", "title": "OAuth application id",
      "description": "Optional: an application (User settings → Applications, scope api) whose redirect URI is <Kild URL>/v1/sources/oauth/callback. Then use \"Sign in with GitLab\".",
      "x-ui": {"group": "OAuth", "order": 10}},
    "oauthClientSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "OAuth application secret",
      "x-ui": {"group": "OAuth", "order": 11, "widget": "password"}},
    "webhookSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Webhook secret token",
      "description": "The webhook's \"Secret token\" (sent as X-Gitlab-Token). Without it or a signing token, webhooks are refused; polling still works.",
      "x-ui": {"group": "Webhooks", "order": 20, "widget": "password"}},
    "signingToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Webhook signing token",
      "description": "Optional: the webhook's signing token (whsec_…). Deliveries are then checked with HMAC-SHA256 (webhook-signature).",
      "x-ui": {"group": "Webhooks", "order": 21, "widget": "password"}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout",
      "x-ui": {"group": "Behaviour", "order": 30, "unit": "s", "advanced": true}},
    "maxChangedFiles": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 100000, "title": "Changed files cap",
      "description": "Longer diffs count as \"everything changed\".", "x-ui": {"group": "Behaviour", "order": 31, "advanced": true}},
    "perPage": {"type": "integer", "default": 100, "minimum": 1, "maximum": 100, "title": "Page size",
      "x-ui": {"group": "Behaviour", "order": 32, "advanced": true}},
    "maxPages": {"type": "integer", "default": 50, "minimum": 1, "maximum": 1000, "title": "Page limit",
      "x-ui": {"group": "Behaviour", "order": 33, "advanced": true}},
    "maxResponseMegabytes": {"type": "integer", "default": 32, "minimum": 1, "maximum": 1024, "title": "Largest response",
      "x-ui": {"group": "Behaviour", "order": 34, "unit": "MB", "advanced": true}},
    "statusContext": {"type": "string", "default": "kild", "minLength": 1, "maxLength": 100, "title": "Status name prefix",
      "description": "Commit statuses are posted as <prefix>/<environment>; statuses with this prefix never count as CI.", "x-ui": {"group": "Behaviour", "order": 35, "advanced": true}},
    "cloneTokenTTLSeconds": {"type": "integer", "default": 3600, "minimum": 60, "maximum": 86400, "title": "Clone credential lifetime",
      "description": "How long a build may use the clone credentials it was given.", "x-ui": {"group": "Behaviour", "order": 36, "unit": "s", "advanced": true}},
    "refreshMarginSeconds": {"type": "integer", "default": 300, "minimum": 0, "maximum": 3000, "title": "OAuth refresh margin",
      "description": "OAuth tokens (2 hours on GitLab) are renewed this long before they expire.", "x-ui": {"group": "OAuth", "order": 12, "unit": "s", "advanced": true}}
  }
}`)

func decode(raw json.RawMessage) (Config, error) {
	c, err := forge.Decode[Config](instanceSchema, raw)
	c.URL = strings.TrimRight(strings.TrimSpace(c.URL), "/")
	c.Token, c.CloneToken = strings.TrimSpace(c.Token), strings.TrimSpace(c.CloneToken)
	return c, err
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	s := &source{env: env}
	if err := s.configure(nil); err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "source", Version: "0.1.0", DisplayName: "GitLab", Icon: "svgl:gitlab",
			Description:    "GitLab.com and self-managed GitLab with an access token or OAuth: webhooks or polling, merge-request previews, pipelines, commit statuses and deployments.",
			DocsURL:        "docs/29-p3-sources.md#gitlab",
			Contracts:      map[string][]string{"source": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { return s.configure(raw) },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(sourcev1connect.NewSourceServiceHandler(s, opts...))
			forge.MountOAuth(mux, func() *forge.OAuth { return s.st().oauth }, func(ctx context.Context) (string, error) {
				u, err := s.st().user(ctx)
				return u.Username, err
			})
		},
		Validate: func(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
			if binding {
				return nil
			}
			d := &componentv1.Diagnostics{}
			if _, err := decode(raw); err != nil {
				d.Errors = append(d.Errors, &componentv1.FieldError{Message: err.Error(), Code: "type"})
			}
			return d
		},
		Test: s.test,
	}, nil
}

type source struct {
	sourcev1connect.UnimplementedSourceServiceHandler
	env *sdk.Env
	cur atomic.Pointer[state]
}

type state struct {
	cfg   Config
	api   *forge.Client
	oauth *forge.OAuth
	log   *slog.Logger
	host  string
}

func (s *source) st() *state { return s.cur.Load() }

func (s *source) configure(raw json.RawMessage) error {
	c, err := decode(raw)
	if err != nil {
		return err
	}
	log := s.env.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	hc := forge.NewHTTP(time.Duration(c.RequestTimeoutSeconds) * time.Second)
	st := &state{cfg: c, log: log, host: forge.HostOf(c.URL)}
	st.oauth = &forge.OAuth{Name: "GitLab", AuthorizeURL: c.URL + "/oauth/authorize", TokenURL: c.URL + "/oauth/token",
		ClientID: c.OAuthClientID, ClientSecret: c.OAuthClientSecret, Scopes: "api", StateDir: s.env.StateDir, HC: hc,
		Margin: time.Duration(c.RefreshMarginSeconds) * time.Second}
	st.api = &forge.Client{Name: "GitLab", API: c.URL + "/api/v4", HC: hc, Log: log, MaxBytes: int64(c.MaxResponseMegabytes) << 20,
		PerPage: c.PerPage, MaxPages: c.MaxPages, PageParam: "per_page", Now: time.Now,
		TokenHelp: fmt.Sprintf("make a token with the api scope at %s/-/user_settings/personal_access_tokens (or a group/project access token) and paste it into the g/gitlab instance, or sign in with OAuth again", c.URL)}
	st.api.Auth = func(h http.Header) {
		if c.Token != "" {
			h.Set("PRIVATE-TOKEN", c.Token)
			return
		}
		if st.oauth.Enabled() {
			if t, err := st.oauth.Token(context.Background()); err == nil {
				h.Set("Authorization", "Bearer "+t)
			} else {
				log.Warn("no GitLab OAuth token", "err", err)
			}
		}
	}
	s.cur.Store(st)
	return nil
}

// secret is the token clones use: the access token or the current OAuth token.
func (st *state) secret(ctx context.Context) (string, error) {
	if st.cfg.Token != "" {
		return st.cfg.Token, nil
	}
	if st.oauth.Enabled() {
		return st.oauth.Token(ctx)
	}
	return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
		"the g/gitlab instance has no access token and no OAuth sign-in. Fix: paste a token with the api scope (%s/-/user_settings/personal_access_tokens) into its config, or set up OAuth and press \"Sign in with GitLab\"", st.cfg.URL))
}

type glUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

func (st *state) user(ctx context.Context) (glUser, error) {
	var u glUser
	_, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: "/user", Out: &u, What: "read the token's user"})
	return u, err
}

func (s *source) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	t := forge.NewTester()
	c, err := decode(raw)
	if !t.Step("Read the settings", func() (string, error) {
		if err != nil {
			return "", err
		}
		if c.Token == "" && (c.OAuthClientID == "" || c.OAuthClientSecret == "") {
			return "", fmt.Errorf("neither an access token nor an OAuth application is set. Make a token with the api scope at %s/-/user_settings/personal_access_tokens and paste it into token", c.URL)
		}
		return "Using " + map[bool]string{true: "the access token", false: "the OAuth application"}[c.Token != ""] + " on " + c.URL + ".", nil
	}) {
		return t.Res
	}
	tmp := &source{env: s.env}
	if err := tmp.configure(raw); err != nil {
		t.Step("Configure", func() (string, error) { return "", err })
		return t.Res
	}
	st := tmp.st()
	if !t.Step("Sign in to GitLab", func() (string, error) {
		u, err := st.user(ctx)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Signed in as %s (@%s).", u.Name, u.Username), nil
	}) {
		return t.Res
	}
	t.Step("Webhooks", func() (string, error) {
		if c.WebhookSecret == "" && c.SigningToken == "" {
			return "No secret token: webhook deliveries will be refused and Kild relies on polling. Set the webhook's secret token in GitLab (Settings → Webhooks) and paste it here.", nil
		}
		return "Set: deliveries are verified.", nil
	})
	if t.Res.Ok {
		t.Res.Message = "Connected to GitLab."
	}
	return t.Res
}
