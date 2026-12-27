// Package ts is n/ts: an exposure (D88) that publishes services on a tailnet
// through this host's own Tailscale (D109), so they are reachable from the
// tailnet (and, with Funnel, from the internet) with no public port open on
// the host. Kild runs no Tailscale node of its own: it drives the host's
// tailscaled with the tailscale CLI.
//
//   - The machine's own name (kild-host.tail1234.ts.net) is published with
//     `tailscale serve --https=443 <router>`, or `tailscale funnel` when
//     Funnel is on.
//   - Any other name <label>.tail1234.ts.net is a Tailscale Service
//     (`tailscale serve --service=svc:<label>`): the machine must be tagged
//     and the Service defined and approved. With API credentials (an OAuth
//     client or an API access token) Kild defines it through the Tailscale
//     API, remembers it as its own, and deletes it once no route needs it
//     (D126); approval comes from autoApprovers.services in the policy file
//     or an admin. Without them, an admin defines and approves each one in
//     the admin console. Services can't use Funnel.
//   - Each new Service name costs one Let's Encrypt certificate, and ts.net
//     is on the Public Suffix List, so a tailnet gets 50 a week
//     (letsencrypt.org/docs/rate-limits, publicsuffix.org/list): Kild counts
//     the names it published, warns early and refuses new ones at the limit.
//
// tailscaled terminates HTTPS with the tailnet's certificate and proxies to
// the router's plain-HTTP side keeping the request's Host (ipnlocal's
// reverse proxy sets Out.Host = In.Host), so router rules, pages and logs
// work as with a public router. Kild never replaces a serve handler it did
// not make: it remembers its own in the state directory.
//
// Sources: Tailscale KB 1242 (tailscale serve), 1223 (Funnel), 1552
// (Tailscale Services), cmd/tailscale/cli/serve_v2.go and
// ipn/ipnlocal/serve.go in tailscale/tailscale.
package ts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/tailscale"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/internal/base"
	"github.com/lu2000luk/kild/plugins/ingress/internal/front"
	"github.com/lu2000luk/kild/plugins/internal/reclaim"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "n/ts"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	TailnetDomain string `json:"tailnetDomain"`
	Funnel        bool   `json:"funnel"`
	RouterURL     string `json:"routerUrl"`
	OriginListen  string `json:"originListen"`        // D140: the origin front tailscaled sends requests to
	OriginHeader  int    `json:"originHeaderSeconds"` // its header timeout
	CLIPath       string `json:"cliPath"`
	Socket        string `json:"socket"`
	CmdSeconds    int    `json:"commandTimeoutSeconds"`
	RetrySeconds  int    `json:"retrySeconds"`
	StatusMillis  int    `json:"statusMillis"`

	// Tailscale API (version 3): define Services instead of an admin.
	APIKey            string   `json:"apiKey"`
	OAuthClientID     string   `json:"oauthClientId"`
	OAuthClientSecret string   `json:"oauthClientSecret"`
	Tailnet           string   `json:"tailnet"`
	ServiceTags       []string `json:"serviceTags"`
	APIBase           string   `json:"apiBase"`
	APISeconds        int      `json:"apiTimeoutSeconds"`
	CertsPerWeek      int      `json:"certificatesPerWeek"`
	CertWarn          int      `json:"certificateWarn"`
	DeleteServices    *bool    `json:"deleteServices"`

	// D168: the origin front's pool to the router and its Server-Timing entry.
	KeepAliveConns   int   `json:"originKeepAliveConnections"`
	KeepAliveSeconds int   `json:"originKeepAliveSeconds"`
	ServerTiming     *bool `json:"serverTiming"`     // nil: on
	PageRetry        *int  `json:"pageRetrySeconds"` // nil: front.DefaultRetry
}

// Defaults for the version 3 settings (the schema's defaults; a config
// written before them has zero values).
const (
	defaultAPIBase      = "https://api.tailscale.com"
	defaultCertsPerWeek = 50 // Let's Encrypt: new certificates per registered domain per 7 days
	defaultCertWarn     = 40
	defaultCmdSeconds   = 15 // commandTimeoutSeconds
	defaultServiceTag   = "tag:kild"
	certWindow          = 7 * 24 * time.Hour // Let's Encrypt's window, not a setting
)

func (c *Config) serviceTags() []string {
	if c.ServiceTags == nil {
		return []string{defaultServiceTag}
	}
	return c.ServiceTags
}

func (c *Config) limits() (limit, warn int) {
	limit = cmp.Or(c.CertsPerWeek, defaultCertsPerWeek)
	return limit, min(limit, cmp.Or(c.CertWarn, defaultCertWarn))
}

func (c *Config) deleteServices() bool { return c.DeleteServices == nil || *c.DeleteServices }

func (c *Config) hasCredentials() bool {
	return c.APIKey != "" || c.OAuthClientID != "" && c.OAuthClientSecret != ""
}

// newAPI is the Tailscale API client for c, nil without credentials.
func (c *Config) newAPI() *api {
	if !c.hasCredentials() {
		return nil
	}
	a := &api{base: strings.TrimSuffix(cmp.Or(strings.TrimSpace(c.APIBase), defaultAPIBase), "/"), tailnet: cmp.Or(c.Tailnet, "-"),
		hc: &http.Client{Timeout: time.Duration(cmp.Or(c.APISeconds, 15)) * time.Second}}
	if c.OAuthClientID != "" { // preferred: an OAuth client doesn't expire
		a.id, a.secret = c.OAuthClientID, c.OAuthClientSecret
	} else {
		a.key = c.APIKey
	}
	return a
}

// marker is the comment on the Services this instance defines: how Kild
// knows its own after a lost state file, and how people know who made them.
func (x *exposure) marker() string { return "managed by Kild (n/ts " + x.env.InstanceID + ")" }

