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
//     and the Service defined and approved in the admin console. Services
//     can't use Funnel.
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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
	CLIPath       string `json:"cliPath"`
	Socket        string `json:"socket"`
	CmdSeconds    int    `json:"commandTimeoutSeconds"`
	RetrySeconds  int    `json:"retrySeconds"`
	StatusMillis  int    `json:"statusMillis"`
}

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
      "description": "Where tailscaled sends requests: the router's plain-HTTP side on this host.", "x-ui": {"group": "Host", "order": 10, "advanced": true}},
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
      "x-ui": {"group": "Host", "order": 15, "unit": "ms", "advanced": true}}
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
}

type exposure struct {
	*base.Base
	env  *sdk.Env
	cfg  sdk.Config[Config]
	file state.File

	mu     sync.Mutex
	st     persisted
	want   map[string]bool
	errs   map[string]error // per host: nil once published
	global error            // tailscaled itself (nil: fine)
	status *tailscale.Status
	kick   chan struct{}
	stop   chan struct{}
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
		kick: make(chan struct{}, 1), stop: make(chan struct{})}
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
	return x, nil
}

func (x *exposure) plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ingress", Role: "exposure", Version: "0.2.0", DisplayName: "Tailscale", Icon: "network",
			Description:    "Publishes services on your tailnet (and optionally the internet with Funnel) through this host's Tailscale, with no open port on this host.",
			Contracts:      map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 2, LiveReload: true,
			Provides: []string{"exposure.tailnet", "exposure.funnel", "tls.tailnet"},
		},
		Configure: x.configure,
		Validate: func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
			return validateConfig(raw)
		},
		Migrate: func(_ context.Context, _ uint32, raw json.RawMessage) (json.RawMessage, []string, error) {
			return tailscale.DropKeys(raw, v1Keys...)
		},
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
	return d
}

func (x *exposure) configure(ctx context.Context, raw json.RawMessage) error {
	if _, err := x.cfg.Set(raw); err != nil {
		return err
	}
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
	return tailscale.Client{CLI: c.CLIPath, Socket: c.Socket, Timeout: time.Duration(max(1, c.CmdSeconds)) * time.Second}
}

func (x *exposure) router() string {
	return strings.TrimSuffix(strings.TrimSpace(x.cfg.Get().RouterURL), "/")
}

// worker reconciles on every Apply and every retrySeconds: it notices drift
// (tailscaled restarted, someone removed a handler) and retries failures.
func (x *exposure) worker() {
	for {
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
	x.mu.Unlock()
	if err != nil {
		x.setAll(want, err)
		return
	}

	dom := x.domain()
	self := st.FQDN()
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
	for h := range want {
		if errs[h] != nil {
			continue
		}
		errs[h] = x.publish(ctx, cl, st, sc, h, dom, own, target, c.Funnel)
	}
	x.mu.Lock()
	x.st.Hosts = own
	saveErr := x.file.Save(&x.st)
	x.errs = errs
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
			return &tailscale.Problem{Code: "tagged", What: host + " needs a Tailscale Service, and this machine isn't tagged",
				Why: "Tailscale publishes names other than the machine's own (" + self + ") as Services, which only tagged machines may host; then define " + svc +
					" in the admin console › Services (endpoint tcp:443) and approve this host",
				Fix:     "Tag the machine (if it asks you to repeat your other settings, add the flags it prints), or publish " + self + " instead",
				Command: "sudo tailscale up --advertise-tags=tag:kild"}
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
			hs.DnsReady, hs.CertificateReady, hs.Message = false, tailscale.Code(err) != "https", err.Error()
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
