package router

import (
	"fmt"
	"html"
	"net"
	"strconv"
	"strings"
	"time"
)

// Pages are the custom pages a router serves for a service while the app
// cannot answer: its own errors (the upstream refused or timed out), no
// deployment yet, waking from sleep, and maintenance. Each is HTML with a few
// placeholders: {{service}} and {{retry_after}} are filled by the core,
// {{request_id}} and {{status}} by the router per request. Empty: the
// project default, then Kild's built-in page.
type Pages struct {
	UpstreamError string `json:"upstreamError,omitempty" doc:"The app refused the connection, crashed or timed out (502/504)."`
	Deploying     string `json:"deploying,omitempty" doc:"No deployment is running yet (503)."`
	Waking        string `json:"waking,omitempty" doc:"Waking from sleep took too long (503)."`
	Maintenance   string `json:"maintenance,omitempty" doc:"Maintenance mode is on (503)."`
}

// PagePlaceholders are the placeholders a page may use.
var PagePlaceholders = []string{"{{service}}", "{{retry_after}}", "{{request_id}}", "{{status}}"}

// Merge fills p's empty pages from def.
func (p Pages) Merge(def Pages) Pages {
	pick := func(a, b string) string {
		if strings.TrimSpace(a) != "" {
			return a
		}
		return b
	}
	return Pages{pick(p.UpstreamError, def.UpstreamError), pick(p.Deploying, def.Deploying), pick(p.Waking, def.Waking), pick(p.Maintenance, def.Maintenance)}
}

// ValidatePages checks sizes and placeholders.
func ValidatePages(p Pages, maxBytes int) error {
	var errs Errors
	for name, v := range map[string]string{"upstreamError": p.UpstreamError, "deploying": p.Deploying, "waking": p.Waking, "maintenance": p.Maintenance} {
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

// Fill replaces the core's placeholders (HTML-escaped).
func Fill(page, service string, retryAfter int) string {
	return strings.NewReplacer("{{service}}", html.EscapeString(service), "{{retry_after}}", strconv.Itoa(retryAfter)).Replace(page)
}

// Maintenance is a service's maintenance mode: on now, or scheduled.
type Maintenance struct {
	Enabled    bool       `json:"enabled" doc:"On (within the window when one is set)."`
	StartsAt   *time.Time `json:"startsAt,omitempty" doc:"Scheduled start; absent: now."`
	EndsAt     *time.Time `json:"endsAt,omitempty" doc:"Scheduled end; absent: until switched off."`
	Bypass     []string   `json:"bypass,omitempty" doc:"Client addresses or ranges (CIDR) that still reach the app."`
	RetryAfter int        `json:"retryAfter,omitempty" doc:"Seconds sent as Retry-After; 0: router.maintenance.retry_after."`
	Message    string     `json:"message,omitempty" doc:"Why, shown on the built-in page and in the activity feed."`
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

// Built-in pages, used when neither the service nor the project has one.
const builtinPage = `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title>` +
	`<style>:root{color-scheme:light dark}body{font:15px/1.5 system-ui,sans-serif;display:grid;place-items:center;min-height:100vh;margin:0}` +
	`main{max-width:32rem;padding:2rem}h1{font-size:1.25rem;margin:0 0 .5rem}small{opacity:.6}</style>` +
	`<main><h1>%s</h1><p>%s</p><small>{{status}} · request {{request_id}}</small></main></html>`

// BuiltinPages are Kild's default pages.
func BuiltinPages() Pages {
	return Pages{
		UpstreamError: fmt.Sprintf(builtinPage, "Not responding", "{{service}} is not responding", "The app did not answer in time or refused the connection. Try again in a moment; if it keeps happening, its owner can check the service's logs in Kild."),
		Deploying:     fmt.Sprintf(builtinPage, "Starting", "{{service}} is starting", "There is no running deployment yet. This page will work again once the deployment is live; try again in {{retry_after}} seconds."),
		Waking:        fmt.Sprintf(builtinPage, "Waking up", "{{service}} is waking up", "It was asleep after a while without traffic and is starting again. Reload in a few seconds."),
		Maintenance:   fmt.Sprintf(builtinPage, "Maintenance", "{{service}} is down for maintenance", "It will be back shortly. Try again in {{retry_after}} seconds."),
	}
}
