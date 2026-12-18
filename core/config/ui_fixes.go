package config

// Settings for the "How to fix" block under errors (D146, core/fixes). After
// changing this file run `bun run gen:settings` in web/.

var (
	UIFixesEnabled = NewBool("ui.fixes.enabled", true, ui(Desc("Explain known errors", "Under an error Kild recognises (disk full, image for another CPU, port in use…), show what it means and the steps that fix it, with commands to copy. The raw error is always one click away."))...)
	UIFixesRawOpen = NewBool("ui.fixes.raw_open", false, ui(Desc("Show the raw error", "Open the raw error text under a “How to fix” block from the start, instead of behind “Show the error”."), IsAdvanced())...)
)
