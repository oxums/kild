package api

// The addresses forges are given for this server (D141): where GitHub sends
// people back after creating, installing or signing in with the GitHub App,
// and where GitHub, GitLab and Gitea deliver webhooks. Each can be its own
// public name (a tunnel, D138), set as build.callback_url and
// build.webhook_url, or per GitHub App creation.
//
// GitHub's API changes only an App's webhook URL (PATCH /app/hook/config with
// the App JWT); its homepage, callback, setup and redirect URLs are edited on
// the App's settings page, so "Update URLs" sets the first and lists the rest.
//
// Sources: GitHub, "Registering a GitHub App from a manifest" (callback_urls,
// at most 10; hook_attributes); GitHub REST, "Update a webhook configuration
// for an app" and "Get the authenticated app" (external_url, events);
// Coolify's GitHub App flow (a webhook endpoint picked from the instance's
// addresses, or a custom one "such as a domain exposed through a tunnel").

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/plugins/source/github"
)

const evGitHubHook = "sources.github.hook"

var (
	setCallbackURL = config.NewString("build.callback_url", "", config.CheckedBy(checkForgeAddress),
		config.Desc("Callback address for forges", "The address GitHub sends people back to after creating, installing or signing in with the GitHub App "+
			"(its redirect, setup and callback URLs), and GitLab and Gitea after an OAuth sign-in, e.g. https://kild.example.com. "+
			"Empty: follows the address Kild is known at: build.public_url, else the name Kild is served at through a tunnel, else server.public_url, else the address the browser used. It only has to work from the admin's browser, so a local address is fine."))
	setWebhookURL = config.NewString("build.webhook_url", "", config.CheckedBy(checkForgeAddress),
		config.Desc("Webhook address for forges", "The address GitHub, GitLab and Gitea deliver webhooks to, when it differs from the callback address "+
			"(for example a tunnel name that only webhooks use), e.g. https://hooks.example.com. Empty: follows the address Kild is known at: build.public_url, else a tunnel name the internet reaches, else server.public_url, else the address the browser used. "+
			"It must be reachable from the internet; a local address means webhooks can't arrive and Kild polls for pushes instead."))
)

// checkForgeAddress accepts "" or an absolute https address; http only for a local test address.
func checkForgeAddress(s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%q is not an absolute address. Write it as https://kild.example.com (the scheme and name; a path only when Kild is served under one)", s)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q has a user name, query or fragment, which forges refuse or drop in callback and webhook URLs. Give only https://<name>[:port][/path]", s)
	}
	if u.Scheme == "http" && isPublicURL(s) {
		return fmt.Errorf("%q uses http, so the setup code, sign-in codes and webhook deliveries would cross the network unencrypted. Use https://%s%s; http works only for a local test address such as http://localhost:8080",
			s, u.Host, u.Path)
	}
	return nil
}

// AddressChoice is one address this server is known at.
type AddressChoice struct {
	URL    string `json:"url"`
	Label  string `json:"label"`
	Source string `json:"source" enum:"build.public_url,server.public_url,tunnel,request" doc:"Where it comes from: a setting, a name Kild is served at through a tunnel (net.publish.kild.hosts), or the address of this request."`
	Reach  string `json:"reach" enum:"internet,tailnet,local" doc:"Who can reach it. Webhooks need internet."`
}

// GitHubURLs are the addresses a GitHub App is given for this server.
type GitHubURLs struct {
	CallbackBase      string          `json:"callbackBase" doc:"The callback address in effect: the request's callbackUrl, else build.callback_url, else the address Kild is known at (build.public_url, a tunnel name, server.public_url, this request's address)."`
	WebhookBase       string          `json:"webhookBase" doc:"The webhook address in effect: the request's webhookUrl, else build.webhook_url, else the address Kild is known at (build.public_url, an internet-reachable tunnel name, server.public_url, this request's address)."`
	HomepageURL       string          `json:"homepageUrl" doc:"The App's homepage."`
	RedirectURL       string          `json:"redirectUrl" doc:"Where GitHub sends the one-time code after the App is created (only used while creating it)."`
	SetupURL          string          `json:"setupUrl" doc:"Where GitHub sends people after they install the App or change an installation."`
	CallbackURLs      []string        `json:"callbackUrls" doc:"User sign-in callbacks (GitHub sign-in and Connect GitHub). Includes the address single sign-on uses (sso.redirect_base_url, server.public_url) when it differs."`
	WebhookURL        string          `json:"webhookUrl" doc:"Where GitHub delivers webhooks. Empty: the webhook address is not reachable from the internet, so the App gets no webhook and Kild polls."`
	WebhooksReachable bool            `json:"webhooksReachable"`
	Choices           []AddressChoice `json:"choices" doc:"Addresses this server is known at, to pick from."`
}

