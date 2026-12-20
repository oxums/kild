package config

import "time"

// The Security tab of a deployment and Settings › Image scanning
// (web/src/scan). The server's settings live in core/scan.

var (
	UIScanIgnoreDays = NewInt("ui.scan.ignore_days", 90, ui(Desc("Ignore for", "The expiry an Ignore offers first, in days from today (the server allows up to a year)."), Range(1, 365), UnitOf("days"))...)
	UIScanRows       = NewInt("ui.scan.rows_shown", 100, ui(Desc("Findings shown", "Findings listed in a deployment's Security tab before a Show all button."), Range(10, 5000))...)
	UIScanPoll       = NewDuration("ui.scan.poll_interval", 3*time.Second, ui(Desc("Scan progress refresh", "While a scan runs or a scanner tool downloads, its state is re-read this often (live events usually come first)."), Range(1000, 120000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
)
