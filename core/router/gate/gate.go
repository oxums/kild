// Package gate is the edge gate (D197): what every router runs before a
// request reaches a service, beyond its own rules. It is pure (no store, no
// calls to the core): a router hands it a route's gate config (gate_json,
// from the core) and a request, and it answers pass, 429, slow down,
// challenge, deny or, from the access package on, sign in. n/caddy runs it
// as a handler module (plugins/ingress/caddy/gate.go), the template routers
// in their decision service (plugins/ingress/internal/tmpl/gate.go).
//
// Order at the router (fixed): the trusted client address, the router rules
// (rate_limit and challenge are rule actions, run in rule order through
// Gate.Func), then the checks registered here (the WAF rule set, then the
// access policy), then wake-on-request and the service.
//
// The reserved path (router.reserved_path, /.kild) is sent to the core
// before any rule, and only on routes with a gate config: the core serves
// /.kild/challenge (core/challenge) and, from wave 2, /.kild/access/*.
package gate

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/router"
)

// Cookie names.
const (
	ClearanceCookie = "kild_clearance" // a passed challenge
	NonceCookie     = "kild_challenge" // set with the challenge page, checked on verify
)

// Headers between a router and the core on the reserved path.
const (
	HeaderToken    = "X-Kild-Gate-Token" // proves the request came from a router
	HeaderResource = "X-Kild-Resource"   // the route's service
	HeaderProject  = "X-Kild-Project"    // the route's project (its keys and challenge provider)
	HeaderClientIP = "X-Kild-Client-Ip"  // the gate's client address
	HeaderProto    = "X-Forwarded-Proto"
	HeaderHost     = "X-Forwarded-Host"
	// HeaderTCPAddress names the TCP address (core/tcphttp) a core_stream
	// route forwards for. Such a route also sets HeaderClientIP to RouteIP:
	// Forward always writes a real address there, so a client that sends
	// HeaderTCPAddress to another service's reserved path gains nothing.
	HeaderTCPAddress = "X-Kild-Tcp-Address"
	RouteIP          = "route"
)

// Config is one route's gate config (HttpRoute.gate_json).
type Config struct {
	Version   int    `json:"v"`
	Resource  string `json:"resource"`
	Project   string `json:"project,omitempty"`
	Keys      []Key  `json:"keys,omitempty" doc:"Clearance signing keys, newest first; every one is accepted."`
	Reserved  string `json:"reserved,omitempty" doc:"router.reserved_path."`
	Core      string `json:"core,omitempty" doc:"host:port of the core's reserved-path server."`
	Token     string `json:"token,omitempty" doc:"Sent to the core on the reserved path."`
	Clearance int    `json:"clearance,omitempty" doc:"Seconds a clearance lasts unless a rule says otherwise (challenge.clearance)."`
	GeoIP     string `json:"geoip,omitempty" doc:"The MMDB file the router reads countries from; empty: none."`
	Rate      Rate   `json:"rate"`
	// Checks are the later stages' configs by name (waf, access), run after
	// the rules in each check's order.
	Checks map[string]json.RawMessage `json:"checks,omitempty"`
}

// Rate are the instance's rate-limit settings (gate.rate.*).
type Rate struct {
	MaxKeys    int `json:"maxKeys,omitempty"`
	IPv6Prefix int `json:"ipv6Prefix,omitempty"`
	MaxDelayMs int `json:"maxDelayMs,omitempty"`
	MaxDelayed int `json:"maxDelayed,omitempty"`
}

// ReservedPath is the reserved path with its default.
func (c *Config) ReservedPath() string {
	if c == nil || c.Reserved == "" {
		return router.DefaultReserved
	}
	return "/" + strings.Trim(c.Reserved, "/")
}

// IsReserved reports whether path is under the reserved path.
func (c *Config) IsReserved(path string) bool {
	r := c.ReservedPath()
	return path == r || strings.HasPrefix(path, r+"/")
}

// Parse decodes a route's gate config ("" is nil: no gate).
func Parse(raw string) (*Config, error) {
	if raw == "" {
		return nil, nil
	}
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("the route's gate config is not valid JSON: %w", err)
	}
	return &c, nil
}

