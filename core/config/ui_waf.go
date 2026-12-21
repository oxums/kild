package config

// The WAF tab, under Settings in the service panel (D217). After changing this file run
// `just gen` (it runs the settings generator for web/).

var (
	UIRouterWAFDays  = NewInt("ui.router.waf_days", 7, ui(Desc("Firewall match window", "How many days back a service's WAF tab counts and lists what the firewall blocked or would have blocked."), Range(1, 90), UnitOf("d"))...)
	UIRouterWAFLimit = NewInt("ui.router.waf_limit", 200, ui(Desc("Firewall matches listed", "How many recent firewall matches the WAF tab reads from the HTTP logs."), Range(10, 5000), IsAdvanced())...)
)
