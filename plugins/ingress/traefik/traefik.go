// Package traefik is n/traefik: Kild's routes served by Traefik (v3), from
// a template folder the admin can edit (D97, plugins/ingress/internal/tmpl).
// The dynamic file is hot-reloaded by Traefik's file provider; rules and
// maintenance run in Kild's decision service through ForwardAuth, whose
// non-2xx answers Traefik returns to the client as they are
// (https://doc.traefik.io/traefik/middlewares/http/forwardauth/).
package traefik

import (
	"embed"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "n/traefik"

func init() { sdk.Register(ID, New) }

//go:embed templates/*.tmpl
var templates embed.FS

// rule is the Traefik rule for a host and a path prefix.
func rule(host, prefix string) string {
	h := "Host(`" + host + "`)"
	if strings.HasPrefix(host, "*.") {
		h = "HostRegexp(`^[^.]+" + regexp.QuoteMeta(host[1:]) + "$`)"
	}
	if prefix == "/" {
		return h
	}
	return h + " && (Path(`" + prefix + "`) || PathPrefix(`" + prefix + "/`))"
}

// Flavor is n/traefik's definition.
var Flavor = &tmpl.Flavor{
	ID: ID, DisplayName: "Traefik", Icon: "server", Binary: "traefik", Requirement: hostreq.Traefik, Router: "traefik",
	Description: "Kild's routes, rules and certificates served by Traefik, from templates you can edit.",
	Templates:   templates,
	Funcs: template.FuncMap{"rule": rule, "str": strconv.Itoa, "path": func(a, b string) string { return filepath.Join(a, b) },
		"listen": func(bind string, port int) string {
			if strings.Contains(bind, ":") {
				bind = "[" + bind + "]"
			}
			return bind + ":" + strconv.Itoa(port)
		}},
	Fields:  []string{"path", "host", "method", "query", "header", "cookie", "ip", "user_agent"},
	Actions: []string{"block", "redirect", "respond", "headers"},
	Run: func(_ *tmpl.Config, bin, dir string) []string {
		return []string{bin, "--configFile=" + filepath.Join(dir, "traefik.yml")}
	},
	RestartFiles: []string{"traefik.yml"},
	ParseLog:     parseLog,
	CheckRules: func(rs []rules.Rule, _ *ingressv1.RouteSnapshot) string {
		for _, r := range rs {
			for _, h := range r.Then.Headers {
				if r.Then.Type == "headers" && h.Where != "request" {
					return "rule " + r.ID + ": n/traefik changes request headers only (ForwardAuth cannot touch the response); use n/caddy, n/nginx or n/envoy for response headers"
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

// parseLog reads one line of Traefik's JSON access log.
func parseLog(line []byte) *ingressv1.AccessLogEntry {
	var l struct {
		RouterName, RequestMethod, RequestHost, RequestPath, ClientHost, StartUTC string
		DownstreamStatus                                                          uint32
		RequestContentSize, DownstreamContentSize                                 uint64
		Duration, OriginDuration                                                  int64
		UA                                                                        string `json:"request_User-Agent"`
		Ref                                                                       string `json:"request_Referer"`
		Rule                                                                      string `json:"downstream_X-Kild-Rule"`
		Rid                                                                       string `json:"request_X-Request-Id"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	id := tmpl.RouteID(l.RouterName)
	if id == "" {
		return nil
	}
	t, _ := time.Parse(time.RFC3339Nano, l.StartUTC)
	return &ingressv1.AccessLogEntry{TimeMs: t.UnixMilli(), RouteId: id, Method: l.RequestMethod, Host: l.RequestHost, Path: l.RequestPath,
		Status: l.DownstreamStatus, BytesIn: l.RequestContentSize, BytesOut: l.DownstreamContentSize,
		DurationMs: uint32(l.Duration / 1e6), UpstreamMs: uint32(l.OriginDuration / 1e6), RemoteAddr: l.ClientHost, UserAgent: l.UA, Referer: l.Ref, RuleId: l.Rule, TraceId: l.Rid,
		StartUs: t.UnixMicro(), DurationUs: l.Duration / 1000}
}
