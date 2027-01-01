// Package fake is n/fake: an in-memory router. It keeps the applied route
// snapshot (persisted in the state directory), pretends to issue certificates
// a few seconds after a route first appears, and streams synthetic access logs
// in the fixed schema for the current routes.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	rules "github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/internal/split"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "n/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	CertSeconds         float64   `json:"certSeconds"`
	CertHours           float64   `json:"certHours"`
	AccessLogsPerMinute float64   `json:"accessLogsPerMinute"`
	Backlog             int       `json:"backlog"`
	TickMillis          int       `json:"tickMillis"`
	PrivateSuffixes     []string  `json:"privateSuffixes"`
	LocalCAPem          string    `json:"localCaPem"`
	Chaos               sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake router",
  "properties": {
    "certSeconds": {"type": "number", "default": 3, "minimum": 0, "maximum": 3600, "title": "Certificate issue time",
      "description": "Seconds after a route first appears until its certificate is ready.", "x-ui": {"group": "Simulation", "order": 1, "unit": "s"}},
    "certHours": {"type": "number", "default": 2160, "minimum": 0.001, "maximum": 87600, "title": "Certificate lifetime",
      "description": "How long the certificates it hands to other machines are valid.", "x-ui": {"group": "Simulation", "order": 1, "unit": "h", "advanced": true}},
    "accessLogsPerMinute": {"type": "number", "default": 120, "minimum": 0, "maximum": 60000, "title": "Requests per minute",
      "description": "Synthetic access-log entries across all routes.", "x-ui": {"group": "Simulation", "order": 2}},
    "backlog": {"type": "integer", "default": 500, "minimum": 0, "maximum": 100000, "title": "Access-log entries kept",
      "x-ui": {"group": "Simulation", "order": 3, "advanced": true}},
    "tickMillis": {"type": "integer", "default": 250, "minimum": 10, "maximum": 10000, "title": "Simulation tick",
      "x-ui": {"group": "Simulation", "order": 4, "unit": "ms", "advanced": true}},
    "privateSuffixes": {"type": "array", "items": {"type": "string"}, "default": [".internal", ".local", ".localhost", ".test"],
      "title": "Private host suffixes", "description": "Hosts ending in these are not public, so TLS off is not warned about.",
      "x-ui": {"group": "Validation", "order": 10, "widget": "tags", "advanced": true}},
    "localCaPem": {"type": "string", "default": "", "title": "Local CA certificate",
      "description": "A PEM root to report as the router's local CA (for the trust hint on private hosts). Empty: none, as with routers that self-sign.",
      "x-ui": {"group": "Validation", "order": 11, "widget": "textarea", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	r := &router{env: env, chaos: sim.NewChaotic(env), snapshot: &ingressv1.RouteSnapshot{}, firstSeen: map[string]int64{}, issued: map[string]*ingressv1.HostCertificate{},
		followers: map[chan *ingressv1.AccessLogEntry]map[string]bool{}, stop: make(chan struct{})}
	if err := r.load(); err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ingress", Role: "router", Version: "0.1.0", DisplayName: "Fake router", Icon: "globe",
			Description:    "Pretends to route traffic and issue certificates, with live access logs. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"tls.auto", "wildcard-subdomains", "websockets"},
		},
		Configure: r.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(ingressv1connect.NewIngressServiceHandler(r, opts...))
		},
		Health: r.chaos.Health,
		Close:  r.close,
	}, nil
}

type router struct {
	ingressv1connect.UnimplementedIngressServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu        sync.Mutex
	snapshot  *ingressv1.RouteSnapshot
	firstSeen map[string]int64                      // route id → ms it first appeared
	issued    map[string]*ingressv1.HostCertificate // host → what ExportCertificates made for it (certs.go)
	backlog   []*ingressv1.AccessLogEntry
	followers map[chan *ingressv1.AccessLogEntry]map[string]bool
	ticking   bool
	stop      chan struct{}
	stopOnce  sync.Once
}

func (r *router) configure(_ context.Context, raw json.RawMessage) error {
	c, err := r.cfg.Set(raw)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if !r.ticking {
		r.ticking = true
		go r.tick()
	}
	r.mu.Unlock()
	r.env.Logger.Info("configured", "routes", len(r.snapshot.HttpRoutes), "generation", r.snapshot.Generation)
	r.chaos.Apply(c.Chaos)
	return nil
}

func (r *router) close() {
	r.chaos.Stop()
	r.stopOnce.Do(func() { close(r.stop) })
}

