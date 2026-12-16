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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/internal/base"
	"github.com/lu2000luk/kild/plugins/internal/reclaim"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "n/cf"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	APIToken       string `json:"apiToken"`
	Zone           string `json:"zone"`
	RouterURL      string `json:"routerUrl"`
	Connector      string `json:"connector"`
	Cloudflared    string `json:"cloudflaredPath"`
	TunnelName     string `json:"tunnelName"`
	DeepNames      bool   `json:"allowDeepNames"`
	APIBase        string `json:"apiBase"`
	RetrySeconds   int    `json:"retrySeconds"`
	TimeoutSeconds int    `json:"requestTimeoutSeconds"`
	RestartSeconds int    `json:"restartSeconds"`
	StatusMillis   int    `json:"statusMillis"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Cloudflare Tunnel",
  "properties": {
    "apiToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API token",
      "description": "A Cloudflare API token with Zone → Zone → Read and Zone → DNS → Edit on the zone, and Account → Cloudflare Tunnel → Edit. Create it at dash.cloudflare.com → My Profile → API Tokens.",
      "x-ui": {"group": "Cloudflare", "order": 1, "widget": "password"}},
    "zone": {"type": "string", "default": "", "title": "Zone",
      "description": "The domain on Cloudflare that services are published under, like example.com. Services get names one level below it (app.example.com).",
      "x-ui": {"group": "Cloudflare", "order": 2, "placeholder": "example.com"}},
    "connector": {"type": "string", "enum": ["process", "external"], "default": "process", "title": "Connector",
      "description": "process: Kild runs cloudflared itself. external: you run cloudflared (or the Cloudflare container) with the tunnel token yourself.",
      "x-ui": {"group": "Tunnel", "order": 10, "widget": "radio"}},
    "routerUrl": {"type": "string", "default": "http://127.0.0.1:80", "title": "Router address",
      "description": "Where the tunnel sends requests: the router's plain-HTTP side on this host. The Host header is kept, so the router picks the service.",
      "x-ui": {"group": "Tunnel", "order": 11, "advanced": true}},
    "cloudflaredPath": {"type": "string", "default": "cloudflared", "title": "cloudflared command",
      "description": "Install it from developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads (Debian or Ubuntu: the pkg.cloudflare.com apt repository).",
      "x-ui": {"group": "Tunnel", "order": 12, "advanced": true}},
    "tunnelName": {"type": "string", "default": "", "title": "Tunnel name",
      "description": "Empty: kild-<instance>. Only used when the tunnel is first created.", "x-ui": {"group": "Tunnel", "order": 13, "advanced": true}},
    "allowDeepNames": {"type": "boolean", "default": false, "title": "Allow deeper names",
      "description": "Allow names two or more levels below the zone (a.b.example.com). Cloudflare's free certificate covers one level only, so these need Advanced Certificate Manager.",
      "x-ui": {"group": "Tunnel", "order": 14, "advanced": true}},
    "retrySeconds": {"type": "integer", "default": 30, "minimum": 5, "maximum": 3600, "title": "Retry after a failure",
      "x-ui": {"group": "Timing", "order": 20, "unit": "s", "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 20, "minimum": 1, "maximum": 300, "title": "Cloudflare API timeout",
      "x-ui": {"group": "Timing", "order": 21, "unit": "s", "advanced": true}},
    "restartSeconds": {"type": "integer", "default": 5, "minimum": 1, "maximum": 600, "title": "Restart cloudflared after",
      "description": "Wait before starting cloudflared again when it exits.", "x-ui": {"group": "Timing", "order": 22, "unit": "s", "advanced": true}},
    "statusMillis": {"type": "integer", "default": 1000, "minimum": 100, "maximum": 60000, "title": "Status refresh",
      "x-ui": {"group": "Timing", "order": 23, "unit": "ms", "advanced": true}},
    "apiBase": {"type": "string", "default": "https://api.cloudflare.com/client/v4", "title": "API base URL",
      "x-ui": {"group": "Timing", "order": 24, "advanced": true}}
  }
}`)

type persisted struct {
	ZoneName  string `json:"zoneName"`
	ZoneID    string `json:"zoneId"`
	AccountID string `json:"accountId"`
	TunnelID  string `json:"tunnelId"`
}

type exposure struct {
	*base.Base
	env  *sdk.Env
	cfg  sdk.Config[Config]
	file state.File
	conn *connector

	mu          sync.Mutex
	st          persisted
	hostErr     map[string]string // host → why it is not published
	hostOK      map[string]bool   // host → its DNS record points at the tunnel
	tunnelState string            // the tunnel's status as Cloudflare reports it
	kick        chan struct{}
	stop        chan struct{}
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
	x := &exposure{env: env, file: state.New(env.StateDir, "tunnel.json"), hostErr: map[string]string{}, hostOK: map[string]bool{},
		kick: make(chan struct{}, 1), stop: make(chan struct{})}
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
	return x, nil
}

func (x *exposure) plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ingress", Role: "exposure", Version: "0.1.0", DisplayName: "Cloudflare Tunnel", Icon: "cloud",
			Description:    "Publishes services through a Cloudflare Tunnel: reachable from the internet with no open port on this host.",
			Contracts:      map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"exposure.tunnel", "tls.edge"},
		},
		Configure: x.configure,
		Validate: func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
			return validateConfig(raw)
		},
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
	return d
}

func (x *exposure) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := x.cfg.Set(raw)
	if err != nil {
		return err
	}
	x.mu.Lock()
	if !strings.EqualFold(x.st.ZoneName, c.Zone) { // another zone: look it up again
		x.st.ZoneName, x.st.ZoneID = c.Zone, ""
	}
	start := !x.running
	x.running = true
	x.mu.Unlock()
	if start {
		go x.loop()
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
	x.once.Do(func() { close(x.stop) })
	x.conn.stop()
	x.Close()
}

