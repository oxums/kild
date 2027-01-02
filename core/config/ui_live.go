package config

import "time"

// Live connection and in-browser mock settings (agent L). The base ui.live.*
// keys (reconnect, pill delay, log buffer, flush) live in ui.go. After changing
// this file run `bun run gen:settings` in web/.

var (
	UILiveProbeTimeout  = NewDuration("ui.live.probe_timeout", 800*time.Millisecond, ui(Desc("Server probe timeout", "At start-up the dashboard checks the server's health this long before falling back (development only) to demo data."), Range(100, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UILiveHeartbeatMiss = NewInt("ui.live.heartbeat_misses", 3, ui(Desc("Missed heartbeats before reconnect", "If nothing arrives from the server for this many heartbeat intervals the connection is treated as dead and reopened."), Range(2, 10), IsAdvanced())...)
	UILivePendingMax    = NewInt("ui.live.pending_max", 2000, ui(Desc("Events held while loading", "Events that arrive before a view has loaded are held, then applied on top of it. Beyond this many the view is refetched instead."), Range(100, 50000), IsAdvanced())...)
	UILivePillLinger    = NewDuration("ui.live.pill_linger", 1400*time.Millisecond, ui(Desc("Reconnected notice", "After a visible reconnect, the pill says Connected for this long before it leaves. 0 hides it at once."), Range(0, 10000), StepOf(100), UnitOf("ms"))...)
	UILiveRefreshRetry  = NewDuration("ui.live.refresh_retry", 15*time.Second, ui(Desc("Try a failed refresh again", "When fresh data can't be loaded, the page keeps what it shows, a note says from when it is, and Kild asks again this often. 0 leaves it to Try again."), Range(0, 600_000), StepOf(1000), UnitOf("ms"))...)
	UILiveBackfillDelay = NewDuration("ui.live.backfill_delay", 300*time.Millisecond, ui(Desc("Sparkline history delay", "After opening an environment or reconnecting, the dashboard waits this long for history the server streams itself, then fetches what is still missing so sparklines never start empty or keep a gap."), Range(0, 10000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIMockLatencyMin    = NewDuration("ui.mock.latency_min", 120*time.Millisecond, ui(Desc("Demo data: fastest response", "Shortest simulated network delay of the in-browser demo backend."), Range(0, 5000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UIMockLatencyMax    = NewDuration("ui.mock.latency_max", 400*time.Millisecond, ui(Desc("Demo data: slowest response", "Longest simulated network delay of the in-browser demo backend."), Range(0, 10000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UIMockAPIFailure    = NewFloat("ui.mock.api_failure_rate", 0, ui(Desc("Demo data: request failures", "Share of demo requests that fail with a server error, to try error states."), Range(0, 1), StepOf(0.01), IsAdvanced())...)
	UIMockDeployFailure = NewFloat("ui.mock.deploy_failure_rate", 0.15, ui(Desc("Demo data: failing deploys", "Share of demo deployments whose build crashes."), Range(0, 1), StepOf(0.01), IsAdvanced())...)
	UIMockTick          = NewDuration("ui.mock.tick", time.Second, ui(Desc("Demo data: metrics interval", "How often the demo backend sends metric and wire samples."), Range(100, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UIMockHeartbeat     = NewDuration("ui.mock.heartbeat", 15*time.Second, ui(Desc("Demo data: heartbeat", "Heartbeat interval the demo server asks the client to use."), Range(1000, 120000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UIMockDropEvery     = NewDuration("ui.mock.drop_every", 0, ui(Desc("Demo data: drop the connection", "Drops the live connection this often to try reconnecting. 0 never drops."), Range(0, 600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UIMockEventLog      = NewInt("ui.mock.event_log", 500, ui(Desc("Demo data: events kept", "Events the demo server keeps for resuming. Older gaps get a full refresh."), Range(10, 100000), IsAdvanced())...)
	UIMockCrashEvery    = NewDuration("ui.mock.component_crash_every", 4*time.Minute, ui(Desc("Demo data: component crashes", "Average time between simulated component crashes. 0 never crashes."), Range(0, 3600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UIMockLogEvery      = NewDuration("ui.mock.log_every", 1500*time.Millisecond, ui(Desc("Demo data: log rate", "Average time between runtime log lines of a running demo service."), Range(100, 60000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UIMockTrafficTTL    = NewDuration("ui.mock.traffic_ttl", 4*time.Hour, ui(Desc("Demo data: traffic wires last", "How long a wire drawn from observed traffic stays without new traffic in the demo backend (net.wires.traffic_ttl on a real server)."), Range(10000, 86400000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
