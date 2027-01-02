package config

import (
	"net"
	"net/url"
	"strings"
	"time"
)

// Settings for generated forms (web/src/forms) and the service Settings tab.
var (
	UIFormsBytesSnap = NewInt("ui.forms.bytes.snap", 10<<20, ui(Desc("Size slider snapping", "Size sliders such as memory and disk limits snap to multiples of this. Hold Alt while dragging to move in 1 MB steps. 0 turns snapping off."), Range(0, 1e12), UnitOf("bytes"))...)
	UIFormsRateSteps = NewString("ui.forms.rate.steps", "0, 1mb, 2mb, 5mb, 10mb, 25mb, 50mb, 100mb, 250mb, 500mb, 1gb", ui(Desc("Speed limit steps", "Stops of speed-limit sliders (per second), separated by commas; 0 is unlimited. Type an exact value in the field next to the slider."), IsAdvanced())...)

	UIFormsDurationSteps = NewString("ui.forms.duration.steps", "1s, 2s, 5s, 10s, 15s, 30s, 1m, 2m, 5m, 10m, 15m, 30m, 1h, 2h, 6h, 12h, 1d, 2d, 7d, 14d, 30d, 90d, 180d, 365d", ui(Desc("Time slider steps", "Stops that time sliders in Settings snap to, separated by commas (s, m, h, d). Both ends of a setting's range are always stops; a narrow range walks in whole seconds, minutes or hours instead. Type an exact value in the field next to the slider."), IsAdvanced())...)
	UIFormsDurationMsMax = NewDuration("ui.forms.duration.ms_max", 5*time.Second, ui(Desc("Milliseconds up to", "A time setting whose range ends at or under this keeps milliseconds and a plain slider, since fractions of a second matter there (animation lengths, typing delays). Longer ones show seconds, minutes, hours or days."), Range(0, 60000), StepOf(500), UnitOf("ms"), IsAdvanced())...)

	UIFormsDNSPoll    = NewDuration("ui.forms.domains.dns_poll", 10*time.Second, ui(Desc("DNS check interval", "How often a custom domain that isn't pointing at its service yet is checked again, while its row is on screen."), Range(2000, 600000), StepOf(1000), UnitOf("ms"))...)
	UIFormsPortsPoll  = NewDuration("ui.forms.domains.ports_poll", 5*time.Second, ui(Desc("Suggested ports check", "How often the ports a service suggests are looked up again while the form for a domain or a public port is open. 0: only when it opens."), Range(0, 600000), UnitOf("ms"), IsAdvanced())...)
	UIFormsDomainWait = NewDuration("ui.forms.domains.check_debounce", 400*time.Millisecond, ui(Desc("Domain check delay", "How long typing in a domain field must pause before the dashboard asks the server whether the name is free."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIFormsTrustHint  = NewBool("ui.forms.domains.trust_hint", true, ui(Desc("Untrusted certificate hint", "On domains whose certificate comes from Kild's local CA (.localhost and other internal names), check whether this browser trusts it and, when not, offer the certificate and the commands that trust it."))...)
	UIFormsTrustProbe = NewDuration("ui.forms.domains.trust_probe_timeout", 3*time.Second, ui(Desc("Certificate check timeout", "How long the dashboard waits for a local-CA domain to answer over HTTPS before it says the certificate isn't trusted yet."), Range(500, 60000), StepOf(500), UnitOf("ms"), IsAdvanced())...)

	UIFormsCronPresets = NewString("ui.forms.cron.presets", "*/15 * * * *, 0 * * * *, 0 3 * * *, 0 3 * * 1, 0 3 1 * *", ui(Desc("Schedule presets", "Cron expressions offered under a schedule field, separated by commas. Their names are written from the expression."))...)
	UIFormsCronPreview = NewInt("ui.forms.cron.preview_count", 3, ui(Desc("Upcoming runs shown", "How many next run times a schedule field lists."), Range(0, 10))...)

	UIFormsSectionsClosed   = NewString("ui.forms.sections.collapsed", "Bandwidth, Teardown, Simulation", ui(Desc("Sections folded by default", "Form sections (by title, separated by commas) that start folded until you open them."))...)
	UIFormsSectionsRemember = NewBool("ui.forms.sections.remember", true, ui(Desc("Remember folded sections", "Keep each form section open or folded the way you left it, in this browser."))...)
	UIFormsSectionsSummary  = NewBool("ui.forms.sections.summary", true, ui(Desc("Summaries on folded sections", "A folded section shows its main values next to its title."))...)

	UIDocsBaseURL = NewString("ui.docs.base_url", "https://github.com/oxums/kild/blob/master/docs/", ui(Desc("Documentation address", "Where the Docs and Learn more links in forms point. Relative links in schemas are resolved against it."), IsAdvanced())...)
)

// Public networking. Limits are enforced by the router in P1 (D47); until then
// the Settings tab applies them. Not user-scoped: an admin sets them.
var (
	pubNet = func(o ...Option) []Option {
		return append([]Option{ClientVisible(), In(ScopeWorkspace, ScopeProject, ScopeEnvironment)}, o...)
	}
	UIDomainsBase    = NewString("ui.forms.domains.base", "kild.localhost", pubNet(Desc("Generated domain base", "Generated public domains are <service>-<random>.<this>. Point a wildcard DNS record for it at this server."))...)
	UIDomainsSuffix  = NewInt("ui.forms.domains.suffix_length", 4, pubNet(Desc("Generated domain suffix length", "Random characters after the service name in a generated domain."), Range(0, 16), IsAdvanced())...)
	UIDomainsMax     = NewInt("ui.forms.domains.max", 5, pubNet(Desc("Domains per service", "Generated and custom domains together."), Range(0, 100))...)
	UIDomainsMaxGen  = NewInt("ui.forms.domains.max_generated", 5, pubNet(Desc("Generated domains per service", "Counted in Domains per service too. Several domains may point at the same port."), Range(0, 100))...)
	UIDomainsMaxCust = NewInt("ui.forms.domains.max_custom", 3, pubNet(Desc("Custom domains per service", ""), Range(0, 100))...)
	UIDomainsMaxTCP  = NewInt("ui.forms.domains.max_tcp", 5, pubNet(Desc("TCP/UDP ports per service", "Public TCP proxies and UDP ports together. A game server often needs a few (game, query, RCON, voice). Staging refuses more and says so (kild config set ui.forms.domains.max_tcp 10)."), Range(0, 100))...)
	UIDomainsPort    = NewInt("ui.forms.domains.default_port", 8080, pubNet(Desc("Default target port", "Port a new TCP proxy or UDP port sends traffic to inside the service. Web domains go to the service's PORT unless they set their own target port."), Range(1, 65535))...)
	UIDomainsTCPHost = NewString("ui.forms.domains.tcp_host", "", pubNet(Desc("TCP/UDP address host", "The host shown, copied and given to apps (KILD_TCP_PROXY_DOMAIN) for TCP proxies and UDP ports, as in host:port. "+
		"Empty: automatic: tcp.<domain base> (udp.<domain base>); for a .localhost base (only browsers resolve those; games, database clients and Windows don't), the host of server.public_url when it isn't localhost, else localhost (the dashboard shows the address you opened it at). "+
		"Set this server's IP or a DNS name pointing at it so other machines can connect (kild config set ui.forms.domains.tcp_host 192.168.1.20). A name behind Cloudflare's proxy (the orange cloud) or a tunnel does not work: those carry websites only."))...)
	UIDomainsTCPMin = NewInt("ui.forms.domains.tcp_port_min", 10000, pubNet(Desc("Public TCP/UDP ports from", "Public TCP and UDP ports are picked between this and the next setting."), Range(1, 65535), IsAdvanced())...)
	// 32767: below Linux's ephemeral range (32768–60999, net.ipv4.ip_local_port_range) and Windows' (49152–65535),
	// so an outgoing connection never holds a port the proxy must listen on after a restart.
	UIDomainsTCPMax = NewInt("ui.forms.domains.tcp_port_max", 32767, pubNet(Desc("Public TCP/UDP ports to", "Keep it below 32768: Linux gives ports from 32768 to outgoing connections (net.ipv4.ip_local_port_range), which can hold a public port when the router reopens it."), Range(1, 65535), IsAdvanced())...)
)

// PublicHost is the host of server.public_url when it names this server to
// other machines: not empty, localhost, a .localhost name or a loopback
// address. It replaces localhost in TCP/UDP addresses (vars.TCPHost).
func PublicHost(r *Resolver) string {
	if r == nil {
		return ""
	}
	if _, ok := Lookup("server.public_url"); !ok {
		return ""
	}
	v, _ := r.Resolve("server.public_url", Instance).Value.(string)
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return ""
	}
	if ip := net.ParseIP(h); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return ""
	}
	return h
}
