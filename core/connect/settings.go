package connect

import (
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

// Flag turns kild connect on or off for the instance or a project
// (features.connect in the plan). Each environment is still off until
// connect.environment.enabled is turned on for it.
var Flag = flags.Define("connect", true, flags.Beta, "kild connect",
	"Join an environment's network from a laptop: its services as local ports over the SSH gateway or over the dashboard's own HTTPS address, or a WireGuard tunnel.")

const group = "kild connect"

var envScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

// Modes.
const (
	ModePorts  = "ports"
	ModeTunnel = "tunnel"
	ModeHTTP   = "http" // ports mode's SSH carried in a WebSocket on the HTTPS origin (D312)
)

// ModeSets are the values of connect.environment.modes: one mode, or modes
// joined with "+". "both" (ports and tunnel) and "all" stay for configs
// written before http mode.
var ModeSets = []string{"ports+http", "ports", "http", "tunnel", "tunnel+http", "both", "all"}

var (
	SetEnvEnabled = config.NewBool("connect.environment.enabled", false, envScopes, config.GroupOf(group),
		config.Desc("Allow kild connect", "Let people with edit rights join this environment's network from their computer. Off by default; a protected environment also needs its explicit grant."))
	SetModes = config.NewEnum("connect.environment.modes", "all", ModeSets, envScopes, config.GroupOf(group),
		config.Desc("Connect modes", "ports: services as local ports over the SSH gateway, no admin rights needed. http: the same over the dashboard's HTTPS address, for networks that only allow the web (and a local proxy for .internal names). tunnel: a WireGuard tunnel into the network (Linux and macOS, needs root on the laptop). Join them with +; both is ports+tunnel, all is every mode."))
	SetPeerTTL = config.NewDuration("connect.peer.ttl", 12*time.Hour, envScopes, config.UnitOf("ms"), config.Range(60_000, 30*24*3600*1000), config.GroupOf(group),
		config.Desc("Session lifetime", "How long a device's connection and its token work before the CLI renews them. Expired devices are removed by the sweeper."))
	SetSweep = config.NewDuration("connect.sweep.interval", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Sweep interval", "How often expired and revoked devices are removed and every tunnel is brought back to the recorded peers (after a node restart too)."))
	SetWGPort = config.NewInt("connect.wireguard.port", 51820, config.Range(1, 65535), config.GroupOf(group),
		config.Desc("WireGuard base port", "Tunnel mode: the UDP port of the first environment's WireGuard interface; the next ones count up from it. Open this range in the node's firewall."))
	SetWGHost = config.NewString("connect.wireguard.host", "", config.GroupOf(group),
		config.Desc("WireGuard host", "Tunnel mode: the host name or address laptops send WireGuard packets to. Empty: the host the CLI reached the API at."))
	SetPoolBase = config.NewString("connect.pool.base", "10.249.0.0/16", config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Tunnel address pool", "Tunnel mode: each environment gets one block of this range for its devices. Pick a range no laptop network uses: a device whose own network overlaps it is refused before any route is added."))
	SetPoolPrefix = config.NewInt("connect.pool.prefix", 24, config.Range(16, 30), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Addresses per environment", "Tunnel mode: the prefix length of each environment's block (24: 253 devices at once)."))
	SetLocalBind = config.NewString("connect.local.bind", "127.0.0.1", envScopes, config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Local address", "Ports mode: the address on the laptop the CLI listens on. Keep a loopback address so nobody else on the laptop's network reaches the services."))
	SetMaxBackoff = config.NewDuration("connect.reconnect.max_backoff", 30*time.Second, envScopes, config.UnitOf("ms"), config.Range(1000, 600_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Longest reconnect wait", "After sleep or a network change the CLI reconnects with growing, jittered waits up to this."))
	SetHeartbeat = config.NewDuration("connect.heartbeat.interval", 30*time.Second, envScopes, config.UnitOf("ms"), config.Range(5000, 600_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Heartbeat", "How often a connected CLI reports traffic and learns whether its device was revoked."))
	SetHTTPKeepalive = config.NewDuration("connect.http.keepalive", 20*time.Second, envScopes, config.UnitOf("ms"), config.Range(5000, 300_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("HTTP mode keepalive", "HTTP mode: how often the CLI sends a keepalive through its WebSocket, so proxies on the way (Cloudflare closes idle WebSockets after 100 s, nginx after 60 s) keep it open, and a dead connection is noticed. Stay under the shortest idle timeout on the path."))
	SetHTTPProxyPort = config.NewInt("connect.http.proxy_port", 1080, envScopes, config.Range(0, 65535), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Local proxy port", "HTTP mode: the port of the CLI's local proxy (HTTP CONNECT and SOCKS5 on one port) that reaches .internal names without root. Taken: the next free one. 0: no proxy, local ports only."))
	SetHandshake = config.NewDuration("connect.handshake.timeout", 15*time.Second, envScopes, config.UnitOf("ms"), config.Range(1000, 300_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Handshake timeout", "Tunnel mode: how long the CLI waits for the first WireGuard handshake before it gives up and suggests ports mode (UDP may be blocked). HTTP mode: how long the local proxy waits for a program to say where it connects, and for an address outside the environment to answer."))
)

// Allows reports whether modes (a connect.environment.modes value) includes mode.
func Allows(modes, mode string) bool {
	switch modes {
	case "all":
		return true
	case "both":
		modes = ModePorts + "+" + ModeTunnel
	}
	return slices.Contains(strings.Split(modes, "+"), mode)
}
