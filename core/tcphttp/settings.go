package tcphttp

import (
	"time"

	"github.com/oxums/kild/core/config"
)

// How an address is reached (tcp_http.form, Address.Form).
const (
	FormAuto = "auto" // host when the automatic domains have a wildcard, else path
	FormHost = "host" // a name of its own, on the router
	FormPath = "path" // /tcp/<id> on Kild's own address
)

var (
	grp       = config.GroupOf("TCP and UDP over HTTPS")
	envScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

	SetEnabled = config.NewBool("tcp_http.enabled", true, grp, envScopes,
		config.Desc("TCP and UDP over HTTPS", "Let people with deploy rights make HTTPS addresses for a service's public TCP and UDP ports, which kild-tcp opens as a port on their own machine. Off: no new addresses, existing ones refuse new connections and open connections close."))
	SetForm = config.NewEnum("tcp_http.form", FormAuto, []string{FormAuto, FormHost, FormPath}, grp, envScopes,
		config.Desc("Address form", "host: a name of its own under ui.forms.domains.base, served by the router. path: /tcp/<id> on Kild's own address. auto: host when a wildcard DNS record covers the base, else path."))
	SetHostPattern = config.NewString("tcp_http.host_pattern", "{slug}", grp, envScopes, config.IsAdvanced(),
		config.Desc("Address host", "The host of an address, before .<ui.forms.domains.base>. {slug} is the service's name and random letters. Keep it one label so the base's wildcard certificate covers it; {slug}.tcp needs a wildcard for *.tcp.<base>."))
	SetRandomLength = config.NewInt("tcp_http.random_length", 8, grp, envScopes, config.IsAdvanced(), config.Range(4, 24),
		config.Desc("Random letters in an address", "How many random letters and digits follow the service's name, so addresses can't be found by guessing. The access policy decides who gets in, not the address."))
	SetMaxPerService = config.NewInt("tcp_http.max_per_service", 20, grp, envScopes, config.Range(1, 1000),
		config.Desc("Addresses per service", "How many addresses one service may have (for example one per teammate, each revocable on its own)."))
	SetMaxConnections = config.NewInt("tcp_http.max_connections", 100, grp, envScopes, config.Range(1, 100_000),
		config.Desc("Connections per address", "How many connections one address carries at once; more are refused until some close. A database client's pool often opens 10 to 20. On a UDP port each program's socket is one."))
	SetIdle = config.NewDuration("tcp_http.idle_timeout", 4*time.Hour, grp, envScopes, config.UnitOf("ms"), config.Range(0, 30*86_400_000), config.ZeroMeans("Never"),
		config.Desc("Idle timeout", "A TCP connection nothing has moved on for this long is closed."))
	SetUDPIdle = config.NewDuration("tcp_http.udp_idle_timeout", 5*time.Minute, grp, envScopes, config.UnitOf("ms"), config.Range(0, 30*86_400_000), config.ZeroMeans("Never"),
		config.Desc("UDP idle timeout", "UDP has no end of a connection, so one without a datagram either way for this long counts as over. The program's next datagram opens a new one. RFC 4787 recommends five minutes or more."))
	SetUDPDelay = config.NewDuration("tcp_http.udp_max_delay", 200*time.Millisecond, grp, envScopes, config.UnitOf("ms"), config.Range(10, 60_000), config.IsAdvanced(),
		config.Desc("UDP: longest wait", "A datagram the line can't take within this time is dropped, since programs that use UDP want the newest one, not a late one. Longer loses less on a slow line and delays more."))
	SetUDPQueue = config.NewInt("tcp_http.udp_queue", 1<<20, grp, envScopes, config.UnitOf("B"), config.Range(65_536, 256<<20), config.IsAdvanced(),
		config.Desc("UDP: queue", "How many bytes of datagrams wait for the line per connection, at most. When it is full, the oldest are dropped."))
	SetPing = config.NewDuration("tcp_http.ping_interval", 25*time.Second, grp, config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced(),
		config.Desc("Ping interval", "How often an open connection is pinged, so proxies on the way don't close it as idle (Cloudflare after 100 s, nginx after 60 s)."))
	SetMaxFrame = config.NewInt("tcp_http.max_frame", 64<<10, grp, config.UnitOf("B"), config.Range(1024, 1<<20), config.IsAdvanced(),
		config.Desc("Largest message", "How many bytes Kild sends in one WebSocket message. Larger moves bulk data with less overhead and holds more memory per connection."))
	SetDialTimeout = config.NewDuration("tcp_http.dial_timeout", 10*time.Second, grp, config.UnitOf("ms"), config.Range(200, 120_000), config.IsAdvanced(),
		config.Desc("Connect timeout", "How long Kild tries each replica before it calls it unreachable."))
	SetFlush = config.NewDuration("tcp_http.usage_flush", 30*time.Second, grp, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Usage save interval", "How often addresses' byte counts and last use are written to the database and sent to open dashboards."))
	SetLive = config.NewDuration("tcp_http.live_interval", time.Second, grp, config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
		config.Desc("Live update interval", "Open dashboards hear of opened and closed connections at most this often, so a database pool opening 20 is one update."))
	SetCleanup = config.NewDuration("tcp_http.cleanup_interval", 24*time.Hour, grp, config.UnitOf("ms"), config.Range(60_000, 30*86_400_000), config.IsAdvanced(),
		config.Desc("Cleanup interval", "How often the addresses of deleted services and environments are deleted."))
	SetDNSTimeout = config.NewDuration("tcp_http.dns_timeout", 3*time.Second, grp, config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
		config.Desc("Wildcard check timeout", "How long making an address waits for DNS to say whether a wildcard record covers ui.forms.domains.base."))
)
