package config

import "time"

// Deploy gates sheet (web/src/gates). The server's gate settings live with
// core/gates. After changing this file run `bun run gen:settings` in web/.

var (
	UIGatesPreviewDelay = NewDuration("ui.gates.preview_debounce", 350*time.Millisecond, ui(Desc("Window preview delay", "How long the deploy-window editor waits after you stop typing before it shows the next openings."), Range(0, 2000), UnitOf("ms"), IsAdvanced())...)
	UIGatesFreezeHours  = NewInt("ui.gates.freeze_hours", 24, ui(Desc("Freeze now length", "How long “Freeze now” freezes deploys for, before you adjust it."), Range(1, 720), UnitOf("h"))...)
	UIGatesUpcoming     = NewInt("ui.gates.upcoming", 3, ui(Desc("Upcoming openings shown", "How many upcoming openings each deploy window lists."), Range(1, 10), IsAdvanced())...)
)