// ---- the later stages ----

// Request is a request as a check sees it.
type Request struct {
	router.GateRequest
	Route   string
	Config  *Config
	Country string
	Now     time.Time
}

// Check is one later stage of the gate: the WAF rule set (wave 7) or the
// access policy (wave 2). Decide returns nil to let the request carry on.
// Checks must be safe for concurrent use.
type Check interface {
	Decide(r *Request) *router.GateAnswer
}

// CheckFactory builds a check from its config in gate_json's checks.
type CheckFactory func(raw json.RawMessage) (Check, error)

type registered struct {
	name  string
	order int
	make  CheckFactory
}

var (
	regMu  sync.RWMutex
	checks []registered
)

// Order of the known checks.
const (
	OrderWAF    = 10
	OrderAccess = 20
)

// RegisterCheck adds a stage (from an init function). name is its key in
// Config.Checks; order places it (OrderWAF, OrderAccess).
func RegisterCheck(name string, order int, f CheckFactory) {
	regMu.Lock()
	defer regMu.Unlock()
	checks = append(checks, registered{name, order, f})
	slices.SortStableFunc(checks, func(a, b registered) int { return a.order - b.order })
}

// ---- the gate a router process keeps ----

// Gate is a router's gate: the rate-limit counters (kept across route
// reloads, lost on a restart), the slow-down budget and compiled checks.
type Gate struct {
	Limiter *Limiter
	Now     func() time.Time
	Sleep   func(time.Duration)
	delayed atomic.Int64

	mu       sync.Mutex
	compiled map[string]*compiled // by gate_json
}

type compiled struct {
	cfg    *Config
	checks []Check
	err    error
	geo    *geoip.Watcher
}

// New makes a gate. Defaults: 100000 keys.
func New() *Gate {
	return &Gate{Limiter: NewLimiter(100_000), Now: time.Now, Sleep: time.Sleep, compiled: map[string]*compiled{}}
}

// Delayed is how many requests are being slowed down now.
func (g *Gate) Delayed() int { return int(g.delayed.Load()) }

// GeoIPReload is how often a router checks the MMDB file for a new version.
var GeoIPReload = time.Minute

// Route compiles a route's gate config (cached by its text, so an
// unchanged route reuses its checks). nil config: no gate.
func (g *Gate) Route(raw string) (*Config, error) {
	c := g.compile(raw)
	return c.cfg, c.err
}

func (g *Gate) compile(raw string) *compiled {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.compiled[raw]; c != nil {
		return c
	}
	c := &compiled{}
	c.cfg, c.err = Parse(raw)
	if c.err == nil && c.cfg != nil {
		if c.cfg.Rate.MaxKeys > 0 {
			g.Limiter.SetMaxKeys(c.cfg.Rate.MaxKeys)
		}
		c.geo = geoip.Shared(c.cfg.GeoIP, GeoIPReload)
		regMu.RLock()
		for name := range c.cfg.Checks {
			if !slices.ContainsFunc(checks, func(r registered) bool { return r.name == name }) {
				c.err = fmt.Errorf("gate check %s is unknown to this router", name)
			}
		}
		for _, r := range checks {
			if cr, ok := c.cfg.Checks[r.name]; ok && c.err == nil {
				ch, err := r.make(cr)
				if err != nil {
					c.err = fmt.Errorf("gate check %s: %w", r.name, err)
					break
				}
				c.checks = append(c.checks, ch)
			}
		}
		regMu.RUnlock()
	}
	if len(g.compiled) > 4096 { // shortcut: drop the whole cache when it grows; routes recompile once
		g.compiled = map[string]*compiled{}
	}
	g.compiled[raw] = c
	return c
}

// Country resolves the client's country with the route's database ("":
// none or unknown).
func (g *Gate) Country(raw, ip string) string {
	c := g.compile(raw)
	a, err := netip.ParseAddr(ip)
	if c.geo == nil || err != nil {
		return ""
	}
	return c.geo.DB().Country(a)
}