func (x *exposure) healthy(context.Context) error { return nil }

func (x *exposure) api() *api {
	c := x.cfg.Get()
	return newAPI(c.APIBase, c.APIToken, time.Duration(max(1, c.TimeoutSeconds))*time.Second)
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
			apply = x.Err() != nil // only a failed table is sent again; Cloudflare rate-limits its API
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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
	c := x.cfg.Get()
	if c.APIToken == "" || c.Zone == "" {
		return errors.New("n/cf is not set up: set \"API token\" and \"Zone\" in Settings → Components → n/cf (" + tokenHelp + ")")
	}
	a := x.api()
	x.mu.Lock()
	st := x.st
	x.mu.Unlock()
	if st.ZoneID == "" || st.AccountID == "" {
		z, err := a.zone(ctx, c.Zone)
		if err != nil {
			return err
		}
		st.ZoneName, st.ZoneID, st.AccountID = c.Zone, z.ID, z.Account.ID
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

	hosts := x.hosts(s)
	rules := make([]ingressRule, 0, len(hosts)+1)
	for _, h := range hosts {
		r := ingressRule{Hostname: h, Service: c.RouterURL}
		if !strings.HasPrefix(h, "*.") {
			r.OriginRequest = map[string]any{"httpHostHeader": h}
		}
		rules = append(rules, r)
	}
	rules = append(rules, ingressRule{Service: "http_status:404"}) // the catch-all Cloudflare requires
	if err := a.putConfig(ctx, st.AccountID, st.TunnelID, rules); err != nil {
		return fmt.Errorf("set the tunnel's routes: %w", err)
	}
	hostErr, hostOK, err := x.syncDNS(ctx, a, st, hosts)
	if err != nil {
		return err
	}
	x.mu.Lock()
	x.hostErr, x.hostOK = hostErr, hostOK
	x.mu.Unlock()

	if c.Connector == "process" {
		tok, err := a.tunnelToken(ctx, st.AccountID, st.TunnelID)
		if err != nil {
			return fmt.Errorf("get the tunnel token for cloudflared: %w", err)
		}
		if err := x.conn.ensure(c.Cloudflared, tok, time.Duration(max(1, c.RestartSeconds))*time.Second); err != nil {
			return err
		}
	} else {
		x.conn.stop()
	}
	return nil
}

// syncDNS makes one proxied CNAME per host, never touching records Kild did not make.
func (x *exposure) syncDNS(ctx context.Context, a *api, st persisted, hosts []string) (map[string]string, map[string]bool, error) {
	recs, err := a.records(ctx, st.ZoneID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the zone's DNS records: %w", err)
	}
	target := st.TunnelID + ".cfargotunnel.com"
	tag := x.tag()
	byName := map[string][]record{}
	for _, r := range recs {
		byName[strings.ToLower(r.Name)] = append(byName[strings.ToLower(r.Name)], r)
	}
	want := map[string]bool{}
	hostErr, hostOK := map[string]string{}, map[string]bool{}
	for _, h := range hosts {
		want[h] = true
		var mine *record
		foreign := ""
		for i, r := range byName[h] {
			if r.Comment == tag {
				mine = &byName[h][i]
			} else {
				foreign = r.Type
			}
		}
		switch {
		case foreign != "":
			hostErr[h] = fmt.Sprintf("%s already has a %s record in Cloudflare that Kild did not make, and Kild never changes those: delete it in the Cloudflare dashboard (DNS → Records), or pick another name", h, foreign)
		case mine == nil:
			if err := a.createRecord(ctx, st.ZoneID, record{Type: "CNAME", Name: h, Content: target, Proxied: true, Comment: tag, TTL: 1}); err != nil {
				hostErr[h] = "create the DNS record: " + err.Error()
				continue
			}
			hostOK[h] = true
		case mine.Type != "CNAME" || !strings.EqualFold(mine.Content, target) || !mine.Proxied:
			if err := a.updateRecord(ctx, st.ZoneID, record{ID: mine.ID, Type: "CNAME", Name: h, Content: target, Proxied: true, Comment: tag, TTL: 1}); err != nil {
				hostErr[h] = "update the DNS record: " + err.Error()
				continue
			}
			hostOK[h] = true
		default:
			hostOK[h] = true
		}
	}
	for _, r := range recs {
		if r.Comment == tag && !want[strings.ToLower(r.Name)] {
			if err := a.deleteRecord(ctx, st.ZoneID, r.ID); err != nil {
				x.env.Logger.Warn("remove a DNS record no route uses", "name", r.Name, "err", err)
			}
		}
	}
	return hostErr, hostOK, nil
}

func (x *exposure) Status(rt *ingressv1.HttpRoute) *ingressv1.RouteStatus {
	x.mu.Lock()
	defer x.mu.Unlock()
	st := &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, CertificateReady: true, UpstreamHealthy: rt.RedirectTo != "" || live(rt)}
	for _, h := range rt.Hosts {
		h = strings.ToLower(h)
		hs := &ingressv1.HostStatus{Host: h, DnsReady: x.hostOK[h], CertificateReady: true, Message: x.hostErr[h]}
		if !hs.DnsReady && hs.Message == "" {
			hs.Message = "publishing the DNS record"
		}
		if hs.Message != "" && st.Message == "" {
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
			return "waiting for cloudflared to connect: run it with this tunnel's token (cloudflared tunnel run --token …; the token is in the Cloudflare dashboard → Zero Trust → Networks → Tunnels)"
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
