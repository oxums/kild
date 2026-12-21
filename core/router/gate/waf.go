package gate

import (
	"strconv"
	"strings"
)

// The WAF check (D217, D295): gate_json's checks.waf, written by core/waf
// and run by core/router/waf (Coraza with the OWASP Core Rule Set), which
// only n/caddy links: the template routers' decision service never sees a
// request body, so they declare Capabilities.waf false and a WAF on a
// service they serve is refused when staged. HttpRoute.waf_json (field 29)
// stays unused, as access_json did (D235): one hook for every check.

// WAFCheck is the WAF's name in gate_json's checks.
const WAFCheck = "waf"

// WAF modes and failure choices.
const (
	WAFDetect = "detect" // log what would have been blocked, block nothing
	WAFBlock  = "block"
	WAFPass   = "pass"
)

// WAFConfig is one route's WAF.
type WAFConfig struct {
	Mode      string `json:"mode" doc:"detect (log only) or block."`
	Paranoia  int    `json:"paranoia" doc:"The Core Rule Set's blocking paranoia level, 1 to 4."`
	Threshold int    `json:"threshold" doc:"The inbound anomaly score that blocks (the Core Rule Set's default is 5: one critical match)."`
	Methods   string `json:"methods,omitempty" doc:"Allowed request methods, space separated (tx.allowed_methods)."`
	// ContentTypes are the allowed request body types, space separated
	// (tx.allowed_request_content_type); empty: the Core Rule Set's list.
	ContentTypes string `json:"contentTypes,omitempty"`
	// InspectBytes is how much of a request body is inspected; the rest
	// streams to the service unread (waf.body.inspect_bytes).
	InspectBytes int    `json:"inspectBytes"`
	OnOversize   string `json:"onOversize" doc:"A body over InspectBytes: pass (inspect the start) or block (413)."`
	OnError      string `json:"onError" doc:"An engine error or panic: pass or block (503)."`
	MaxLogRules  int    `json:"maxLogRules,omitempty" doc:"How many matched rule ids the access line names."`
	MaxEngines   int    `json:"maxEngines,omitempty" doc:"How many compiled rule sets a router keeps (waf.engines.max)."`
	// Exclusions skip rules, everywhere or on a path.
	Exclusions []WAFExclusion `json:"exclusions,omitempty"`
}

// WAFExclusion skips Core Rule Set rules on a path.
type WAFExclusion struct {
	Rules []int  `json:"rules" doc:"Rule ids, such as 942100."`
	Path  string `json:"path,omitempty" doc:"/exact, /prefix/* or empty for every path."`
}

// Defaults fills what is unset with the settings' defaults.
func (c *WAFConfig) Defaults() {
	if c.Mode == "" {
		c.Mode = WAFDetect
	}
	if c.Paranoia == 0 {
		c.Paranoia = 1
	}
	if c.Threshold == 0 {
		c.Threshold = 5
	}
	if c.InspectBytes == 0 {
		c.InspectBytes = 128 << 10
	}
	if c.OnOversize == "" {
		c.OnOversize = WAFPass
	}
	if c.OnError == "" {
		c.OnError = WAFPass
	}
	if c.MaxLogRules == 0 {
		c.MaxLogRules = 8
	}
	if c.MaxEngines == 0 {
		c.MaxEngines = 16
	}
}

// EngineKey is what needs a compiled rule set of its own: routes that
// differ only in mode or exclusions share one (both are applied per request).
func (c *WAFConfig) EngineKey() string {
	return "p" + strconv.Itoa(c.Paranoia) + "|t" + strconv.Itoa(c.Threshold) + "|b" + strconv.Itoa(c.InspectBytes) + "|m" + c.Methods + "|c" + c.ContentTypes
}

// Excluded is the rule ids skipped for a request path (as sent, still
// escaped). A path an app may read differently from the router (an encoded
// slash, backslash or percent) gets only the exclusions for every path, so
// /upload%2F..%2Flogin never borrows /upload/*'s.
func (c *WAFConfig) Excluded(p string) []int {
	var out []int
	amb := ambiguous(p)
	cp := ""
	for _, e := range c.Exclusions {
		pat := strings.TrimSpace(e.Path)
		if pat != "" && pat != "/*" && pat != "*" {
			if amb {
				continue
			}
			if cp == "" {
				cp = CleanPath(p)
			}
			if !MatchPath(pat, cp) {
				continue
			}
		}
		out = append(out, e.Rules...)
	}
	return out
}
