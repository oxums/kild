// Package nginx is n/nginx: Kild's routes and rules served by nginx, from a
// template folder the admin can edit (D97, plugins/ingress/internal/tmpl).
// Rules and maintenance run in Kild's decision service through auth_request;
// its answers come back through error_page, the pattern oauth2-proxy
// documents for nginx (https://oauth2-proxy.github.io/oauth2-proxy/configuration/integration).
package nginx

import (
	"embed"
	"encoding/json"
	"strconv"
	"strings"
	"text/template"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "n/nginx"

func init() { sdk.Register(ID, New) }

//go:embed templates/*.tmpl
var templates embed.FS

// nq quotes s for nginx: a double-quoted string where $ cannot start a variable.
func nq(s string) string { return nqv(s, "") }

// nqv quotes s and appends raw (an nginx variable such as $request_uri).
func nqv(s, raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", "${kild_dollar}", "\n", " ", "\r", " ")
	return `"` + r.Replace(s) + raw + `"`
}

// Flavor is n/nginx's definition.
var Flavor = &tmpl.Flavor{
	ID: ID, DisplayName: "nginx", Icon: "server", Binary: "nginx", Requirement: hostreq.Nginx, Router: "nginx",
	Description: "Kild's routes, rules and certificates served by nginx, from templates you can edit.",
	Templates:   templates,
	Funcs: template.FuncMap{"nq": nq, "nqv": nqv,
		"listen": func(bind string, port int) string {
			if bind == "" {
				return strconv.Itoa(port)
			}
			if strings.Contains(bind, ":") {
				bind = "[" + bind + "]"
			}
			return bind + ":" + strconv.Itoa(port)
		},
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		}},
	Fields:  []string{"path", "host", "method", "query", "header", "cookie", "ip", "user_agent"},
	Actions: []string{"block", "redirect", "respond", "rewrite", "headers", "cache", "route"},
	Run: func(_ *tmpl.Config, bin, dir string) []string {
		return []string{bin, "-p", dir, "-c", "nginx.conf", "-g", "daemon off;"}
	},
	Validate: func(_ *tmpl.Config, bin, dir string) []string {
		return []string{bin, "-t", "-q", "-p", dir, "-c", "nginx.conf"}
	},
	Reload: func(_ *tmpl.Config, bin, dir string) []string {
		return []string{bin, "-p", dir, "-c", "nginx.conf", "-s", "reload"}
	},
	ParseLog: parseLog,
	CheckRules: func(rs []rules.Rule, _ *ingressv1.RouteSnapshot) string {
		for _, r := range rs {
			for _, h := range r.Then.Headers {
				if r.Then.Type == "headers" && h.Where != "request" && h.Op == "remove" {
					return "rule " + r.ID + ": n/nginx cannot remove a response header for only some requests; set it to an empty value instead, or use n/caddy"
				}
			}
		}
		return ""
	},
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	r, err := tmpl.New(Flavor, env)
	if err != nil {
		return nil, err
	}
	return r.Plugin(), nil
}

// parseLog reads one line of the "kild" log_format.
func parseLog(line []byte) *ingressv1.AccessLogEntry {
	var l struct{ T, Route, Host, Method, Path, Status, In, Out, Dur, Up, Addr, IP, UA, Ref, Rule, Rid string }
	if json.Unmarshal(line, &l) != nil || l.Route == "" || l.Route == "-" {
		return nil
	}
	f := func(s string) float64 {
		s, _, _ = strings.Cut(s, ",") // several upstream tries: the first
		v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return v
	}
	u := func(s string) uint64 { v, _ := strconv.ParseUint(s, 10, 64); return v }
	return &ingressv1.AccessLogEntry{TimeMs: int64(f(l.T) * 1000), RouteId: l.Route, Method: l.Method, Host: l.Host, Path: l.Path,
		Status: uint32(u(l.Status)), BytesIn: u(l.In), BytesOut: u(l.Out), DurationMs: uint32(f(l.Dur) * 1000), UpstreamMs: uint32(f(l.Up) * 1000),
		RemoteAddr: l.IP, UserAgent: l.UA, Referer: l.Ref, RuleId: l.Rule, TraceId: l.Rid,
		StartUs: int64((f(l.T) - f(l.Dur)) * 1e6), DurationUs: int64(f(l.Dur) * 1e6)} // its time is the end of the request
}
