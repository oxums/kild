package config

import "time"

// Settings for "Also serve Kild through…" in Settings › Networking ›
// Publishing (D138). After changing this file run `bun run gen:settings` in web/.

var (
	UIPublishingKildDebounce = NewDuration("ui.publishing.kild_check_debounce", 400*time.Millisecond, ui(Desc("Kild name check delay", "After you stop typing the name Kild is served at through a tunnel, wait this long before asking the server whether it can be used."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIPublishingKildPoll     = NewDuration("ui.publishing.kild_poll", 3*time.Second, ui(Desc("Kild name status refresh", "While the name Kild is served at through a tunnel is still being published, how often its state is read again. 0: only when you reopen the page."), Range(0, 60000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UIPublishingKildLabel    = NewString("ui.publishing.kild_label", "kild", ui(Desc("Suggested name for Kild", "The first label offered when you serve Kild itself through Cloudflare Tunnel, as in kild.apps.example.com."), IsAdvanced())...)
)
