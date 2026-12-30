package router

import (
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Pages are the custom pages a router serves for a service while the app
// cannot answer: its own errors (the upstream refused or timed out), no
// deployment yet, a deployment on its way, waking from sleep, and
// maintenance. Each is HTML with a few placeholders: {{service}},
// {{retry_after}}, {{state}} and {{accent}} are filled by the core,
// {{request_id}} and {{status}} by the router per request. Empty: the
// project default, then Kild's built-in page.
type Pages struct {
	UpstreamError string `json:"upstreamError,omitempty" doc:"The app refused the connection, crashed or timed out (502/504), or answered 502 itself (browsers get this page instead, as Cloudflare does)."`
	Deploying     string `json:"deploying,omitempty" doc:"No deployment is running yet (503)."`
	Waking        string `json:"waking,omitempty" doc:"The service slept and is starting again (503)."`
	Maintenance   string `json:"maintenance,omitempty" doc:"Maintenance mode is on (503)."`
	Building      string `json:"building,omitempty" doc:"Nothing serves yet and a deployment is on its way (503); {{state}} is Waiting, Building or Deploying."`
	Failed        string `json:"failed,omitempty" doc:"Nothing serves, nothing is on its way and the newest deploy failed (503)."`
	Offline       string `json:"offline,omitempty" doc:"A sandbox's exposed port while the sandbox is paused (503); it answers again once resumed (D126)."`
	Crashed       string `json:"crashed,omitempty" doc:"Nothing serves, nothing is on its way and the newest deployment crashed: it exited while starting, or its restarts gave up (503)."`
	Paused        string `json:"paused,omitempty" doc:"The service's deployment is paused: stopped until someone resumes it (503)."`
}

// PagePlaceholders are the placeholders a page may use.
var PagePlaceholders = []string{"{{service}}", "{{retry_after}}", "{{request_id}}", "{{status}}", "{{state}}", "{{accent}}"}

// Merge fills p's empty pages from def.
func (p Pages) Merge(def Pages) Pages {
	pick := func(a, b string) string {
		if strings.TrimSpace(a) != "" {
			return a
		}
		return b
	}
	return Pages{pick(p.UpstreamError, def.UpstreamError), pick(p.Deploying, def.Deploying), pick(p.Waking, def.Waking), pick(p.Maintenance, def.Maintenance), pick(p.Building, def.Building), pick(p.Failed, def.Failed), pick(p.Offline, def.Offline),
		pick(p.Crashed, def.Crashed), pick(p.Paused, def.Paused)}
}

// ValidatePages checks sizes and placeholders.
func ValidatePages(p Pages, maxBytes int) error {
	var errs Errors
	for name, v := range map[string]string{"upstreamError": p.UpstreamError, "deploying": p.Deploying, "waking": p.Waking, "maintenance": p.Maintenance, "building": p.Building, "failed": p.Failed, "offline": p.Offline, "crashed": p.Crashed, "paused": p.Paused} {
		if maxBytes > 0 && len(v) > maxBytes {
			errs = append(errs, Error{"/" + name, fmt.Sprintf("the page is %d bytes; at most %d (router.pages.max_bytes). Move images and styles to a URL", len(v), maxBytes)})
		}
		if strings.ContainsRune(v, 0) {
			errs = append(errs, Error{"/" + name, "the page contains a NUL byte; save it as UTF-8 text"})
		}
		for rest := v; ; {
			i := strings.Index(rest, "{{")
			if i < 0 {
				break
			}
			j := strings.Index(rest[i:], "}}")
			if j < 0 {
				break
			}
			ph := rest[i : i+j+2]
			known := false
			for _, k := range PagePlaceholders {
				known = known || k == ph
			}
			if !known {
				errs = append(errs, Error{"/" + name, fmt.Sprintf("unknown placeholder %s; use %s", ph, strings.Join(PagePlaceholders, ", "))})
			}
			rest = rest[i+j+2:]
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// Fill replaces the core's placeholders (HTML-escaped): the service's
// name, the seconds to wait, the building state's title ({{state}}) and the
// accent colour ({{accent}}).
func Fill(page, service string, retryAfter int, state, accent string) string {
	return strings.NewReplacer("{{service}}", html.EscapeString(service), "{{retry_after}}", strconv.Itoa(retryAfter),
		"{{state}}", html.EscapeString(StateTitle(state)), "{{accent}}", html.EscapeString(accent)).Replace(page)
}

// StateTitle is the building page's title for a deployment state.
func StateTitle(state string) string {
	switch state {
	case "building":
		return "Building"
	case "deploying":
		return "Deploying"
	case "starting": // the starting page: nothing on its way, no endpoint yet
		return "Starting"
	case "failed": // the deploy failed page
		return "Deploy failed"
	case "crashed":
		return "Crashed"
	case "paused":
		return "Paused"
	}
	return "Waiting" // queued, or waiting on dependencies or an approval
}

// Maintenance is a service's maintenance mode: on now, or scheduled.
type Maintenance struct {
	Enabled    bool       `json:"enabled" doc:"On (within the window when one is set)."`
	StartsAt   *time.Time `json:"startsAt,omitempty" doc:"Scheduled start; absent: now."`
	EndsAt     *time.Time `json:"endsAt,omitempty" doc:"Scheduled end; absent: until switched off."`
	Bypass     []string   `json:"bypass,omitempty" doc:"Client addresses or ranges (CIDR) that still reach the app."`
	RetryAfter int        `json:"retryAfter,omitempty" doc:"Seconds sent as Retry-After; 0: router.maintenance.retry_after."`
	Message    string     `json:"message,omitempty" doc:"Why, shown on the built-in page and in the activity feed."`
	AllowTeam  *bool      `json:"allowTeam,omitempty" doc:"Team members get through with a link from POST /v1/resources/{id}/maintenance/bypass-link (D66). Absent: router.maintenance.allow_team."`
}

// Team bypass (D66): the router lets a request through maintenance when it
// carries cookie BypassCookie=<secret>, and turns ?BypassQuery=<secret> into
// that cookie with a redirect, the way Vercel's protection bypass sets its
// cookie (x-vercel-set-bypass-cookie, a redirect with Set-Cookie, SameSite=Lax).
const (
	BypassCookie = "kild_maintenance"
	BypassQuery  = "kild_bypass"
)

// NewBypassSecret is a fresh random team-bypass secret (256 bits, base64url).
func NewBypassSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24+)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ValidBypassSecret reports whether s is safe to put in a cookie, a query
// string and a router's matcher unescaped: 22-128 characters of A-Z a-z 0-9 - _.
func ValidBypassSecret(s string) bool {
	if len(s) < 22 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// Active reports whether maintenance is on at t.
func (m Maintenance) Active(t time.Time) bool {
	return m.Enabled && (m.StartsAt == nil || !t.Before(*m.StartsAt)) && (m.EndsAt == nil || t.Before(*m.EndsAt))
}

// ValidateMaintenance checks the window and the bypass list.
func ValidateMaintenance(m Maintenance, maxBypass int) error {
	var errs Errors
	if m.StartsAt != nil && m.EndsAt != nil && !m.EndsAt.After(*m.StartsAt) {
		errs = append(errs, Error{"/endsAt", "the end is not after the start; pick a later end"})
	}
	if maxBypass > 0 && len(m.Bypass) > maxBypass {
		errs = append(errs, Error{"/bypass", fmt.Sprintf("%d addresses; at most %d (router.maintenance.max_bypass)", len(m.Bypass), maxBypass)})
	}
	for i, b := range m.Bypass {
		if NormalizeCIDR(b) == "" {
			errs = append(errs, Error{"/bypass/" + strconv.Itoa(i), fmt.Sprintf("%q is not an address or range; write 203.0.113.7 or 203.0.113.0/24", b)})
		}
	}
	if m.RetryAfter < 0 || m.RetryAfter > 86400 {
		errs = append(errs, Error{"/retryAfter", "retryAfter is 0–86400 seconds"})
	}
	if len(m.Message) > 500 {
		errs = append(errs, Error{"/message", "the message is at most 500 characters"})
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// NormalizeCIDR turns an address or range into CIDR form ("" when invalid).
func NormalizeCIDR(s string) string {
	if _, n, err := net.ParseCIDR(s); err == nil {
		return n.String()
	}
	if ip := net.ParseIP(s); ip != nil {
		if ip.To4() != nil {
			return ip.String() + "/32"
		}
		return ip.String() + "/128"
	}
	return ""
}

// pageTemplate is the one design of every built-in page (the Figma
// "Kild/Building" frame): the Kild sphere and a big title in Cal Sans (a 4 KB
// subset of the titles' letters and the digits, OFL) on near-black, the explanation in muted
// text, and at the bottom left a countdown and the status with the request id.
// Everything is inline (font, 192 px WebP logo), so it loads with no further
// request. At 0 the page fetches itself again: the same kind of page swaps its
// title and text in place and counts down again; anything else (the app is
// back, or another page) replaces it. Without scripts a meta refresh reloads.
// The waking page asks at once and the activator holds that request (Prefer: wait)
// while it counts down, so it is replaced the moment the service is up.
// [[kind]], [[title]], [[text]] and [[foot]] are filled here; the
// <!--retry--> regions (countdown, script, meta refresh) are kept or cut.
//
//go:embed page.html
var pageTemplate string

var retryRegion = regexp.MustCompile(`(?s)<!--retry-->.*?<!--/retry-->`)

func builtin(kind, title, text, foot string, retry bool) string {
	s := strings.NewReplacer("<!--retry-->", "", "<!--/retry-->", "").Replace(pageTemplate)
	if !retry {
		s = retryRegion.ReplaceAllString(pageTemplate, "")
	}
	return strings.NewReplacer("[[kind]]", kind, "[[title]]", title, "[[text]]", text, "[[foot]]", foot).Replace(s)
}

const foot = "{{status}} · request {{request_id}}"

// DefaultAccent is router.pages.accent's default (the UI's "building" purple).
const DefaultAccent = "#8f86f7"

// BuiltinPages are Kild's default pages. retry: the error pages (not
// responding, starting, waking, maintenance, deploy failed, crashed, paused)
// count down and check again (router.pages.auto_retry; deploy failed, crashed
// and paused only with their router.pages.*_retry); the building page always does.
func BuiltinPages(retry bool) Pages {
	return Pages{
		UpstreamError: builtin("upstream-error", "{{status}}", "{{service}} could not answer: it refused the connection, timed out, or reported a bad gateway. Try again in a moment; if it keeps happening, its owner can check the service's logs in Kild.", "request {{request_id}}", retry),
		Deploying:     builtin("starting", "Starting", "{{service}} has no running deployment yet. It answers here once its deployment is live.", foot, retry),
		Waking:        WakingPage("{{service}} was asleep after a while without traffic and is starting again.", retry),
		Maintenance:   builtin("maintenance", "Under maintenance", "{{service}} is down for maintenance and will be back shortly.", foot, retry),
		Building:      builtin("building", "{{state}}", "", "", true),
		Failed:        builtin("failed", "Deploy failed", "The latest deploy of {{service}} failed, and no earlier deployment is running. Its owner can open the deploy's logs in Kild to see why, then deploy again.", foot, retry),
		Offline:       builtin("offline", "Offline", "{{service}} is paused, so nothing answers here right now. This page checks again by itself; its owner can resume it in Kild (Sandboxes › Resume).", foot, retry),
		Crashed:       builtin("crashed", "Crashed", "{{service}} stopped: its process exited and was not restarted, and no earlier deployment is running. Its owner can open its logs in Kild to see why, then deploy again.", foot, retry),
		Paused:        builtin("paused", "Paused", "{{service}} is paused, so nothing answers here right now. It answers again once its owner resumes it in Kild.", foot, retry),
	}
}

// The pages of a sleeping service (D373). While it wakes: the design and the
// countdown of the building page, with what it waits for as the text. text is HTML.
func WakingPage(text string, retry bool) string {
	return builtin("waking", "Starting", text, foot, retry)
}

// WakeFailedPage says why a wake failed, and does not ask again by itself. text
// is HTML; logs is where somebody with access reads more ("": a stranger).
func WakeFailedPage(text, logs string) string {
	link := ""
	if logs != "" {
		link = `<a class="k-b" href="` + html.EscapeString(logs) + `">Open the deploy logs</a>`
	}
	return builtin("waking-failed", "Still asleep", text+`</p><style>`+
		`.k-a{display:flex;flex-wrap:wrap;gap:.7em;margin-top:clamp(18px,2.2vw,30px)}`+
		`.k-b{display:inline-flex;align-items:center;min-height:44px;padding:.62em 1.05em;border-radius:.7em;font-weight:500;text-decoration:none;color:#f4f4f5;background:#27272a;transition:transform .16s cubic-bezier(.22,1,.36,1),background .16s}`+
		`.k-1{color:#111112;background:#f4f4f5}.k-b:active{transform:scale(.97)}.k-b:focus-visible{outline:2px solid {{accent}};outline-offset:3px}`+
		`@media (hover:hover){.k-b:hover{background:#3f3f46}.k-1:hover{background:#fff}}</style>`+
		`<div class="k-a"><a class="k-b k-1" href="">Try again</a>`+link+`</div><p hidden>`, foot, false)
}

// NotSentPage answers a form that waited for a sleeping service in vain. It has
// no countdown: loading it again would send the form again.
func NotSentPage() string {
	return builtin("waking-form", "Still starting", "{{service}} was asleep and needs longer to start, so what you sent was not delivered. Go back, wait a moment and send it again.", foot, false)
}

// Refreshing makes a waking page of the user's own load again by itself, as
// Kild's does. One made from Kild's page, or with a refresh of its own, does already.
func Refreshing(page string) string {
	if strings.Contains(page, `name="kild-page"`) || strings.Contains(strings.ToLower(page), `http-equiv="refresh"`) {
		return page
	}
	return page + `<meta http-equiv="refresh" content="{{retry_after}}">`
}

// DownAnswer is what programs get where a route's failed_html would go to a
// browser (state: RoutePages.failed_state): a JSON body and a plain-text one
// naming host, the same on every router.
func DownAnswer(state, host string) (jsonBody, text string) {
	switch state {
	case "crashed":
		return `{"error":"crashed"}`, "Kild: " + host + " has no running deployment: it crashed. Its owner can open its logs in Kild and deploy again.\n"
	case "paused":
		return `{"error":"paused"}`, "Kild: " + host + " is paused. It answers again once its owner resumes it in Kild.\n"
	}
	return `{"error":"deploy_failed"}`, "Kild: " + host + " has no running deployment: its latest deploy failed. Its owner can open the deploy's logs in Kild and deploy again.\n"
}

// KildPage is a page in the look of Kild's router pages, with no countdown,
// for the core's own pages under the reserved path (the challenge page).
// title and foot are plain text; bodyHTML is trusted HTML placed after the
// text paragraph.
func KildPage(kind, title, text, bodyHTML, foot, service, accent string) string {
	e := html.EscapeString
	return Fill(builtin(kind, e(title), e(text)+"</p>"+bodyHTML+"<p hidden>", e(foot), false), service, 0, "", accent)
}

// UnreachablePage is the page of a sandbox's exposed port while the router has no way to the machine it runs on (D371).
func UnreachablePage(retry bool) string {
	return builtin("offline", "Out of reach", "{{service}} runs on another machine, which Kild cannot reach right now. This page checks again by itself; its owner sees the reason and the fix in Kild, beside the port.", foot, retry)
}

// FrontMessage is what a tunnel's origin front (plugins/ingress/internal/front) says where it
// has nothing to serve: Text to the visitor; Owner, with a link to the guide, to whoever runs the server.
type FrontMessage struct {
	Kind, Title, Text  string
	Owner, Link, Guide string
	Status             int
}

// Page is m in the look of Kild's pages. retry: the seconds until it looks again by itself; 0: it does not.
func (m FrontMessage) Page(retry int) string {
	e := html.EscapeString
	body := e(m.Text) + `</p><p style="margin:1em 0 0;max-width:42em;color:#8b8b94">` + e(m.Owner) + ` <a style="color:inherit" href="` + e(m.Guide) + `">` + e(m.Link) + `</a>`
	return Fill(builtin(m.Kind, m.Title, body, strconv.Itoa(m.Status), retry > 0), "Kild", retry, "", DefaultAccent)
}

// PlainText is m for programs.
func (m FrontMessage) PlainText() string { return m.Text + "\n" + m.Owner + " " + m.Guide + "\n" }

// NotFoundPage is the page for a host no route claims. {{host}} is left for
// the router (the request's host), like {{request_id}}.
func NotFoundPage() string {
	return Fill(builtin("not-found", "Not found", "Nothing is published at {{host}}. If this domain is yours, add it to a service in Kild (the service's Settings › Networking) and point its DNS at this server.", foot, false),
		"Kild", 0, "", DefaultAccent)
}

// Browser detection (D86): Kild's pages go to people, not to scripts. A
// request gets a page when its User-Agent is a browser's (BrowserUA) and not
// a bot's, a crawler's, a link preview's or an HTTP library's (NotBrowserUA),
// and its Accept names text/html (a page load, not the app's own fetch()).
// The patterns are RE2, so routers can match them themselves (Caddy's
// header_regexp).
const (
	BrowserUA    = `Mozilla/`
	NotBrowserUA = `(?i)bot\b|bot/|crawl|spider|slurp|headless|lighthouse|preview|facebookexternalhit|embedly|whatsapp|curl|wget|httpie|python|go-http-client|okhttp|axios|node-fetch|undici|postman|insomnia|java/|apache-httpclient|libwww|guzzle|ruby|dart|scrapy|uptime|pingdom|monitor|check`
)

var browserUA, notBrowserUA = regexp.MustCompile(BrowserUA), regexp.MustCompile(NotBrowserUA)

// IsBrowser reports whether a request with these User-Agent and Accept
// headers gets Kild's pages.
func IsBrowser(userAgent, accept string) bool {
	return strings.Contains(accept, "text/html") && browserUA.MatchString(userAgent) && !notBrowserUA.MatchString(userAgent)
}