// Checks runs the later stages in order; nil: carry on. A check that lets
// the request carry on (Status 0) may still set request headers: they are
// merged, and the next check runs. A config naming a check this router does
// not know (a newer core, an older router), or a config it cannot read,
// refuses the request: an access policy must never be skipped silently.
func (g *Gate) Checks(routeID, raw string, r router.GateRequest, country string) *router.GateAnswer {
	c := g.compile(raw)
	if c.err != nil && (c.cfg == nil || len(c.cfg.Checks) > 0) {
		return &router.GateAnswer{Status: http.StatusServiceUnavailable, Tag: "denied",
			Headers: map[string]string{"Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store", "Retry-After": "30"},
			Body:    "Kild: this router cannot run the checks this service needs (" + c.err.Error() + "). Update the router component (Settings › Components) so it matches the Kild server.\n"}
	}
	if len(c.checks) == 0 {
		return nil
	}
	req := &Request{GateRequest: r, Route: routeID, Config: c.cfg, Country: country, Now: g.Now()}
	var out *router.GateAnswer
	for _, ch := range c.checks {
		a := ch.Decide(req)
		if a == nil {
			continue
		}
		if a.Status != 0 {
			return a
		}
		if out == nil {
			out = &router.GateAnswer{Request: map[string]string{}}
		}
		for k, v := range a.Request {
			out.Request[k] = v
		}
		if a.Tag != "" {
			out.Tag = a.Tag
		}
		if a.Rule != "" {
			out.Rule = a.Rule
		}
	}
	return out
}

// Func is the GateFunc a router passes to router.EvaluateGate for one
// request of route routeID. peek counts nothing (nginx asks twice for a
// request it refuses: the second time only renders the answer).
func (g *Gate) Func(routeID, raw string, peek bool) router.GateFunc {
	c := g.compile(raw)
	return func(rule router.Rule, r router.GateRequest) router.GateAnswer {
		if c.cfg == nil {
			return router.GateAnswer{Effect: "no gate config: carries on"}
		}
		switch rule.Then.Type {
		case "challenge":
			return g.challenge(c.cfg, rule, r)
		case "rate_limit":
			return g.rateLimit(routeID, c.cfg, rule, r, peek)
		}
		return router.GateAnswer{}
	}
}

// Cleared reports whether the request holds a valid clearance for rule.
func Cleared(cfg *Config, rule router.Rule, r router.GateRequest, now time.Time) bool {
	hr := http.Request{Header: r.Header}
	ck, err := hr.Cookie(ClearanceCookie)
	if err != nil {
		return false
	}
	payload, k, ok := Verify(cfg.Keys, ck.Value, now)
	if !ok {
		return false
	}
	c, ok := ParseClearance(payload)
	if !ok || c.Resource != cfg.Resource && c.Resource != "*" {
		return false
	}
	life := rule.Then.Clearance
	if life == 0 {
		life = cfg.Clearance
	}
	if life > 0 && now.Unix() >= c.Issued+int64(life) {
		return false
	}
	if rule.Then.BindAddress && c.Address != AddressTag(k, r.IP) {
		return false
	}
	return true
}

// Clearance is a clearance cookie's payload.
type Clearance struct {
	Resource string // the service it was earned on ("*": the project)
	Issued   int64  // unix seconds
	Address  string // AddressTag of the address that earned it
}

// String encodes it ("c1|resource|issued|address").
func (c Clearance) String() string {
	return "c1|" + c.Resource + "|" + strconv.FormatInt(c.Issued, 10) + "|" + c.Address
}

// ParseClearance decodes a clearance payload.
func ParseClearance(s string) (Clearance, bool) {
	p := strings.Split(s, "|")
	if len(p) != 4 || p[0] != "c1" {
		return Clearance{}, false
	}
	n, err := strconv.ParseInt(p[2], 10, 64)
	if err != nil {
		return Clearance{}, false
	}
	return Clearance{Resource: p[1], Issued: n, Address: p[3]}, true
}

func (g *Gate) challenge(cfg *Config, rule router.Rule, r router.GateRequest) router.GateAnswer {
	if Cleared(cfg, rule, r, g.Now()) {
		return router.GateAnswer{Tag: "cleared", Effect: "holds a clearance: carries on"}
	}
	ans := router.Challenge(cfg.ReservedPath(), r)
	if rule.Then.Mode == "checkbox" && ans.Location != "" {
		ans.Location += "&m=checkbox"
	}
	return ans
}