// requestBase is the address this request came to.
func requestBase(ctx context.Context) string {
	r := requestFrom(ctx)
	if r == nil {
		return ""
	}
	return baseOf(r)
}

func baseOf(r *http.Request) string {
	scheme := "http"
	if askedHTTPS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// askedHTTPS is whether the visitor used https, for addresses shown back to
// them; never for trust. Behind two proxies (Cloudflare, then Caddy) the inner
// one overwrites X-Forwarded-Proto with its own http, so what Cloudflare and
// the browser itself say counts too.
func askedHTTPS(r *http.Request) bool {
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.Contains(r.Header.Get("Cf-Visitor"), `"https"`) {
		return true
	}
	for _, h := range []string{"Origin", "Referer"} {
		if u, err := url.Parse(r.Header.Get(h)); err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, r.Host) {
			return true
		}
	}
	return false
}

func reachOf(base string) string {
	if isPublicURL(base) {
		return "internet"
	}
	return "local"
}

// githubURLs works out the App's URLs from the given addresses (empty: the
// settings), for a new App (instance "") or an existing one.
func (s *Server) githubURLs(ctx context.Context, callback, webhook, instance string) (GitHubURLs, error) {
	for name, v := range map[string]string{"callbackUrl": callback, "webhookUrl": webhook} {
		if err := checkForgeAddress(v); err != nil {
			return GitHubURLs{}, problem(http.StatusUnprocessableEntity, "bad_address", "Unusable "+name, err.Error())
		}
	}
	cb := firstNonEmpty(strings.TrimRight(callback, "/"), s.forgeCallbackBase(ctx))
	wh := firstNonEmpty(strings.TrimRight(webhook, "/"), s.forgeWebhookBase(ctx))
	out := GitHubURLs{CallbackBase: cb, WebhookBase: wh, HomepageURL: cb, RedirectURL: cb + "/v1/sources/github/callback",
		SetupURL: cb + setGitHubReturn.Get(s.cfg, config.Instance), CallbackURLs: []string{cb + sso.CallbackPath(sso.GitHubKey)},
		WebhooksReachable: isPublicURL(wh), Choices: s.addressChoices(ctx)}
	if svc := s.SSO(); svc != nil {
		if u := svc.RedirectURI(requestFrom(ctx), sso.GitHubKey); !slices.Contains(out.CallbackURLs, u) {
			out.CallbackURLs = append(out.CallbackURLs, u) // sign-in sends this one; GitHub refuses a redirect_uri it wasn't given
		}
	}
	if out.WebhooksReachable {
		path := "/webhooks/github" // a new App's instance id is not known yet: see serveWebhook
		if instance != "" {
			path = "/webhooks/" + url.PathEscape(instance)
		}
		out.WebhookURL = wh + path
	}
	return out, nil
}

// forgeCallbackBase is build.callback_url, else the address Kild is known at (knownBase).
func (s *Server) forgeCallbackBase(ctx context.Context) string {
	return s.knownBase(ctx, setCallbackURL.Get(s.cfg, config.Instance), false)
}

// forgeWebhookBase is build.webhook_url, else the address Kild is known at that the internet reaches.
func (s *Server) forgeWebhookBase(ctx context.Context) string {
	return s.knownBase(ctx, setWebhookURL.Get(s.cfg, config.Instance), true)
}

// knownBase follows the instance's own address when the setting is empty (owner: "sync with the known
// instance URL, from the tunnel if present"): build.public_url, else the first name Kild is served at
// through a tunnel (D138; for webhooks only one the internet reaches), else server.public_url, else this request's address.
func (s *Server) knownBase(ctx context.Context, set string, internet bool) string {
	if v := strings.TrimRight(firstNonEmpty(set, setPublicURL.Get(s.cfg, config.Instance)), "/"); v != "" {
		return v
	}
	for _, c := range s.addressChoices(ctx) {
		if c.Source == "tunnel" && (!internet || c.Reach == "internet") {
			return c.URL
		}
	}
	return strings.TrimRight(firstNonEmpty(s.publicURL(), s.publicBase(ctx)), "/")
}

