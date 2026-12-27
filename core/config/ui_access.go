package config

// Access and share links in the web app (web/src/access, D199). The server's
// own settings live in core/access and core/share. After changing this file
// run `bun run gen:settings` in web/.

var (
	UIShareLifetimes = NewString("ui.share.lifetime_presets", "15m,1h,1d,7d", ui(Desc("Share link lifetimes", "The lifetimes the Share dialog and Extend offer, comma-separated (m, h, d). Longer than share.max_lifetime shows disabled."))...)
	// Share terminal (web/src/termshare, D402).
	UITermShareUses     = NewString("ui.terminal_share.uses_presets", "1,3,10", ui(Desc("Terminal link uses", "The numbers of uses Share terminal offers, comma-separated. More than terminal.share.max_uses is left out."), IsAdvanced())...)
	UITermShareLifetime = NewString("ui.terminal_share.lifetime_presets", "15m,1h,1d", ui(Desc("Terminal link times", "The times to join Share terminal offers, comma-separated (m, h, d). Longer than terminal.share.max_lifetime is left out."), IsAdvanced())...)
	UITermShareSession  = NewString("ui.terminal_share.session_presets", "30m,1h,4h", ui(Desc("Guest session lengths", "The session lengths Share terminal offers, comma-separated (m, h, d). Longer than terminal.share.max_session_lifetime is left out."), IsAdvanced())...)

	UIAccessSessions = NewString("ui.access.session_presets", "0,1h,8h,1d,7d,30d", ui(Desc("Sign-in lengths", "The session lengths the Access tab offers, comma-separated (m, h, d); 0 is access.session.max_age."), IsAdvanced())...)
	UIAccessDefaults = NewInt("ui.access.defaults_rows", 12, ui(Desc("Default policies shown", "How many workspaces and projects Settings › Service access lists before Show all. Longer lists also get a filter field."), Range(3, 500), IsAdvanced())...)
)
