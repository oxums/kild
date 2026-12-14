package config

import "time"

// Router tab, certificates and maintenance settings (router agent, P2b).
// After changing this file run `bun run gen:settings` in web/.

var (
	UIRouterHitsHours    = NewInt("ui.router.hits_hours", 24, ui(Desc("Rule hit window", "How many hours back the Router tab counts each rule's hits."), Range(1, 720), UnitOf("h"))...)
	UIRouterHitsRefresh  = NewDuration("ui.router.hits_refresh", 30*time.Second, ui(Desc("Rule hit refresh", "How often the Router tab refreshes the hit counts while open."), Range(5000, 600_000), UnitOf("ms"), IsAdvanced())...)
	UIRouterTryDebounce  = NewDuration("ui.router.try_debounce", 250*time.Millisecond, ui(Desc("Try a request delay", "How long after you stop typing the rules are tried against the request again."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIRouterTryURL       = NewString("ui.router.try_url", "/", ui(Desc("Try a request: default path", "The path or URL the Try a request box starts with."))...)
	UIRouterCertWarnDays = NewInt("ui.router.cert_warn_days", 30, ui(Desc("Certificate warning badge", "Uploaded certificates that expire within this many days show a warning badge."), Range(1, 365), UnitOf("d"))...)
)