func (g *Gate) rateLimit(routeID string, cfg *Config, rule router.Rule, r router.GateRequest, peek bool) router.GateAnswer {
	a := rule.Then
	prefix := cfg.Rate.IPv6Prefix
	if prefix == 0 {
		prefix = 64
	}
	label, value := router.Bucket(a, r.IP, r.Header, prefix)
	period := time.Duration(a.Period()) * time.Second
	t := period / time.Duration(a.Rate)
	b := a.BurstOr()
	// The parameters are part of the key: a rule whose id and numbers did not
	// change keeps its counters across route reloads; a changed one starts afresh.
	key := KeyOf(routeID, rule.ID, a.Key, strconv.Itoa(a.Rate), a.Per, strconv.Itoa(b), label, value)
	now := g.Now()
	maxWait := time.Duration(0)
	if a.Over == "delay" && !peek {
		maxWait = time.Duration(max(cfg.Rate.MaxDelayMs, 0)) * time.Millisecond
		if cfg.Rate.MaxDelayMs == 0 {
			maxWait = 2 * time.Second
		}
	}
	var v Verdict
	if peek {
		v = g.Limiter.Peek(key, t, b, now)
	} else {
		v = g.Limiter.Take(key, t, b, now, maxWait)
	}
	effect := fmt.Sprintf("bucket %s %s: %d left", label, value, v.Remaining)
	if v.Allowed {
		return router.GateAnswer{Effect: effect}
	}
	if v.Wait > 0 && maxWait > 0 && v.Wait <= maxWait {
		limit := int64(cfg.Rate.MaxDelayed)
		if limit == 0 {
			limit = 256
		}
		if g.delayed.Add(1) <= limit {
			g.Sleep(v.Wait)
			g.delayed.Add(-1)
			return router.GateAnswer{Delay: v.Wait, Tag: "delayed", Effect: effect + ", held " + v.Wait.String()}
		}
		g.delayed.Add(-1)
		// Too many held at once: reject. Its slot stays taken, like a request served.
	}
	if a.Over == "challenge" {
		if Cleared(cfg, router.Rule{ID: rule.ID, Then: router.Action{Clearance: 0}}, r, now) {
			return router.GateAnswer{Tag: "cleared", Effect: effect + ", over the limit but holds a clearance"}
		}
		ans := router.Challenge(cfg.ReservedPath(), r)
		ans.Tag = "rate_limited"
		return ans
	}
	return Reject(a, v, period, r)
}

// Reject is the answer over a rate limit: the rule's status (429), with
// Retry-After (RFC 9110 §10.2.3) and the IETF RateLimit fields
// (draft-ietf-httpapi-ratelimit-headers-12: RateLimit-Policy with the quota
// q and window w, RateLimit with what is available a and the seconds w
// until the bucket is full again).
func Reject(a router.Action, v Verdict, period time.Duration, r router.GateRequest) router.GateAnswer {
	retry := int(math.Ceil(v.Wait.Seconds()))
	if retry < 1 {
		retry = 1
	}
	h := map[string]string{
		"Retry-After":      strconv.Itoa(retry),
		"RateLimit-Policy": fmt.Sprintf(`"kild";q=%d;w=%d`, a.Rate, int(period.Seconds())),
		"RateLimit":        fmt.Sprintf(`"kild";a=0;w=%d`, max(1, int(math.Ceil(v.Reset.Seconds())))),
		"Cache-Control":    "no-store",
	}
	body := fmt.Sprintf("Kild: too many requests. Try again in %d seconds.\n", retry)
	if strings.Contains(r.Header.Get("Accept"), "json") {
		h["Content-Type"] = "application/json"
		body = fmt.Sprintf(`{"error":"rate_limited","retryAfter":%d}`+"\n", retry)
	} else {
		h["Content-Type"] = "text/plain; charset=utf-8"
	}
	return router.GateAnswer{Status: a.StatusOr(), Headers: h, Body: body, Tag: "rate_limited",
		Effect: fmt.Sprintf("over the limit: answers %d, retry in %ds", a.StatusOr(), retry)}
}
