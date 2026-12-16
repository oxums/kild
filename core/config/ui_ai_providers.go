package config

import "time"

// UI settings of Settings → AI → Providers (web/src/settings; D110). Run
// `bun run gen:settings` in web/ after changes.

var (
	UIAIHealthInterval = NewDuration("ui.ai.health_interval", time.Minute, ui(Desc("Provider check interval", "How often Settings → AI tests each model provider again while you look at it (staggered). 0: only when you press Test."), Range(0, 3_600_000), StepOf(5000), UnitOf("ms"), ZeroMeans("Only on Test"), IsAdvanced())...)
)
