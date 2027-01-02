package component

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Every tunable of the component host. Instance scope only: these are server internals.
var (
	setHandshakeTimeout = config.NewDuration("component.handshake.timeout", 10*time.Second, config.UnitOf("ms"), config.Range(100, 300_000),
		config.Desc("Handshake timeout", "How long a spawned component may take to print its handshake line."))
	setCallTimeout = config.NewDuration("component.call.timeout", 15*time.Second, config.UnitOf("ms"), config.Range(100, 600_000),
		config.Desc("Lifecycle call timeout", "Timeout for GetInfo, Configure, MigrateConfig and Reconcile while starting an instance, and for validation calls."))

	setHealthInterval = config.NewDuration("component.health.interval", 5*time.Second, config.UnitOf("ms"), config.Range(10, 600_000),
		config.Desc("Health check interval", "How often each running component is health-checked."))
	setHealthTimeout = config.NewDuration("component.health.timeout", 2*time.Second, config.UnitOf("ms"), config.Range(50, 60_000),
		config.Desc("Health check timeout", "A health check slower than this counts as a failure."))
	setHealthFailures = config.NewInt("component.health.failures", 3, config.Range(1, 100),
		config.Desc("Health failures before restart", "Consecutive failed health checks after which the component is restarted."))

	setBackoffBase = config.NewDuration("component.supervisor.backoff.base", 500*time.Millisecond, config.UnitOf("ms"), config.Range(10, 600_000),
		config.Desc("Restart backoff: first delay", "Delay before the first restart after a crash. Doubles (see factor) on every further crash."))
	setBackoffMax = config.NewDuration("component.supervisor.backoff.max", 30*time.Second, config.UnitOf("ms"), config.Range(10, 3_600_000),
		config.Desc("Restart backoff: longest delay", "Upper bound of the exponential restart delay."))
	setBackoffFactor = config.NewFloat("component.supervisor.backoff.factor", 2, config.Range(1, 10), config.StepOf(0.1),
		config.Desc("Restart backoff: factor", "Each further crash multiplies the delay by this."))
	setBackoffJitter = config.NewFloat("component.supervisor.backoff.jitter", 0.2, config.Range(0, 1), config.StepOf(0.05),
		config.Desc("Restart backoff: jitter", "Random fraction taken off each delay so many components restarting together do not stampede."))
	setStable = config.NewDuration("component.supervisor.stable", time.Minute, config.UnitOf("ms"), config.Range(1000, 86_400_000),
		config.Desc("Stable after", "A component that runs this long is considered recovered: the backoff starts again from its first delay."))
	setLoopRestarts = config.NewInt("component.supervisor.crashloop.restarts", 5, config.Range(1, 1000),
		config.Desc("Crash loop: restarts", "More crashes than this within the crash-loop window mark the instance Degraded."))
	setLoopWindow = config.NewDuration("component.supervisor.crashloop.window", 2*time.Minute, config.UnitOf("ms"), config.Range(1000, 86_400_000),
		config.Desc("Crash loop: window", "The window crashes are counted in."))
	setDegradedRetry = config.NewDuration("component.supervisor.degraded.retry", 5*time.Minute, config.UnitOf("ms"), config.Range(0, 86_400_000),
		config.Desc("Degraded retry", "How often a Degraded instance is tried again. 0 waits for a manual restart. One that only waits for something that is not up yet, such as Docker while the server starts, is tried again sooner: at the latest after the longest restart delay."))

	setDrainTimeout = config.NewDuration("component.drain.timeout", 5*time.Second, config.UnitOf("ms"), config.Range(0, 600_000),
		config.Desc("Drain timeout", "How long a stopping component may finish in-flight calls before it is asked to exit."))
	setStopTimeout = config.NewDuration("component.stop.timeout", 5*time.Second, config.UnitOf("ms"), config.Range(0, 600_000),
		config.Desc("Stop timeout", "How long a component may take to exit after being asked, before it is killed."))
	setProbeIdle = config.NewDuration("component.probe.idle", time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Probe idle time", "An unconfigured process started to answer GetInfo, validation or option lookups for a component with no running instance is stopped after this much idle time."))

	setLogBuffer = config.NewInt("component.logs.buffer", 500, config.Range(0, 100_000),
		config.Desc("Log lines kept", "Recent log lines kept in memory per component instance, for its card."))
	setLogMaxLine = config.NewInt("component.logs.max-line", 64*1024, config.UnitOf("bytes"), config.Range(256, 16<<20), config.NeedsRestart(),
		config.Desc("Longest log line", "Longer component log lines are cut."))
	setLogLevel = config.NewEnum("component.logs.level", "info", []string{"debug", "info", "warn", "error"},
		config.Desc("Component log level", "Passed to components when they start."))

	setTransport = config.NewEnum("component.transport", "auto", []string{"auto", "unix", "tcp"}, config.IsAdvanced(),
		config.Desc("Component transport", "auto uses a unix socket and falls back to loopback TCP with a per-component token."))
	setSocketDir = config.NewString("component.socket.dir", "", config.IsAdvanced(),
		config.Desc("Socket directory", "Where component sockets are created. Empty: the system temp directory."))
	setStateDir = config.NewString("component.state.dir", "", config.NeedsRestart(),
		config.Desc("Component state directory", "Parent of each instance's persistent state directory. Empty: kild/components in the user cache directory."))
	setSchemaDepth = config.NewInt("component.schema.max-depth", 4, config.Range(1, 16), config.IsAdvanced(),
		config.Desc("Config form depth", "Deepest object nesting a component config schema may use and still pass the linter."))
)

// Supported lists the contract versions this host speaks, newest last.
// Negotiation picks the highest version both sides list.
var Supported = map[string][]string{
	"component":  {"1.0"},
	"container":  {"1.0"},
	"network":    {"1.0"},
	"ingress":    {"1.0"},
	"builder":    {"1.0"},
	"buildcache": {"1.0"},
	"source":     {"1.0"},
	"telemetry":  {"1.0"},
	"volume":     {"1.0"},
	"storage":    {"1.0"},
	"egress":     {"1.0"}, // D89
	"function":   {"1.0"}, // P3 functions (f/*)
	"ai":         {"1.0"}, // P3 model providers (ai/*, D105)
	"dns":        {"1.0"}, // P3b DNS providers (dns/*, D201)
	"chat":       {"1.0"}, // P3b chat platforms (chat/*, D209, D259)
	"queue":      {"1.0"}, // P3b queue stores (q/*, D207, D251)
	"kv":         {"1.0"}, // P3b key-value stores (kv/*, D207, D271)
}
