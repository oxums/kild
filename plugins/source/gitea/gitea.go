// Package gitea is g/gitea: Gitea and Forgejo (Codeberg included) through an
// access token or an OAuth2 application. Its API and webhooks follow
// GitHub's shapes, so parsing mirrors g/github: push, pull_request, delete
// and status webhooks become common events (signed with HMAC-SHA256 in
// X-Gitea-Signature, or X-Forgejo-Signature), branch heads are polled, and
// commit statuses and one edited-in-place PR comment are reported back.
// Gitea has no deployments API, so deployments are reported as commit
// statuses only.
//
// Docs used:
//   - https://docs.gitea.com/usage/webhooks (headers, X-Gitea-Signature)
//   - https://docs.gitea.com/api/1.22/ (repos, branches, compare, statuses, issue comments)
//   - https://docs.gitea.com/development/oauth2-provider (authorize, access_token, rotating refresh tokens)
//   - https://forgejo.org/docs/latest/user/webhooks/ (X-Forgejo-* headers)
package gitea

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

const ID = "g/gitea"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	URL                   string `json:"url"`
	Token                 string `json:"token"`
	CloneToken            string `json:"cloneToken"`
	OAuthClientID         string `json:"oauthClientId"`
	OAuthClientSecret     string `json:"oauthClientSecret"`
	WebhookSecret         string `json:"webhookSecret"`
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
  "title": "Gitea / Forgejo",
  "properties": {
    "url": {"type": "string", "default": "https://gitea.com", "pattern": "^https?://", "title": "Server URL",
      "description": "Your Gitea or Forgejo server (https://git.example.com, https://codeberg.org).", "x-ui": {"group": "Server", "order": 1, "widget": "url"}},
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Access token",
      "description": "Settings → Applications → Generate new token, with read:user and write:repository and write:issue. Leave empty to sign in with OAuth instead.",
      "x-ui": {"group": "Server", "order": 2, "widget": "password"}},
    "cloneToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Read-only token for checkouts",
      "description": "Optional: a second token with only read:repository. Builds, dev boxes and coding sandboxes then check out with it and never see the access token, which can write.",
      "x-ui": {"group": "Server", "order": 3, "widget": "password"}},
    "oauthClientId": {"type": "string", "default": "", "title": "OAuth2 client id",
      "description": "Optional: an OAuth2 application (Settings → Applications) whose redirect URI is <Kild URL>/v1/sources/oauth/callback. Then use \"Sign in\".",
      "x-ui": {"group": "OAuth", "order": 10}},
    "oauthClientSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "OAuth2 client secret",
      "x-ui": {"group": "OAuth", "order": 11, "widget": "password"}},
    "webhookSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Webhook secret",
      "description": "The webhook's secret. Deliveries are verified with HMAC-SHA256; without it they are refused and Kild relies on polling.",
      "x-ui": {"group": "Webhooks", "order": 20, "widget": "password"}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout",
      "x-ui": {"group": "Behaviour", "order": 30, "unit": "s", "advanced": true}},
    "maxChangedFiles": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 100000, "title": "Changed files cap",
      "description": "Longer diffs count as \"everything changed\".", "x-ui": {"group": "Behaviour", "order": 31, "advanced": true}},
    "perPage": {"type": "integer", "default": 50, "minimum": 1, "maximum": 100, "title": "Page size",
      "description": "Gitea caps pages at its MAX_RESPONSE_ITEMS (50 by default).", "x-ui": {"group": "Behaviour", "order": 32, "advanced": true}},
    "maxPages": {"type": "integer", "default": 50, "minimum": 1, "maximum": 1000, "title": "Page limit",
      "x-ui": {"group": "Behaviour", "order": 33, "advanced": true}},
    "maxResponseMegabytes": {"type": "integer", "default": 32, "minimum": 1, "maximum": 1024, "title": "Largest response",
      "x-ui": {"group": "Behaviour", "order": 34, "unit": "MB", "advanced": true}},
    "statusContext": {"type": "string", "default": "kild", "minLength": 1, "maxLength": 100, "title": "Status context prefix",
      "description": "Commit statuses are posted as <prefix>/<environment>; statuses with this prefix never count as CI.", "x-ui": {"group": "Behaviour", "order": 35, "advanced": true}},
    "cloneTokenTTLSeconds": {"type": "integer", "default": 3600, "minimum": 60, "maximum": 86400, "title": "Clone credential lifetime",
      "x-ui": {"group": "Behaviour", "order": 36, "unit": "s", "advanced": true}},
    "refreshMarginSeconds": {"type": "integer", "default": 300, "minimum": 0, "maximum": 3000, "title": "OAuth refresh margin",
      "x-ui": {"group": "OAuth", "order": 12, "unit": "s", "advanced": true}}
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
			ID: ID, Kind: "source", Version: "0.1.0", DisplayName: "Gitea / Forgejo", Icon: "svgl:gitea",
			Description:    "Gitea, Forgejo and Codeberg with an access token or OAuth: webhooks or polling, pull-request previews, commit statuses and PR comments.",
			DocsURL:        "docs/29-p3-sources.md#gitea-and-forgejo",
			Contracts:      map[string][]string{"source": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { return s.configure(raw) },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(sourcev1connect.NewSourceServiceHandler(s, opts...))
			forge.MountOAuth(mux, func() *forge.OAuth { return s.st().oauth }, func(ctx context.Context) (string, error) {
				u, err := s.st().user(ctx)
				return u.Login, err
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
	st.oauth = &forge.OAuth{Name: "Gitea", AuthorizeURL: c.URL + "/login/oauth/authorize", TokenURL: c.URL + "/login/oauth/access_token",
		ClientID: c.OAuthClientID, ClientSecret: c.OAuthClientSecret, StateDir: s.env.StateDir, HC: hc,
		Margin: time.Duration(c.RefreshMarginSeconds) * time.Second}
	st.api = &forge.Client{Name: "Gitea", API: c.URL + "/api/v1", HC: hc, Log: log, MaxBytes: int64(c.MaxResponseMegabytes) << 20,
		PerPage: c.PerPage, MaxPages: c.MaxPages, PageParam: "limit", Now: time.Now,
		TokenHelp: fmt.Sprintf("generate a token at %s/user/settings/applications with read:user, write:repository and write:issue, paste it into the g/gitea instance, or sign in with OAuth again", c.URL)}
	st.api.Auth = func(h http.Header) {
		if c.Token != "" {
			h.Set("Authorization", "token "+c.Token)
			return
		}
		if st.oauth.Enabled() {
			if t, err := st.oauth.Token(context.Background()); err == nil {
				h.Set("Authorization", "Bearer "+t)
			} else {
				log.Warn("no Gitea OAuth token", "err", err)
			}
		}
	}
	s.cur.Store(st)
	return nil
}

func (st *state) secret(ctx context.Context) (string, error) {
	if st.cfg.Token != "" {
		return st.cfg.Token, nil
	}
	if st.oauth.Enabled() {
		return st.oauth.Token(ctx)
	}
	return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
		"the g/gitea instance has no access token and no OAuth sign-in. Fix: generate a token at %s/user/settings/applications and paste it into its config, or set up OAuth and press \"Sign in\"", st.cfg.URL))
}