// v1Keys are the tsnet-era settings version 2 dropped (D109).
var v1Keys = []string{"authKey", "controlUrl", "tags", "ephemeral", "upTimeoutSeconds"}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Tailscale",
  "properties": {
    "funnel": {"type": "boolean", "default": false, "title": "Public through Funnel",
      "description": "Also publish this machine's own name to the whole internet with Tailscale Funnel. Needs HTTPS certificates and the funnel attribute in the tailnet's access controls. Other names are Tailscale Services, which can't use Funnel.",
      "x-ui": {"group": "Tailnet", "order": 1}},
    "tailnetDomain": {"type": "string", "default": "", "title": "Tailnet DNS name",
      "description": "Empty: read from this host's Tailscale. Set it only to override, like tail1234.ts.net (Tailscale admin console › DNS › Tailnet DNS name).",
      "x-ui": {"group": "Tailnet", "order": 2, "placeholder": "tail1234.ts.net", "advanced": true}},
    "routerUrl": {"type": "string", "default": "http://127.0.0.1:80", "title": "Router address",
      "description": "Where the origin front forwards requests: the router's plain-HTTP side on this host.", "x-ui": {"group": "Host", "order": 10, "advanced": true}},
    "originListen": {"type": "string", "default": "127.0.0.1:0", "title": "Origin front address",
      "description": "Where this instance's origin front listens on this host: tailscaled sends every request here, and the front alone forwards them to the router with this instance's token and the tailnet visitor's address, so a request counts as Tailscale's only if tailscaled sent it. Port 0: a free port, kept across restarts.",
      "x-ui": {"group": "Host", "order": 15, "advanced": true, "placeholder": "127.0.0.1:0"}},
    "originHeaderSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Origin front header timeout",
      "description": "How long the origin front waits for a request's headers from tailscaled.", "x-ui": {"group": "Host", "order": 16, "unit": "s", "advanced": true}},
    "originKeepAliveConnections": {"type": "integer", "default": 100, "minimum": 1, "maximum": 10000, "title": "Router connections kept open",
      "description": "Idle connections the origin front keeps to the router, so requests skip a new connection.", "x-ui": {"group": "Host", "order": 17, "advanced": true}},
    "originKeepAliveSeconds": {"type": "integer", "default": 90, "minimum": 1, "maximum": 3600, "title": "Router connection idle time",
      "description": "How long an idle connection from the origin front to the router stays open.", "x-ui": {"group": "Host", "order": 18, "unit": "s", "advanced": true}},
    "pageRetrySeconds": {"type": "integer", "default": 5, "minimum": 0, "maximum": 3600, "title": "Outage page checks again after",
      "description": "While the router does not answer, visitors see a page that looks again by itself after this long (sent as Retry-After too). 0: it does not.",
      "x-ui": {"group": "Host", "order": 20, "unit": "s", "advanced": true}},
    "serverTiming": {"type": "boolean", "default": true, "title": "Server-Timing header",
      "description": "Answers carry Server-Timing: kild-front;dur=<ms>, the time from the request reaching the origin front to the router's answer. Durations only: no names, ids or addresses. Visitors see it too; turn it off to hide it.",
      "x-ui": {"group": "Host", "order": 19, "advanced": true}},
    "cliPath": {"type": "string", "default": "tailscale", "title": "tailscale program",
      "description": "The tailscale CLI: a name on PATH or a full path.", "x-ui": {"group": "Host", "order": 11, "advanced": true}},
    "socket": {"type": "string", "default": "", "title": "tailscaled socket",
      "description": "Empty: the CLI's default (/var/run/tailscale/tailscaled.sock on Linux).", "x-ui": {"group": "Host", "order": 12, "advanced": true}},
    "commandTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 600, "title": "Command timeout",
      "x-ui": {"group": "Host", "order": 13, "unit": "s", "advanced": true}},
    "retrySeconds": {"type": "integer", "default": 30, "minimum": 5, "maximum": 3600, "title": "Check every",
      "description": "How often Kild checks what tailscaled serves and fixes what drifted or failed.",
      "x-ui": {"group": "Host", "order": 14, "unit": "s", "advanced": true}},
    "statusMillis": {"type": "integer", "default": 1000, "minimum": 100, "maximum": 60000, "title": "Status refresh",
      "x-ui": {"group": "Host", "order": 15, "unit": "ms", "advanced": true}},
    "oauthClientId": {"type": "string", "default": "", "title": "OAuth client ID",
      "description": "Lets Kild define a Tailscale Service for each name it publishes, and delete it when no longer needed. Without credentials, an admin defines and approves each Service by hand. Create an OAuth client (preferred: it doesn't expire) in the admin console › Settings › Trust credentials with the scope services (write); add policy_file:read to let Kild check autoApprovers, and devices:core to let it check this host's approval.",
      "x-ui": {"group": "Tailscale API", "order": 20, "placeholder": "k123456CNTRL"}},
    "oauthClientSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "OAuth client secret",
      "description": "The OAuth client's secret (tskey-client-…). Shown once when you create the client.",
      "x-ui": {"group": "Tailscale API", "order": 21, "widget": "password"}},
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API access token",
      "description": "Instead of an OAuth client: an API access token (tskey-api-…) from the admin console › Settings › Keys. It acts as its owner and expires after 1 to 90 days, so Kild stops defining Services when it does.",
      "x-ui": {"group": "Tailscale API", "order": 22, "widget": "password", "advanced": true}},
    "serviceTags": {"type": "array", "items": {"type": "string", "pattern": "^tag:[A-Za-z0-9-]+$"}, "default": ["tag:kild"], "title": "Service tags",
      "description": "Tags Kild puts on the Services it defines. Each must be in the policy file's tagOwners, owned by the OAuth client's tags or the token's owner. Use one in autoApprovers.services, like {\"tag:kild\": [\"tag:kild\"]}, so this host is approved for every name without an admin.",
      "x-ui": {"group": "Tailscale API", "order": 23}},
    "tailnet": {"type": "string", "default": "-", "title": "Tailnet ID",
      "description": "\"-\": the tailnet the credentials belong to. Set it only for a credential that reaches several tailnets (admin console › Settings › General › Tailnet ID).",
      "x-ui": {"group": "Tailscale API", "order": 24, "advanced": true}},
    "deleteServices": {"type": "boolean", "default": true, "title": "Delete unused Services",
      "description": "Delete the Service definitions Kild created once no route needs them. Kild never deletes a Service it didn't create.",
      "x-ui": {"group": "Tailscale API", "order": 25, "advanced": true}},
    "certificatesPerWeek": {"type": "integer", "default": 50, "minimum": 1, "maximum": 10000, "title": "Certificates a week",
      "description": "Each new Service name needs its own HTTPS certificate from Let's Encrypt, which issues 50 a week per registered domain; ts.net is a public suffix, so that is 50 per tailnet, shared with every machine in it. At this many new names in 7 days Kild refuses more (published names keep working). Raise it only if Let's Encrypt raised your tailnet's limit.",
      "x-ui": {"group": "Certificates", "order": 30, "advanced": true}},
    "certificateWarn": {"type": "integer", "default": 40, "minimum": 1, "maximum": 10000, "title": "Warn at",
      "description": "Warn once this many new Service names were published in 7 days.",
      "x-ui": {"group": "Certificates", "order": 31, "advanced": true}},
    "apiBase": {"type": "string", "default": "https://api.tailscale.com", "title": "Tailscale API address",
      "x-ui": {"group": "Tailscale API", "order": 26, "advanced": true}},
    "apiTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 300, "title": "API timeout",
      "x-ui": {"group": "Tailscale API", "order": 27, "unit": "s", "advanced": true}}
  }
}`)

// owned is a host Kild published, as remembered in the state directory.
type owned struct {
	Service string `json:"service,omitempty"` // svc:<label>; empty: the machine's own name
	Funnel  bool   `json:"funnel,omitempty"`
	Target  string `json:"target"`
}

type persisted struct {
	Hosts map[string]owned `json:"hosts"`
	// Services Kild defined through the API (svc:<label> → unix ms): only
	// these are ever changed or deleted.
	Services map[string]int64 `json:"services,omitempty"`
	// Certificates: when each new Service name was first published (host →
	// unix ms), kept for Let's Encrypt's 7-day window.
	Certificates map[string]int64 `json:"certificates,omitempty"`
}

type exposure struct {
	*base.Base
	env   *sdk.Env
	cfg   sdk.Config[Config]
	file  state.File
	front *front.Front // the only address tailscaled sends to (D140)

	mu     sync.Mutex
	st     persisted
	want   map[string]bool
	errs   map[string]error // per host: nil once published
	global error            // tailscaled itself (nil: fine)
	status *tailscale.Status
	apiErr error           // the Tailscale API's last failure (nil: fine or unused)
	policy error           // why autoApprovers doesn't approve this host (nil: it does or unknown)
	ok     map[string]bool // svc:<label> → approved for this host (cache)
	api    *api
	apiCfg [5]string // what api was made from
	kick   chan struct{}
	stop   chan struct{}
	done   chan struct{} // closed when the worker returned
	once   sync.Once
	loop   bool
	run    sync.Mutex // one reconcile at a time
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	x, err := newExposure(env)
	if err != nil {
		return nil, err
	}
	p := x.plugin()
	if env.InstanceID != "" {
		release := reclaim.Take(ID+"/"+env.InstanceID, x.close)
		p.Close = func() { release(); x.close() }
	}
	return p, nil
}

func newExposure(env *sdk.Env) (*exposure, error) {
	x := &exposure{env: env, file: state.New(env.StateDir, "serve.json"), want: map[string]bool{}, errs: map[string]error{},
		ok: map[string]bool{}, kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	if err := x.file.Load(&x.st); err != nil {
		return nil, err
	}
	if x.st.Hosts == nil {
		x.st.Hosts = map[string]owned{}
	}
	b, err := base.New(env, x, func() base.Options {
		return base.Options{StatusEvery: time.Duration(max(100, x.cfg.Get().StatusMillis)) * time.Millisecond}
	})
	if err != nil {
		return nil, err
	}
	x.Base = b
	x.front = front.New(front.Tailscale, env.StateDir, env.Logger)
	return x, nil
}

func (x *exposure) plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ingress", Role: "exposure", Version: "0.2.0", DisplayName: "Tailscale", Icon: "network",
			Description:    "Publishes services on your tailnet (and optionally the internet with Funnel) through this host's Tailscale, with no open port on this host.",
			Contracts:      map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 3, LiveReload: true,
			Provides: []string{"exposure.tailnet", "exposure.funnel", "tls.tailnet"},
		},
		Configure: x.configure,
		Validate: func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
			return validateConfig(raw)
		},
		// 1 → 2 drops the tsnet settings; 2 → 3 only adds optional settings
		// whose zero values mean their defaults, so nothing changes (as do D168's).
		Migrate: func(_ context.Context, _ uint32, raw json.RawMessage) (json.RawMessage, []string, error) {
			return tailscale.DropKeys(raw, v1Keys...)
		},
		Test: x.test,
		Health: func(context.Context) error {
			x.mu.Lock()
			defer x.mu.Unlock()
			return x.global
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(ingressv1connect.NewIngressServiceHandler(x, opts...))
		},
		Close: x.close,
	}
}

func validateConfig(raw json.RawMessage) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	var c Config
	if json.Unmarshal(raw, &c) != nil {
		return d
	}
	if c.TailnetDomain != "" && (!base.ValidHost(c.TailnetDomain) || strings.HasPrefix(c.TailnetDomain, "*")) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/tailnetDomain", Code: "format", Message: fmt.Sprintf("%q is not a DNS name like tail1234.ts.net", c.TailnetDomain)})
	}
	if u, err := url.Parse(c.RouterURL); c.RouterURL != "" && (err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "") {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/routerUrl", Code: "format", Message: "the router address is a URL like http://127.0.0.1:80"})
	}
	d.Errors = append(d.Errors, front.ValidateConfig(c.OriginListen, nil)...)
	if u, err := url.Parse(c.APIBase); c.APIBase != "" && (err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "") {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/apiBase", Code: "format", Message: "the Tailscale API address is a URL like " + defaultAPIBase})
	}
	switch {
	case c.OAuthClientID != "" && c.OAuthClientSecret == "":
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/oauthClientSecret", Code: "required", Message: "an OAuth client needs its secret too (tskey-client-…, shown once when you create the client)"})
	case c.OAuthClientID == "" && c.OAuthClientSecret != "":
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/oauthClientId", Code: "required", Message: "an OAuth client secret needs its client ID too (admin console › Settings › Trust credentials)"})
	case c.OAuthClientID != "" && c.APIKey != "":
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/apiKey", Code: "conflict", Message: "use an OAuth client or an API access token, not both: clear the API access token (the OAuth client doesn't expire)"})
	}
	for i, t := range c.ServiceTags {
		if !strings.HasPrefix(t, "tag:") || len(t) == len("tag:") {
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: fmt.Sprintf("/serviceTags/%d", i), Code: "format", Message: fmt.Sprintf("%q is not a tag: tags look like tag:kild", t)})
		}
	}
	if c.CertWarn > 0 && c.CertsPerWeek > 0 && c.CertWarn > c.CertsPerWeek {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/certificateWarn", Code: "range", Message: fmt.Sprintf("warn at %d or fewer: Kild refuses new names at %d", c.CertsPerWeek, c.CertsPerWeek)})
	}
	return d
}

func (x *exposure) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := x.cfg.Set(raw)
	if err != nil {
		return err
	}
	if err := x.front.Configure(c.RouterURL, nil); err != nil { // tailscaled is always on this host
		return err
	}
	if err := x.front.Listen(c.OriginListen, time.Duration(max(1, c.OriginHeader))*time.Second); err != nil {
		return err
	}
	x.front.Tune(c.KeepAliveConns, time.Duration(c.KeepAliveSeconds)*time.Second, c.ServerTiming == nil || *c.ServerTiming, front.RetryOr(c.PageRetry))
	x.mu.Lock()
	start := !x.loop
	x.loop = true
	x.mu.Unlock()
	x.readStatus(ctx) // the tailnet's name, before Check sees the first routes
	if start {
		go x.worker()
	}
	return x.Restore(ctx)
}

// readStatus rereads tailscaled's state: the tailnet's name and whether it is up.
func (x *exposure) readStatus(ctx context.Context) *tailscale.Status {
	st, err := x.client().Status(ctx)
	if err == nil {
		err = st.Up()
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if st != nil {
		x.status = st
	}
	x.global = err
	return st
}

func (x *exposure) client() tailscale.Client {
	c := x.cfg.Get()
	return tailscale.Client{CLI: c.CLIPath, Socket: c.Socket, Timeout: time.Duration(cmp.Or(c.CmdSeconds, defaultCmdSeconds)) * time.Second}
}

// tsAPI is the API client for the current config (nil without credentials),
// kept while the credentials stay the same so an OAuth token is reused.
func (x *exposure) tsAPI() *api {
	c := x.cfg.Get()
	key := [5]string{c.APIKey, c.OAuthClientID, c.OAuthClientSecret, c.Tailnet, fmt.Sprint(c.APIBase, c.APISeconds)}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.apiCfg != key || x.api == nil && c.hasCredentials() {
		x.api, x.apiCfg = c.newAPI(), key
	}
	return x.api
}

// router is what tailscale serve proxies to: the origin front (D140).
func (x *exposure) router() string {
	return x.front.URL()
}

// worker reconciles on every Apply and every retrySeconds: it notices drift
// (tailscaled restarted, someone removed a handler) and retries failures.
func (x *exposure) worker() {
	defer close(x.done)
	for {
		select {
		case <-x.stop: // checked first: a kick that raced Close never runs tailscale again
			return
		default:
		}
		x.reconcile()
		select {
		case <-x.stop:
			return
		case <-x.kick:
		case <-time.After(time.Duration(max(5, x.cfg.Get().RetrySeconds)) * time.Second):
		}
	}
}

func (x *exposure) close() {
	x.once.Do(func() { close(x.stop) })
	x.mu.Lock()
	loop := x.loop
	x.mu.Unlock()
	if loop { // no tailscale call after Close: a reconcile in flight finishes first
		<-x.done
	}
	x.front.Close()
	x.Close()
	// The serve handlers stay: tailscaled keeps serving them (--bg) while
	// Kild restarts; an instance's deletion sends an empty table first.
}

// ---- Driver ----

func (x *exposure) domain() string {
	if d := x.cfg.Get().TailnetDomain; d != "" {
		return strings.ToLower(strings.Trim(d, "."))
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.status.Suffix()
}

func (x *exposure) Capabilities() *ingressv1.Capabilities {
	var suffixes []string
	if d := x.domain(); d != "" {
		suffixes = []string{d}
	}
	return &ingressv1.Capabilities{
		Role:       ingressv1.Role_ROLE_EXPOSURE,
		TlsModes:   []ingressv1.TlsMode{ingressv1.TlsMode_TLS_MODE_AUTO, ingressv1.TlsMode_TLS_MODE_OFF}, // tailscaled serves the tailnet's certificate
		Websockets: true, HostSuffixes: suffixes,
	}
}

// label is the first label of host under the tailnet's name.
func label(host, domain string) string {
	return strings.TrimSuffix(strings.ToLower(host), "."+domain)
}

func (x *exposure) Check(s *ingressv1.RouteSnapshot) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	base.CheckCommon(s, d)
	dom := x.domain()
	if dom == "" { // tailscaled may have come up since: ask again before refusing
		x.readStatus(context.Background())
		dom = x.domain()
	}
	x.mu.Lock()
	why := x.global
	x.mu.Unlock()
	for i, rt := range s.GetHttpRoutes() {
		for j, h := range rt.Hosts {
			hp := fmt.Sprintf("/httpRoutes/%d/hosts/%d", i, j)
			h = strings.ToLower(h)
			bad := func(code, msg string) {
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: hp, Code: code, Message: msg})
			}
			switch {
			case !base.ValidHost(h):
			case dom == "" && why != nil:
				bad("domain", "n/ts can't tell the tailnet's DNS name: "+why.Error())
			case dom == "":
				bad("domain", "n/ts doesn't know the tailnet's DNS name yet: it reads it from this host's Tailscale within a few seconds, or set \"Tailnet DNS name\" in its settings")
			case strings.HasPrefix(h, "*."):
				bad("wildcard", "a tailnet name can't be a wildcard: publish each name on its own")
			case !base.HostUnder(h, dom) || h == dom:
				bad("domain", fmt.Sprintf("%s is not a name on the tailnet: use <name>.%s", h, dom))
			case strings.Contains(label(h, dom), "."):
				bad("depth", fmt.Sprintf("a tailnet name is one label: use %s.%s", strings.ReplaceAll(label(h, dom), ".", "-"), dom))
			}
		}
	}
	return d
}

// Apply records the hosts to publish; the worker makes them so.
func (x *exposure) Apply(_ context.Context, s *ingressv1.RouteSnapshot) error {
	want := map[string]bool{}
	for _, rt := range s.GetHttpRoutes() {
		for _, h := range rt.Hosts {
			want[strings.ToLower(h)] = true
		}
	}
	x.front.Set(slices.Collect(maps.Keys(want)), s)
	x.mu.Lock()
	x.want = want
	for h := range x.errs {
		if !want[h] {
			delete(x.errs, h)
		}
	}
	x.mu.Unlock()
	select {
	case x.kick <- struct{}{}:
	default:
	}
	return nil
}

// reconcile makes tailscaled serve exactly the wanted hosts Kild owns.
func (x *exposure) reconcile() {
	x.run.Lock()
	defer x.run.Unlock()
	ctx := context.Background()
	c := x.cfg.Get()
	cl := x.client()
	target := x.router()

	st := x.readStatus(ctx)
	x.mu.Lock()
	err := x.global
	x.mu.Unlock()
	var sc *tailscale.ServeConfig
	if err == nil {
		sc, err = cl.Serve(ctx)
	}
	x.mu.Lock()
	x.global = err
	want := make(map[string]bool, len(x.want))
	for h := range x.want {
		want[h] = true
	}
	own := make(map[string]owned, len(x.st.Hosts))
	for h, o := range x.st.Hosts {
		own[h] = o
	}
	svcs, certs := maps.Clone(x.st.Services), maps.Clone(x.st.Certificates)
	x.mu.Unlock()
	if err == nil && target == "" {
		err = errors.New("n/ts's origin front is not listening, so tailscaled would have nowhere to send requests: open n/ts in Settings › Components for the reason (originListen)")
	}
	if err != nil {
		x.setAll(want, err)
		return
	}
	if svcs == nil {
		svcs = map[string]int64{}
	}
	if certs == nil {
		certs = map[string]int64{}
	}

	dom := x.domain()
	self := st.FQDN()
	now := time.Now()
	for h, t := range certs {
		if now.Sub(time.UnixMilli(t)) >= certWindow {
			delete(certs, h)
		}
	}
	had := maps.Clone(own) // published before this pass: not new names
	a := x.tsAPI()
	isService := func(h string) bool { return h != self && dom != "" && base.HostUnder(h, dom) }
	var defs map[string]service
	var apiErr error
	if a != nil && (len(svcs) > 0 || slices.ContainsFunc(slices.Collect(maps.Keys(want)), isService)) {
		defs, apiErr = a.services(ctx) // once per pass
	}
	policy := sync.OnceValues(func() (map[string][]string, error) { return a.autoApprovers(ctx) })
	errs := map[string]error{}
	// Unpublish first: a host that moved between modes frees its handler.
	for h, o := range own {
		if want[h] && o.Target == target && o.Funnel == (c.Funnel && o.Service == "") && o.Service == x.serviceFor(h, dom, self) {
			continue
		}
		if err := x.unpublish(ctx, cl, h, o); err != nil {
			errs[h] = err
			continue
		}
		delete(own, h)
	}
	var policyErr error
	for h := range want {
		if errs[h] != nil {
			continue
		}
		svc := ""
		if isService(h) {
			svc = x.serviceFor(h, dom, self)
			_, known := had[h]
			if _, counted := certs[h]; !known && !counted {
				if err := admit(h, certs, c, now); err != nil {
					errs[h] = err
					continue
				}
			}
			if a != nil {
				if err := x.define(ctx, a, svc, known, defs, apiErr, svcs, c); err != nil {
					errs[h] = err
					continue
				}
			}
		}
		errs[h] = x.publish(ctx, cl, st, sc, h, dom, own, target, c.Funnel)
		if errs[h] != nil || svc == "" {
			continue
		}
		if _, counted := certs[h]; !counted {
			if _, known := had[h]; !known {
				certs[h] = now.UnixMilli() // a new name: tailscaled gets it a certificate on first use
			}
		}
		if a != nil {
			var perr error
			errs[h], perr = x.approval(ctx, a, st, svc, c, policy)
			policyErr = cmp.Or(policyErr, perr)
		}
	}

	// Delete the definitions Kild made that nothing serves any more.
	keep := map[string]bool{}
	for h := range want {
		keep[x.serviceFor(h, dom, self)] = true
	}
	for _, o := range own {
		keep[o.Service] = true
	}
	var gone []string
	for svc := range svcs {
		if keep[svc] {
			continue
		}
		if a != nil && c.deleteServices() {
			if err := a.delete(ctx, svc); err != nil {
				apiErr = err
				x.env.Logger.Warn("could not delete a Tailscale Service Kild defined", "service", svc, "err", err)
				continue
			}
			x.env.Logger.Info("deleted the Tailscale Service definition", "service", svc)
		}
		delete(svcs, svc)
		gone = append(gone, svc)
	}

	x.mu.Lock()
	x.st.Hosts, x.st.Services, x.st.Certificates = own, svcs, certs
	saveErr := x.file.Save(&x.st)
	x.errs = errs
	x.apiErr, x.policy = apiErr, policyErr
	for _, svc := range gone {
		delete(x.ok, svc)
	}
	x.mu.Unlock()
	if saveErr != nil {
		x.env.Logger.Warn("could not save the published hosts", "err", saveErr)
	}
}

func (x *exposure) setAll(hosts map[string]bool, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for h := range hosts {
		x.errs[h] = err
	}
}

// serviceFor is the Tailscale Service that publishes host ("" for the machine's own name).
func (x *exposure) serviceFor(host, dom, self string) string {
	if host == self {
		return ""
	}
	return "svc:" + label(host, dom)
}

func (x *exposure) publish(ctx context.Context, cl tailscale.Client, st *tailscale.Status, sc *tailscale.ServeConfig,
	host, dom string, own map[string]owned, target string, funnel bool) error {
	if dom == "" || !base.HostUnder(host, dom) {
		return fmt.Errorf("%s is not a name on this tailnet (%s): use <name>.%s", host, dom, dom)
	}
	if err := st.HTTPS(); err != nil {
		return err
	}
	self := st.FQDN()
	svc := x.serviceFor(host, dom, self)
	want := owned{Service: svc, Funnel: funnel && svc == "", Target: target}
	var args []string
	if svc == "" {
		hp := host + ":443"
		cur := tailscale.Root(sc.Web, hp)
		if cur == "proxy "+target && sc.AllowFunnel[hp] == want.Funnel {
			own[host] = want
			return nil
		}
		if _, mine := own[host]; cur != "" && !mine {
			return &tailscale.Problem{Code: "conflict", What: "this machine already serves something else at https://" + host + "/",
				Why: "tailscale serve has \"" + cur + "\" there, which Kild did not set; Kild never replaces a handler it didn't make",
				Fix: "Remove it if you no longer need it; Kild publishes within its check interval", Command: "tailscale serve --https=443 off"}
		}
		if want.Funnel {
			if err := st.Funnel(); err != nil {
				return err
			}
			args = []string{"funnel", "--bg", "--yes", "--https=443", target}
		} else {
			args = []string{"serve", "--bg", "--yes", "--https=443", target}
		}
	} else {
		if funnel {
			x.env.Logger.Debug("funnel skipped: Tailscale Services can't use it", "host", host)
		}
		if cfg := sc.Services[svc]; cfg != nil {
			for hp := range cfg.Web {
				if cur := tailscale.Root(cfg.Web, hp); cur != "" && cur != "proxy "+target {
					if _, mine := own[host]; !mine {
						return &tailscale.Problem{Code: "conflict", What: "the Tailscale Service " + svc + " already serves something else",
							Why: "it has \"" + cur + "\", which Kild did not set; Kild never replaces a handler it didn't make",
							Fix: "Clear it if you no longer need it, or publish another name", Command: "tailscale serve clear " + svc}
					}
				} else if cur != "" {
					own[host] = want
					return nil
				}
			}
		} else if o, ok := own[host]; ok && o == want && sc.Services == nil {
			return nil // this tailscale doesn't list Services in serve status: trust what Kild set
		}
		if len(st.Self.Tags) == 0 {
			return untagged(host, self)
		}
		args = []string{"serve", "--service=" + svc, "--https=443", target}
	}
	if _, err := cl.Run(ctx, args...); err != nil {
		return err
	}
	own[host] = want
	x.env.Logger.Info("published on the tailnet", "host", host, "service", svc, "funnel", want.Funnel)
	return nil
}

// untagged is the problem of a Service name on a machine that isn't tagged.
func untagged(host, self string) *tailscale.Problem {
	what := "this machine isn't tagged, so it can't host Tailscale Services"
	if host != "" {
		what = host + " needs a Tailscale Service, and this machine isn't tagged"
	}
	return &tailscale.Problem{Code: "tagged", What: what,
		Why: "Tailscale publishes names other than the machine's own (" + self + ") as Services, which only tagged machines may host (tailscale.com/kb/1552/tailscale-services); the tag must be in the policy file's tagOwners",
		Fix: "Tag the machine (if it asks you to repeat your other settings, add the flags it prints), or publish " + self + " instead", Command: "sudo tailscale up --advertise-tags=" + defaultServiceTag}
}

// admit refuses a new Service name once this week's certificates are used:
// Let's Encrypt issues 50 new certificates per registered domain per 7 days,
// and ts.net is on the Public Suffix List, so each tailnet is one
// registered domain (letsencrypt.org/docs/rate-limits; publicsuffix.org/list).
func admit(host string, certs map[string]int64, c *Config, now time.Time) error {
	limit, _ := c.limits()
	n, next := budget(certs, now)
	if n < limit {
		return nil
	}
	return &tailscale.Problem{Code: "certificates", What: fmt.Sprintf("%s is a new Tailscale Service name, and Kild already published %d new names on this tailnet in the last 7 days", host, n),
		Why: "each new name needs its own HTTPS certificate from Let's Encrypt, which issues 50 a week per registered domain, and ts.net is a public suffix, so the whole tailnet shares those 50; published names keep working",
		Fix: "Kild publishes it by itself once a slot frees up, at " + next.UTC().Format("Mon 2 Jan 15:04 MST") + " (Let's Encrypt may refill sooner, one slot every 3 h 22 min, but other machines on the tailnet use the same slots). " +
			"Until then reuse a published name, or publish through the router or Cloudflare. Raise \"Certificates a week\" only if Let's Encrypt raised your tailnet's limit"}
}

// budget counts the new Service names published in the last 7 days, and
// when the oldest of them leaves the window.
func budget(certs map[string]int64, now time.Time) (n int, next time.Time) {
	var oldest int64
	for _, t := range certs {
		if now.Sub(time.UnixMilli(t)) < certWindow {
			n++
			if oldest == 0 || t < oldest {
				oldest = t
			}
		}
	}
	if n > 0 {
		next = time.UnixMilli(oldest).Add(certWindow)
	}
	return n, next
}

// define makes sure the Tailscale Service svc is defined, by Kild: created
// or updated through the API when missing or Kild's own, never touched when
// someone else made it. known: Kild serves it already (an API failure or a
// Service defined by hand before Kild had credentials doesn't stop that).
func (x *exposure) define(ctx context.Context, a *api, svc string, known bool, defs map[string]service, listErr error, svcs map[string]int64, c *Config) error {
	if listErr != nil {
		if known {
			return nil
		}
		return listErr
	}
	want := service{Name: svc, Comment: x.marker(), Ports: []string{"tcp:443"}, Tags: c.serviceTags()}
	cur, exists := defs[svc]
	_, mine := svcs[svc]
	mine = mine || exists && cur.Comment == want.Comment
	switch {
	case exists && !mine && known:
		return nil
	case exists && !mine:
		return &tailscale.Problem{Code: "conflict", What: "the Tailscale Service " + svc + " already exists, and Kild didn't define it",
			Why: fmt.Sprintf("someone else made it (comment %q); Kild never changes or deletes a Service it didn't create, and serving it here would make this host one of its backends", cur.Comment),
			Fix: "Publish another name, or delete " + svc + " in the admin console › Services (https://login.tailscale.com/admin/services) if nobody uses it. " +
				"If it was made for Kild by hand, set its comment to \"" + want.Comment + "\" and Kild takes it over"}
	case !exists || cur.Comment != want.Comment || !slices.Equal(cur.Ports, want.Ports) || !slices.Equal(slices.Sorted(slices.Values(cur.Tags)), slices.Sorted(slices.Values(want.Tags))):
		want.Addrs = cur.Addrs // keep its addresses on an update
		if err := a.put(ctx, want); err != nil {
			return err
		}
		x.env.Logger.Info("defined the Tailscale Service", "service", svc)
	}
	if _, ok := svcs[svc]; !ok {
		svcs[svc] = time.Now().UnixMilli()
	}
	return nil
}

// approval is nil once this host may serve svc. Otherwise it explains how to
// approve it; perr is why the policy doesn't (for the exposure's problems).
// Without devices:core Kild can't tell, and trusts it (the Test says so).
func (x *exposure) approval(ctx context.Context, a *api, st *tailscale.Status, svc string, c *Config,
	policy func() (map[string][]string, error)) (err, perr error) {
	x.mu.Lock()
	done := x.ok[svc]
	x.mu.Unlock()
	if done || st.Self == nil || st.Self.ID == "" {
		return nil, nil
	}
	ok, aerr := a.approved(ctx, svc, st.Self.ID)
	if aerr != nil {
		x.env.Logger.Debug("could not read the Service's approval", "service", svc, "err", aerr)
		return nil, nil
	}
	if ok {
		x.mu.Lock()
		x.ok[svc] = true
		x.mu.Unlock()
		return nil, nil
	}
	why := "an admin hasn't approved it yet"
	rules, rerr := policy()
	switch {
	case rerr != nil:
		perr = &tailscale.Problem{Code: "auto_approve", What: "Kild can't read the policy file to check autoApprovers", Why: rerr.Error(),
			Fix: "Add the scope policy_file:read to the OAuth client, or check the policy by hand: it needs this", Command: snippet(c.serviceTags(), st.Self.Tags)}
	case covers(rules, svc, c.serviceTags(), st.Self.Tags):
		why = "the policy's autoApprovers.services approves it, and the approval hasn't arrived yet (it takes a few seconds)"
	default:
		why += ", and the policy file's autoApprovers.services doesn't approve this host's tags (" + strings.Join(st.Self.Tags, ", ") + ") for it"
		perr = &tailscale.Problem{Code: "auto_approve", What: "every new Tailscale Service name waits for an admin's approval",
			Why: "the policy file's autoApprovers.services doesn't let this host's tags (" + strings.Join(st.Self.Tags, ", ") + ") approve the Services Kild defines",
			Fix: "Add this to the policy file (admin console › Access controls, https://login.tailscale.com/admin/acls)", Command: snippet(c.serviceTags(), st.Self.Tags)}
	}
	return &tailscale.Problem{Code: "service_approval", What: "this host is not approved to serve " + svc + " yet",
		Why:     "a Tailscale Service answers only on hosts approved for it, and " + why,
		Fix:     "Approve this host in the admin console › Services › " + svc + " (https://login.tailscale.com/admin/services), or approve every name Kild defines at once with this in the policy file (admin console › Access controls)",
		Command: snippet(c.serviceTags(), st.Self.Tags)}, perr
}

// covers reports whether autoApprovers.services lets one of hostTags approve
// svc, by its name or one of its tags.
func covers(rules map[string][]string, svc string, svcTags, hostTags []string) bool {
	for _, k := range append([]string{svc}, svcTags...) {
		for _, v := range rules[k] {
			if slices.Contains(hostTags, v) {
				return true
			}
		}
	}
	return false
}

// snippet is the policy file's autoApprovers entry that approves this host
// for every Service Kild defines (tailscale.com/kb/1552/tailscale-services).
func snippet(svcTags, hostTags []string) string {
	key := cmp.Or(strings.Join(svcTags[:min(1, len(svcTags))], ""), "svc:<name>")
	if len(hostTags) == 0 {
		hostTags = []string{defaultServiceTag}
	}
	b, _ := json.Marshal(map[string]any{"services": map[string][]string{key: hostTags}})
	return `"autoApprovers": ` + string(b)
}

func (x *exposure) unpublish(ctx context.Context, cl tailscale.Client, host string, o owned) error {
	var err error
	switch {
	case o.Service != "":
		_, err = cl.Run(ctx, "serve", "clear", o.Service)
	case o.Funnel:
		_, err = cl.Run(ctx, "funnel", "--yes", "--https=443", "--set-path=/", "off")
	default:
		_, err = cl.Run(ctx, "serve", "--yes", "--https=443", "--set-path=/", "off")
	}
	if err == nil {
		x.env.Logger.Info("unpublished from the tailnet", "host", host)
	}
	return err
}

func (x *exposure) Status(rt *ingressv1.HttpRoute) *ingressv1.RouteStatus {
	x.mu.Lock()
	defer x.mu.Unlock()
	st := &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, CertificateReady: true, UpstreamHealthy: rt.RedirectTo != "" || live(rt)}
	for _, h := range rt.Hosts {
		h = strings.ToLower(h)
		hs := &ingressv1.HostStatus{Host: h, DnsReady: true, CertificateReady: true}
		err, done := x.errs[h]
		switch {
		case !done:
			hs.DnsReady, hs.Message = false, "publishing through this host's Tailscale"
		case err != nil:
			code := tailscale.Code(err)
			hs.DnsReady, hs.CertificateReady, hs.Message = false, code != "https" && code != "certificates", err.Error()
		}
		if hs.Message != "" && st.Message == "" {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, h+": "+hs.Message
			if err != nil {
				st.State = ingressv1.RouteState_ROUTE_STATE_ERROR
			}
		}
		st.Hosts = append(st.Hosts, hs)
		st.PublicUrls = append(st.PublicUrls, "https://"+h+strings.TrimSuffix(rt.PathPrefix, "/"))
	}
	if !st.UpstreamHealthy && st.Message == "" {
		st.Message = "no running deployment to send traffic to"
	}
	return st
}

func live(rt *ingressv1.HttpRoute) bool {
	for _, e := range rt.Endpoints {
		switch e.State {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR, ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			return true
		}
	}
	return false
}

// hosts lists what Kild publishes now, sorted (tests, logs).
func (x *exposure) hosts() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]string, 0, len(x.st.Hosts))
	for h := range x.st.Hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// ---- Exposure status and test ----

// ExposureStatus is what Settings › Networking shows for this exposure: the
// tailnet's name generated names go under, the certificate budget and the
// problems with their fixes. Base calls it under its own lock: only x.mu here.
func (x *exposure) ExposureStatus() *ingressv1.ExposureStatus {
	c := x.cfg.Get()
	dom := x.domain()
	limit, warn := c.limits()
	x.mu.Lock()
	defer x.mu.Unlock()
	es := &ingressv1.ExposureStatus{CertificateLimit: uint32(limit)}
	if dom != "" {
		es.GeneratedBases = []string{dom}
	}
	add := func(sev, host string, err error) { es.Problems = append(es.Problems, toProblem(sev, host, err)) }
	n, next := budget(x.st.Certificates, time.Now())
	es.CertificatesWeek = uint32(n)
	if x.global != nil {
		add("error", "", x.global)
		return es
	}
	self := x.status.FQDN()
	if x.status != nil && x.status.Self != nil && len(x.status.Self.Tags) == 0 {
		add("warning", "", untagged("", self))
	}
	if !c.hasCredentials() {
		add("warning", "", &tailscale.Problem{Code: "manual_services", What: "Kild can't define Tailscale Services: no API credentials",
			Why: "every name other than " + cmp.Or(self, "this machine's own") + " is a Tailscale Service that must be defined and approved before it answers, so an admin does both by hand for each new name",
			Fix: scopeHelp + ". Or define each Service in the admin console › Services (endpoint tcp:443, tag " + defaultServiceTag + ") and approve this host",
		})
	}
	if x.apiErr != nil {
		add("error", "", x.apiErr)
	}
	if x.policy != nil {
		add("warning", "", x.policy)
	}
	switch {
	case n >= limit:
		es.NextCertificateMs = next.UnixMilli()
		add("error", "", &tailscale.Problem{Code: "certificates_full", What: fmt.Sprintf("Kild published %d new Tailscale Service names in 7 days, the limit of %d", n, limit),
			Why: "Let's Encrypt issues 50 new certificates a week per registered domain, and the whole tailnet is one (ts.net is a public suffix); published names keep working",
			Fix: "New names wait until a slot frees up at " + next.UTC().Format("Mon 2 Jan 15:04 MST") + "; reuse published names or publish through the router or Cloudflare until then"})
	case n >= warn:
		add("warning", "", &tailscale.Problem{Code: "certificates_low", What: fmt.Sprintf("%d of %d new certificates used this week", n, limit),
			Why: "each new Tailscale Service name needs a certificate, and Let's Encrypt allows the tailnet 50 a week",
			Fix: "Reuse published names where you can; at the limit Kild refuses new ones until the oldest is 7 days old (" + next.UTC().Format("Mon 2 Jan 15:04 MST") + ")"})
	}
	for _, h := range slices.Sorted(maps.Keys(x.errs)) {
		if err := x.errs[h]; err != nil && tailscale.Code(err) != "tagged" {
			add("error", h, err)
		}
	}
	return es
}

func toProblem(sev, host string, err error) *ingressv1.Problem {
	out := &ingressv1.Problem{Severity: sev, Host: host, Code: "failed", What: err.Error()}
	var p *tailscale.Problem
	if errors.As(err, &p) {
		out.Code, out.What, out.Why, out.Fix, out.Command = strings.ReplaceAll(p.Code, "-", "_"), p.What, p.Why, p.Fix, p.Command
	}
	return out
}

// test backs "Test connection" for raw, the config being edited. It reads
// only: tailscaled's status, the Service list and the policy file.
func (x *exposure) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	res := &componentv1.TestConfigResponse{Ok: true}
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return &componentv1.TestConfigResponse{Message: err.Error()}
	}
	start := time.Now()
	step := func(id, name, state, msg string, err error) {
		s := &componentv1.TestStep{Id: id, Name: name, State: state, Ok: state != "error", Message: msg, DurationMs: time.Since(start).Milliseconds()}
		var p *tailscale.Problem
		switch {
		case errors.As(err, &p):
			s.Message, s.Fix, s.Command = cmp.Or(msg, p.What+": "+p.Why), p.Fix, p.Command
		case err != nil:
			s.Message = cmp.Or(msg, err.Error())
		}
		res.Steps = append(res.Steps, s)
		if state == "error" && res.Ok {
			res.Ok, res.Message = false, s.Message
		}
		start = time.Now()
	}
	limit, warn := c.limits()
	cl := tailscale.Client{CLI: c.CLIPath, Socket: c.Socket, Timeout: time.Duration(cmp.Or(c.CmdSeconds, defaultCmdSeconds)) * time.Second}
	st, err := cl.Status(ctx)
	if err == nil {
		err = st.Up()
	}
	if err != nil {
		step("tailscaled", "Tailscale is up", "error", "", err)
		for _, s := range [][2]string{{"https", "HTTPS certificates"}, {"tagged", "Machine is tagged"}, {"credentials", "Tailscale API"}, {"auto_approve", "Services are approved automatically"}} {
			step(s[0], s[1], "skipped", "needs Tailscale up first", nil)
		}
	} else {
		step("tailscaled", "Tailscale is up", "ok", "logged in as "+st.FQDN(), nil)
		if err := st.HTTPS(); err != nil {
			step("https", "HTTPS certificates", "error", "", err)
		} else {
			step("https", "HTTPS certificates", "ok", "the tailnet issues certificates to this machine", nil)
		}
		tags := []string(nil)
		if st.Self != nil {
			tags = st.Self.Tags
		}
		if len(tags) == 0 {
			step("tagged", "Machine is tagged", "error", "", untagged("", st.FQDN()))
		} else {
			step("tagged", "Machine is tagged", "ok", "tagged "+strings.Join(tags, ", "), nil)
		}
		a := c.newAPI()
		if a == nil {
			step("credentials", "Tailscale API", "warn", "no API credentials: an admin defines and approves each new Service name by hand", &tailscale.Problem{Fix: scopeHelp})
			step("auto_approve", "Services are approved automatically", "skipped", "needs API credentials", nil)
		} else if defs, err := a.services(ctx); err != nil {
			step("credentials", "Tailscale API", "error", "", err)
			step("auto_approve", "Services are approved automatically", "skipped", "needs the Tailscale API", nil)
		} else {
			mine := 0
			for _, d := range defs {
				if d.Comment == x.marker() {
					mine++
				}
			}
			step("credentials", "Tailscale API", "ok", fmt.Sprintf("the API answers: %d Services in the tailnet, %d defined by this Kild", len(defs), mine), nil)
			rules, err := a.autoApprovers(ctx)
			switch {
			case err != nil:
				step("auto_approve", "Services are approved automatically", "warn", "Kild can't read the policy file ("+tailscale.Code(err)+"), so it can't tell", &tailscale.Problem{
					Fix: "Add the scope policy_file:read to the OAuth client, or check the policy file has this", Command: snippet(c.serviceTags(), tags)})
			case covers(rules, "", c.serviceTags(), tags):
				step("auto_approve", "Services are approved automatically", "ok", "autoApprovers.services approves this host for Kild's service tags", nil)
			default:
				step("auto_approve", "Services are approved automatically", "warn", "each new name waits for an admin's approval: the policy file's autoApprovers.services doesn't cover this host's tags", &tailscale.Problem{
					Fix: "Add this to the policy file (admin console › Access controls, https://login.tailscale.com/admin/acls)", Command: snippet(c.serviceTags(), tags)})
			}
		}
	}
	x.mu.Lock()
	n, next := budget(x.st.Certificates, time.Now())
	x.mu.Unlock()
	msg := fmt.Sprintf("%d of %d new certificates used in the last 7 days", n, limit)
	switch {
	case n >= limit:
		step("certificates", "Certificates left this week", "error", msg+"; new names wait until "+next.UTC().Format("Mon 2 Jan 15:04 MST"), &tailscale.Problem{
			Fix: "Reuse published names, or publish through the router or Cloudflare until then"})
	case n >= warn:
		step("certificates", "Certificates left this week", "warn", msg, &tailscale.Problem{Fix: "Reuse published names where you can: Let's Encrypt allows the tailnet 50 new certificates a week"})
	default:
		step("certificates", "Certificates left this week", "ok", msg, nil)
	}
	if res.Ok {
		res.Message = "Ready to publish on the tailnet"
	}
	return res
}