// ---- persistence ----

type persisted struct {
	Snapshot  json.RawMessage  `json:"snapshot"`
	FirstSeen map[string]int64 `json:"firstSeen"`
}

func (r *router) statePath() string {
	if r.env.StateDir == "" {
		return ""
	}
	return filepath.Join(r.env.StateDir, "routes.json")
}

func (r *router) load() error {
	path := r.statePath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var p persisted
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := protojson.Unmarshal(p.Snapshot, r.snapshot); err != nil {
		return err
	}
	if p.FirstSeen != nil {
		r.firstSeen = p.FirstSeen
	}
	r.env.Logger.Info("recovered routes", "generation", r.snapshot.Generation)
	return nil
}

// save writes the state atomically. Callers hold r.mu.
func (r *router) save() error {
	path := r.statePath()
	if path == "" {
		return nil
	}
	snap, _ := protojson.Marshal(r.snapshot)
	data, _ := json.Marshal(persisted{Snapshot: snap, FirstSeen: r.firstSeen})
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return state.Rename(tmp, path)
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

func (r *router) public(host string) bool {
	for _, s := range r.cfg.Get().PrivateSuffixes {
		if s != "" && strings.HasSuffix(strings.ToLower(host), strings.ToLower(s)) {
			return false
		}
	}
	return true
}

func (r *router) validate(s *ingressv1.RouteSnapshot) *componentv1.Diagnostics {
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
			case rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_OFF && r.public(h):
				d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: p + "/tls/mode", Code: "insecure", Message: h + " is public but served without TLS"})
			}
		}
		if rt.PathPrefix != "" && !strings.HasPrefix(rt.PathPrefix, "/") {
			bad(p+"/pathPrefix", "format", "a path prefix starts with /")
		}
		if rs, err := rules.Parse([]byte(rt.RulesJson)); err != nil {
			bad(p+"/rulesJson", "rules", err.Error())
		} else if err := rules.Validate(rs, rules.Limits{}, rules.Caps{}, nil); err != nil {
			bad(p+"/rulesJson", "rules", "router rules: "+err.Error())
		} else if _, err := gate.Parse(rt.GateJson); err != nil {
			bad(p+"/gateJson", "gate", err.Error())
		}
		if sec := rt.GetMaintenance().GetBypassSecret(); sec != "" && !rules.ValidBypassSecret(sec) {
			bad(p+"/maintenance/bypassSecret", "format", "the team-bypass secret must be 22-128 characters of A-Z a-z 0-9 - _")
		}
		if rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED && rt.GetTls().GetCertificatePem() == "" && rt.GetTls().GetCertificateRef() == "" && s.GetChallengeUpstream() == "" && len(s.GetCertificates()) == 0 {
			bad(p+"/tls", "required", "TLS provided needs the certificate (certificatePem and privateKeyPem)")
		}
		for _, sp := range split.Validate(rt.GetSplit()) { // release splits (D196)
			bad(p+sp.Path, sp.Code, sp.Message)
		}
	}
	for i, rt := range s.GetL4Routes() {
		p := fmt.Sprintf("/l4Routes/%d", i)
		checkID(p+"/id", rt.Id)
		if rt.TlsTerminate {
			if rt.Protocol != "tcp" || rt.Port != 0 || !validHost(rt.ServerName) || strings.Contains(rt.ServerName, "*") {
				bad(p+"/serverName", "hostname", "a TLS-terminated TCP route needs protocol tcp, port 0 and one exact server name")
			}
		} else if rt.Port == 0 || rt.Port > 65535 {
			bad(p+"/port", "range", "port must be 1–65535")
		}
		if rt.Protocol != "tcp" && rt.Protocol != "udp" {
			bad(p+"/protocol", "enum", `protocol must be "tcp" or "udp"`)
		}
		if rt.ProxyProtocol && rt.Protocol == "udp" {
			bad(p+"/proxyProtocol", "unsupported", "the PROXY protocol header is sent on TCP ports only")
		}
	}
	return d
}

// ---- status ----