type gtUser struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	FullName string `json:"full_name"`
}

func (st *state) user(ctx context.Context) (gtUser, error) {
	var u gtUser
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
			return "", fmt.Errorf("neither an access token nor an OAuth application is set. Generate a token at %s/user/settings/applications and paste it into token", c.URL)
		}
		return "Using " + c.URL + ".", nil
	}) {
		return t.Res
	}
	tmp := &source{env: s.env}
	if err := tmp.configure(raw); err != nil {
		t.Step("Configure", func() (string, error) { return "", err })
		return t.Res
	}
	st := tmp.st()
	if !t.Step("Sign in", func() (string, error) {
		u, err := st.user(ctx)
		if err != nil {
			return "", err
		}
		var v struct {
			Version string `json:"version"`
		}
		_, _ = st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: "/version", Out: &v, What: "read the server version"})
		return fmt.Sprintf("Signed in as %s on version %s.", u.Login, v.Version), nil
	}) {
		return t.Res
	}
	t.Step("Webhooks", func() (string, error) {
		if c.WebhookSecret == "" {
			return "No secret: webhook deliveries will be refused and Kild relies on polling. Set the webhook's secret in the repository's Settings → Webhooks and paste it here.", nil
		}
		return "Set: deliveries are verified with HMAC-SHA256.", nil
	})
	if t.Res.Ok {
		t.Res.Message = "Connected."
	}
	return t.Res
}
