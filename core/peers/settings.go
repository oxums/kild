package peers

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/notify"
)

func ms(d time.Duration) float64 { return float64(d / time.Millisecond) }

const group = "Instances"

var (
	SetEnabled = config.NewBool("peers.enabled", true, config.GroupOf(group),
		config.Desc("Other instances", "The Instances page: a list of your other Kild instances with their state, alerts and updates. Nothing is asked of anybody until you add one. Off: the page is gone, nothing is watched, and nobody signs in on one of them with an account of another; what was added stays."))
	setPrivate = config.NewBool("peers.private_addresses", false, config.GroupOf(group),
		config.Desc("Instances in your own network", "Let this server ask instances at private addresses (10.x, 172.16.x, 192.168.x, a tailnet), also over plain http. Leave it off when nobody you add lives there: whoever may add instances could make the server ask machines in its network. Loopback and cloud metadata addresses are always refused."),
		config.IsDangerous())
	setTimeout = config.NewDuration("peers.timeout", 5*time.Second, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Answer within", "How long another instance has to answer one question, from this server or from your browser, before it counts as not reachable."),
		config.UnitOf("ms"), config.Range(500, 60_000))
	setMaxAnswer = config.NewInt("peers.max_answer_bytes", 1<<20, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Longest answer", "This server and the page stop reading another instance's answer here, so a broken or hostile one cannot fill their memory."),
		config.UnitOf("bytes"), config.Range(16<<10, 64<<20), config.IsAdvanced())
	setMax = config.NewInt("peers.max", 50, config.GroupOf(group),
		config.Desc("Most instances", "How many other instances can be added."), config.Range(1, 1000))
	setTokenLife = config.NewDuration("peers.token.lifetime", 90*24*time.Hour, config.GroupOf(group),
		config.Desc("Sign-in lifetime", "How long your access to another instance lasts when nobody uses it. It is renewed while you do. The other instance may allow less (auth.token.max_lifetime there)."),
		config.UnitOf("ms"), config.Range(ms(24*time.Hour), ms(3650*24*time.Hour)))
	setWatchEvery = config.NewDuration("peers.watch.interval", 30*time.Second, config.GroupOf(group),
		config.Desc("Watch interval", "How often this server asks each instance it watches whether it is there."),
		config.UnitOf("ms"), config.Range(5_000, 3_600_000))
	setDownAfter = config.NewDuration("peers.down_after", 2*time.Minute, config.GroupOf(group),
		config.Desc("Down after", "A watched instance that has not answered for this long counts as down, and you are told once. A restart for an update is usually shorter."),
		config.UnitOf("ms"), config.Range(0, 86_400_000))
	setProbeChecks = config.NewInt("peers.probe.max_checks", 100, config.GroupOf(group),
		config.Desc("Checks run for others", "The most uptime checks this server runs for one project of another instance; the rest are left out."),
		config.Range(1, 500), config.IsAdvanced())
	setProbeEvery = config.NewDuration("peers.probe.min_interval", 30*time.Second, config.GroupOf(group),
		config.Desc("Shortest check interval for others", "The other instance says how often its checks run; this server never runs one more often than this."),
		config.UnitOf("ms"), config.Range(5_000, 3_600_000), config.IsAdvanced())
	setProbes = config.NewInt("peers.probe.max_projects", 50, config.GroupOf(group),
		config.Desc("Projects checked for others", "Of how many projects of one other instance this server runs the uptime checks at most."),
		config.Range(1, 500), config.IsAdvanced())
	setWatchParallel = config.NewInt("peers.watch.parallel", 8, config.GroupOf(group),
		config.Desc("Watched at once", "How many instances this server asks at the same time in one round of watching."),
		config.Range(1, 100), config.IsAdvanced())

	// The page (web/src/peers) and kild peers.
	_ = config.NewDuration("peers.slow_timeout", 30*time.Second, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Slow questions answer within", "How long another instance has for its own server checks and for looking whether an update is out. It asks others for those, so they take longer than peers.timeout."),
		config.UnitOf("ms"), config.Range(1_000, 300_000), config.IsAdvanced())
	_ = config.NewInt("peers.page.alerts", 8, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Alerts shown first", "How many open alerts the Instances page lists before Show all."), config.Range(1, 200), config.IsAdvanced())
	_ = config.NewInt("peers.search.limit", 8, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Search results per instance", "How many projects and services of one other instance the command palette asks for."), config.Range(1, 100), config.IsAdvanced())
	_ = config.NewDuration("peers.search.debounce", 250*time.Millisecond, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Search after", "How long after the last key the command palette asks the other instances."),
		config.UnitOf("ms"), config.Range(0, 5_000), config.IsAdvanced())
	_ = config.NewDuration("peers.update.poll_interval", 3*time.Second, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Follow an update every", "How often the page and kild peers update ask an instance that is updating how far it is."),
		config.UnitOf("ms"), config.Range(500, 60_000), config.IsAdvanced())
	_ = config.NewDuration("peers.poll.interval", 30*time.Second, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Refresh", "How often the Instances page asks every instance again while it is open."),
		config.UnitOf("ms"), config.Range(5_000, 3_600_000))
	_ = config.NewDuration("peers.look.debounce", 400*time.Millisecond, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Look while typing", "How long after the last key Add an instance looks what is at the address."),
		config.UnitOf("ms"), config.Range(100, 5_000), config.IsAdvanced())
	_ = config.NewDuration("peers.search.timeout", 1500*time.Millisecond, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Search waits", "How long the command palette waits for the projects and services of another instance."),
		config.UnitOf("ms"), config.Range(200, 30_000))
	_ = config.NewDuration("peers.update.health_timeout", 10*time.Minute, config.GroupOf(group), config.ClientVisible(),
		config.Desc("Update takes at most", "Update all goes on to the next instance once the last one runs the new version and answers. After this long without that it stops."),
		config.UnitOf("ms"), config.Range(30_000, 7_200_000))
)

func init() {
	for _, t := range []notify.EventType{
		{Name: "peer.down", Group: "Instances", Title: "Instance does not answer", Description: "Another Kild you watch from here has been silent for peers.down_after, seen from here.", Severity: notify.Critical},
		{Name: "peer.up", Group: "Instances", Title: "Instance answers again", Description: "A watched Kild that was down is back.", Severity: notify.Info},
		{Name: "peer.update_available", Group: "Instances", Title: "Instance can be updated", Description: "A Kild you watch runs an older version than the newest on this one's channel.", Severity: notify.Info},
	} {
		notify.RegisterEvent(t)
	}
}
