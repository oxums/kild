package config

import "time"

// Settings › Build cache screen (web/src/cache): build cache usage, the
// registry's pull-through cache and image auto-updates. The server's own
// settings live with core/api/ops_cache.go, core/registry/mirror.go and
// core/autoupdate. After changing this file run `bun run gen:settings` in web/.

var (
	UICachePoll        = NewDuration("ui.cache.poll_interval", 5*time.Second, ui(Desc("Image update refresh", "While an image update is deploying or soaking, its state is re-fetched this often."), Range(1000, 120000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UICacheRefresh     = NewDuration("ui.cache.refresh_interval", 30*time.Second, ui(Desc("Cache usage refresh", "How often Settings › Build cache re-reads usage and pull-through statistics while it is open."), Range(5000, 600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UICacheServices    = NewInt("ui.cache.services_shown", 6, ui(Desc("Services shown per project", "How many services (largest first) each project lists before a Show all button."), Range(1, 100))...)
	UICacheHitRateGood = NewInt("ui.cache.hit_rate_good", 60, ui(Desc("Good hit rate", "A cache hit rate at or above this percentage shows green; below it amber, and under a third of it red."), Range(1, 100), UnitOf("%"))...)
	UICacheToolFull    = NewDuration("ui.cache.tool_full_window", 24*time.Hour, ui(Desc("Tool cache full warning", "A tool cache shows a Full badge when the project's quota (toolcache.quota.max_bytes) turned one of its uploads away within this long."), Range(60_000, 30*24*3_600_000), StepOf(60_000), UnitOf("ms"), IsAdvanced())...)
	UICacheToolLogos   = NewInt("ui.cache.tool_logos", 8, ui(Desc("Logos of folded tools", "How many logos the row shows that folds the tool caches a project has not used."), Range(0, 12), IsAdvanced())...)
	UICacheToolShell   = NewEnum("ui.cache.tool_shell", "auto", []string{"auto", "sh", "fish", "powershell", "cmd"}, ui(Desc("Shell for tool cache settings", "The shell the Set up sheet of tool caches writes variables for. auto: PowerShell on Windows, sh elsewhere."))...)

	// The layers (web/src/cache/layers, D395).
	UICacheStale        = NewDuration("ui.cache.stale_after", 30*24*time.Hour, ui(Desc("Long unused layers", "Layers nothing used for this long are striped on the Build cache map."), Range(3_600_000, 365*24*3_600_000), StepOf(3_600_000), UnitOf("ms"))...)
	UICacheTileMin      = NewInt("ui.cache.tile_min", 26, ui(Desc("Smallest tile", "Layers whose tile on the map would be narrower or lower than this are added up in one tile."), Range(8, 80), UnitOf("px"), IsAdvanced())...)
	UICacheBuilds       = NewInt("ui.cache.builds_shown", 24, ui(Desc("Builds shown per step", "How many of a service's last builds the Services tab of the build cache shows."), Range(5, 100))...)
	UICacheTimeline     = NewInt("ui.cache.timeline_days", 60, ui(Desc("Time line length", "How many days back the time line under Clean up reaches. Older layers stand at its end."), Range(7, 365), UnitOf("days"))...)
	UICacheCleanDays    = NewInt("ui.cache.clean_days", 30, ui(Desc("Clean up older than", "Where the line under Clean up stands when the tab opens."), Range(0, 365), UnitOf("days"))...)
	UICacheKeepTimes    = NewString("ui.cache.keep_times", "1d,2d,7d,14d,30d,60d,90d,180d", ui(Desc("Times to keep layers", "The times the build cache offers for keeping layers, comma-separated (h, d)."), IsAdvanced())...)
	UICacheKeepSizes    = NewString("ui.cache.keep_sizes", "1,2,5,10,20,50,100", ui(Desc("Sizes to keep of layers", "The sizes a rule of the build cache offers, in GiB, comma-separated."), IsAdvanced())...)
	UICacheRuleAge      = NewDuration("ui.cache.new_rule_age", 60*24*time.Hour, ui(Desc("New rule: time", "How long a new rule of the build cache keeps layers, until you change it."), Range(3_600_000, 365*24*3_600_000), StepOf(3_600_000), UnitOf("ms"), IsAdvanced())...)
	UICacheRulePreview  = NewDuration("ui.cache.new_rule_preview_age", 2*24*time.Hour, ui(Desc("New rule: time for previews", "The same for a new rule for preview branches."), Range(3_600_000, 365*24*3_600_000), StepOf(3_600_000), UnitOf("ms"), IsAdvanced())...)
	UICacheRuleSize     = NewInt("ui.cache.new_rule_size", 20, ui(Desc("New rule: size", "How much a new rule of the build cache with a size keeps."), Range(1, 10_000), UnitOf("GiB"), IsAdvanced())...)
	UICachePreviewDelay = NewDuration("ui.cache.preview_delay", 250*time.Millisecond, ui(Desc("Clean-up preview delay", "How long after the last change the build cache asks the server what a clean-up or a rule would delete."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
)
