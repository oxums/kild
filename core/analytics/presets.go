package analytics

import (
	"net/netip"
	"slices"

	"github.com/lu2000luk/kild/core/router/bots"
)

// Preset is one counting-filter bundle (D38). User-agent presets are the
// lists in core/router/bots (shared with the router's firewall presets);
// "kild" and "private" are Kild's own traffic and the private address
// ranges, which are no third-party bot list.
type Preset struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	UserAgents  []string `json:"userAgents,omitempty" doc:"Substrings matched case-insensitively."`
	Exact       []string `json:"exact,omitempty" doc:"Whole user agents matched case-insensitively."`
	Ranges      []string `json:"ranges,omitempty" doc:"Address ranges (CIDR)."`
	EmptyUA     bool     `json:"emptyUserAgent,omitempty" doc:"Also matches a request with no user agent."`
	Default     bool     `json:"default" doc:"On in analytics.filters.default_presets' default."`
}

// PresetUpdate is a newer version of a preset a service still uses an older one of.
type PresetUpdate struct {
	ID      string   `json:"id"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

// presetOrder is the spec's table order (docs/17 "Counting filters").
var presetOrder = []string{"search-engines", "ai-crawlers", "social", "seo-tools", "uptime", "kild", "libraries", "headless", "feeds", "scanners", "private"}

// defaultPresets are on in a new service (the default of analytics.filters.default_presets).
var defaultPresets = []string{"search-engines", "ai-crawlers", "social", "seo-tools", "uptime", "kild"}

// kildAgents are the user agents Kild's own requests send (uptime checks,
// health checks, the activator's wake probes, the doctor).
var kildAgents = []string{"kild-uptime", "kild-doctor", "kild-helpers", "kild-registry-mirror"}

// privateRanges: loopback, RFC 1918, CGNAT (also Tailscale), link-local and IPv6 unique local.
var privateRanges = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16", "::1/128", "fc00::/7", "fe80::/10"}

func fromList(l bots.List, version string) Preset {
	p := Preset{ID: l.ID, Name: l.Name, Description: l.Description, Version: version, UserAgents: l.UserAgents, Default: slices.Contains(defaultPresets, l.ID)}
	if l.ID == "libraries" {
		p.Name, p.EmptyUA = "Non-browser user agents", true
		p.Description = "Programs rather than browsers, and requests with no user agent. APIs get this traffic legitimately, so it is off by default."
	}
	return p
}

// Presets lists every preset at today's version, in the spec's order.
func Presets() []Preset {
	var out []Preset
	for _, id := range presetOrder {
		if p, ok := presetAt(id, ""); ok {
			out = append(out, p)
		}
	}
	return out
}

// presetAt is a preset at a version ("" or the current one: today's).
func presetAt(id, version string) (Preset, bool) {
	switch id {
	case "kild":
		return Preset{ID: id, Name: "Kild internal", Version: bots.Version, Default: true, Exact: []string{"kild"},
			UserAgents:  kildAgents,
			Description: "Kild's own requests: uptime checks, health checks, wake probes and the doctor."}, true
	case "private":
		return Preset{ID: id, Name: "Private networks", Version: bots.Version, Ranges: privateRanges,
			Description: "Loopback, RFC 1918, CGNAT and Tailscale (100.64.0.0/10), link-local and IPv6 unique local addresses: traffic from inside your own networks."}, true
	}
	l, _, ok := bots.At(id, version)
	if !ok {
		return Preset{}, false
	}
	v := l.Version
	if v == "" {
		v = bots.Version
	}
	return fromList(l, v), true
}

// presetUpdate says what moving a preset from version to today adds and removes (nil: nothing newer).
func presetUpdate(id, version string) *PresetUpdate {
	if version == "" || version == bots.Version {
		return nil
	}
	old, ok1 := presetAt(id, version)
	cur, ok2 := presetAt(id, "")
	if !ok1 || !ok2 || old.Version == cur.Version {
		return nil
	}
	u := &PresetUpdate{ID: id, From: old.Version, To: cur.Version, Added: []string{}, Removed: []string{}}
	all := func(p Preset) []string {
		return append(append(append([]string{}, p.UserAgents...), p.Exact...), p.Ranges...)
	}
	o, c := all(old), all(cur)
	for _, x := range c {
		if !slices.Contains(o, x) {
			u.Added = append(u.Added, x)
		}
	}
	for _, x := range o {
		if !slices.Contains(c, x) {
			u.Removed = append(u.Removed, x)
		}
	}
	return u
}

// prefixes parses a preset's ranges (they are constants; a bad one is a bug caught by the tests).
func prefixes(rs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(rs))
	for _, r := range rs {
		if p, err := netip.ParsePrefix(r); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}
