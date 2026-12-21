package config

// Access and share links in the web app (web/src/access, D199). The server's
// own settings live in core/access and core/share. After changing this file
// run `bun run gen:settings` in web/.

var (
	UIShareLifetimes = NewString("ui.share.lifetime_presets", "15m,1h,1d,7d", ui(Desc("Share link lifetimes", "The lifetimes the Share dialog and Extend offer, comma-separated (m, h, d). Longer than share.max_lifetime shows disabled."))...)
	UIAccessSessions = NewString("ui.access.session_presets", "0,1h,8h,1d,7d,30d", ui(Desc("Sign-in lengths", "The session lengths the Access tab offers, comma-separated (m, h, d); 0 is access.session.max_age."), IsAdvanced())...)
	UIAccessDefaults = NewInt("ui.access.defaults_rows", 12, ui(Desc("Default policies shown", "How many workspaces and projects Settings › Service access lists before Show all. Longer lists also get a filter field."), Range(3, 500), IsAdvanced())...)
)
