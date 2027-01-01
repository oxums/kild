// Package caddy is n/caddy, Kild's built-in router (docs/06-networking.md,
// "Ingress"): Caddy embedded in the process. It routes HTTP(S) by host and
// path to service endpoints, terminates TLS with automatic certificates
// (Caddy's local CA for *.localhost and other internal names, ACME — Let's
// Encrypt by default — for public ones), proxies TCP ports, checks that
// custom domains point at the service, and streams access logs in the fixed
// schema. It also plays n/regular, the exposure that binds the public ports
// 80 and 443 and runs ACME, since only one process can own those ports.
package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	caddyv2 "github.com/caddyserver/caddy/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	// The Caddy modules the generated config uses, and nothing else.
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/headers"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/logging"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/rewrite"
	_ "github.com/caddyserver/caddy/v2/modules/caddypki"
	"github.com/caddyserver/caddy/v2/modules/caddytls"
	_ "github.com/caddyserver/caddy/v2/modules/filestorage"
	_ "github.com/caddyserver/caddy/v2/modules/logging"

	"github.com/lu2000luk/kild/core/certs"
	rules "github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/internal/split"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "n/caddy"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	HTTPPort           int      `json:"httpPort"`
	HTTPSPort          int      `json:"httpsPort"`
	PortsOnly          bool     `json:"portsOnly"` // D436: neither of these two is opened
	BindHost           string   `json:"bindHost"`
	PublicIssuer       string   `json:"publicIssuer"`
	ACMECA             string   `json:"acmeCA"`
	ACMEEmail          string   `json:"acmeEmail"`
	ACMETrustedRoots   string   `json:"acmeTrustedRoots"`
	InternalSuffixes   []string `json:"internalSuffixes"`
	PlainHTTPSuffixes  []string `json:"plainHttpSuffixes"`
	InstallTrust       bool     `json:"installTrust"`
	StorageDir         string   `json:"storageDir"`
	DialTimeoutMillis  int      `json:"dialTimeoutMillis"`
	TLSHandshakeMillis int      `json:"tlsHandshakeMillis"` // D317: connections on the HTTPS port while a TCP route shares it
	FallbackMillis     int      `json:"fallbackFailMillis"` // D275: how long an unreachable first endpoint of a fallback target is skipped
	UDPIdleMillis      int      `json:"udpIdleTimeoutMillis"`
	UDPMaxSessions     int      `json:"udpMaxSessions"`
	UDPBufferBytes     int      `json:"udpMaxDatagramBytes"`
	L4ProbeMillis      int      `json:"l4ProbeMillis"`
	L4LogMillis        int      `json:"l4LogMillis"`
	GraceMillis        int      `json:"gracePeriodMillis"`
	DNSCheckSeconds    int      `json:"dnsCheckSeconds"`
	StatusMillis       int      `json:"statusIntervalMillis"`
	Backlog            int      `json:"accessLogBacklog"`
	BatchMillis        int      `json:"accessLogBatchMillis"`
	LogLevel           string   `json:"logLevel"`
	ServerTiming       *bool    `json:"serverTiming"` // D168; nil: on
	// On a machine whose certificates come from the core (D356, pushed.go).
	ChallengeTimeoutMillis int   `json:"challengeTimeoutMillis"`
	ChallengeMaxBytes      int64 `json:"challengeMaxBytes"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Caddy router",
  "properties": {
    "httpPort": {"type": "integer", "default": 80, "minimum": 1, "maximum": 65535, "title": "HTTP port",
      "description": "Plain HTTP: redirects to HTTPS and answers ACME HTTP-01 challenges. Ports below 1024 need root or CAP_NET_BIND_SERVICE.", "x-ui": {"group": "Ports", "order": 1}},
    "httpsPort": {"type": "integer", "default": 443, "minimum": 1, "maximum": 65535, "title": "HTTPS port", "x-ui": {"group": "Ports", "order": 2}},
    "portsOnly": {"type": "boolean", "default": false, "title": "TCP and UDP ports only",
      "description": "On a node that only carries ports of services: this router serves no websites and opens neither the HTTP nor the HTTPS port, so another web server on the machine can keep both. Kild sets it by itself.", "x-ui": {"group": "Ports", "order": 4, "advanced": true}},
    "bindHost": {"type": "string", "default": "", "title": "Listen address", "description": "Empty: every address of the host.", "x-ui": {"group": "Ports", "order": 3, "advanced": true}},
    "publicIssuer": {"type": "string", "enum": ["acme", "internal"], "default": "acme", "title": "Certificates for public domains",
      "description": "acme: from the ACME CA below (Let's Encrypt). internal: from Kild's local CA, for closed networks and tests.", "x-ui": {"group": "Certificates", "order": 10, "widget": "select"}},
    "acmeCA": {"type": "string", "default": "https://acme-v02.api.letsencrypt.org/directory", "title": "ACME directory",
      "description": "Use https://acme-staging-v02.api.letsencrypt.org/directory while testing, so mistakes do not count against Let's Encrypt's rate limits.", "x-ui": {"group": "Certificates", "order": 11, "widget": "url"}},
    "acmeEmail": {"type": "string", "default": "", "title": "ACME account email", "description": "Let's Encrypt writes here before a certificate expires unrenewed.", "x-ui": {"group": "Certificates", "order": 12, "widget": "email"}},
    "acmeTrustedRoots": {"type": "string", "default": "", "title": "ACME CA root (PEM file)", "description": "Only for a private ACME CA such as Pebble or step-ca.", "x-ui": {"group": "Certificates", "order": 13, "advanced": true}},
    "internalSuffixes": {"type": "array", "items": {"type": "string"}, "default": [".localhost", ".internal", ".test", ".local", ".lan", ".home.arpa"],
      "title": "Internal domain suffixes", "description": "Hosts ending in these get certificates from Kild's local CA, never from ACME.", "x-ui": {"group": "Certificates", "order": 14, "widget": "tags"}},
    "plainHttpSuffixes": {"type": "array", "items": {"type": "string"}, "default": [".localhost"],
      "title": "Also over plain HTTP", "description": "Hosts ending in these are served over plain HTTP too, with no redirect to HTTPS, so they open before the local CA is trusted. Browsers treat http://*.localhost as a secure context. Empty: always redirect to HTTPS.", "x-ui": {"group": "Certificates", "order": 14, "widget": "tags"}},
    "installTrust": {"type": "boolean", "default": false, "title": "Trust the local CA on this host",
      "description": "Install the local CA's root into this machine's trust store. Off: browsers warn until you trust <storage>/pki/authorities/local/root.crt yourself.", "x-ui": {"group": "Certificates", "order": 15, "advanced": true}},
    "storageDir": {"type": "string", "default": "", "title": "Certificate storage",
      "description": "Certificates and ACME accounts persist here, so restarts never hit rate limits. Empty: the component's state directory.", "x-ui": {"group": "Certificates", "order": 16, "advanced": true}},
    "challengeTimeoutMillis": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 120000, "title": "Challenge pass-on timeout",
      "description": "On a node: how long the server's router may take to answer a certificate challenge this router passes on to it. Let's Encrypt itself waits about 10 seconds.", "x-ui": {"group": "Certificates", "order": 17, "unit": "ms", "advanced": true}},
    "challengeMaxBytes": {"type": "integer", "default": 16384, "minimum": 256, "maximum": 1048576, "title": "Challenge answer limit",
      "description": "On a node: the longest answer to a certificate challenge that is passed back. A real one has about 90 bytes.", "x-ui": {"group": "Certificates", "order": 18, "unit": "bytes", "advanced": true}},
    "dialTimeoutMillis": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 120000, "title": "Upstream connect timeout", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "tlsHandshakeMillis": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 120000, "title": "TLS handshake timeout",
      "description": "While a public KV connection string shares the HTTPS port, a client gets this long to finish its TLS handshake.", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "fallbackFailMillis": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 600000, "title": "Fallback skip time",
      "description": "When the webhook inspector's recorder in front of a service cannot be reached, requests go straight to the service and the recorder is skipped this long before it is tried again.", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "serverTiming": {"type": "boolean", "default": true, "title": "Server-Timing header",
      "description": "Answers carry Server-Timing entries kild-router (time in this router) and kild-upstream (its wait for the service's headers), so you can tell Kild's time from the network's. Durations only: no names, ids or addresses. Visitors see it too. Per project or environment: the net.server_timing setting; this turns it off for every route of this router.", "x-ui": {"group": "Proxy", "order": 21, "advanced": true}},
    "udpIdleTimeoutMillis": {"type": "integer", "default": 60000, "minimum": 1000, "maximum": 3600000, "title": "UDP session idle timeout", "description": "A UDP client that sends and gets nothing for this long loses its session (and its pinned replica).", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "udpMaxSessions": {"type": "integer", "default": 1024, "minimum": 1, "maximum": 1000000, "title": "UDP sessions per port", "description": "Each UDP client (address and port) holds a socket and a buffer while it talks. New clients past this are dropped and counted, so a flood of fake sources can't exhaust the server.", "x-ui": {"group": "Proxy", "order": 20, "advanced": true}},
    "udpMaxDatagramBytes": {"type": "integer", "default": 16384, "minimum": 512, "maximum": 65535, "title": "UDP reply buffer", "description": "Largest reply datagram relayed whole (nginx's stream proxy_buffer_size; Envoy uses 1500). Larger ones are cut. Game and voice traffic stays under 1500.", "x-ui": {"group": "Proxy", "order": 20, "unit": "bytes", "advanced": true}},
    "l4ProbeMillis": {"type": "integer", "default": 10000, "minimum": 0, "maximum": 3600000, "title": "TCP endpoint check interval", "description": "How often the router connects to a replica behind a TCP port that is failing or untried, to report whether the app listens. Replicas that answered are not checked again, and these checks write nothing to the service's logs. 0: off.", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "l4LogMillis": {"type": "integer", "default": 10000, "minimum": 0, "maximum": 3600000, "title": "TCP/UDP failure log interval", "description": "At most one line per port in this time in the service's logs when somebody's connection can't reach the app.", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "gracePeriodMillis": {"type": "integer", "default": 30000, "minimum": 0, "maximum": 86400000, "title": "Reload grace period", "description": "After a route change, requests still running on the previous config get this long to finish before they are cut (Caddy's grace_period). 0: wait forever.", "x-ui": {"group": "Proxy", "order": 20, "unit": "ms", "advanced": true}},
    "dnsCheckSeconds": {"type": "integer", "default": 30, "minimum": 0, "maximum": 86400, "title": "Custom domain DNS check interval", "description": "At least 5 seconds. 0: off, and every domain counts as pointing here (on a node, where the server checks them).", "x-ui": {"group": "Proxy", "order": 21, "unit": "s"}},
    "statusIntervalMillis": {"type": "integer", "default": 1000, "minimum": 100, "maximum": 60000, "title": "Status refresh", "description": "How often route status is recomputed for WatchStatus.", "x-ui": {"group": "Proxy", "order": 22, "unit": "ms", "advanced": true}},
    "accessLogBacklog": {"type": "integer", "default": 500, "minimum": 0, "maximum": 100000, "title": "Access-log entries kept", "description": "Replayed to a new AccessLogs stream.", "x-ui": {"group": "Logs", "order": 30, "advanced": true}},
    "accessLogBatchMillis": {"type": "integer", "default": 250, "minimum": 10, "maximum": 10000, "title": "Access-log batching", "x-ui": {"group": "Logs", "order": 31, "unit": "ms", "advanced": true}},
    "logLevel": {"type": "string", "enum": ["DEBUG", "INFO", "WARN", "ERROR"], "default": "INFO", "title": "Caddy log level", "x-ui": {"group": "Logs", "order": 32, "widget": "select", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	r, err := newRouter(env)
	if err != nil {
		return nil, err
	}
	return r.plugin(), nil
}

func newRouter(env *sdk.Env) (*router, error) {
	r := &router{env: env, snapshot: &ingressv1.RouteSnapshot{}, l4: newL4Set(), udp: newUDPSet(), dns: map[string]certs.DNSStatus{},
		followers: map[chan *ingressv1.AccessLogEntry]map[string]bool{}, stop: make(chan struct{}), resolver: net.DefaultResolver}
	r.pushed.Store(newCertStore(r.snapshot))
	return r, r.load()
}

func (r *router) plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ingress", Role: "router", Version: "0.1.0", DisplayName: "Caddy router", Icon: "globe",
			Description:    "The built-in router: HTTPS with automatic certificates, TCP proxies, custom-domain checks and access logs. Also binds the public ports (n/regular).",
			DocsURL:        "https://github.com/oxums/kild/blob/master/docs/06-networking.md",
			Contracts:      map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"tls.auto", "tls.internal", "websockets", "sticky", "l4.tcp", "l4.udp", "access-logs", "exposure.regular"},
		},
		Configure: r.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(ingressv1connect.NewIngressServiceHandler(r, opts...))
		},
		Health: r.health,
		Close:  r.close,
	}
}

type router struct {
	ingressv1connect.UnimplementedIngressServiceHandler
	env      *sdk.Env
	cfg      sdk.Config[Config]
	resolver certs.Resolver

	mu       sync.Mutex
	snapshot *ingressv1.RouteSnapshot
	saved    bool // snapshot is on disk as it is
	loadErr  error
	loaded   bool
	l4       *l4Set
	udp      *udpSet
	dns      map[string]certs.DNSStatus // custom host → last check
	looping  bool
	// rejected are the routes of the last table left out because they are
	// invalid (route id → why), reported as ERROR statuses. One bad route
	// never keeps the others from being served (D78).
	rejected map[string]string

	// The log path never takes mu: Caddy logs from request goroutines, and a
	// reload holding mu waits for those requests to finish.
	endpoints atomic.Pointer[map[string]*ingressv1.Endpoint] // "route|address" → endpoint
	tracing   atomic.Pointer[map[string]*ingressv1.Tracing]  // route → what its spans record
	pushed    atomic.Pointer[certStore]                      // the certificates the core sent (pushed.go), read by handshakes
	logMu     sync.Mutex
	backlog   []*ingressv1.AccessLogEntry
	followers map[chan *ingressv1.AccessLogEntry]map[string]bool
	stop      chan struct{}
	stopOnce  sync.Once
}

func (r *router) storage() string {
	if d := r.cfg.Get().StorageDir; d != "" {
		return d
	}
	if r.env.StateDir != "" {
		return filepath.Join(r.env.StateDir, "caddy")
	}
	return filepath.Join(os.TempDir(), "kild-caddy-"+r.env.InstanceID)
}

func (r *router) configure(_ context.Context, raw json.RawMessage) error {
	if _, err := r.cfg.Set(raw); err != nil {
		return err
	}
	if cur := active.Load(); cur != nil && cur != r {
		if cur.env.InstanceID != r.env.InstanceID {
			return errors.New("only one built-in Caddy router can run per Kild process, and another instance is running: disable it first, or run this one on another node")
		}
		cur.close() // the same instance restarted in-process after a crash: take over its ports
	}
	active.Store(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.reload(); err != nil {
		// Keep running: TCP/UDP proxies don't need Caddy, and a restart can't fix
		// a port in use. Every web route reports the error (statuses, D78).
		r.env.Logger.Error("the router serves no web routes", "err", err)
	}
	if !r.looping {
		r.looping = true
		go r.dnsLoop()
	}
	r.env.Logger.Info("configured", "routes", len(r.snapshot.HttpRoutes), "l4", len(r.snapshot.L4Routes), "storage", r.storage())
	return nil
}

// reload renders the snapshot and swaps Caddy's config. Callers hold r.mu.
func (r *router) reload() error {
	c := r.cfg.Get()
	idx := map[string]*ingressv1.Endpoint{}
	for _, rt := range r.snapshot.HttpRoutes {
		for _, e := range rt.Endpoints {
			idx[rt.Id+"|"+e.Address] = e
			// Requests the router answers itself (rules, maintenance) belong to
			// the deployment serving the route, so they reach the service's logs.
			if idx[rt.Id+"|"] == nil && e.DeploymentId != "" && e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
				idx[rt.Id+"|"] = e
			}
		}
	}
	r.endpoints.Store(&idx)
	r.tracing.Store(tracings(r.snapshot.HttpRoutes))
	r.pushed.Store(newCertStore(r.snapshot))
	// TCP/UDP first: they don't depend on Caddy (D78) and never wait for its reload.
	var tcp, udp []*ingressv1.L4Route
	for _, rt := range r.snapshot.L4Routes {
		if rt.Protocol == "udp" {
			udp = append(udp, rt)
		} else {
			tcp = append(tcp, rt)
		}
	}
	o := l4Opts{bind: c.BindHost, dialMs: max(c.DialTimeoutMillis, 100), probeMs: c.L4ProbeMillis, logMs: c.L4LogMillis,
		udpIdleMs: max(c.UDPIdleMillis, 1000), udpMax: max(c.UDPMaxSessions, 1), udpBuf: max(c.UDPBufferBytes, 512), log: r.record}
	r.l4.apply(o, tcp)
	r.udp.apply(o, udp)
	cfg, err := c.caddyJSON(r.snapshot, r.storage())
	if err == nil {
		// Unchanged config: no reload (the 30 s resync sends the same table), so
		// idle keep-alive connections and in-flight requests are left alone.
		err = caddyv2.Load(cfg, false)
	}
	r.loadErr, r.loaded = explain(err, c), err == nil
	return r.loadErr
}

// explain turns a Caddy load failure into what happened and how to fix it.
func explain(err error, c *Config) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "address already in use") || strings.Contains(s, "Only one usage of each socket address"):
		return fmt.Errorf("the router cannot listen: another program already uses port %d or %d (nginx, Apache, another Caddy or a Docker container are typical). Find it with `ss -ltnp 'sport = :%d or sport = :%d'` and stop it, or change httpPort/httpsPort in the router's settings. Caddy said: %w",
			c.HTTPPort, c.HTTPSPort, c.HTTPPort, c.HTTPSPort, err)
	case strings.Contains(s, "permission denied"):
		return fmt.Errorf("the router may not listen on ports %d and %d: ports below 1024 need root. Run Kild as root (the systemd unit does), or `setcap cap_net_bind_service=+ep $(command -v kild)`, or use ports above 1023. Caddy said: %w",
			c.HTTPPort, c.HTTPSPort, err)
	}
	return fmt.Errorf("load the router config into Caddy: %w", err)
}

// health is always healthy once configured: a Caddy load error (a port in
// use, no privilege) is reported on every web route's status instead. Failing
// health made the supervisor restart the router, which stopped Caddy and
// closed every TCP/UDP listener: one HTTP problem took all routing down (D78).
func (r *router) health(context.Context) error { return nil }

func (r *router) close() {
	r.stopOnce.Do(func() { close(r.stop) })
	r.l4.close()
	r.udp.close()
	if active.CompareAndSwap(r, nil) {
		_ = caddyv2.Stop()
	}
}

// ---- persistence ----

func (r *router) statePath() string {
	if r.env.StateDir == "" {
		return ""
	}
	return filepath.Join(r.env.StateDir, "routes.json")
}

// load reads the last table, so a router serves it before the core is there,
// and while it is not. A newer version's fields are ignored; a damaged file is
// too, as the core sends the table again.
func (r *router) load() error {
	path := r.statePath()
	if path == "" {
		return nil
	}
	_ = os.Remove(path + ".tmp") // left by a power cut; it may hold keys
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, r.snapshot); err != nil {
		// Not the parser's words: they may quote a private key.
		r.env.Logger.Error("the saved route table is damaged, so it was deleted: this router serves nothing until the core sends the routes again, within a minute of being reachable", "file", path)
		r.snapshot = &ingressv1.RouteSnapshot{}
		return os.Remove(path)
	}
	r.saved = true
	return nil
}

// save writes the route table atomically, and to the disk before it takes the
// old one's place: a power cut leaves one or the other. Callers hold r.mu.
func (r *router) save() error {
	path := r.statePath()
	if path == "" || r.saved {
		return nil
	}
	data, _ := protojson.Marshal(r.snapshot)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(data)
		err = errors.Join(err, f.Sync(), f.Close())
	}
	if err == nil {
		err = state.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save the route table: %w (is the disk full or read-only?)", err)
	}
	r.saved = true
	return nil
}

// ---- validation ----

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validHost(h string) bool {
	h = strings.ToLower(h)
	if h == "" || len(h) > 253 {
		return false
	}
	for i, l := range strings.Split(h, ".") {
		if l == "*" && i == 0 {
			continue
		}
		if !label.MatchString(l) {
			return false
		}
	}
	return true
}

func (r *router) validate(s *ingressv1.RouteSnapshot) *componentv1.Diagnostics {
	c := r.cfg.Get()
	d := &componentv1.Diagnostics{}
	bad := func(path, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: msg})
	}
	ids := map[string]bool{}
	checkID := func(path, id string) {
		switch {
		case id == "":
			bad(path, "required", "route id is required")
		case ids[id]:
			bad(path, "duplicate", "route id "+id+" is used twice")
		}
		ids[id] = true
	}
	for i, rt := range s.GetHttpRoutes() {
		p := fmt.Sprintf("/httpRoutes/%d", i)
		checkID(p+"/id", rt.Id)
		if c.PortsOnly {
			bad(p+"/id", "ports-only", "this router carries TCP and UDP ports only (portsOnly in its settings), so it serves no websites")
			continue
		}
		if len(rt.Hosts) == 0 {
			bad(p+"/hosts", "required", "a route needs at least one host")
		}
		for j, h := range rt.Hosts {
			hp := fmt.Sprintf("%s/hosts/%d", p, j)
			switch {
			case strings.Contains(h, "*") && !strings.HasPrefix(h, "*.") || strings.Count(h, "*") > 1:
				bad(hp, "wildcard", "a wildcard must be the whole leftmost label, like *.example.com")
			case !validHost(h):
				bad(hp, "hostname", fmt.Sprintf("%q is not a valid hostname", h))
			case strings.HasPrefix(h, "*.") && !tlsOff(rt) && !c.internalHost(h) && !pushedHost(s, rt, h) && (!viaDNS01(rt) || !rules.Covers(rt.Tls.DnsWildcards, h)):
				bad(hp, "wildcard-tls", h+" needs a wildcard certificate, which takes ACME DNS-01: connect the domain's DNS provider in Kild, list the subdomains one by one, or serve it with TLS off")
			}
		}
		switch rt.GetTls().GetMode() {
		case ingressv1.TlsMode_TLS_MODE_UNSPECIFIED, ingressv1.TlsMode_TLS_MODE_AUTO, ingressv1.TlsMode_TLS_MODE_OFF:
		case ingressv1.TlsMode_TLS_MODE_PROVIDED:
			t := rt.GetTls()
			switch {
			case t.GetCertificatePem() == "" && (passesChallenges(s) || len(s.Certificates) > 0): // the core sends one, or will
			case t.GetCertificatePem() == "" || t.GetPrivateKeyPem() == "":
				bad(p+"/tls", "required", "TLS provided needs certificatePem and privateKeyPem: upload the certificate in Kild (project Settings → Certificates)")
			default: // Caddy refuses the whole table over one pair that does not fit
				if c, _ := readCert(&ingressv1.HostCertificate{CertificatePem: t.CertificatePem, PrivateKeyPem: t.PrivateKeyPem}); c == nil {
					bad(p+"/tls", "certificate", "the uploaded certificate cannot be read, or its private key belongs to another one: upload both again (project Settings → Certificates)")
				}
			}
		default:
			if !viaDNS01(rt) && !passesChallenges(s) {
				bad(p+"/tls/mode", "unsupported", fmt.Sprintf("n/caddy supports TLS auto, provided, off and DNS-01 with a provider; %s is not available yet", rt.GetTls().GetMode()))
			}
		}
		if _, err := routeRules(rt); err != nil {
			bad(p+"/rulesJson", "rules", "router rules: "+err.Error())
		}
		if _, err := gate.Parse(rt.GateJson); err != nil {
			bad(p+"/gateJson", "gate", err.Error())
		}
		if sec := rt.GetMaintenance().GetBypassSecret(); sec != "" && !rules.ValidBypassSecret(sec) {
			bad(p+"/maintenance/bypassSecret", "format", "the team-bypass secret must be 22-128 characters of A-Z a-z 0-9 - _ (the core makes these; switch maintenance off and on to get a new one)")
		}
		if rt.PathPrefix != "" && !strings.HasPrefix(rt.PathPrefix, "/") {
			bad(p+"/pathPrefix", "format", "a path prefix starts with /")
		}
		for _, sp := range split.Validate(rt.GetSplit()) { // release splits (D196)
			bad(p+sp.Path, sp.Code, sp.Message)
		}
	}
	if passesChallenges(s) {
		if _, port, err := net.SplitHostPort(s.ChallengeUpstream); err != nil || port == "" {
			bad("/challengeUpstream", "format", fmt.Sprintf("%q is not host:port of the router that asks for the certificates, like 203.0.113.7:80", s.ChallengeUpstream))
		}
	}
	// TCP and UDP ports are separate spaces: tcp/5000 and udp/5000 can both be published.
	ports := map[string]bool{}
	if !c.PortsOnly {
		ports["tcp/"+strconv.Itoa(c.HTTPPort)], ports["tcp/"+strconv.Itoa(c.HTTPSPort)] = true, true
	}
	for i, rt := range s.GetL4Routes() {
		p := fmt.Sprintf("/l4Routes/%d", i)
		checkID(p+"/id", rt.Id)
		key := rt.Protocol + "/" + strconv.Itoa(int(rt.Port))
		if rt.TlsTerminate {
			key = "sni/" + strings.ToLower(rt.ServerName)
		}
		switch {
		case rt.TlsTerminate:
			switch {
			case rt.Protocol != "tcp" || rt.Port != 0:
				bad(p+"/tlsTerminate", "unsupported", "TLS is terminated for TCP routes on the HTTPS port only: use protocol tcp and port 0")
			case !validHost(rt.ServerName) || strings.Contains(rt.ServerName, "*"):
				bad(p+"/serverName", "hostname", fmt.Sprintf("%q is not a hostname: a TLS-terminated TCP route is found by one exact server name", rt.ServerName))
			case ports[key] || slices.ContainsFunc(s.GetHttpRoutes(), func(h *ingressv1.HttpRoute) bool {
				return slices.ContainsFunc(h.Hosts, func(x string) bool { return strings.EqualFold(x, rt.ServerName) })
			}):
				bad(p+"/serverName", "conflict", rt.ServerName+" is already used by another route: pick another name")
			}
		case rt.Port == 0 || rt.Port > 65535:
			bad(p+"/port", "range", "port must be 1–65535")
		case ports[key]:
			bad(p+"/port", "conflict", fmt.Sprintf("%s port %d is already used by the router or another proxy: pick another", rt.Protocol, rt.Port))
		}
		ports[key] = true
		if rt.Protocol != "tcp" && rt.Protocol != "udp" {
			bad(p+"/protocol", "unsupported", `n/caddy proxies "tcp" and "udp" (TLS passthrough is not available yet)`)
		}
		if rt.ProxyProtocol && rt.Protocol == "udp" {
			bad(p+"/proxyProtocol", "unsupported", "the PROXY protocol header is sent on TCP ports only: turn it off for this UDP port")
		}
	}
	return d
}

// prune drops the routes validate finds wrong, so the rest is served: one
// invalid or conflicting route (a host typo, two services on one public
// port) must not freeze the whole table (D78). It returns the kept table and
// why each dropped route was dropped (by route id, or "httpRoutes[i]" when it has none).
func (r *router) prune(s *ingressv1.RouteSnapshot) (*ingressv1.RouteSnapshot, map[string]string) {
	d := r.validate(s)
	if len(d.Errors) == 0 {
		return s, nil
	}
	bad := map[string]map[int]string{"httpRoutes": {}, "l4Routes": {}}
	for _, e := range d.Errors {
		parts := strings.SplitN(strings.TrimPrefix(e.Path, "/"), "/", 3)
		if len(parts) < 2 || bad[parts[0]] == nil {
			continue
		}
		if i, err := strconv.Atoi(parts[1]); err == nil {
			if _, seen := bad[parts[0]][i]; !seen {
				bad[parts[0]][i] = e.Message
			}
		}
	}
	out := proto.Clone(s).(*ingressv1.RouteSnapshot)
	why := map[string]string{}
	name := func(list string, i int, id string) string {
		if id != "" {
			return id
		}
		return fmt.Sprintf("%s[%d]", list, i)
	}
	out.HttpRoutes = out.HttpRoutes[:0]
	for i, rt := range s.HttpRoutes {
		if msg, ok := bad["httpRoutes"][i]; ok {
			why[name("httpRoutes", i, rt.Id)] = "not served: " + msg
			continue
		}
		out.HttpRoutes = append(out.HttpRoutes, proto.Clone(rt).(*ingressv1.HttpRoute))
	}
	out.L4Routes = out.L4Routes[:0]
	for i, rt := range s.L4Routes {
		if msg, ok := bad["l4Routes"][i]; ok {
			why[name("l4Routes", i, rt.Id)] = "not listening: " + msg
			continue
		}
		out.L4Routes = append(out.L4Routes, proto.Clone(rt).(*ingressv1.L4Route))
	}
	return out, why
}

// holdersFirst puts first, among L4 routes that share a public port, the one
// serving it now, so prune drops the newcomer: two services that staged the
// same port never move a running service's traffic to the other (the later
// one gets the conflict error instead).
func holdersFirst(s, cur *ingressv1.RouteSnapshot) *ingressv1.RouteSnapshot {
	held := map[string]string{}
	key := func(rt *ingressv1.L4Route) string {
		return rt.Protocol + "/" + strconv.Itoa(int(rt.Port)) + "/" + strings.ToLower(rt.ServerName) // the name: routes that share the HTTPS port
	}
	for _, rt := range cur.GetL4Routes() {
		held[key(rt)] = rt.Id
	}
	holds := func(rt *ingressv1.L4Route) bool { return held[key(rt)] == rt.Id }
	if !slices.ContainsFunc(s.GetL4Routes(), holds) {
		return s
	}
	out := proto.Clone(s).(*ingressv1.RouteSnapshot)
	slices.SortStableFunc(out.L4Routes, func(a, b *ingressv1.L4Route) int {
		switch ha, hb := holds(a), holds(b); {
		case ha && !hb:
			return -1
		case hb && !ha:
			return 1
		}
		return 0
	})
	return out
}

// ---- status ----

// certReady reports whether Caddy serves a certificate for host: in its
// cache, not merely on disk, so a ready route really answers. Else why not, and
// whether waiting will not help (broken).
func (r *router) certReady(host string) (ready, broken bool, msg string) {
	if st := r.pushed.Load(); st.wants(host) {
		return st.state(host, time.Now())
	}
	msg = "issuing the certificate"
	app, err := caddyv2.ActiveContext().AppIfConfigured("tls")
	if err != nil {
		return false, false, msg
	}
	if t, ok := app.(*caddytls.TLS); ok && t.HasCertificateForSubject(host) {
		return true, false, ""
	}
	return false, false, msg
}

// certFile is where Caddy's file storage keeps a host's certificate.
func certFile(storage, host string) []string {
	name := strings.ReplaceAll(strings.ToLower(host), "*", "wildcard_")
	m, _ := filepath.Glob(filepath.Join(storage, "certificates", "*", name, name+".crt"))
	return m
}

func (r *router) publicURL(rt *ingressv1.HttpRoute, h string) string {
	c := r.cfg.Get()
	scheme, port, std := "https", c.HTTPSPort, 443
	if tlsOff(rt) {
		scheme, port, std = "http", c.HTTPPort, 80
	}
	u := scheme + "://" + h
	if port != std {
		u += ":" + strconv.Itoa(port)
	}
	if p := strings.TrimSuffix(rt.PathPrefix, "/"); p != "" {
		u += p
	}
	return u
}

// statuses computes every route's status. Callers hold r.mu.
func (r *router) statuses() []*ingressv1.RouteStatus {
	var out []*ingressv1.RouteStatus
	c := r.cfg.Get()
	for _, rt := range r.snapshot.HttpRoutes {
		st := &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_READY, CertificateReady: !tlsOff(rt),
			UpstreamHealthy: rt.RedirectTo != "" || len(liveEndpoints(rt.Endpoints)) > 0}
		for _, h := range rt.Hosts {
			hs := &ingressv1.HostStatus{Host: h, DnsReady: true}
			broken := false
			if rt.DnsTarget != "" && !strings.EqualFold(h, rt.DnsTarget) && c.DNSCheckSeconds > 0 {
				d, checked := r.dns[strings.ToLower(h)]
				hs.DnsReady = d.Ready
				switch {
				case !checked:
					hs.Message = "checking DNS"
				case !d.Ready:
					hs.Message = "waiting for DNS: " + d.Message
				}
			}
			if !tlsOff(rt) {
				var msg string
				hs.CertificateReady, broken, msg = r.certReady(h)
				if hs.Message == "" || broken {
					hs.Message = msg
				}
			}
			st.CertificateReady = st.CertificateReady && hs.CertificateReady
			switch {
			case broken && st.State != ingressv1.RouteState_ROUTE_STATE_ERROR:
				st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_ERROR, h+": "+hs.Message
			case hs.Message != "" && st.Message == "":
				st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, h+": "+hs.Message
			}
			st.Hosts = append(st.Hosts, hs)
			st.PublicUrls = append(st.PublicUrls, r.publicURL(rt, h))
		}
		if !st.UpstreamHealthy && st.Message == "" {
			st.Message = "no running deployment to send traffic to"
		}
		if r.loadErr != nil {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_ERROR, r.loadErr.Error()
		}
		out = append(out, st)
	}
	for _, rt := range r.snapshot.L4Routes {
		out = append(out, r.l4Status(rt, c))
	}
	for _, id := range slices.Sorted(maps.Keys(r.rejected)) {
		out = append(out, &ingressv1.RouteStatus{RouteId: id, State: ingressv1.RouteState_ROUTE_STATE_ERROR, Message: r.rejected[id]})
	}
	return out
}

// l4Status is an L4 route's status: ERROR when its port can't be opened,
// else READY with what the port saw (L4Status) and, when the app refused
// the last connect, why.
func (r *router) l4Status(rt *ingressv1.L4Route, c *Config) *ingressv1.RouteStatus {
	proto := firstNonEmpty(rt.Protocol, "tcp")
	host := c.BindHost
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost" // every address of this host; the core shows the address people use
	}
	st := &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: len(liveEndpoints(rt.Endpoints)) > 0,
		PublicUrls: []string{proto + "://" + net.JoinHostPort(host, strconv.Itoa(int(rt.Port)))}}
	broken, certMsg := false, ""
	if rt.TlsTerminate {
		st.PublicUrls = []string{"tls://" + net.JoinHostPort(rt.ServerName, strconv.Itoa(c.HTTPSPort))}
		st.CertificateReady, broken, certMsg = r.certReady(rt.ServerName)
	}
	msg, l4 := r.l4.status(rt.Id)
	if proto == "udp" {
		msg, l4 = r.udp.status(rt.Id)
	}
	st.L4 = l4
	switch {
	case msg != "":
		st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_ERROR, msg
	case rt.TlsTerminate && r.loadErr != nil:
		st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_ERROR, r.loadErr.Error()
	case broken:
		st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_ERROR, rt.ServerName+": "+certMsg
	case rt.TlsTerminate && !st.CertificateReady:
		st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, rt.ServerName+": "+certMsg
	case !st.UpstreamHealthy:
		st.Message = "no running replica to send connections to"
	case l4 != nil && l4.LastDialErrorMs > l4.LastDialOkMs:
		st.UpstreamHealthy = false
		st.Message = fmt.Sprintf("the app at %s refused the last connection: %s", l4.LastDialErrorEndpoint, l4.LastDialError)
	}
	return st
}

// endpoint finds the endpoint behind an upstream address of a route.
func (r *router) endpoint(routeID, addr string) *ingressv1.Endpoint {
	if m := r.endpoints.Load(); m != nil {
		return (*m)[routeID+"|"+addr]
	}
	return nil
}

// ---- custom-domain DNS checks ----

// customHosts lists hosts that must point at their route's dns_target. Callers hold r.mu.
func (r *router) customHosts() map[string]string {
	out := map[string]string{}
	for _, rt := range r.snapshot.HttpRoutes {
		for _, h := range rt.Hosts {
			if rt.DnsTarget != "" && !strings.EqualFold(h, rt.DnsTarget) {
				out[strings.ToLower(h)] = rt.DnsTarget
			}
		}
	}
	return out
}

func (r *router) checkDNS() {
	if r.cfg.Get().DNSCheckSeconds <= 0 {
		return
	}
	r.mu.Lock()
	hosts := r.customHosts()
	r.mu.Unlock()
	results := map[string]certs.DNSStatus{}
	for h, target := range hosts {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		results[h] = certs.CheckDNS(ctx, r.resolver, h, target)
		cancel()
	}
	r.mu.Lock()
	r.dns = results
	r.mu.Unlock()
}

func (r *router) dnsLoop() {
	for {
		r.checkDNS()
		select {
		case <-r.stop:
			return
		case <-time.After(time.Duration(max(5, r.cfg.Get().DNSCheckSeconds)) * time.Second):
		}
	}
}

// ---- service ----

func (r *router) GetCapabilities(context.Context, *connect.Request[ingressv1.GetCapabilitiesRequest]) (*connect.Response[ingressv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&ingressv1.GetCapabilitiesResponse{Capabilities: &ingressv1.Capabilities{
		Role:          ingressv1.Role_ROLE_ROUTER,
		TlsModes:      []ingressv1.TlsMode{ingressv1.TlsMode_TLS_MODE_AUTO, ingressv1.TlsMode_TLS_MODE_PROVIDED, ingressv1.TlsMode_TLS_MODE_OFF},
		WildcardHosts: true, Websockets: true, StickySessions: true, L4Tcp: true, L4Udp: true, AccessLogs: true,
		RuleFields: ruleFields, RuleActions: ruleActions, CustomPages: true, MaintenanceTeamBypass: true, Gate: true, Access: true,
		WeightedBackends: true, SplitSticky: true, // release splits (split.go, D196)
		L4TlsTerminate:     true, // l4tls.go (D317)
		Failover:           true, // failover.go (D356)
		ExportCertificates: true, // pushed.go (D356)
		Waf:                true, // Coraza with the Core Rule Set in the gate (waf.go, D217)
	}}), nil
}

func (r *router) Validate(_ context.Context, req *connect.Request[ingressv1.ValidateRequest]) (*connect.Response[ingressv1.ValidateResponse], error) {
	return connect.NewResponse(&ingressv1.ValidateResponse{Diagnostics: r.validate(req.Msg.Snapshot)}), nil
}

func (r *router) ApplyRoutes(_ context.Context, req *connect.Request[ingressv1.ApplyRoutesRequest]) (*connect.Response[ingressv1.ApplyRoutesResponse], error) {
	s := req.Msg.Snapshot
	if s == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("snapshot is required"))
	}
	r.mu.Lock()
	if s.Generation < r.snapshot.Generation { // stale: a newer table is already live
		defer r.mu.Unlock()
		return connect.NewResponse(&ingressv1.ApplyRoutesResponse{AppliedGeneration: r.snapshot.Generation, Statuses: r.statuses()}), nil
	}
	if s.KeepCertificates {
		s = proto.CloneOf(s)
		rules.KeepCertificates(s, r.snapshot)
	}
	// Invalid routes are left out and reported, the rest is served (D78).
	s, rejected := r.prune(holdersFirst(s, r.snapshot))
	for id, why := range rejected {
		if r.rejected[id] != why {
			r.env.Logger.Warn("route left out", "route", id, "why", why)
		}
	}
	r.saved = r.saved && proto.Equal(s, r.snapshot) // the core sends the same table twice a minute
	r.snapshot, r.rejected = proto.Clone(s).(*ingressv1.RouteSnapshot), rejected
	newHosts := len(r.customHosts()) > 0
	// A Caddy load failure keeps Caddy on its last good config (caddy.Load
	// starts the new one before it stops the old), while the TCP/UDP
	// listeners follow the new table: they don't depend on Caddy (D78).
	loadErr := r.reload()
	if err := r.save(); err != nil {
		r.mu.Unlock()
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	resp := &ingressv1.ApplyRoutesResponse{AppliedGeneration: s.Generation, Statuses: r.statuses()}
	r.mu.Unlock()
	if newHosts {
		go r.checkDNS() // answer new custom domains now, not at the next tick
	}
	if loadErr != nil {
		// The core keeps the old deployments in the routes until it succeeds, and reads the statuses with GetStatus.
		return nil, connect.NewError(connect.CodeFailedPrecondition, loadErr)
	}
	r.env.Logger.Info("routes applied", "generation", s.Generation, "http", len(s.HttpRoutes), "l4", len(s.L4Routes), "left out", len(rejected))
	return connect.NewResponse(resp), nil
}

func (r *router) GetStatus(context.Context, *connect.Request[ingressv1.GetStatusRequest]) (*connect.Response[ingressv1.GetStatusResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cfg.Get()
	res := &ingressv1.GetStatusResponse{AppliedGeneration: r.snapshot.Generation, Statuses: r.statuses(),
		InternalSuffixes: c.InternalSuffixes, AllInternal: c.PublicIssuer == "internal", PlainHttpSuffixes: c.PlainHTTPSuffixes}
	// Caddy creates the root when it first loads a config (the pki app); none yet: empty. A router that gets its certificates has no CA of its own.
	if passesChallenges(r.snapshot) {
		return connect.NewResponse(res), nil
	}
	if pem, err := os.ReadFile(filepath.Join(r.storage(), "pki", "authorities", "local", "root.crt")); err == nil {
		res.LocalCaPem = string(pem)
	}
	return connect.NewResponse(res), nil
}

func (r *router) WatchStatus(ctx context.Context, _ *connect.Request[ingressv1.WatchStatusRequest], stream *connect.ServerStream[ingressv1.WatchStatusResponse]) error {
	var last *ingressv1.WatchStatusResponse
	for {
		r.mu.Lock()
		cur := &ingressv1.WatchStatusResponse{AppliedGeneration: r.snapshot.Generation, Statuses: r.statuses()}
		r.mu.Unlock()
		if last == nil || !proto.Equal(cur, last) {
			if err := stream.Send(cur); err != nil {
				return err
			}
			last = cur
		}
		select {
		case <-ctx.Done():
			return nil
		case <-r.stop:
			return nil
		case <-time.After(time.Duration(max(100, r.cfg.Get().StatusMillis)) * time.Millisecond):
		}
	}
}

// ---- access logs ----

// record keeps e in the backlog and hands it to followers.
func (r *router) record(e *ingressv1.AccessLogEntry) {
	keep := r.cfg.Get().Backlog
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if keep > 0 {
		r.backlog = append(r.backlog, e)
		if over := len(r.backlog) - keep; over > 0 {
			r.backlog = append(r.backlog[:0:0], r.backlog[over:]...)
		}
	}
	for ch, ids := range r.followers {
		if len(ids) > 0 && !ids[e.RouteId] {
			continue
		}
		select {
		case ch <- e:
		default: // a follower that cannot keep up misses entries rather than slowing requests
		}
	}
}

func (r *router) AccessLogs(ctx context.Context, req *connect.Request[ingressv1.AccessLogsRequest], stream *connect.ServerStream[ingressv1.AccessLogsResponse]) error {
	ids := map[string]bool{}
	for _, id := range req.Msg.RouteIds {
		ids[id] = true
	}
	ch := make(chan *ingressv1.AccessLogEntry, 1024)
	r.logMu.Lock()
	var first []*ingressv1.AccessLogEntry
	for _, e := range r.backlog {
		if len(ids) == 0 || ids[e.RouteId] {
			first = append(first, e)
		}
	}
	if req.Msg.Follow {
		r.followers[ch] = ids
	}
	r.logMu.Unlock()
	defer func() {
		r.logMu.Lock()
		delete(r.followers, ch)
		r.logMu.Unlock()
	}()
	sort.SliceStable(first, func(i, j int) bool { return first[i].TimeMs < first[j].TimeMs })
	if len(first) > 0 {
		if err := stream.Send(&ingressv1.AccessLogsResponse{Entries: first}); err != nil {
			return err
		}
	}
	if !req.Msg.Follow {
		return nil
	}
	batch := time.Duration(max(10, r.cfg.Get().BatchMillis)) * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.stop:
			return nil
		case e := <-ch:
			entries := []*ingressv1.AccessLogEntry{e}
			deadline := time.After(batch)
		gather:
			for {
				select {
				case e := <-ch:
					entries = append(entries, e)
				case <-deadline:
					break gather
				case <-ctx.Done():
					return nil
				}
			}
			if err := stream.Send(&ingressv1.AccessLogsResponse{Entries: entries}); err != nil {
				return err
			}
		}
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
