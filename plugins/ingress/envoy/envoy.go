// Package envoy is n/envoy: Kild's routes served by Envoy, from a template
// folder the admin can edit (D97, plugins/ingress/internal/tmpl). Listeners
// and clusters are files Envoy watches (filesystem dynamic configuration);
// rules and maintenance run in Kild's decision service through the ext_authz
// HTTP filter, with cluster_header picking a route action's target
// (https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/ext_authz_filter).
package envoy

import (
	"embed"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "n/envoy"

func init() { sdk.Register(ID, New) }

//go:embed templates/*.tmpl
var templates embed.FS

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

var funcs = template.FuncMap{
	"path": func(a, b string) string { return filepath.Join(a, b) },
	"host": func(addr string) string { h, _, _ := net.SplitHostPort(addr); return h },
	"port": func(addr string) int { _, p, _ := net.SplitHostPort(addr); n, _ := strconv.Atoi(p); return n },
	"bind": func(b string) string {
		if b == "" {
			return "0.0.0.0"
		}
		return b
	},
	"dict": func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
	"list": func(v ...any) []any { return v },
	"ifs": func(c bool, a, b string) string {
		if c {
			return a
		}
		return b
	},
	"vhost": func(h string) string { return strings.NewReplacer("*", "_wildcard_", ".", "_").Replace(h) },
	"servers": func(ss []*tmpl.Server, tls bool) []*tmpl.Server {
		var out []*tmpl.Server
		for _, s := range ss {
			if s.TLS == tls {
				out = append(out, s)
			}
		}
		return out
	},
	"tlsServers": func(ss []*tmpl.Server) bool {
		return slices.ContainsFunc(ss, func(s *tmpl.Server) bool { return s.TLS })
	},
	"redirects": func(ss []*tmpl.Server) []*tmpl.Server {
		var out []*tmpl.Server
		for _, s := range ss {
			if s.Redirect {
				out = append(out, s)
			}
		}
		return out
	},
	"hasBackup": func(us []tmpl.Upstream) bool {
		return slices.ContainsFunc(us, func(u tmpl.Upstream) bool { return u.Backup })
	},
	// matches are the route matches for a path prefix: "/" or the path itself and below it.
	"matches": func(prefix string) []string {
		if prefix == "/" {
			return []string{`{prefix: "/"}`}
		}
		return []string{"{path: " + jsonStr(prefix) + "}", "{prefix: " + jsonStr(prefix+"/") + "}"}
	},
	"redirect": func(to string) string {
		u, err := url.Parse(to)
		if err != nil {
			return "{}"
		}
		out := "{scheme_redirect: " + jsonStr(u.Scheme) + ", host_redirect: " + jsonStr(u.Hostname())
		if p := u.Port(); p != "" {
			out += ", port_redirect: " + p
		}
		return out + ", response_code: PERMANENT_REDIRECT}"
	},
	// envoyLit keeps a header value literal: % starts Envoy's formatter.
	"envoyLit": func(v string) string { return strings.ReplaceAll(v, "%", "%%") },
	"reqHeaders": func(rs []*tmpl.Route) []string {
		var out []string
		for _, r := range rs {
			for _, h := range r.ReqHeaders {
				if !slices.Contains(out, h) {
					out = append(out, h)
				}
			}
		}
		return out
	},
	"respHeaders": func(rs []*tmpl.Route) []string {
		var out []string
		for _, r := range rs {
			for _, h := range r.RespHeaders {
				if !slices.Contains(out, h) {
					out = append(out, h)
				}
			}
		}
		return out
	},
}

// Flavor is n/envoy's definition.
var Flavor = &tmpl.Flavor{
	ID: ID, DisplayName: "Envoy", Icon: "server", Binary: "envoy", Requirement: hostreq.Envoy, Router: "envoy",
	Description: "Kild's routes, rules and certificates served by Envoy, from templates you can edit.",
	Templates:   templates, Funcs: funcs,
	Fields:  []string{"path", "host", "method", "query", "header", "cookie", "ip", "user_agent"},
	Actions: []string{"block", "redirect", "respond", "headers", "cache", "route"},
	Run: func(_ *tmpl.Config, bin, dir string) []string {
		return []string{bin, "-c", filepath.Join(dir, "envoy.yaml"), "--log-level", "warn"}
	},
	Validate: func(_ *tmpl.Config, bin, dir string) []string {
		return []string{bin, "--mode", "validate", "-c", filepath.Join(dir, "envoy.yaml")}
	},
	RestartFiles: []string{"envoy.yaml"},
	ParseLog:     parseLog,
	CheckRules:   checkRules,
}

// checkRules refuses what ext_authz cannot do: remove a response header,
// and one header name used for both the request and the response (the
// allowed-header lists are shared by every route).
func checkRules(rs []rules.Rule, all *ingressv1.RouteSnapshot) string {
	req, resp := map[string]bool{}, map[string]bool{}
	for _, rt := range all.GetHttpRoutes() {
		other, _ := rules.Parse([]byte(rt.RulesJson))
		for _, r := range other {
			for _, h := range r.Then.Headers {
				if r.Then.Type != "headers" {
					continue
				}
				if h.Where == "request" {
					req[http.CanonicalHeaderKey(h.Name)] = true
				} else {
					resp[http.CanonicalHeaderKey(h.Name)] = true
				}
			}
		}
	}
	for _, r := range rs {
		if r.Then.Type != "headers" {
			continue
		}
		for _, h := range r.Then.Headers {
			n := http.CanonicalHeaderKey(h.Name)
			switch {
			case h.Where != "request" && h.Op == "remove":
				return "rule " + r.ID + ": n/envoy cannot remove a response header for only some requests; set it to an empty value instead, or use n/caddy"
			case req[n] && resp[n]:
				return "rule " + r.ID + ": n/envoy cannot use " + n + " as both a request and a response header in rules on the same router; rename one"
			}
		}
	}
	return ""
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	r, err := tmpl.New(Flavor, env)
	if err != nil {
		return nil, err
	}
	return r.Plugin(), nil
}

func parseLog(line []byte) *ingressv1.AccessLogEntry {
	var l struct{ T, Route, Host, Method, Path, Status, In, Out, Dur, Up, IP, UA, Ref, Rule, Rid string }
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	id := tmpl.RouteID(l.Route)
	if id == "" {
		return nil
	}
	dash := func(s string) string {
		if s == "-" {
			return ""
		}
		return s
	}
	u := func(s string) uint64 { v, _ := strconv.ParseUint(s, 10, 64); return v }
	t, _ := strconv.ParseFloat(l.T, 64)
	return &ingressv1.AccessLogEntry{TimeMs: int64(t * 1000), RouteId: id, Method: l.Method, Host: l.Host, Path: l.Path,
		Status: uint32(u(l.Status)), BytesIn: u(l.In), BytesOut: u(l.Out), DurationMs: uint32(u(l.Dur)), UpstreamMs: uint32(u(l.Up)),
		RemoteAddr: l.IP, UserAgent: dash(l.UA), Referer: dash(l.Ref), RuleId: dash(l.Rule), TraceId: dash(l.Rid)}
}
