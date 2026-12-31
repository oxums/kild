// Package link is what the server and a node's agent share about the
// connection between them (D350): the join token, the pinned root, the file a
// node keeps its identity in, and the reversed HTTP/2 tunnel. The server's half
// is core/nodes, the node's is core/agent.
package link

import (
	"errors"
	"regexp"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// ListenOff as cluster.listen: the server opens no port for nodes.
const ListenOff = "off"

// ListenTailscale as cluster.listen: the port is open at this server's own Tailscale
// addresses and at no other, also while those are not known (D465).
const ListenTailscale = "tailscale"

var tag = regexp.MustCompile(`^tag:[A-Za-z][A-Za-z0-9-]{0,99}$`)

func checkTag(v string) error {
	if !tag.MatchString(v) {
		return errors.New("a Tailscale tag is tag: and a name of letters, digits and hyphens that starts with a letter, such as tag:kild-node")
	}
	return nil
}

const (
	group     = "Nodes"
	meshGroup = "Network between nodes"
)

// Settings of the cluster connection. The server's values rule: a node learns
// the ones it needs in the welcome of every tunnel, and falls back to its own
// (the defaults, or /etc/kild/agent.yaml) only before the first.
var (
	SetListen = config.NewString("cluster.listen", "", config.GroupOf(group), config.WidgetOf("node-listen"),
		config.Desc("Node address", "Where this server listens for other machines, such as :7443 or 10.0.0.1:7443. Empty: at cluster.listen.default, and only while a node or an open command on TCP or Tailscale needs it. tailscale: at this server's Tailscale addresses alone, with the port of cluster.listen.default; nodes that come another way over TCP cannot connect then. off: no port at all, so move nodes on TCP or Tailscale to HTTP first. Applies at once. To move joined nodes to another port, name it in cluster.advertise first: they learn it from there."))
	SetListenDefault = config.NewString("cluster.listen.default", ":7443", config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Default node address", "What Add a node opens when cluster.listen is empty."))
	SetAdvertise = config.NewString("cluster.advertise", "", config.GroupOf(group),
		config.Desc("Address nodes dial", "Where other machines reach this server. For TCP a host name or IP address, with or without a port; several separated by commas are tried in order. For HTTP an https:// address. Empty: the address the dashboard opens with. Behind Cloudflare Tunnel that one is good for HTTP only, so TCP needs one here; with it, Add a node has TCP picked. Connected nodes learn a change at once."))
	SetHTTPS = config.NewBool("cluster.https.enabled", true, config.GroupOf(group),
		config.Desc("Nodes over HTTP", "Let machines connect through the dashboard's own HTTPS address, inside a WebSocket. It works behind Cloudflare Tunnel or a reverse proxy with no port open, and is slower than TCP. The same certificates protect the connection inside, so whoever carries it can neither read nor change it. Off: TCP and Tailscale only. A node on HTTP cannot come back then, so move those first."))
	SetFallback = config.NewBool("cluster.https.fallback", false, config.GroupOf(group),
		config.Desc("Go over to HTTP alone", "A node on TCP or Tailscale goes over to HTTP by itself when that does not get through any more, and stays there. Images and builds are slower then. Off: it says so on its page, and waits for you to pick HTTP."))
	SetAsk = config.NewDuration("cluster.https.ask_interval", 5*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(200, 600_000),
		config.Desc("Say that TCP is blocked every", "On a machine that uses TCP or Tailscale: how soon it says at the dashboard's address that it does not get through, and asks whether to use HTTP instead. One that joins asks this often. A node begins once it has been away for cluster.heartbeat.timeout, and waits longer each time, up to cluster.reconnect.max_backoff."))
	SetHTTPSCheck = config.NewDuration("cluster.https.check_interval", 10*time.Minute, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.ZeroMeans("never"),
		config.Desc("Check HTTP every", "How often the server looks whether its own HTTPS address lets nodes through, while a node or an open join command may need it. A login page or a firewall in front is then named in Add a node."))
	SetTailscaleRefresh = config.NewDuration("cluster.tailscale.refresh", 15*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Ask Tailscale every", "How often the server asks its own Tailscale for its address and the machines of the tailnet, while a node uses Tailscale or somebody looks at the nodes."))
	SetTailscaleMachines = config.NewInt("cluster.tailscale.machines", 100, config.GroupOf(group), config.IsAdvanced(), config.Range(0, 1000), config.ZeroMeans("none"),
		config.Desc("Machines of the tailnet", "How many machines of the tailnet Add a node lists, those that are online first."))
	SetTailscaleExpiry = config.NewDuration("cluster.tailscale.expiry_warning", 14*24*time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 180*24*3_600_000), config.ZeroMeans("never"),
		config.Desc("Warn before a Tailscale sign-in ends", "A machine's sign-in to a tailnet ends after 180 days, unless it is tagged or key expiry is off for it. How long before that a node on Tailscale, and this server, show a warning."))
	SetTailscaleTag = config.NewString("cluster.tailscale.tag", "tag:kild-node", config.GroupOf(group), config.CheckedBy(checkTag),
		config.Desc("Tailscale tag of new nodes", "What a machine is on your tailnet when the command of Add a node signs it in: it belongs to this tag and not to a person. The tag has to be under tagOwners in the tailnet's access controls, owned by the tag of Kild's OAuth client (the component Tailscale). Do not give it rights a node should not have."))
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
		config.Desc("Calls at once per connection", "How many calls and streams one connection to a node carries at the same time. A node may have as many requests of its own open, such as for the layers of an image."))
	SetHeartbeat = config.NewDuration("cluster.heartbeat.interval", 10*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 600_000),
		config.Desc("Heartbeat", "How often the server asks every node for a sign of life and its load."))
	SetHeartbeatTimeout = config.NewDuration("cluster.heartbeat.timeout", 30*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(300, 3_600_000),
		config.Desc("Unreachable after", "Silence after which a node counts as unreachable. What runs on it keeps running."))
	SetMaxBackoff = config.NewDuration("cluster.reconnect.max_backoff", 30*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 3_600_000),
		config.Desc("Longest reconnect wait", "A node that lost the server tries again with growing, jittered waits up to this."))
	SetDialTimeout = config.NewDuration("cluster.dial.timeout", 10*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(500, 300_000),
		config.Desc("Connect timeout", "How long a node waits for one address of the server to answer, and the server for a new connection to finish its handshake. When a second machine shows a connected node's certificate, the server waits half of this for the connected one to answer before it lets the other in."))
	SetDialStagger = config.NewDuration("cluster.dial.stagger", time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 60_000), config.ZeroMeans("when it failed"),
		config.Desc("Try the next address after", "On a node: how long it waits for one address of the server before it tries the next beside it. The first that answers is used."))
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
	SetPackets = config.NewBool("mesh.carry.enabled", true, config.GroupOf(meshGroup),
		config.Desc("Network between nodes without UDP", "Where UDP does not get through between the server and a machine, their packets travel over that machine's own connection to the server, whichever way it uses. Everything works then, slower than direct. Off: UDP or nothing."))
	SetPacketsDelay = config.NewDuration("mesh.carry.max_delay", 100*time.Millisecond, config.GroupOf(meshGroup), config.IsAdvanced(), config.UnitOf("ms"), config.Range(5, 10_000),
		config.Desc("Queue without UDP", "How much longer than the way there and back packets between machines may take while they travel over such a connection. More is under way only while they are faster than that. Higher uses a line with losses better, lower keeps it quick. Each machine uses its own value for what it sends, a node the one in its /etc/kild/agent.yaml."))
	SetPacketsWindow = config.NewInt("mesh.carry.window_kib", 4096, config.GroupOf(meshGroup), config.IsAdvanced(), config.UnitOf("KiB"), config.Range(64, 262_144),
		config.Desc("Most under way without UDP", "The most data between the server and one machine that is on its way over such a connection at once. It bounds the memory a fast sender on a slow line can take. Each machine uses its own value for what it sends."))
	SetIdentityPoll = config.NewDuration("cluster.identity.poll", 2*time.Second, config.GroupOf(group), config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 60_000),
		config.Desc("Join pickup", "On a node: how often the agent looks whether kild agent join or leave changed this machine's identity."))
)
