package config

import "time"

// Egress page settings (net agent, P3, D89).
// After changing this file run `bun run gen:settings` in web/.

var (
	UIEgressWindow  = NewEnum("ui.egress.usage_window", "24h", []string{"1h", "24h", "7d", "30d", "90d"}, ui(Desc("Egress usage window", "How far back the Egress page counts bytes sent and received when it opens."))...)
	UIEgressRefresh = NewDuration("ui.egress.usage_refresh", 60*time.Second, ui(Desc("Egress usage refresh", "How often the Egress page refreshes the byte counts while open."), Range(5000, 3_600_000), UnitOf("ms"), IsAdvanced())...)
)