// statuses recomputes every route's status at now. Callers hold r.mu.
func (r *router) statuses(now time.Time) []*ingressv1.RouteStatus {
	certMs := int64(r.cfg.Get().CertSeconds * 1000)
	var out []*ingressv1.RouteStatus
	for _, rt := range r.snapshot.HttpRoutes {
		st := &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: rt.RedirectTo != "" || hasActive(rt.Endpoints)}
		scheme := "https://"
		pushed := fromCore(r.snapshot, rt)
		if rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_OFF {
			scheme = "http://"
		} else if pushed {
			st.CertificateReady = !slices.ContainsFunc(rt.Hosts, func(h string) bool { return !sent(r.snapshot, h) })
			if !st.CertificateReady {
				st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, "waiting for its certificate from the server"
			}
		} else if now.UnixMilli() >= r.firstSeen[rt.Id]+certMs {
			st.CertificateReady = true
		} else {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, "issuing certificate"
		}
		for _, h := range rt.Hosts {
			st.PublicUrls = append(st.PublicUrls, scheme+h+rt.PathPrefix)
			// Pretend DNS for a custom host appears along with its certificate.
			hs := &ingressv1.HostStatus{Host: h, DnsReady: rt.DnsTarget == "" || h == rt.DnsTarget || st.CertificateReady, CertificateReady: st.CertificateReady}
			if pushed {
				hs.DnsReady, hs.CertificateReady = true, sent(r.snapshot, h)
			}
			if !hs.DnsReady {
				hs.Message = "waiting for DNS: add a CNAME record " + h + " → " + rt.DnsTarget
			}
			st.Hosts = append(st.Hosts, hs)
		}
		if !st.UpstreamHealthy && st.Message == "" {
			st.Message = "no active endpoints"
		}
		out = append(out, st)
	}
	for _, rt := range r.snapshot.L4Routes {
		// Simulated: the port "listens" on both stacks and every active endpoint answers.
		n, ok := uint32(0), int64(0)
		for _, e := range rt.Endpoints {
			if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE || e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR {
				n++
			}
		}
		if n > 0 {
			ok = r.firstSeen[rt.Id]
		}
		st := &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: n > 0,
			PublicUrls: []string{fmt.Sprintf("%s://localhost:%d", rt.Protocol, rt.Port)},
			L4:         &ingressv1.L4Status{Listening: true, ListenAddresses: []string{fmt.Sprintf("0.0.0.0:%d", rt.Port), fmt.Sprintf("[::]:%d", rt.Port)}, Endpoints: n, LastDialOkMs: ok}}
		if rt.TlsTerminate {
			st.CertificateReady, st.PublicUrls, st.L4.ListenAddresses = true, []string{"tls://" + rt.ServerName + ":443"}, []string{"0.0.0.0:443", "[::]:443"}
		}
		if n == 0 {
			st.Message = "no running replica to send connections to"
		}
		out = append(out, st)
	}
	return out
}

func hasActive(eps []*ingressv1.Endpoint) bool {
	for _, e := range eps {
		if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
			return true
		}
	}
	return false
}

// ---- service ----

