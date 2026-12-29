package live

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Every tunable of the hub. Values are read when a connection or stream
// starts, so a change applies to new connections without a restart.
var (
	setHeartbeat = config.NewDuration("live.heartbeat.interval", 15*time.Second,
		config.Desc("Heartbeat interval", "Clients ping this often (sent to them in Hello). HTTP streams send a keepalive this often when idle."),
		config.Range(500, 300_000), config.UnitOf("ms"))
	setHeartbeatMissed = config.NewInt("live.heartbeat.missed", 3,
		config.Desc("Missed heartbeats", "A WebSocket that sends nothing for this many heartbeat intervals is closed."),
		config.Range(1, 20), config.IsAdvanced())
	setFlushInterval = config.NewDuration("live.flush.interval", 50*time.Millisecond,
		config.Desc("Flush interval", "Events are collected and sent as one Batch frame this often. Lower is snappier, higher sends fewer frames."),
		config.Range(1, 5_000), config.UnitOf("ms"), config.IsAdvanced())
	setFlushMaxEvents = config.NewInt("live.flush.max_events", 500,
		config.Desc("Events per batch", "A Batch is sent early once it holds this many events. Also sizes the per-connection inbox."),
		config.Range(1, 100_000), config.UnitOf("events"), config.IsAdvanced())
	setFlushMaxBytes = config.NewInt("live.flush.max_bytes", 1<<20,
		config.Desc("Batch size limit", "A Batch is sent early once its encoded size reaches this. One event larger than this goes alone."),
		config.Range(1024, 64<<20), config.UnitOf("bytes"), config.IsAdvanced())
	setQueue = config.NewInt("live.connection.queue", 64,
		config.Desc("Outbound queue", "Frames waiting to be written to one client. A client that lets it fill up is told it is too slow and disconnected; publishers never wait for it."),
		config.Range(1, 100_000), config.UnitOf("frames"), config.IsAdvanced())
	setMaxTopics = config.NewInt("live.connection.max_topics", 256,
		config.Desc("Topics per connection", "Subscriptions one connection or stream may hold. Topics past this are denied."),
		config.Range(1, 100_000), config.UnitOf("topics"), config.IsAdvanced())
	setTopicMaxLen = config.NewInt("live.topics.max_length", 200,
		config.Desc("Longest topic", "Topics longer than this are rejected as malformed."),
		config.Range(16, 4096), config.UnitOf("chars"), config.IsAdvanced())
	setWriteTimeout = config.NewDuration("live.write.timeout", 10*time.Second,
		config.Desc("Write timeout", "A single write to a client that takes longer than this drops the connection."),
		config.Range(100, 300_000), config.UnitOf("ms"), config.IsAdvanced())
	setReadLimit = config.NewInt("live.ws.read_limit", 64<<10,
		config.Desc("Largest client frame", "WebSocket frames from clients larger than this close the connection."),
		config.Range(1024, 16<<20), config.UnitOf("bytes"), config.IsAdvanced())
	setCompression = config.NewEnum("live.ws.compression", "disabled", []string{"disabled", "context_takeover", "no_context_takeover"},
		config.Desc("WebSocket compression", "permessage-deflate mode. context_takeover compresses best but keeps ~1.2 MB per connection; no_context_takeover uses pooled buffers."),
		config.IsAdvanced())
	// SetAuthRecheck is also the rhythm of what other long requests check (core/api whileSignedIn).
	SetAuthRecheck = config.NewDuration("live.auth.recheck", time.Minute,
		config.Desc("Session recheck", "How often an open connection checks that its session or token is still valid, and that it may still read each topic it subscribed to (revoked ones get a Resync). 0 = only at expiry; topics are then checked only when subscribed."),
		config.Range(0, 24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setShutdownRetry = config.NewDuration("live.goodbye.shutdown_retry_after", 2*time.Second,
		config.Desc("Reconnect after shutdown", "Sent to clients when the server stops: how long to wait before reconnecting."),
		config.Range(0, 600_000), config.UnitOf("ms"), config.IsAdvanced())
	setSlowRetry = config.NewDuration("live.goodbye.slow_retry_after", 5*time.Second,
		config.Desc("Reconnect after falling behind", "Sent to a client disconnected for being too slow: how long to wait before reconnecting."),
		config.Range(0, 600_000), config.UnitOf("ms"), config.IsAdvanced())
	setStreamMaxDuration = config.NewDuration("live.stream.max_duration", 0,
		config.Desc("Longest HTTP stream", "HTTP streams end with Goodbye{reason: max_duration} after this long; clients reconnect and resume. 0 = unlimited."),
		config.Range(0, 7*24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setSSERetry = config.NewDuration("live.sse.retry", 3*time.Second,
		config.Desc("SSE reconnect delay", "The retry field sent to EventSource clients: how long the browser waits before reconnecting."),
		config.Range(0, 600_000), config.UnitOf("ms"), config.IsAdvanced())
	setProducerErrLog = config.NewDuration("live.producer.error_log_interval", time.Minute,
		config.Desc("Producer error logging", "A failing metrics or wires sampler logs at most once per this interval per topic."),
		config.Range(0, 3_600_000), config.UnitOf("ms"), config.IsAdvanced())
	setProducerInterval = config.NewDuration("live.producer.default_interval", time.Second,
		config.Desc("Default sample interval", "Used when a sampler reports no interval of its own."),
		config.Range(10, 3_600_000), config.UnitOf("ms"), config.IsAdvanced())
)
