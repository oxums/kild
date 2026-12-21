package caddy

import (
	"io"
	"net"
	"net/http"
	"strconv"

	caddyv2 "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	rules "github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The edge gate in n/caddy (D197): the http.handlers.kild_gate module runs
// core/router/gate at three places of a route:
//   - pre, first (after the exposure's visitor address): the request body
//     limit, the client address the gate trusts (the peer, or the visitor an
//     exposure reported with its token; never X-Forwarded-For), the country,
//     and the reserved path, sent to the core before any rule;
//   - rule, at a rate_limit or challenge rule's place in the rules subroute,
//     behind the rule's own CEL matcher, so it sees the request the earlier
//     rules left;
//   - checks, after the rules: the later stages (waf, access).
//
// The counters live in one gate for the process, so they survive every
// config reload (caddy.Load) and reset when the router restarts.

var edgeGate = gate.New()

const (
	gateIPVar      = "kild_gate_ip"
	countryVar     = "kild_country"
	gateTagLogKey  = "kild_gate"
	countryLogKey  = "kild_country"
	gateRuleLogKey = "kild_rule"
)

func init() { caddyv2.RegisterModule(gateHandler{}) }

// gateHandler is the http.handlers.kild_gate module.
type gateHandler struct {
	Phase   string      `json:"phase"` // pre, rule, checks
	Route   string      `json:"route"`
	Config  string      `json:"config,omitempty"` // HttpRoute.gate_json
	Rule    *rules.Rule `json:"rule,omitempty"`
	MaxBody uint64      `json:"max_body,omitempty"`
}

func (gateHandler) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "http.handlers.kild_gate", New: func() caddyv2.Module { return new(gateHandler) }}
}

func logField(r *http.Request, key, value string) {
	if extra, ok := r.Context().Value(caddyhttp.ExtraLogFieldsCtxKey).(*caddyhttp.ExtraLogFields); ok && value != "" {
		extra.Add(zap.String(key, value))
	}
}

// clientIP is the address the gate trusts: the exposure's visitor (set by
// visitorHandler only with the route's token), else the peer.
func clientIP(r *http.Request) string {
	if v, _ := caddyhttp.GetVar(r.Context(), visitorIPVar).(string); v != "" {
		return v
	}
	if v, _ := caddyhttp.GetVar(r.Context(), caddyhttp.ClientIPVarKey).(string); v != "" {
		return v
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func scheme(r *http.Request) string {
	if v, _ := caddyhttp.GetVar(r.Context(), visitorProtoVar).(string); v != "" {
		return v
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func gateRequest(r *http.Request) rules.GateRequest {
	ip, _ := caddyhttp.GetVar(r.Context(), gateIPVar).(string)
	if ip == "" {
		ip = clientIP(r)
	}
	country, _ := caddyhttp.GetVar(r.Context(), countryVar).(string)
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return rules.GateRequest{Method: r.Method, Host: host, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, IP: ip, Country: country, Header: r.Header, HTTP: r}
}

func (h *gateHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	switch h.Phase {
	case "pre":
		if h.MaxBody > 0 {
			if r.ContentLength > int64(h.MaxBody) {
				logField(r, gateTagLogKey, "denied")
				return write(w, rules.GateAnswer{Status: http.StatusRequestEntityTooLarge, Headers: map[string]string{"Content-Type": "text/plain; charset=utf-8", "Connection": "close"},
					Body: "Kild: the request body is larger than this service accepts (" + strconv.FormatUint(h.MaxBody, 10) + " bytes).\n"})
			}
			r.Body = http.MaxBytesReader(w, r.Body, int64(h.MaxBody))
		}
		cfg, err := edgeGate.Route(h.Config)
		if err != nil || cfg == nil {
			return next.ServeHTTP(w, r)
		}
		ip := clientIP(r)
		caddyhttp.SetVar(r.Context(), gateIPVar, ip)
		if c := edgeGate.Country(h.Config, ip); c != "" {
			caddyhttp.SetVar(r.Context(), countryVar, c)
			logField(r, countryLogKey, c)
		}
		if cfg.IsReserved(r.URL.Path) {
			gate.Forward(cfg, ip, scheme(r)).ServeHTTP(w, r)
			return nil
		}
	case "rule":
		if h.Rule != nil {
			ans := edgeGate.Func(h.Route, h.Config, false)(*h.Rule, gateRequest(r))
			if done, err := gateAnswer(w, r, ans, h.Rule.ID); done {
				return err
			}
		}
	case "checks":
		g := gateRequest(r)
		if ans := edgeGate.Checks(h.Route, h.Config, g, g.Country); ans != nil {
			rule := "gate"
			if ans.Rule != "" { // the WAF's matched rule ids (waf.go), logged even when it only detected
				rule = ans.Rule
				if ans.Status == 0 {
					logField(r, gateRuleLogKey, rule)
				}
			}
			if done, err := gateAnswer(w, r, *ans, rule); done {
				return err
			}
			for k, v := range ans.Request { // the access check's identity headers (D199); "" strips one a client sent
				if v == "" {
					r.Header.Del(k)
				} else {
					r.Header.Set(k, v)
				}
			}
		}
	}
	return next.ServeHTTP(w, r)
}

// gateAnswer writes a stopping answer and logs what the gate did; false: carry on.
func gateAnswer(w http.ResponseWriter, r *http.Request, a rules.GateAnswer, ruleID string) (bool, error) {
	logField(r, gateTagLogKey, a.Tag)
	if a.Status == 0 {
		return false, nil
	}
	logField(r, gateRuleLogKey, ruleID)
	return true, write(w, a)
}

func write(w http.ResponseWriter, a rules.GateAnswer) error {
	for k, v := range a.Headers {
		w.Header().Set(k, v)
	}
	if a.Location != "" {
		w.Header().Set("Location", a.Location)
	}
	w.WriteHeader(a.Status)
	_, err := io.WriteString(w, a.Body)
	return err
}

// gatePre is the handler that opens a route's gate (nil: the route needs none).
func gatePre(rt *ingressv1.HttpRoute) obj {
	if rt.GateJson == "" && rt.MaxBodyBytes == 0 {
		return nil
	}
	return obj{"handler": "kild_gate", "phase": "pre", "route": rt.Id, "config": rt.GateJson, "max_body": rt.MaxBodyBytes}
}

// gateChecks runs the later stages after the rules (nil: none configured).
func gateChecks(rt *ingressv1.HttpRoute) obj {
	cfg, err := gate.Parse(rt.GateJson)
	if err != nil || cfg == nil || len(cfg.Checks) == 0 {
		return nil
	}
	return obj{"handler": "kild_gate", "phase": "checks", "route": rt.Id, "config": rt.GateJson}
}

// gateRule is a gate action's handler at its place among the rules.
func gateRule(rt *ingressv1.HttpRoute, r rules.Rule) obj {
	return obj{"handler": "kild_gate", "phase": "rule", "route": rt.Id, "config": rt.GateJson, "rule": r}
}
