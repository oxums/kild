package config

import "time"

// Settings for the "How to fix" block under errors (D146 and D399, core/fixes).
// After changing this file run `bun run gen:settings` in web/.

var (
	UIFixesEnabled     = NewBool("ui.fixes.enabled", true, ui(GroupOf("How to fix"), Desc("Explain known errors", "Under an error Kild recognises (disk full, image for another CPU, port in use…), show what it means and the steps that fix it, with commands to copy. The raw error is always one click away."))...)
	UIFixesRawOpen     = NewBool("ui.fixes.raw_open", false, ui(GroupOf("How to fix"), Desc("Show the raw error", "Open the raw error text under a “How to fix” block from the start, instead of behind “Show the error”."), IsAdvanced())...)
	UIFixesConfirmRoot = NewEnum("ui.fixes.confirm_root", "first", []string{"first", "always", "never"}, ui(GroupOf("How to fix"), Desc("Ask before a check runs as root", "“How to fix” can run some commands on the machine for admins, and a few of them need root. Show exactly what will run and ask: the first time for each of them, every time, or never. Every run is in the audit log in any case."))...)
	UIFixesPoll        = NewDuration("ui.fixes.poll_interval", 2*time.Second, ui(GroupOf("How to fix"), Desc("Fix suggestions refresh", "When you open a deployment whose suggested fixes are still being written, this is how often the card looks for them."), Range(500, 60000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
)
