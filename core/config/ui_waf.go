package config

// The firewall card on the Router tab (D217). After changing this file run
// `just gen` (it runs the settings generator for web/).

var (
	UIRouterWAFDays  = NewInt("ui.router.waf_days", 7, ui(Desc("Firewall match window", "How many days back the Router tab's firewall card counts and lists what the firewall blocked or would have blocked."), Range(1, 90), UnitOf("d"))...)
	UIRouterWAFLimit = NewInt("ui.router.waf_limit", 200, ui(Desc("Firewall matches listed", "How many recent firewall matches the Router tab reads from the HTTP logs."), Range(10, 5000), IsAdvanced())...)
)
