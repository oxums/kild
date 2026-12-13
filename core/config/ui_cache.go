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
)
