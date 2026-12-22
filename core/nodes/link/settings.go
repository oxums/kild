// Package link is what the server and a node's agent share about the
// connection between them (D350): the join token, the pinned root, the file a
// node keeps its identity in, and the reversed HTTP/2 tunnel. The server's half
// is core/nodes, the node's is core/agent.
package link

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

const group = "Nodes"

// Settings of the cluster connection. The server's values rule: a node learns
// the ones it needs in the welcome of every tunnel, and falls back to its own
// (the defaults, or /etc/kild/agent.yaml) only before the first.
var (
	SetListen = config.NewString("cluster.listen", "", config.GroupOf(group),
		config.Desc("Node address", "Where this server listens for other machines, such as :7443 or 10.0.0.1:7443. Empty: closed until the first Add a node, which opens cluster.listen.default, and closed again when no node and no open token is left. Applies at once. To move joined nodes to another port, name it in cluster.advertise first: they learn it from there."))
	SetListenDefault = config.NewString("cluster.listen.default", ":7443", config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Default node address", "What Add a node opens when cluster.listen is empty."))
	SetAdvertise = config.NewString("cluster.advertise", "", config.GroupOf(group),
		config.Desc("Address nodes dial", "Host or IP address, with or without a port, that other machines reach this server at; several separated by commas are tried in order. Empty: the instance's own host. Set it when Kild is behind Cloudflare Tunnel or a proxy, which cannot carry this connection. Connected nodes learn a change at once."))
	SetJoinTTL = config.NewDuration("cluster.join.ttl", time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000),
		config.Desc("Join command lifetime", "How long the command from Add a node works. It works once."))
	SetJoinAttempts = config.NewInt("cluster.join.max_attempts", 10, config.GroupOf(group), config.IsAdvanced(), config.Range(1, 10_000),
		config.Desc("Failed joins per hour", "Refused joins one address may cause per hour before it has to wait. Each is written to the audit log."))
	SetJoinDelay = config.NewDuration("cluster.join.refusal_delay", time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 30_000), config.ZeroMeans("none"),
		config.Desc("Wait before refusing", "A refused join is answered only after this, which slows guessing down."))
	SetJoinReclaim = config.NewDuration("cluster.join.reclaim_after", 5*time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.ZeroMeans("at once"),
		config.Desc("Take over an unfinished join after", "A machine that got its certificate and never connected is replaced by the next join from the same machine after this long. Sooner, that join has to say --replace, since machines copied from one image look the same."))
	SetRootLifetime = config.NewDuration("cluster.root.lifetime", 10*365*24*time.Hour, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(30*24*3_600_000, 50*365*24*3_600_000),
		config.Desc("Authority lifetime", "How long the installation's own certificate authority lasts. Read once, when the first node is added."))
	SetRootWarn = config.NewDuration("cluster.root.warn_before", 180*24*time.Hour, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 3650*24*3_600_000), config.ZeroMeans("never"),
		config.Desc("Warn before the authority ends", "How long before the end of the installation's certificate authority kild doctor warns. No node can connect after it, and each has to be added again in its place."))
	SetCertLifetime = config.NewDuration("cluster.cert.lifetime", 7*24*time.Hour, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(3_600_000, 365*24*3_600_000),
		config.Desc("Node certificate lifetime", "Nodes renew on their own, so a short life costs nothing and ends a stolen certificate soon."))
	SetRenewAt = config.NewFloat("cluster.cert.renew_at", 0.66, config.GroupOf(group), config.IsAdvanced(), config.Range(0.1, 0.95),
		config.Desc("Renew after", "The part of a certificate's life after which the node asks for the next one."))
	SetExpiredGrace = config.NewDuration("cluster.cert.expired_grace", 30*24*time.Hour, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 3650*24*3_600_000), config.ZeroMeans("never"),
		config.Desc("Renewal after a long time off", "How long after its certificate expired a node that was switched off may still renew it. After that it has to join again."))
	SetConnections = config.NewInt("cluster.tunnel.connections", 2, config.GroupOf(group), config.IsAdvanced(), config.Range(1, 8),
		config.Desc("Connections per node", "Short calls use the first, long streams such as terminals and image pulls the last, so a big transfer never delays a health check."))
	SetMaxStreams = config.NewInt("cluster.tunnel.max_streams", 1000, config.GroupOf(group), config.IsAdvanced(), config.Range(10, 100_000),
		config.Desc("Calls at once per connection", "How many calls and streams one connection to a node carries at the same time."))
	SetHeartbeat = config.NewDuration("cluster.heartbeat.interval", 10*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 600_000),
		config.Desc("Heartbeat", "How often the server asks every node for a sign of life and its load."))
	SetHeartbeatTimeout = config.NewDuration("cluster.heartbeat.timeout", 30*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(300, 3_600_000),
		config.Desc("Unreachable after", "Silence after which a node counts as unreachable. What runs on it keeps running."))
	SetMaxBackoff = config.NewDuration("cluster.reconnect.max_backoff", 30*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 3_600_000),
		config.Desc("Longest reconnect wait", "A node that lost the server tries again with growing, jittered waits up to this."))
	SetDialTimeout = config.NewDuration("cluster.dial.timeout", 10*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(500, 300_000),
		config.Desc("Connect timeout", "How long a node waits for one address of the server to answer, and the server for a new connection to finish its handshake. When a second machine shows a connected node's certificate, the server waits half of this for the connected one to answer before it lets the other in."))
	SetLastSeenWrite = config.NewDuration("cluster.last_seen.write_interval", time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Save last seen every", "Heartbeats stay in memory; the time a node was last seen is saved at most this often."))
	SetMaxNodes = config.NewInt("cluster.nodes.max", 100, config.GroupOf(group), config.IsAdvanced(), config.Range(1, 10_000),
		config.Desc("Most nodes", "Joining is refused above this many machines."))
	SetMaxPending = config.NewInt("cluster.listen.max_pending", 64, config.GroupOf(group), config.IsAdvanced(), config.Range(4, 10_000),
		config.Desc("Unproven connections", "How many connections that have not shown a node's certificate may be open on the node address at once."))
	SetCallTimeout = config.NewDuration("cluster.call.timeout", 5*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 300_000),
		config.Desc("Page data timeout", "How long a page waits for one node before it shows that node's last answer, marked as old. Work on a node is not cut off by it."))
	SetCallMax = config.NewDuration("cluster.call.max_time", 10*time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 24*3_600_000),
		config.Desc("Longest call to a node", "A call that has no time limit of its own, such as deleting a sandbox or pruning images, is given up after this, so a node that never answers holds nothing up for ever. Terminals and logs are not affected."))
	SetMaxComponents = config.NewInt("cluster.components.max", 100, config.GroupOf(group), config.IsAdvanced(), config.Range(3, 10_000),
		config.Desc("Components per node", "A node that says it runs more components than this is not believed."))
	SetMaxAnswer = config.NewInt("cluster.call.max_mib", 64, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("MiB"), config.Range(1, 1024),
		config.Desc("Largest message from a node", "A longer single message is refused, so a broken or hostile node cannot fill the server's memory."))
	SetClockTolerance = config.NewDuration("cluster.clock.tolerance", 5*time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Clock difference", "How far a node's clock may be from the server's. Beyond it a join is refused and a joined node shows a warning."))
	SetDrainTimeout = config.NewDuration("cluster.drain.timeout", time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 30*24*3_600_000), config.ZeroMeans("ask at once"),
		config.Desc("Drain wait", "How long Move work away waits for sandboxes in use to finish before it asks what to do with them."))
	SetDrainIdle = config.NewDuration("cluster.drain.idle", time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Idle before a drain pauses it", "A sandbox nobody is connected to counts as idle once it had no command for this long, and Move work away then pauses it."))
	SetDrainParallel = config.NewInt("cluster.drain.parallel", 4, config.GroupOf(group), config.IsAdvanced(), config.Range(1, 64),
		config.Desc("Sandboxes at once", "How many sandboxes are paused or deleted at the same time when a node is emptied or removed."))
	SetIdentityPoll = config.NewDuration("cluster.identity.poll", 2*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 60_000),
		config.Desc("Join pickup", "On a node: how often the agent looks whether kild agent join or leave changed this machine's identity."))
)