// addressChoices lists the addresses this server is known at, first the settings, then tunnels, then this request's.
func (s *Server) addressChoices(ctx context.Context) []AddressChoice {
	out := []AddressChoice{}
	add := func(c AddressChoice) {
		c.URL = strings.TrimRight(strings.TrimSpace(c.URL), "/")
		if c.URL == "" || slices.ContainsFunc(out, func(o AddressChoice) bool { return strings.EqualFold(o.URL, c.URL) }) {
			return
		}
		if c.Reach == "" {
			c.Reach = reachOf(c.URL)
		}
		out = append(out, c)
	}
	add(AddressChoice{URL: setPublicURL.Get(s.cfg, config.Instance), Label: "Public address for forges", Source: "build.public_url"})
	add(AddressChoice{URL: s.publicURL(), Label: "Kild's public address", Source: "server.public_url"})
	if s.deploy != nil {
		if hosts := s.deploy.SelfHosts(); len(hosts) > 0 {
			insts, _ := s.deploy.Components().Instances(ctx, deploy.KindIngress)
			for _, h := range hosts {
				c := AddressChoice{URL: "https://" + h.Host, Label: "Tunnel (" + h.Via + ")", Source: "tunnel", Reach: "internet"}
				for _, ci := range insts {
					if ci.ID == h.Via {
						c.Label, c.Reach = "Tunnel: "+ci.Name, exposureReach(ci.Component, ci.Config)
					}
				}
				add(c)
			}
		}
	}
	add(AddressChoice{URL: requestBase(ctx), Label: "This address", Source: "request"})
	return out
}

// exposureReach is who reaches a name through an exposure: n/ts without Funnel is tailnet only.
func exposureReach(componentName string, cfg json.RawMessage) string {
	if componentName != "n/ts" {
		return "internet"
	}
	var c struct {
		Funnel bool `json:"funnel"`
	}
	if json.Unmarshal(cfg, &c) != nil || !c.Funnel {
		return "tailnet"
	}
	return "internet"
}

// GitHubHookView compares an existing App's addresses on GitHub with the ones configured here.
type GitHubHookView struct {
	Current       github.Hook `json:"current" doc:"What GitHub's API reports: the webhook URL, the homepage and the subscribed events."`
	Want          GitHubURLs  `json:"want" doc:"The URLs the App should have, for this App's instance."`
	WebhookDiffer bool        `json:"webhookDiffers" doc:"GitHub delivers webhooks somewhere else than want.webhookUrl. Update URLs fixes it."`
	HomeDiffer    bool        `json:"homepageDiffers" doc:"The homepage differs; change it on the App's settings page (GitHub's API can't)."`
	NoEvents      bool        `json:"noEvents" doc:"The App subscribes to no events: its webhook was off when it was created. Tick Active under Webhook and subscribe to wantEvents on the settings page."`
	WantEvents    []string    `json:"wantEvents"`
}

func (s *Server) githubHookView(ctx context.Context, instance, callback, webhook string) (*GitHubHookView, error) {
	want, err := s.githubURLs(ctx, callback, webhook, instance)
	if err != nil {
		return nil, err
	}
	v := &GitHubHookView{Want: want, WantEvents: github.Events()}
	if err := s.githubCall(ctx, instance, http.MethodGet, github.PathHook, nil, &v.Current); err != nil {
		return nil, err
	}
	s.compareHook(v)
	return v, nil
}

func (s *Server) compareHook(v *GitHubHookView) {
	v.WebhookDiffer = v.Want.WebhookURL != "" && v.Current.URL != v.Want.WebhookURL
	v.HomeDiffer = strings.TrimRight(v.Current.HomepageURL, "/") != v.Want.HomepageURL
	v.NoEvents = len(v.Current.Events) == 0
}

