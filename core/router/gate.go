package router

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// The gate actions (rate_limit, challenge, D197) run in the router's edge
// gate (core/router/gate), which keeps the counters and checks clearance
// cookies. Evaluate describes them without state, for "Try a request"; the
// gate passes its own GateFunc to EvaluateGate. What both share lives here,
// so a challenge looks the same in "Try a request" and at the router.

// DefaultReserved is the reserved path's default (setting router.reserved_path).
const DefaultReserved = "/.kild"

// ChallengeHeader marks a 403 that a passed challenge would lift.
const ChallengeHeader = "X-Kild-Challenge"

// GateRequest is the request as a gate action sees it: as the rules before
// it left it.
type GateRequest struct {
	Method, Host, Path, Query, IP, Country string
	Header                                 http.Header
	// HTTP is the request itself where the router has it (n/caddy), for a
	// check that reads the body (the WAF, D217); nil in the decision service
	// of the template routers, which never see bodies.
	HTTP *http.Request
}

// GateAnswer is what a gate action did. Status 0: the request carries on
// (after Delay).
type GateAnswer struct {
	Status   int
	Headers  map[string]string
	Body     string
	Location string
	Delay    time.Duration
	Tag      string // for the access log: rate_limited, delayed, challenged, cleared
	Effect   string // for "Try a request"
	// Request holds request headers to set before the service when the
	// request carries on (Status 0); an empty value removes the header. The
	// access check (D199) sets and strips the identity headers this way.
	Request map[string]string
	// Rule names what decided for the access line when it is not a router
	// rule: the WAF's matched Core Rule Set ids ("waf:942100,941100", or
	// "waf-detect:…" when it only detected).
	Rule string
}

// GateFunc runs one gate action for a router.
type GateFunc func(rule Rule, r GateRequest) GateAnswer

// Bucket is what a rate_limit counts a request against: a label for people
// and the value (an address or prefix, or a header's value, which the gate
// hashes before keeping). IPv6 addresses are grouped by v6Prefix bits, since
// one client usually holds a whole /64. A request without the key's header
// counts against its address.
func Bucket(a Action, ip string, h http.Header, v6Prefix int) (label, value string) {
	name := ""
	switch {
	case a.Key == "token":
		name = "Authorization"
	case strings.HasPrefix(a.Key, "header:"):
		name = strings.TrimPrefix(a.Key, "header:")
	}
	if name != "" {
		if v := strings.Join(h.Values(name), ","); v != "" {
			return "header " + http.CanonicalHeaderKey(name), v
		}
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "address", ip
	}
	addr = addr.Unmap()
	if addr.Is6() && v6Prefix > 0 && v6Prefix < 128 {
		p, _ := addr.Prefix(v6Prefix)
		return "address range", p.String()
	}
	return "address", addr.String()
}

// Challenge is the answer to a request a challenge rule stops: a browser
// loading a page goes to the challenge page and comes back to rd; anything
// else gets 403 with X-Kild-Challenge (JSON when it accepts JSON), since a
// program cannot solve it.
func Challenge(reserved string, r GateRequest) GateAnswer {
	if reserved == "" {
		reserved = DefaultReserved
	}
	page := reserved + "/challenge"
	accept := r.Header.Get("Accept")
	if (r.Method == "GET" || r.Method == "HEAD") && IsBrowser(r.Header.Get("User-Agent"), accept) {
		rd := r.Path
		if r.Query != "" {
			rd += "?" + r.Query
		}
		return GateAnswer{Status: http.StatusFound, Location: page + "?rd=" + url.QueryEscape(rd), Tag: "challenged",
			Headers: map[string]string{"Cache-Control": "no-store"}, Effect: "sends the visitor to the challenge page"}
	}
	h := map[string]string{ChallengeHeader: "required", "Cache-Control": "no-store"}
	body := "Kild: this address asks visitors to prove they are human first. Open it in a browser, or ask the site's owner for an API route without a challenge.\n"
	if strings.Contains(accept, "json") {
		h["Content-Type"] = "application/json"
		body = fmt.Sprintf(`{"error":"challenge_required","challenge":%q}`+"\n", page)
	} else {
		h["Content-Type"] = "text/plain; charset=utf-8"
	}
	return GateAnswer{Status: http.StatusForbidden, Headers: h, Body: body, Tag: "challenged", Effect: "answers 403: a program cannot solve a challenge"}
}

// tryGate describes a gate action with no state, for "Try a request".
func tryGate(rule Rule, r GateRequest, cleared bool) GateAnswer {
	a := rule.Then
	if a.Type == "challenge" {
		if cleared {
			return GateAnswer{Tag: "cleared", Effect: "the visitor holds a clearance, so it carries on"}
		}
		return Challenge(DefaultReserved, r)
	}
	label, value := Bucket(a, r.IP, r.Header, 64)
	over := map[string]string{"": "rejects with 429", "reject": fmt.Sprintf("rejects with %d", a.StatusOr()), "challenge": "challenges", "delay": "slows it down, then rejects"}[a.Over]
	return GateAnswer{Effect: fmt.Sprintf("counts against the bucket for %s %s: %d per %s, burst %d; over the limit it %s",
		label, value, a.Rate, firstNonEmpty(a.Per, "minute"), a.BurstOr(), over)}
}
