package placement

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

const group = "Placement"

// Settings (docs/33 `placement`, D356).
var (
	SetStrategy = config.NewEnum("placement.strategy", Spread, []string{Spread, Pack}, config.GroupOf(group),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Placement strategy", "How replicas are put on machines once there is more than one. spread: copies of a service on different machines first, so one dead machine never takes all of them. "+
			"pack: fill one machine before using the next, so others stay empty."))
	SetUseServer = config.NewBool("placement.use_server", true, config.GroupOf(group),
		config.Desc("Run services on the server", "Services may run on the server's own machine too. Off: only on the other nodes, which keeps the machine Kild itself runs on free. "+
			"What has a volume there stays until the volume is moved."))
	SetServerRegion = config.NewString("placement.server_region", "", config.GroupOf(group),
		config.Desc("The server's region", "The region the server's own machine counts for, like eu-west. Nodes get theirs on Settings, Nodes. Empty: none."))
	SetLostAfter = config.NewDuration("placement.lost_after", 5*time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(10_000, 7*24*3_600_000),
		config.Desc("Replace replicas after", "How long a node may be unreachable before its replicas are started on other machines. Most outages are a restart or a network blip and end sooner. "+
			"Traffic leaves a silent node long before that. Services with a volume are never started elsewhere by themselves."))
	SetAtOnce = config.NewInt("placement.replace_at_once", 10, config.GroupOf(group), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Replicas replaced at once", "How many replicas of a lost node are started elsewhere in one round, so the other machines are not asked to start everything in the same second."))
	SetRecheck = config.NewDuration("placement.recheck", 10*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Look for a machine again", "How often a replica that no machine can take looks again, and how often machines are searched for copies that were replaced while they were away."))
	SetRebalance = config.NewBool("placement.rebalance", false, config.GroupOf(group),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Rebalance", "Redeploy a service whose replicas are unevenly spread once a machine is added or comes back. Off: they even out with the next deployment."))
	SetLocality = config.NewFloat("placement.image_locality_weight", 0.1, config.GroupOf(group), config.Range(0, 1), config.StepOf(0.05), config.IsAdvanced(),
		config.Desc("Worth of having the image", "How much a machine that has the image already is preferred, against 1 for a full machine."))
	SetReserve = config.NewInt("placement.reserve_memory", 256<<20, config.GroupOf(group), config.UnitOf("bytes"), config.Range(0, 1<<40),
		config.Desc("Memory kept free", "Memory left for the machine itself on every node: a machine with less than this free gets no new replicas."))
	SetSettle = config.NewDuration("placement.settle", time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced(),
		config.Desc("Count started replicas for", "How long the memory a new replica was promised is taken off what its machine reports free, until the replica really uses it."))

	SetDNSRemoveAfter = config.NewDuration("placement.dns.remove_after", time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(5000, 24*3_600_000),
		config.Desc("Remove a silent node's address after", "How long a node that serves public traffic may be unreachable before its address is taken out of the DNS records Kild manages. The last address is never removed."))
	SetDNSTTL = config.NewDuration("placement.dns.ttl", time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(1000, 24*3_600_000),
		config.Desc("TTL of node addresses", "How long resolvers may remember which nodes serve a name. Shorter moves visitors away from a dead node sooner."))
	SetKeepOld = config.NewDuration("placement.move.keep_old", 7*24*time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 365*24*3_600_000),
		config.Desc("Keep the old copy of a moved volume", "After a volume was moved, its old copy stays closed on the machine it came from for this long, to move back to. 0: deleted at once."))
)
