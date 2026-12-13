package config

import "time"

// Settings for generated forms (web/src/forms) and the service Settings tab.
var (
	UIFormsBytesSnap = NewInt("ui.forms.bytes.snap", 500_000_000, ui(Desc("Size slider snapping", "Size sliders such as memory and disk limits snap to multiples of this. Hold Alt while dragging for fine control. 0 turns snapping off."), Range(0, 1e12), UnitOf("bytes"))...)
	UIFormsRateSteps = NewString("ui.forms.rate.steps", "0, 1mb, 2mb, 5mb, 10mb, 25mb, 50mb, 100mb, 250mb, 500mb, 1gb", ui(Desc("Speed limit steps", "Stops of speed-limit sliders (per second), separated by commas; 0 is unlimited. Type an exact value in the field next to the slider."), IsAdvanced())...)

	UIFormsDNSPoll = NewDuration("ui.forms.domains.dns_poll", 10*time.Second, ui(Desc("DNS check interval", "How often a custom domain that isn't pointing at its service yet is checked again, while its row is on screen."), Range(2000, 600000), StepOf(1000), UnitOf("ms"))...)

	UIFormsCronPresets = NewString("ui.forms.cron.presets", "*/15 * * * *, 0 * * * *, 0 3 * * *, 0 3 * * 1, 0 3 1 * *", ui(Desc("Schedule presets", "Cron expressions offered under a schedule field, separated by commas. Their names are written from the expression."))...)
	UIFormsCronPreview = NewInt("ui.forms.cron.preview_count", 3, ui(Desc("Upcoming runs shown", "How many next run times a schedule field lists."), Range(0, 10))...)

	UIFormsSectionsClosed   = NewString("ui.forms.sections.collapsed", "Bandwidth, Teardown, Simulation", ui(Desc("Sections folded by default", "Form sections (by title, separated by commas) that start folded until you open them."))...)
	UIFormsSectionsRemember = NewBool("ui.forms.sections.remember", true, ui(Desc("Remember folded sections", "Keep each form section open or folded the way you left it, in this browser."))...)
	UIFormsSectionsSummary  = NewBool("ui.forms.sections.summary", true, ui(Desc("Summaries on folded sections", "A folded section shows its main values next to its title."))...)

	UIDocsBaseURL = NewString("ui.docs.base_url", "https://github.com/lu2000luk/kild/blob/master/docs/", ui(Desc("Documentation address", "Where the Docs and Learn more links in forms point. Relative links in schemas are resolved against it."), IsAdvanced())...)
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
	UIDomainsMaxCust = NewInt("ui.forms.domains.max_custom", 3, pubNet(Desc("Custom domains per service", ""), Range(0, 100))...)
	UIDomainsMaxTCP  = NewInt("ui.forms.domains.max_tcp", 1, pubNet(Desc("TCP proxies per service", ""), Range(0, 20))...)
	UIDomainsPort    = NewInt("ui.forms.domains.default_port", 8080, pubNet(Desc("Default target port", "Port a new domain or TCP proxy sends traffic to inside the service."), Range(1, 65535))...)
	UIDomainsTCPMin  = NewInt("ui.forms.domains.tcp_port_min", 10000, pubNet(Desc("TCP proxy ports from", "Public TCP proxy ports are picked between this and the next setting."), Range(1, 65535), IsAdvanced())...)
	UIDomainsTCPMax  = NewInt("ui.forms.domains.tcp_port_max", 60000, pubNet(Desc("TCP proxy ports to", ""), Range(1, 65535), IsAdvanced())...)
)
