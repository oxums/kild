// Package cf is n/cf: an exposure (D88) that publishes services through a
// Cloudflare Tunnel, so they are reachable with no public port open on the
// host. The router stays in front: every published host is forwarded to the
// router's plain-HTTP side with its Host header kept, so router rules,
// pages and access logs work the same as with a public router (the Coolify
// and Dokploy setups do the same: tunnel → http://localhost:80).
//
// It drives Cloudflare's API with a scoped token: it creates a remotely
// managed tunnel once, replaces the tunnel's ingress rules with the routes it
// is given (PUT …/cfd_tunnel/{id}/configurations, ending with a 404
// catch-all), and keeps one proxied CNAME per host pointing at
// <tunnel>.cfargotunnel.com. It only ever changes DNS records it made
// (marked in the record's comment) and refuses hosts that already have
// other records. The connector, cloudflared, runs as a child process with the
// tunnel token, or externally.
package cf

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/ingress/internal/base"
	"github.com/lu2000luk/kild/plugins/ingress/internal/front"
	"github.com/lu2000luk/kild/plugins/internal/reclaim"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "n/cf"

var accountIDRe = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	APIToken  string `json:"apiToken"`
	Zone      string `json:"zone"`
	RouterURL string `json:"routerUrl"`
	Connector string `json:"connector"`
	// D140: the origin front cloudflared sends requests to.
	OriginListen   string   `json:"originListen"`
	OriginSources  []string `json:"originSources"`
	OriginHeader   int      `json:"originHeaderSeconds"`
	Cloudflared    string   `json:"cloudflaredPath"`
	TunnelName     string   `json:"tunnelName"`
	DeepNames      bool     `json:"allowDeepNames"`
	APIBase        string   `json:"apiBase"`
	RetrySeconds   int      `json:"retrySeconds"`
	TimeoutSeconds int      `json:"requestTimeoutSeconds"`
	RestartSeconds int      `json:"restartSeconds"`
	StatusMillis   int      `json:"statusMillis"`
	// D126: generated names under one wildcard ("*.apps.example.com").
	Wildcard        string `json:"wildcard"`
	ReplaceWildcard bool   `json:"replaceWildcardRecord"`
	HaveCertificate bool   `json:"haveCertificate"`
	CertCheckMins   int    `json:"certCheckMinutes"`
	RecordWarn      int    `json:"recordWarn"`
	// D137: the admin made the * record; Kild never writes DNS.
	DNSFree   bool   `json:"dnsFree"`
	AccountID string `json:"accountId"`
	// D168: cloudflared's tunnel settings, what it reports, and request timing.
	Protocol         string `json:"protocol"`
	EdgeIPVersion    string `json:"edgeIpVersion"`
	Region           string `json:"region"`
	LogLevel         string `json:"cloudflaredLogLevel"`
	RTTWarnMillis    int    `json:"rttWarnMillis"`
	KeepAliveConns   int    `json:"originKeepAliveConnections"`
	KeepAliveSeconds int    `json:"originKeepAliveSeconds"`
	ServerTiming     *bool  `json:"serverTiming"`     // nil: on
	PageRetry        *int   `json:"pageRetrySeconds"` // nil: front.DefaultRetry
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Cloudflare Tunnel",
  "properties": {
    "apiToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API token",
      "description": "A Cloudflare API token with Zone → Zone → Read and Zone → DNS → Edit on the zone, and Account → Cloudflare Tunnel → Edit; add Zone → SSL and Certificates → Read so Kild can check the wildcard's certificate. Create it at dash.cloudflare.com → My Profile → API Tokens.",
      "x-ui": {"group": "Cloudflare", "order": 1, "widget": "password"}},
    "zone": {"type": "string", "default": "", "title": "Zone",
      "description": "The domain on Cloudflare that services are published under, like example.com. Services get names one level below it (app.example.com).",
      "x-ui": {"group": "Cloudflare", "order": 2, "placeholder": "example.com"}},
    "accountId": {"type": "string", "default": "", "title": "Account ID",
      "description": "Only needed in DNS-free mode when the token can't read the zone and sees more than one account: the 32-character id in the dashboard's address (dash.cloudflare.com/<account id>) or on the zone's Overview page. Empty: Kild takes it from the zone, or from the only account the token sees.",
      "x-ui": {"group": "Cloudflare", "order": 3, "advanced": true, "placeholder": "0123456789abcdef0123456789abcdef"}},
    "connector": {"type": "string", "enum": ["process", "external"], "default": "process", "title": "Connector",
      "description": "process: Kild runs cloudflared itself. external: you run cloudflared (or the Cloudflare container) with the tunnel token yourself.",
      "x-ui": {"group": "Tunnel", "order": 10, "widget": "radio"}},
    "routerUrl": {"type": "string", "default": "http://127.0.0.1:80", "title": "Router address",
      "description": "Where the tunnel's origin front forwards requests: the router's plain-HTTP side on this host. The Host header is kept, so the router picks the service.",
      "x-ui": {"group": "Tunnel", "order": 11, "advanced": true}},
    "originListen": {"type": "string", "default": "127.0.0.1:0", "title": "Origin front address",
      "description": "Where this tunnel's origin front listens: cloudflared sends every request here, and the front alone forwards them to the router with this tunnel's token, so a request counts as Cloudflare's only if cloudflared sent it. Port 0: a free port, kept across restarts. With an external connector on another machine, use an address of this host that machine reaches (like 10.0.0.2:8443) and add the machine to originSources.",
      "x-ui": {"group": "Tunnel", "order": 15, "advanced": true, "placeholder": "127.0.0.1:0"}},
    "originSources": {"type": "array", "items": {"type": "string"}, "default": ["127.0.0.1/32", "::1/128"], "title": "cloudflared connects from",
      "description": "Addresses (CIDR) allowed to reach the origin front: this host by default. Add the address of an external cloudflared.",
      "x-ui": {"group": "Tunnel", "order": 16, "advanced": true}},
    "originHeaderSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Origin front header timeout",
      "description": "How long the origin front waits for a request's headers from cloudflared.", "x-ui": {"group": "Timing", "order": 25, "unit": "s", "advanced": true}},
    "cloudflaredPath": {"type": "string", "default": "cloudflared", "title": "cloudflared command",
      "description": "Install it from developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads (Debian or Ubuntu: the pkg.cloudflare.com apt repository).",
      "x-ui": {"group": "Tunnel", "order": 12, "advanced": true}},
    "tunnelName": {"type": "string", "default": "", "title": "Tunnel name",
      "description": "Empty: kild-<instance>. Only used when the tunnel is first created.", "x-ui": {"group": "Tunnel", "order": 13, "advanced": true}},
    "allowDeepNames": {"type": "boolean", "default": false, "title": "Allow deeper names",
      "description": "Allow names two or more levels below the zone (a.b.example.com). Cloudflare's free certificate covers one level only, so these need Advanced Certificate Manager.",
      "x-ui": {"group": "Tunnel", "order": 14, "advanced": true}},
    "wildcard": {"type": "string", "default": "", "title": "Wildcard for generated names",
      "description": "One name pattern like *.apps.example.com (or *.example.com). Kild keeps one DNS record and one tunnel rule for every name under it, so a new generated name needs no Cloudflare call; names take one label (web-ab12.apps.example.com). A pattern deeper than the zone needs a Cloudflare certificate that covers it (Advanced Certificate Manager). Empty: one DNS record per name.",
      "x-ui": {"group": "Generated names", "order": 30, "placeholder": "*.apps.example.com"}},
    "dnsFree": {"type": "boolean", "default": false, "title": "I made the * record myself (DNS-free)",
      "description": "Kild never creates, changes or deletes DNS records: you create one proxied CNAME for the wildcard (like *.apps.example.com → <tunnel id>.cfargotunnel.com; Settings › Networking › Publishing shows the exact record), and Kild publishes only names one label under it. The token then needs only Account → Cloudflare Tunnel → Edit; add Zone → Zone → Read and Zone → DNS → Read so Kild can check the record. Records Kild made before stay until you delete them; turning this off makes Kild manage them again.",
      "x-ui": {"group": "Generated names", "order": 29}},
    "replaceWildcardRecord": {"type": "boolean", "default": false, "title": "Replace a wildcard record Kild didn't make",
      "description": "Turn a * record that already exists at the wildcard (one Kild didn't make, like an A record from before the tunnel) into the tunnel's record. Set from the confirm dialog in Settings › Networking › Publishing, which shows the record. Off: Kild leaves it alone and gives each name its own record.",
      "x-ui": {"group": "Generated names", "order": 31, "advanced": true}},
    "haveCertificate": {"type": "boolean", "default": false, "title": "I have a certificate for the wildcard",
      "description": "Only used when the API token can't read certificate packs (Zone → SSL and Certificates → Read): you confirm Cloudflare has an edge certificate covering the wildcard, so Kild publishes names under it anyway. Giving the token that permission lets Kild check instead.",
      "x-ui": {"group": "Generated names", "order": 32, "advanced": true}},
    "certCheckMinutes": {"type": "integer", "default": 60, "minimum": 1, "maximum": 10080, "title": "Certificate check every",
      "description": "How often Kild checks that Cloudflare has a certificate for the wildcard.",
      "x-ui": {"group": "Generated names", "order": 33, "unit": "min", "advanced": true}},
    "recordWarn": {"type": "integer", "default": 150, "minimum": 1, "maximum": 1000000, "title": "Warn at DNS records",
      "description": "Warn when the zone holds this many DNS records, Kild's or not (Free zones allow 200).",
      "x-ui": {"group": "Generated names", "order": 34, "advanced": true}},
    "retrySeconds": {"type": "integer", "default": 30, "minimum": 5, "maximum": 3600, "title": "Retry after a failure",
      "x-ui": {"group": "Timing", "order": 20, "unit": "s", "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 20, "minimum": 1, "maximum": 300, "title": "Cloudflare API timeout",
      "x-ui": {"group": "Timing", "order": 21, "unit": "s", "advanced": true}},
    "restartSeconds": {"type": "integer", "default": 5, "minimum": 1, "maximum": 600, "title": "Restart cloudflared after",
      "description": "Wait before starting cloudflared again when it exits.", "x-ui": {"group": "Timing", "order": 22, "unit": "s", "advanced": true}},
    "statusMillis": {"type": "integer", "default": 1000, "minimum": 100, "maximum": 60000, "title": "Status refresh",
      "x-ui": {"group": "Timing", "order": 23, "unit": "ms", "advanced": true}},
    "apiBase": {"type": "string", "default": "https://api.cloudflare.com/client/v4", "title": "API base URL",
      "x-ui": {"group": "Timing", "order": 24, "advanced": true}},
    "protocol": {"type": "string", "enum": ["auto", "quic", "http2"], "default": "auto", "title": "Tunnel protocol",
      "description": "How cloudflared reaches Cloudflare's edge. auto: QUIC, falling back to HTTP/2 only when UDP can't connect at all. If requests are slow and the tunnel's round trip or packet loss is high, a network that shapes UDP may be the cause: try http2 and compare.",
      "x-ui": {"group": "Tunnel", "order": 17, "advanced": true, "widget": "radio"}},
    "edgeIpVersion": {"type": "string", "enum": ["auto", "4", "6"], "default": "4", "title": "Edge IP version",
      "description": "Which IP version cloudflared uses to reach the edge. auto picks what the host's DNS resolves first.",
      "x-ui": {"group": "Tunnel", "order": 18, "advanced": true, "widget": "radio"}},
    "region": {"type": "string", "enum": ["", "us"], "default": "", "title": "Edge region",
      "description": "Empty: Cloudflare's global network, the nearest location. us: only data centers in the United States (for data-locality rules; slower from elsewhere).",
      "x-ui": {"group": "Tunnel", "order": 19, "advanced": true}},
    "cloudflaredLogLevel": {"type": "string", "enum": ["debug", "info", "warn", "error"], "default": "info", "title": "cloudflared log level",
      "description": "What cloudflared writes to n/cf's logs. Kild reads the tunnel's connections and metrics address from its info lines: warn or error hide them, so the tunnel's round trip is not shown.",
      "x-ui": {"group": "Tunnel", "order": 20, "advanced": true}},
    "rttWarnMillis": {"type": "integer", "default": 150, "minimum": 1, "maximum": 60000, "title": "Warn at tunnel round trip",
      "description": "Raise a problem when cloudflared's QUIC round trip to the edge is above this. A healthy tunnel to a nearby location is usually under 50 ms.",
      "x-ui": {"group": "Timing", "order": 26, "unit": "ms", "advanced": true}},
    "originKeepAliveConnections": {"type": "integer", "default": 100, "minimum": 1, "maximum": 10000, "title": "Router connections kept open",
      "description": "Idle connections the origin front keeps to the router, so requests skip a new connection (cloudflared keeps 100 to the front).",
      "x-ui": {"group": "Timing", "order": 27, "advanced": true}},
    "originKeepAliveSeconds": {"type": "integer", "default": 90, "minimum": 1, "maximum": 3600, "title": "Router connection idle time",
      "description": "How long an idle connection from the origin front to the router stays open.",
      "x-ui": {"group": "Timing", "order": 28, "unit": "s", "advanced": true}},
    "pageRetrySeconds": {"type": "integer", "default": 5, "minimum": 0, "maximum": 3600, "title": "Outage page checks again after",
      "description": "While the router does not answer, visitors see a page that looks again by itself after this long (sent as Retry-After too). 0: it does not.",
      "x-ui": {"group": "Timing", "order": 29, "unit": "s", "advanced": true}},
    "serverTiming": {"type": "boolean", "default": true, "title": "Server-Timing header",
      "description": "Answers carry Server-Timing: kild-front;dur=<ms>, the time from the request reaching this tunnel's origin front to the router's answer. Subtract it from what the browser or curl measures to get the time spent in Cloudflare and the tunnel. Durations only: no names, ids or addresses. Visitors see it too; turn it off to hide it.",
      "x-ui": {"group": "Tunnel", "order": 21, "advanced": true}}
  }
}`)

type persisted struct {
	ZoneName  string `json:"zoneName"`
	ZoneID    string `json:"zoneId"`
	AccountID string `json:"accountId"`
	TunnelID  string `json:"tunnelId"`
	RulesHash string `json:"rulesHash,omitempty"` // of the tunnel id and the last ingress rules Cloudflare accepted
}

type exposure struct {
	*base.Base
	env   *sdk.Env
	cfg   sdk.Config[Config]
	file  state.File
	conn  *connector
	front *front.Front // the only address cloudflared sends to (D140)

	mu          sync.Mutex
	st          persisted
	hostErr     map[string]string // host → why it is not published
	hostOK      map[string]bool   // host → its DNS record points at the tunnel
	hostNote    map[string]string // host → what to know though it is published (DNS-free: unverified)
	wildRecord  string            // DNS-free: the * record's state (ok, missing, wrong, unknown)
	tunnelState string            // the tunnel's status as Cloudflare reports it
	cert        certCheck         // the wildcard's certificate, last checked
	dnsProblems []*ingressv1.Problem
	recTotal    int // DNS records in the zone at the last sync
	recKild     int // of those, Kild's
	kick        chan struct{}
	stop        chan struct{}
	life        context.Context // ends at close, so an apply in flight stops early
	endLife     context.CancelFunc
	loopDone    chan struct{} // closed when loop returns; nil before it starts
	once        sync.Once
	running     bool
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
	x := &exposure{env: env, file: state.New(env.StateDir, "tunnel.json"), hostErr: map[string]string{}, hostOK: map[string]bool{}, hostNote: map[string]string{},
		kick: make(chan struct{}, 1), stop: make(chan struct{})}
	x.life, x.endLife = context.WithCancel(context.Background())
	if err := x.file.Load(&x.st); err != nil {
		return nil, err
	}
	b, err := base.New(env, x, func() base.Options {
		return base.Options{StatusEvery: time.Duration(max(100, x.cfg.Get().StatusMillis)) * time.Millisecond}
	})
	if err != nil {
		return nil, err
	}
	x.Base = b
	x.conn = newConnector(env.Logger)
	x.front = front.New(front.Cloudflare, env.StateDir, env.Logger)
	return x, nil
}

func (x *exposure) plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ingress", Role: "exposure", Version: "0.1.0", DisplayName: "Cloudflare Tunnel", Icon: "cloud",
			Description:    "Publishes services through a Cloudflare Tunnel: reachable from the internet with no open port on this host.",
			Contracts:      map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 3, LiveReload: true,
			Provides:     []string{"exposure.tunnel", "tls.edge"},
			Requirements: []require.Requirement{hostreq.Cloudflared},
		},
		Configure: x.configure,
		Validate: func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
			return validateConfig(raw)
		},
		// 1 → 2 (D126) and 2 → 3 (D168) only add keys, which take their defaults.
		Migrate: func(_ context.Context, _ uint32, raw json.RawMessage) (json.RawMessage, []string, error) {
			return raw, nil, nil
		},
		Test: x.test,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(ingressv1connect.NewIngressServiceHandler(x, opts...))
		},
		Health: x.healthy,
		Close:  x.close,
	}
}

func validateConfig(raw json.RawMessage) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	var c Config
	if json.Unmarshal(raw, &c) != nil {
		return d
	}
	if c.Zone != "" && !base.ValidHost(c.Zone) || strings.HasPrefix(c.Zone, "*") {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/zone", Code: "format", Message: fmt.Sprintf("%q is not a domain like example.com", c.Zone)})
	}
	if u, err := url.Parse(c.RouterURL); c.RouterURL != "" && (err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "") {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/routerUrl", Code: "format", Message: "the router address is a URL like http://127.0.0.1:80"})
	}
	d.Errors = append(d.Errors, front.ValidateConfig(c.OriginListen, c.OriginSources)...)
	if code, msg := checkWildcard(c.Wildcard, c.Zone); code != "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/wildcard", Code: code, Message: msg})
	} else if c.DNSFree && wildcardBase(c.Wildcard) == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/wildcard", Code: "required", Message: fmt.Sprintf(
			"DNS-free mode (\"I made the * record myself\") needs a wildcard: Kild publishes only names under the * record you made. Set \"Wildcard for generated names\" (like *.apps.%s), or turn DNS-free off so Kild makes a record per name", zoneOr(c.Zone))})
	}
	if id := strings.TrimSpace(c.AccountID); id != "" && !accountIDRe.MatchString(id) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/accountId", Code: "format", Message: fmt.Sprintf(
			"%q is not a Cloudflare account ID: it is 32 letters a-f and digits, the part after dash.cloudflare.com/ in the dashboard's address. Leave it empty to let Kild find it", id)})
	}
	return d
}

func (x *exposure) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := x.cfg.Set(raw)
	if err != nil {
		return err
	}
	if err := x.front.Configure(c.RouterURL, c.OriginSources); err != nil {
		return err
	}
	if err := x.front.Listen(c.OriginListen, time.Duration(max(1, c.OriginHeader))*time.Second); err != nil {
		return err
	}
	x.front.Tune(c.KeepAliveConns, time.Duration(c.KeepAliveSeconds)*time.Second, c.ServerTiming == nil || *c.ServerTiming, front.RetryOr(c.PageRetry))
	x.mu.Lock()
	if !strings.EqualFold(x.st.ZoneName, c.Zone) { // another zone: look it up again
		x.st.ZoneName, x.st.ZoneID = c.Zone, ""
	}
	start := !x.running
	x.running = true
	done := make(chan struct{})
	if start {
		x.loopDone = done
	}
	x.mu.Unlock()
	if start {
		go func() { defer close(done); x.loop() }()
	}
	x.poke()
	return nil
}

func (x *exposure) poke() {
	select {
	case x.kick <- struct{}{}:
	default:
	}
}

func (x *exposure) close() {
	x.once.Do(func() { close(x.stop); x.endLife() })
	x.mu.Lock()
	done := x.loopDone
	x.mu.Unlock()
	if done != nil { // let an apply in flight finish before the state dir goes
		<-done
	}
	x.conn.stop()
	x.front.Close()
	x.Close()
}

func (x *exposure) healthy(context.Context) error { return nil }

func (x *exposure) api() *api {
	return apiFor(x.cfg.Get())
}

// loop applies the table again after failures and follows the tunnel's health.
func (x *exposure) loop() {
	for {
		c := x.cfg.Get()
		wait := time.Duration(max(5, c.RetrySeconds)) * time.Second
		apply := false
		select {
		case <-x.stop:
			return
		case <-x.kick:
			apply = true
		case <-time.After(wait):
			// only a failed table, a due certificate check or a DNS-free * record still missing is sent again; Cloudflare rate-limits its API
			apply = x.Err() != nil || x.certDue() || x.recordDue()
		}
		ctx, cancel := context.WithTimeout(x.life, 2*time.Minute)
		if apply {
			if err := x.Restore(ctx); err != nil {
				x.env.Logger.Warn("publishing through the tunnel failed; retrying", "err", err, "in", wait)
			}
		}
		x.refreshHealth(ctx)
		cancel()
	}
}

func (x *exposure) refreshHealth(ctx context.Context) {
	x.mu.Lock()
	acc, id := x.st.AccountID, x.st.TunnelID
	x.mu.Unlock()
	if acc == "" || id == "" {
		return
	}
	t, err := x.api().getTunnel(ctx, acc, id)
	x.mu.Lock()
	defer x.mu.Unlock()
	if err != nil {
		x.tunnelState = ""
		return
	}
	x.tunnelState = t.Status
}

// ---- Driver ----

func (x *exposure) Capabilities() *ingressv1.Capabilities {
	var suffixes []string
	if z := x.cfg.Get().Zone; z != "" {
		suffixes = []string{z}
	}
	return &ingressv1.Capabilities{
		Role: ingressv1.Role_ROLE_EXPOSURE,
		// The edge terminates TLS with Cloudflare's certificate whatever the route asks.
		TlsModes:      []ingressv1.TlsMode{ingressv1.TlsMode_TLS_MODE_AUTO, ingressv1.TlsMode_TLS_MODE_OFF},
		WildcardHosts: true, Websockets: true, HostSuffixes: suffixes,
	}
}

func (x *exposure) Check(s *ingressv1.RouteSnapshot) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	base.CheckCommon(s, d)
	c := x.cfg.Get()
	zone := strings.ToLower(strings.Trim(c.Zone, "."))
	wb := wildcardBase(c.Wildcard)
	for i, rt := range s.GetHttpRoutes() {
		for j, h := range rt.Hosts {
			hp := fmt.Sprintf("/httpRoutes/%d/hosts/%d", i, j)
			h = strings.ToLower(h)
			switch {
			case !base.ValidHost(h):
			case zone == "":
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: hp, Code: "zone", Message: "n/cf has no zone yet: set \"Zone\" in its settings (Settings → Components → n/cf)"})
			case !base.HostUnder(h, zone):
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: hp, Code: "zone", Message: fmt.Sprintf("%s is outside the zone %s this tunnel publishes: pick a name ending in .%s, or add another n/cf instance for that zone", h, zone, zone)})
			case h == zone:
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: hp, Code: "apex", Message: fmt.Sprintf("Kild publishes names below %s, not the apex itself (it usually holds your website): use a name like app.%s", zone, zone)})
			case covered(h, wb):
				// One label under the wildcard: its record and rule are the wildcard's.
				// The certificate is checked in Apply and shown per host, so a fixed
				// certificate needs no new table.
			case c.DNSFree:
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: hp, Code: "dns_free", Message: outsideWildcard(h, wb)})
			case !c.DeepNames && strings.Count(strings.TrimSuffix(h, "."+zone), ".") > 0:
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: hp, Code: "depth", Message: fmt.Sprintf("%s is two or more levels below %s, which Cloudflare's free certificate does not cover: use one level (like %s.%s), or turn on \"Allow deeper names\" if you have Advanced Certificate Manager", h, zone, strings.ReplaceAll(strings.TrimSuffix(h, "."+zone), ".", "-"), zone)})
			}
		}
	}
	return d
}

func (x *exposure) hosts(s *ingressv1.RouteSnapshot) []string {
	seen := map[string]bool{}
	var out []string
	for _, rt := range s.GetHttpRoutes() {
		for _, h := range rt.Hosts {
			h = strings.ToLower(h)
			if !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (x *exposure) tag() string { return "managed by Kild (" + ID + " " + x.env.InstanceID + ")" }

// Apply publishes s: the tunnel, its ingress rules, the DNS records and the connector.
func (x *exposure) Apply(ctx context.Context, s *ingressv1.RouteSnapshot) error {
	x.front.Set(x.hosts(s), s) // first, so the front serves the new names as soon as Cloudflare does
	c := x.cfg.Get()
	if c.APIToken == "" || c.Zone == "" {
		return errors.New("n/cf is not set up: set \"API token\" and \"Zone\" in Settings → Components → n/cf (" + tokenHelp + ")")
	}
	if c.DNSFree && wildcardBase(c.Wildcard) == "" {
		return fmt.Errorf("n/cf is in DNS-free mode (\"I made the * record myself\") but has no wildcard, so it can publish nothing: set one in Settings › Networking › Publishing (like *.apps.%s), or turn DNS-free off", zoneOr(c.Zone))
	}
	a := x.api()
	x.mu.Lock()
	st := x.st
	x.mu.Unlock()
	zoneWhy := "" // DNS-free with a token that can't see the zone: why
	if st.ZoneID == "" || st.AccountID == "" {
		z, err := a.zone(ctx, c.Zone)
		switch {
		case err == nil:
			st.ZoneName, st.ZoneID, st.AccountID = c.Zone, z.ID, z.Account.ID
		case c.DNSFree && zoneHidden(err):
			// D137: a tunnel-only token sees no zone; the tunnel needs only the account.
			acc, aerr := resolveAccount(ctx, a, c, err)
			if aerr != nil {
				return aerr
			}
			st.ZoneName, st.ZoneID, st.AccountID = c.Zone, "", acc
			zoneWhy = fmt.Sprintf("the token can't see the zone %s (it has no Zone → Zone → Read on it)", c.Zone)
		default:
			return err
		}
	}
	if st.TunnelID != "" {
		if _, err := a.getTunnel(ctx, st.AccountID, st.TunnelID); err != nil && strings.Contains(err.Error(), "HTTP 404") {
			x.env.Logger.Warn("the tunnel is gone from Cloudflare; creating a new one", "tunnel", st.TunnelID)
			st.TunnelID = ""
		}
	}
	if st.TunnelID == "" {
		name := c.TunnelName
		if name == "" {
			name = "kild-" + x.env.InstanceID
		}
		t, err := a.createTunnel(ctx, st.AccountID, name)
		if err != nil {
			return fmt.Errorf("create the tunnel: %w", err)
		}
		st.TunnelID = t.ID
	}
	x.mu.Lock()
	x.st = st
	err := x.file.Save(&x.st)
	x.mu.Unlock()
	if err != nil {
		return fmt.Errorf("save the tunnel id: %w", err)
	}

	wb := wildcardBase(c.Wildcard)
	var others, cov []string
	var outside []string // DNS-free: names the * record can't serve (Check refuses them first)
	for _, h := range x.hosts(s) {
		switch {
		case covered(h, wb):
			cov = append(cov, h)
		case c.DNSFree:
			outside = append(outside, h)
		default:
			others = append(others, h)
		}
	}
	origin := x.front.URL()
	if origin == "" {
		return errors.New("n/cf's origin front is not listening, so cloudflared would have nowhere to send requests; its config was not applied: open n/cf in Settings › Components for the reason (originListen)")
	}
	rules := make([]ingressRule, 0, len(others)+2)
	for _, h := range others {
		r := ingressRule{Hostname: h, Service: origin}
		if !strings.HasPrefix(h, "*.") {
			r.OriginRequest = map[string]any{"httpHostHeader": h}
		}
		rules = append(rules, r)
	}
	if wb != "" {
		// Sent even with no name under it yet, so a new generated name needs no
		// Cloudflare call. No httpHostHeader: cloudflared keeps the visitor's Host.
		rules = append(rules, ingressRule{Hostname: "*." + wb, Service: origin})
	}
	rules = append(rules, ingressRule{Service: "http_status:404"}) // the catch-all Cloudflare requires
	if err := x.putRules(ctx, a, st, rules); err != nil {
		return err
	}
	if wb != "" && x.certDue() {
		x.checkCert(ctx, a, st.ZoneID, wb)
	}
	var res dnsResult
	if c.DNSFree {
		res = x.verifyDNS(ctx, a, st, cov, wb, zoneWhy)
		for _, h := range outside {
			res.hostErr[h] = outsideWildcard(h, wb)
		}
	} else if res, err = x.syncDNS(ctx, a, st, others, cov, wb, c.ReplaceWildcard); err != nil {
		return err
	}
	if msg := x.certHostError(); msg != "" {
		for _, h := range cov {
			if res.hostErr[h] == "" {
				res.hostErr[h] = msg
			}
		}
	}
	x.mu.Lock()
	x.hostErr, x.hostOK, x.dnsProblems, x.recTotal, x.recKild = res.hostErr, res.hostOK, res.problems, res.total, res.kild
	x.hostNote, x.wildRecord = res.hostNote, res.wildcard
	x.mu.Unlock()

	if c.Connector == "process" {
		tok, err := a.tunnelToken(ctx, st.AccountID, st.TunnelID)
		if err != nil {
			return fmt.Errorf("get the tunnel token for cloudflared: %w", err)
		}
		run := runOpts{path: c.Cloudflared, token: tok, env: tunnelEnv(c)}
		if err := x.conn.ensure(run, time.Duration(max(1, c.RestartSeconds))*time.Second, time.Duration(max(100, c.StatusMillis))*time.Millisecond); err != nil {
			return err
		}
	} else {
		x.conn.stop()
	}
	return nil
}

// putRules replaces the tunnel's ingress rules, unless Cloudflare already
// has exactly these (the hash covers the tunnel id, so a new tunnel gets them).
func (x *exposure) putRules(ctx context.Context, a *api, st persisted, rules []ingressRule) error {
	raw, _ := json.Marshal(rules)
	sum := sha256.Sum256(append([]byte(st.TunnelID+"\n"), raw...))
	hash := hex.EncodeToString(sum[:])
	x.mu.Lock()
	same := x.st.RulesHash == hash
	x.mu.Unlock()
	if same {
		return nil
	}
	if err := a.putConfig(ctx, st.AccountID, st.TunnelID, rules); err != nil {
		return fmt.Errorf("set the tunnel's routes: %w", err)
	}
	x.mu.Lock()
	x.st.RulesHash = hash
	err := x.file.Save(&x.st)
	x.mu.Unlock()
	if err != nil {
		return fmt.Errorf("save the tunnel's rules hash: %w", err)
	}
	return nil
}

type dnsResult struct {
	hostErr  map[string]string // host → why it is not published
	hostOK   map[string]bool   // host → its DNS record (or the wildcard's) points at the tunnel
	problems []*ingressv1.Problem
	total    int               // records in the zone
	kild     int               // of those, Kild's
	hostNote map[string]string // DNS-free: published but unverified, and why
	wildcard string            // DNS-free: the * record's state
}

// syncDNS makes one proxied CNAME per name in others, plus one for the
// wildcard that serves every covered host, never touching records Kild did not
// make (unless replace allows the foreign * record). Creates run before
// deletes, so a host moving onto the wildcard is never without a record.
func (x *exposure) syncDNS(ctx context.Context, a *api, st persisted, others, cov []string, wb string, replace bool) (dnsResult, error) {
	recs, err := a.records(ctx, st.ZoneID)
	if err != nil {
		return dnsResult{}, fmt.Errorf("read the zone's DNS records: %w", err)
	}
	c := x.cfg.Get()
	target := st.TunnelID + ".cfargotunnel.com"
	tag := x.tag()
	byName := map[string][]record{}
	res := dnsResult{hostErr: map[string]string{}, hostOK: map[string]bool{}, total: len(recs)}
	for _, r := range recs {
		byName[strings.ToLower(r.Name)] = append(byName[strings.ToLower(r.Name)], r)
		if r.Comment == tag {
			res.kild++
		}
	}
	created := 0
	quotaMsg := func(err error) string {
		if !overQuota(err) {
			return ""
		}
		return fmt.Sprintf("Cloudflare refused a new DNS record: the zone is at its record quota (200 on Free; it holds %d, Kild owns %d of them). %s Cloudflare said: %v",
			res.total+created, res.kild+created, quotaFix(wb), err)
	}
	// ensure makes h's record Kild's proxied CNAME to the tunnel; adopt is a
	// foreign record to turn into it. It answers why it failed, or "".
	ensure := func(h string, mine, adopt *record) string {
		want := record{Type: "CNAME", Name: h, Content: target, Proxied: true, Comment: tag, TTL: 1}
		switch {
		case mine == nil && adopt == nil:
			if err := a.createRecord(ctx, st.ZoneID, want); err != nil {
				if q := quotaMsg(err); q != "" {
					res.problems = appendOnce(res.problems, &ingressv1.Problem{Code: "record_quota", Severity: "error", What: "Cloudflare refused a new DNS record: the zone is at its record quota",
						Why: fmt.Sprintf("Free zones allow 200 records (Pro and above 3,500); records other Cloudflare services make count too. The zone holds %d, Kild owns %d.", res.total+created, res.kild+created),
						Fix: quotaFix(wb), Command: "wildcard"})
					return q
				}
				return "create the DNS record: " + err.Error()
			}
			created++
		case mine == nil || mine.Type != "CNAME" || !strings.EqualFold(mine.Content, target) || !mine.Proxied:
			if mine == nil {
				mine = adopt
			}
			want.ID = mine.ID
			if err := a.updateRecord(ctx, st.ZoneID, want); err != nil {
				return "update the DNS record: " + err.Error()
			}
		}
		return ""
	}
	split := func(h string) (mine *record, foreign []record) {
		for i, r := range byName[h] {
			if r.Comment == tag {
				mine = &byName[h][i]
			} else {
				foreign = append(foreign, r)
			}
		}
		return mine, foreign
	}
	want := map[string]bool{}
	exact, fallback := others, false
	if wb != "" {
		wn := "*." + wb
		want[wn] = true
		mine, foreign := split(wn)
		wildOK := false
		switch {
		case mine == nil && len(foreign) == 1 && pointsAt(foreign[0], target):
			// The admin's own record (D137: left from DNS-free mode) already serves the tunnel: keep it as it is.
			wildOK = true
		case len(foreign) > 0 && !replace:
			// Kild never changes it unasked: exact records beat a wildcard, so each covered name gets one.
			exact, fallback = append(append([]string{}, others...), cov...), true
			res.problems = append(res.problems, foreignWildcardProblem(wn, foreign))
		case len(foreign) > 0 && mine == nil:
			// The admin confirmed replacing it: the first record becomes Kild's, the rest
			// at that name go (a CNAME cannot share its name with other records).
			for _, r := range foreign[1:] {
				if err := a.deleteRecord(ctx, st.ZoneID, r.ID); err != nil {
					x.env.Logger.Warn("remove a * record being replaced", "name", r.Name, "type", r.Type, "err", err)
				}
			}
			if msg := ensure(wn, nil, &foreign[0]); msg != "" {
				for _, h := range cov {
					res.hostErr[h] = "replace the wildcard record " + wn + ": " + msg
				}
			} else {
				wildOK = true
			}
		case len(foreign) > 0:
			for _, h := range cov {
				res.hostErr[h] = fmt.Sprintf("%s has a %s record Kild did not make next to Kild's own, so Cloudflare cannot serve the wildcard through the tunnel: delete it in Cloudflare (DNS › Records)", wn, foreign[0].Type)
			}
		default:
			if msg := ensure(wn, mine, nil); msg != "" {
				for _, h := range cov {
					res.hostErr[h] = "the wildcard record " + wn + ": " + msg
				}
			} else {
				wildOK = true
			}
		}
		if wildOK {
			for _, h := range cov {
				want[h] = false
				if _, foreign := split(h); len(foreign) > 0 && h != wn {
					res.hostErr[h] = fmt.Sprintf("%s has a %s record Kild did not make, and an exact record wins over the wildcard, so this name never reaches the tunnel: delete it in Cloudflare (DNS › Records), or pick another name", h, foreign[0].Type)
					res.problems = append(res.problems, &ingressv1.Problem{Code: "record_shadowed", Severity: "error", Host: h,
						What: fmt.Sprintf("%s has a %s record Kild did not make", h, foreign[0].Type),
						Why:  "An exact DNS record wins over the wildcard, so this name never reaches the tunnel.",
						Fix:  "Delete it in Cloudflare (DNS › Records), or pick another name."})
					continue
				}
				res.hostOK[h] = true
			}
		} else if !fallback {
			for _, h := range cov { // keep their old exact records until the wildcard exists
				want[h] = true
			}
		}
	}
	for _, h := range exact {
		want[h] = true
		mine, foreign := split(h)
		if len(foreign) > 0 {
			res.hostErr[h] = fmt.Sprintf("%s already has a %s record in Cloudflare that Kild did not make, and Kild never changes those: delete it in the Cloudflare dashboard (DNS → Records), or pick another name", h, foreign[0].Type)
			continue
		}
		if msg := ensure(h, mine, nil); msg != "" {
			res.hostErr[h] = msg
			continue
		}
		res.hostOK[h] = true
	}
	for _, r := range recs {
		if r.Comment == tag && !want[strings.ToLower(r.Name)] {
			if err := a.deleteRecord(ctx, st.ZoneID, r.ID); err != nil {
				x.env.Logger.Warn("remove a DNS record no route uses", "name", r.Name, "err", err)
				continue
			}
			res.kild--
			res.total--
		}
	}
	res.total += created
	res.kild += created
	if res.total >= cmp.Or(c.RecordWarn, defaultRecordWarn) {
		res.problems = append(res.problems, &ingressv1.Problem{Code: "record_count", Severity: "warning",
			What: fmt.Sprintf("The zone holds %d DNS records (Kild's: %d)", res.total, res.kild),
			Why:  "Cloudflare caps records per zone (200 on Free, 3,500 on Pro and above); at the cap no new name can be published.",
			Fix:  quotaFix(wb) + " The warning level is n/cf's \"Warn at DNS records\" (recordWarn).", Command: "recordWarn"})
	}
	return res, nil
}

func (x *exposure) Status(rt *ingressv1.HttpRoute) *ingressv1.RouteStatus {
	x.mu.Lock()
	defer x.mu.Unlock()
	st := &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, CertificateReady: true, UpstreamHealthy: rt.RedirectTo != "" || live(rt)}
	for _, h := range rt.Hosts {
		h = strings.ToLower(h)
		hs := &ingressv1.HostStatus{Host: h, DnsReady: x.hostOK[h], CertificateReady: true, Message: cmp.Or(x.hostErr[h], x.hostNote[h])}
		if !hs.DnsReady && hs.Message == "" {
			hs.Message = "publishing the DNS record"
		}
		if (!hs.DnsReady || x.hostErr[h] != "") && st.Message == "" { // a note alone keeps the route ready
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, h+": "+hs.Message
			if x.hostErr[h] != "" {
				st.State = ingressv1.RouteState_ROUTE_STATE_ERROR
			}
		}
		st.Hosts = append(st.Hosts, hs)
		st.PublicUrls = append(st.PublicUrls, "https://"+h+strings.TrimSuffix(rt.PathPrefix, "/"))
	}
	if st.State == ingressv1.RouteState_ROUTE_STATE_READY {
		if msg := x.connMessage(); msg != "" {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, msg
		}
	}
	if !st.UpstreamHealthy && st.Message == "" {
		st.Message = "no running deployment to send traffic to"
	}
	return st
}

// connMessage says why the tunnel is not carrying traffic yet. Callers hold x.mu.
func (x *exposure) connMessage() string {
	if x.cfg.Get().Connector == "process" {
		if msg := x.conn.problem(); msg != "" {
			return msg
		}
	}
	switch x.tunnelState {
	case "healthy", "degraded", "":
		return ""
	case "inactive":
		if x.cfg.Get().Connector == "external" {
			return "waiting for cloudflared to connect: run it with this tunnel's token and n/cf's tunnel settings (cloudflared tunnel " + tunnelFlags(x.cfg.Get()) + " run --token …; the token is in the Cloudflare dashboard → Zero Trust → Networks → Tunnels)"
		}
		return "waiting for cloudflared to connect"
	default:
		return "the tunnel is " + x.tunnelState + " in Cloudflare: check cloudflared's log (Settings → Components → n/cf → Logs)"
	}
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
