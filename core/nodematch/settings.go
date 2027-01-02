package nodematch

import (
	"time"

	"github.com/oxums/kild/core/config"
)

// Speed is the network speed of machines that do not know theirs, in bytes per second.
func Speed(cfg *config.Resolver) float64 {
	return float64(SetNetwork.Get(cfg, config.Instance)) * 1e6 / 8
}

const group = "Placement"

// Settings (docs/39-several-nodes.md part 4, D514).
var (
	SetWindow = config.NewDuration("nodes.match.window", 10*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced(),
		config.Desc("Average measurements over", "How long the memory, processor, disk and network of a node are averaged before nodes are compared, so that one peak moves nothing. "+
			"Nodes report every cluster.heartbeat.interval; a shorter time than that uses the newest report alone."))
	SetStale = config.NewDuration("nodes.match.stale_after", 30*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Measurements are too old after", "A node that has not reported for this long counts as unknown: it does not meet needs about what is free, and comes last where nodes are compared. Keep it above cluster.heartbeat.interval."))
	SetNetwork = config.NewInt("nodes.match.network_speed", 1000, config.GroupOf(group), config.UnitOf("Mbit/s"), config.Range(1, 10_000_000), config.IsAdvanced(),
		config.Desc("Assumed network speed", "The speed of a node's network in megabits per second, for nodes that do not know theirs. Virtual machines often do not. Used for networkFree."))
	SetWait = config.NewDuration("nodes.match.wait", 10*time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Wait for a node", "How long work waits for a node that fits when none does now and nothing else is set (preferOptions.wait). It does not wait when none ever can."))
	SetRecheck = config.NewDuration("nodes.match.recheck", 10*time.Second, config.GroupOf(group), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Look for a node again", "How often waiting work looks for a node again, and how often Kild checks that what is held on nodes belongs to work that still runs."))
	SetBegin = config.NewDuration("nodes.match.begin_within", time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(10_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Time for work to begin", "What new work holds on a node is left alone for this long, even if the work is not seen to run yet. After that, what nobody needs is released."))
	SetMost = config.NewInt("nodes.match.max_entries", 32, config.GroupOf(group), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Most needs and preferences", "How many entries required and prefers may have each."))
	SetLabels = config.NewInt("nodes.labels.max", 20, config.GroupOf(group), config.Range(1, 200), config.IsAdvanced(),
		config.Desc("Most labels of a node", "How many labels a node may have."))
	SetServerLabels = config.NewString("placement.server_labels", "", config.GroupOf(group), config.CheckedBy(func(s string) error { _, err := ParseLabels(s); return err }),
		config.Desc("The server's labels", "The labels of the server's own machine, with commas, like ssd,office. Nodes get theirs on Settings, Nodes."))
)