func (r *router) GetCapabilities(context.Context, *connect.Request[ingressv1.GetCapabilitiesRequest]) (*connect.Response[ingressv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&ingressv1.GetCapabilitiesResponse{Capabilities: &ingressv1.Capabilities{
		Role:          ingressv1.Role_ROLE_ROUTER,
		TlsModes:      []ingressv1.TlsMode{ingressv1.TlsMode_TLS_MODE_AUTO, ingressv1.TlsMode_TLS_MODE_ON_DEMAND, ingressv1.TlsMode_TLS_MODE_PROVIDED, ingressv1.TlsMode_TLS_MODE_OFF},
		WildcardHosts: true, Websockets: true, StickySessions: true, L4Tcp: true, L4Udp: true, AccessLogs: true, RateLimits: true,
		RuleFields: rules.Fields, RuleActions: rules.Actions, CustomPages: true, MaintenanceTeamBypass: true, Gate: true, Access: true,
		WeightedBackends: true, SplitSticky: true, // release splits (D196): simulated requests follow the shares
		L4TlsTerminate: true, Failover: true, ExportCertificates: true, // D356
		Waf: true, // accepts checks.waf (D217); requests are simulated, so nothing is inspected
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
	if d := r.validate(s); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.Generation < r.snapshot.Generation { // stale: a newer table is already live
		return connect.NewResponse(&ingressv1.ApplyRoutesResponse{AppliedGeneration: r.snapshot.Generation, Statuses: r.statuses(now)}), nil
	}
	seen := map[string]int64{}
	note := func(id string) {
		if t, ok := r.firstSeen[id]; ok {
			seen[id] = t
		} else {
			seen[id] = now.UnixMilli()
		}
	}
	for _, rt := range s.HttpRoutes {
		note(rt.Id)
	}
	for _, rt := range s.L4Routes {
		note(rt.Id)
	}
	last := r.snapshot
	r.snapshot, r.firstSeen = proto.Clone(s).(*ingressv1.RouteSnapshot), seen
	if s.KeepCertificates {
		rules.KeepCertificates(r.snapshot, last)
	}
	if err := r.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	r.env.Logger.Info("routes applied", "generation", s.Generation, "http", len(s.HttpRoutes), "l4", len(s.L4Routes))
	return connect.NewResponse(&ingressv1.ApplyRoutesResponse{AppliedGeneration: s.Generation, Statuses: r.statuses(now)}), nil
}

func (r *router) GetStatus(context.Context, *connect.Request[ingressv1.GetStatusRequest]) (*connect.Response[ingressv1.GetStatusResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cfg.Get()
	return connect.NewResponse(&ingressv1.GetStatusResponse{AppliedGeneration: r.snapshot.Generation, Statuses: r.statuses(time.Now()),
		LocalCaPem: c.LocalCAPem, InternalSuffixes: c.PrivateSuffixes}), nil
}

func (r *router) WatchStatus(ctx context.Context, _ *connect.Request[ingressv1.WatchStatusRequest], stream *connect.ServerStream[ingressv1.WatchStatusResponse]) error {
	var last *ingressv1.WatchStatusResponse
	for {
		r.mu.Lock()
		cur := &ingressv1.WatchStatusResponse{AppliedGeneration: r.snapshot.Generation, Statuses: r.statuses(time.Now())}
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
		case <-time.After(time.Duration(max(10, r.cfg.Get().TickMillis)) * time.Millisecond):
		}
	}
}

// ---- access logs ----

// edgeGate keeps the fake router's rate-limit counters, as a real one does (D197).
var edgeGate = gate.New()

var (
	paths   = []string{"/", "/api/users", "/api/orders", "/api/orders/42", "/healthz", "/static/app.js", "/login", "/api/search?q=kild", "/favicon.ico"}
	methods = []string{"GET", "GET", "GET", "GET", "GET", "POST", "PUT", "DELETE"}
	agents  = []string{"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) Safari/605.1.15", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0", "curl/8.7.1", "kube-probe/1.31"}
)

// tick generates synthetic requests at the configured rate.
func (r *router) tick() {
	carry := 0.0
	for {
		c := r.cfg.Get()
		d := time.Duration(max(10, c.TickMillis)) * time.Millisecond
		select {
		case <-r.stop:
			return
		case <-time.After(d):
		}
		now := time.Now()
		carry += c.AccessLogsPerMinute * d.Minutes()
		r.mu.Lock()
		for ; carry >= 1; carry-- {
			if e := r.entry(now); e != nil {
				r.record(e, c.Backlog)
			}
		}
		r.mu.Unlock()
	}
}

// entry fakes one request to a random HTTP route. Callers hold r.mu.
func (r *router) entry(now time.Time) *ingressv1.AccessLogEntry {
	var routes []*ingressv1.HttpRoute
	for _, rt := range r.snapshot.HttpRoutes {
		if len(rt.Hosts) > 0 {
			routes = append(routes, rt)
		}
	}
	if len(routes) == 0 {
		return nil
	}
	rt := routes[rand.IntN(len(routes))]
	host := strings.Replace(rt.Hosts[rand.IntN(len(rt.Hosts))], "*", "app", 1)
	load := sim.Bursty(sim.Seed(rt.Id), now, 40*time.Second)
	e := &ingressv1.AccessLogEntry{
		TimeMs: now.UnixMilli(), RouteId: rt.Id, Method: methods[rand.IntN(len(methods))], Host: host,
		Path: strings.TrimSuffix(rt.PathPrefix, "/") + paths[rand.IntN(len(paths))], Status: 200,
		BytesIn: uint64(200 + rand.IntN(800)), BytesOut: uint64(300 + rand.IntN(20000)),
		TraceId: fmt.Sprintf("%016x%016x", rand.Uint64(), rand.Uint64()), RemoteAddr: fmt.Sprintf("203.0.113.%d", 1+rand.IntN(254)),
		UserAgent: agents[rand.IntN(len(agents))],
	}
	var live []*ingressv1.Endpoint
	for _, ep := range rt.Endpoints {
		if ep.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE {
			live = append(live, ep)
		}
	}
	// Rules and maintenance as a real router would run them (core/router's
	// evaluator), logged under the deployment serving the route like n/caddy.
	answered := func() *ingressv1.AccessLogEntry {
		if len(live) > 0 {
			e.DeploymentId = live[0].DeploymentId
		}
		return e
	}
	// Maintenance lets bypass ranges through, and team members (D66): about one
	// simulated visitor in five carries the bypass cookie when it is on.
	if m := rt.GetMaintenance(); m.GetActive() && !inRanges(e.RemoteAddr, m.BypassCidrs) && (m.BypassSecret == "" || rand.Float64() >= 0.2) {
		e.Status, e.RuleId, e.DurationMs = 503, "maintenance", 1
		return answered()
	}
	if rs, err := rules.Parse([]byte(rt.RulesJson)); err == nil && len(rs) > 0 {
		var gf rules.GateFunc
		if rt.GateJson != "" { // the edge gate as a real router runs it (D197)
			gf = edgeGate.Func(rt.Id, rt.GateJson, false)
			e.Country = edgeGate.Country(rt.GateJson, e.RemoteAddr)
		}
		if res, err := rules.EvaluateGate(rs, rules.Request{Method: e.Method, URL: "http://" + host + e.Path, IP: e.RemoteAddr, Country: e.Country,
			Headers: map[string]string{"User-Agent": e.UserAgent}}, gf); err == nil {
			e.Gate = res.Gate
			if res.DecidedBy != "" {
				e.Status, e.RuleId, e.DurationMs = uint32(res.Status), res.DecidedBy, 1
				return answered()
			}
		}
	}
	switch {
	case rt.RedirectTo != "":
		e.Status, e.BytesOut = 308, 0
	case len(live) == 0:
		e.Status, e.DurationMs = 502, uint32(1+rand.IntN(3))
		return e
	default:
		if rt.GetSplit() != nil && len(split.Validate(rt.Split)) == 0 { // the group first, then an endpoint of it (D196)
			groups := split.Groups(rt.Split, rt.Endpoints)
			if ch := split.Pick(rt.Split, func(dep string) bool { return len(groups[dep]) > 0 }, "", "", rand.IntN(1000)); ch.Group != "" {
				live = groups[ch.Group]
			}
		}
		ep := live[rand.IntN(len(live))]
		e.DeploymentId, e.Replica = ep.DeploymentId, ep.Replica
		e.Status = []uint32{200, 200, 200, 200, 200, 201, 204, 304, 404}[rand.IntN(9)]
		if rand.Float64() < 0.08*load {
			e.Status = 500
		}
	}
	e.UpstreamMs = uint32(2 + 200*load*rand.Float64())
	e.DurationMs = e.UpstreamMs + uint32(1+rand.IntN(4))
	return e
}

func inRanges(ip string, cidrs []string) bool {
	a := net.ParseIP(ip)
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil && a != nil && n.Contains(a) {
			return true
		}
	}
	return false
}

// record keeps e in the backlog and sends it to followers. Callers hold r.mu.
func (r *router) record(e *ingressv1.AccessLogEntry, keep int) {
	r.backlog = append(r.backlog, e)
	if over := len(r.backlog) - keep; over > 0 {
		r.backlog = append(r.backlog[:0:0], r.backlog[over:]...)
	}
	for ch, ids := range r.followers {
		if len(ids) > 0 && !ids[e.RouteId] {
			continue
		}
		select {
		case ch <- e:
		default: // a follower that cannot keep up misses entries rather than blocking the router
		}
	}
}

func (r *router) AccessLogs(ctx context.Context, req *connect.Request[ingressv1.AccessLogsRequest], stream *connect.ServerStream[ingressv1.AccessLogsResponse]) error {
	ids := map[string]bool{}
	for _, id := range req.Msg.RouteIds {
		ids[id] = true
	}
	ch := make(chan *ingressv1.AccessLogEntry, 256)
	r.mu.Lock()
	var first []*ingressv1.AccessLogEntry
	for _, e := range r.backlog {
		if len(ids) == 0 || ids[e.RouteId] {
			first = append(first, e)
		}
	}
	if req.Msg.Follow {
		r.followers[ch] = ids
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.followers, ch)
		r.mu.Unlock()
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
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.stop:
			return nil
		case e := <-ch:
			batch := []*ingressv1.AccessLogEntry{e}
			for len(ch) > 0 {
				batch = append(batch, <-ch)
			}
			if err := stream.Send(&ingressv1.AccessLogsResponse{Entries: batch}); err != nil {
				return err
			}
		}
	}
}