// sessionOrigin is where to send a forge's redirect back to: origin, when it
// landed at another address (the callback address) where this browser has no
// Kild session, so the session that started the flow finishes it; "" to
// handle it here. origin was read from the admin's own request.
func sessionOrigin(r *http.Request, origin string) string {
	if origin == "" || principalFrom(r.Context()) != nil {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || strings.EqualFold(u.Host, r.Host) {
		return ""
	}
	return origin
}

// githubInstance checks that id is a running g/github instance.
func (s *Server) githubInstance(ctx context.Context, id string) error {
	for _, snap := range s.githubInstances(ctx) {
		if snap.ID == id {
			if snap.State != component.StateServing {
				return problem(http.StatusConflict, "not_running", "The GitHub component isn't running", notRunning(snap))
			}
			return nil
		}
	}
	return problem(http.StatusNotFound, "no_github_app", "No such GitHub App",
		fmt.Sprintf("%q is not a g/github instance here. List them with GET /v1/sources/github (instanceId).", id))
}

func (s *Server) registerGitHubURLs() {
	tags := []string{"Sources"}
	type urlsIn struct {
		CallbackURL string `query:"callbackUrl" doc:"Use this callback address instead of build.callback_url."`
		WebhookURL  string `query:"webhookUrl" doc:"Use this webhook address instead of build.webhook_url."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "github-app-urls", Method: http.MethodGet, Path: "/v1/sources/github/urls", Tags: tags,
		Summary: "The URLs a new GitHub App would be given (admins)",
		Description: "Exactly what GET /v1/sources/github/manifest puts in the manifest for these addresses, and the addresses this server is known at " +
			"(build.public_url, server.public_url, Kild's tunnel names, this request's address) to choose from."},
		func(ctx context.Context, in *urlsIn) (*struct{ Body GitHubURLs }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			u, err := s.githubURLs(ctx, in.CallbackURL, in.WebhookURL, "")
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body GitHubURLs }{u}, nil
		})

	type hookIn struct {
		Instance    string `path:"instance" doc:"The g/github instance id."`
		CallbackURL string `query:"callbackUrl" doc:"Use this callback address instead of build.callback_url."`
		WebhookURL  string `query:"webhookUrl" doc:"Use this webhook address instead of build.webhook_url."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-github-app-urls", Method: http.MethodGet, Path: "/v1/sources/github/{instance}/urls", Tags: tags,
		Summary: "An existing GitHub App's URLs against the configured ones (admins)",
		Description: "Reads the App's webhook URL, homepage and events from GitHub (App JWT) and says what differs from build.callback_url and build.webhook_url. " +
			"GitHub's API can't read or change the callback, setup and redirect URLs: want lists them to paste on the App's settings page (current.settingsUrl)."},
		func(ctx context.Context, in *hookIn) (*struct{ Body *GitHubHookView }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.githubInstance(ctx, in.Instance); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.githubHookView(ctx, in.Instance, in.CallbackURL, in.WebhookURL)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *GitHubHookView }{v}, nil
		})

	type setIn struct {
		Instance string `path:"instance" doc:"The g/github instance id."`
		Body     struct {
			CallbackURL string `json:"callbackUrl,omitempty" doc:"Callback address the listed URLs are built from; empty: build.callback_url."`
			WebhookURL  string `json:"webhookUrl,omitempty" doc:"Webhook address; empty: build.webhook_url."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-github-app-urls", Method: http.MethodPost, Path: "/v1/sources/github/{instance}/urls", Tags: tags,
		Summary: "Point an existing GitHub App's webhook here (admins)",
		Description: "Sets the App's webhook URL to want.webhookUrl through GitHub's API (PATCH /app/hook/config with the App JWT, content type json; the secret is kept). " +
			"Refused when the webhook address isn't reachable from the internet. An App created without a webhook stays inactive (the API can't turn it on): noEvents says so. " +
			"Returns the comparison afterwards, with the callback, setup and homepage URLs to paste on the App's settings page. Audited (" + evGitHubHook + ")."},
		func(ctx context.Context, in *setIn) (*struct{ Body *GitHubHookView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.githubInstance(ctx, in.Instance); err != nil {
				return nil, s.fail(err)
			}
			want, err := s.githubURLs(ctx, in.Body.CallbackURL, in.Body.WebhookURL, in.Instance)
			if err != nil {
				return nil, s.fail(err)
			}
			if want.WebhookURL == "" {
				return nil, problem(http.StatusConflict, "webhook_unreachable", "GitHub can't reach that address",
					fmt.Sprintf("%s is a local address, so GitHub couldn't deliver webhooks there and Kild keeps polling. Pick a public https address: "+
						"set build.webhook_url (kild config set build.webhook_url https://hooks.example.com), or serve Kild through a tunnel in Settings › Networking › Publishing.", want.WebhookBase))
			}
			v := &GitHubHookView{Want: want, WantEvents: github.Events()}
			if err := s.githubCall(ctx, in.Instance, http.MethodPatch, github.PathHook, github.HookUpdate{URL: want.WebhookURL}, &v.Current); err != nil {
				return nil, s.fail(err)
			}
			s.compareHook(v)
			_ = s.audit(ctx, p, evGitHubHook, map[string]any{"instance": in.Instance, "webhookUrl": want.WebhookURL})
			return &struct{ Body *GitHubHookView }{v}, nil
		})
}
