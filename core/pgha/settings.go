package pgha

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings (pgha.*).

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

// The parts that come from elsewhere, pinned by digest. Newer ones are a setting away.
const (
	VoterImage = "gcr.io/etcd-development/etcd:v3.6.18@sha256:476376559da943bafe3b507f7066837a7d8e056bac011e81ccea36b1629055e3"
	ProxyImage = "haproxy:3.4.10-alpine@sha256:eb760ad68bff4bef110822057c299adf13919dcf21bcd4883e16516e8c7f9388"
)

var (
	// SetEnabled is the feature.
	SetEnabled = config.NewBool("pgha.enabled", true,
		config.Desc("High availability for Postgres", "Turn a Postgres database into a group of several, on several machines, with Patroni. Off: no new groups; those that exist keep running and failing over, and can still go back to a single Postgres."), config.ClientVisible())
	setTTL = config.NewDuration("pgha.ttl", 30*time.Second,
		config.Desc("Failover after", "How long a primary may be silent before another member takes over. Shorter: less downtime, and more failovers because of a slow disk or network. It is never less than pgha.loop_wait plus twice pgha.retry_timeout."), config.UnitOf("ms"), config.Range(20_000, 600_000), scoped)
	setLoop = config.NewDuration("pgha.loop_wait", 10*time.Second,
		config.Desc("Check interval", "How often each member says that it is alive and looks at the others."), config.UnitOf("ms"), config.Range(1_000, 120_000), scoped)
	setRetry = config.NewDuration("pgha.retry_timeout", 10*time.Second,
		config.Desc("Retry for", "How long a member keeps trying to reach the voters or its own Postgres before it counts that as a failure. A primary that can't renew its vote for this long stops taking writes."), config.UnitOf("ms"), config.Range(3_000, 120_000), scoped, config.IsAdvanced())
	setMaxLag = config.NewInt("pgha.max_lag_on_failover", 1<<20,
		config.Desc("Most data a failover may lose", "A replica that is further behind than this does not take over by itself. How far behind it was is measured every pgha.loop_wait, so what was written since the last look comes on top. Without a loss: turn on pgha.synchronous."), config.UnitOf("bytes"), config.Range(0, 1<<40), scoped)
	setSync = config.NewBool("pgha.synchronous", false,
		config.Desc("Synchronous by default", "What the wizard suggests for new groups. On: a commit waits until a replica has it too, so a failover loses nothing that was acknowledged, and every write takes a round trip longer."), scoped)
	setStrict = config.NewBool("pgha.synchronous.strict", false,
		config.Desc("Stop writes without a replica", "For synchronous groups. On: while no replica is there, nothing is committed. Off: the primary goes on alone and nothing fails over until a replica has caught up."), scoped, config.IsAdvanced())
	setFailsafe = config.NewBool("pgha.failsafe", true,
		config.Desc("Keep the primary when only the voters are gone", "While no voter answers, the primary stays as long as it reaches every other member. Off: it stops taking writes."), scoped)
	setWatchdog = config.NewEnum("pgha.watchdog", "auto", []string{"auto", "required", "off"},
		config.Desc("Watchdog", "A device that restarts a machine whose primary froze. auto: used where the container has one. required: a member without one never becomes primary. Kild's containers have no such device today, so auto means none, and the page says so."), scoped, config.IsAdvanced())
	setWindow = config.NewDuration("pgha.revert.window", 7*24*time.Hour,
		config.Desc("Time to go back to a single Postgres", "How long after a conversion its way back is offered, and the backup taken before it is kept. 0: always."), config.UnitOf("ms"), config.Range(0, 3650*24*3_600_000), scoped)
	setReplicas = config.NewInt("pgha.replicas", 1,
		config.Desc("Replicas", "How many copies besides the primary the wizard suggests. Each is on a machine of its own."), config.Range(1, 8), scoped)
	setImage = config.NewString("pgha.image", "cr.hf.co/lu2000luk/kild-postgres-ha:{major}",
		config.Desc("Image of the members", "The official Postgres image with Patroni in it; {major} is the version. For extensions it lacks, build your own: docker build --build-arg BASE=<your image> "+buildContext+"."), scoped)
	setVoterImage = config.NewString("pgha.voter.image", VoterImage,
		config.Desc("Image of the voters", "etcd 3.6 or later."), config.IsAdvanced())
	setVoterMemory = config.NewInt("pgha.voter.memory", 128<<20,
		config.Desc("Memory of a voter", "The limit of each etcd container."), config.UnitOf("bytes"), config.Range(64<<20, 8<<30), scoped)
	setVoterBeat = config.NewDuration("pgha.voter.heartbeat", 250*time.Millisecond,
		config.Desc("Heartbeat between voters", "Should be above the round trip between your machines. An election starts after ten missed ones."), config.UnitOf("ms"), config.Range(50, 5_000), scoped, config.IsAdvanced())
	setProxyImage = config.NewString("pgha.proxy.image", ProxyImage,
		config.Desc("Image of the proxies", "HAProxy 3.0 or later."), config.IsAdvanced())
	setProxyMemory = config.NewInt("pgha.proxy.memory", 128<<20,
		config.Desc("Memory of a proxy", "The limit of each HAProxy container."), config.UnitOf("bytes"), config.Range(32<<20, 8<<30), scoped, config.IsAdvanced())
	setProxyConns = config.NewInt("pgha.proxy.max_connections", 2000,
		config.Desc("Connections per proxy", "More than this wait in line."), config.Range(10, 1_000_000), scoped, config.IsAdvanced())
	setProxyIdle = config.NewDuration("pgha.proxy.idle_timeout", 24*time.Hour,
		config.Desc("Idle connections end after", "A connection nobody uses for this long is closed by the proxy."), config.UnitOf("ms"), config.Range(60_000, 24*24*3_600_000), scoped, config.IsAdvanced())
	setProxyCheck = config.NewDuration("pgha.proxy.check_interval", time.Second,
		config.Desc("Proxy check interval", "How often a proxy asks each member whether it is the primary."), config.UnitOf("ms"), config.Range(200, 60_000), scoped, config.IsAdvanced())
	setRetained = config.NewInt("pgha.max_retained", 0,
		config.Desc("Log kept for a replica that is away", "Most log the primary keeps on its disk for a replica that does not answer (max_slot_wal_keep_size). A replica that needs more copies everything again, after pgha.stuck_after. At least 64 MiB; leave the disk room for it. 0: what fitted when the group was made, which is 10% of the volume, at least 1 GiB, and never more than half of the free space."), config.UnitOf("bytes"), config.Range(0, 1<<50), scoped)
	setFresh = config.NewBool("pgha.fresh_copy", true,
		config.Desc("Copy again when rewinding fails", "A member that can't get on with the data it has deletes that and copies all of it again: an old primary that can't be rewound to the new one, one that led on its own while the group had another primary, or a replica that is stuck. Off: it stays out until someone looks at it."), scoped, config.IsAdvanced())
	setStuck = config.NewDuration("pgha.stuck_after", 5*time.Minute,
		config.Desc("A replica is stuck after", "How long a replica may run without following the primary and without getting any further. Then it copies the data again (pgha.fresh_copy), if it can reach the primary."), config.UnitOf("ms"), config.Range(30_000, 24*3_600_000), scoped, config.IsAdvanced())
	setPoll = config.NewDuration("pgha.poll_interval", 3*time.Second,
		config.Desc("Status interval", "How often Kild asks the members how they are. Failing over does not wait for this: the group does that alone."), config.UnitOf("ms"), config.Range(500, 600_000), config.IsAdvanced())
	setDegraded = config.NewDuration("pgha.degraded_after", 2*time.Minute,
		config.Desc("Tell people after", "How long a group may be incomplete before a notification goes out."), config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped, config.IsAdvanced())
	setStart = config.NewDuration("pgha.start_timeout", 10*time.Minute,
		config.Desc("Start timeout", "How long voters, proxies or the primary may take to start during a change, pulling their images included. After it the change is undone where that loses nothing."), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), scoped, config.IsAdvanced())
	setStop = config.NewDuration("pgha.stop_timeout", 2*time.Minute,
		config.Desc("Stop timeout", "How long Postgres gets to end cleanly during a change."), config.UnitOf("ms"), config.Range(1_000, 3_600_000), scoped, config.IsAdvanced())
	setLook = config.NewDuration("pgha.plan_timeout", 25*time.Second,
		config.Desc("Wait for the image while planning", "The plan of a conversion looks into the group's image. If it has to be downloaded and is not here by then, the plan says so and the conversion looks later."), config.UnitOf("ms"), config.Range(1_000, 600_000), scoped, config.IsAdvanced())
	setCopy = config.NewDuration("pgha.copy_timeout", 24*time.Hour,
		config.Desc("Copy timeout", "How long the first copy to the replicas may take before the conversion says that something is wrong. The database serves meanwhile, and the copy goes on."), config.UnitOf("ms"), config.Range(60_000, 31*24*3_600_000), scoped, config.IsAdvanced())
	setCert = config.NewDuration("pgha.certificate.lifetime", 90*24*time.Hour,
		config.Desc("Certificate lifetime", "Members and voters prove who they are with certificates of the group's own authority. Kild renews them when a third of this is left."), config.UnitOf("ms"), config.Range(24*3_600_000, 3650*24*3_600_000), scoped, config.IsAdvanced())
)

// Tuning is every setting that goes into the files of a group.
type Tuning struct {
	TTL, Loop, Retry         time.Duration
	MaxLag, Retained         int
	Strict, Failsafe, Fresh  bool
	Watchdog                 string
	VoterImage, ProxyImage   string
	VoterMemory, ProxyMemory int
	Beat, Idle, Check        time.Duration
	Conns                    int
	StartTimeout             time.Duration
}

// tuning reads the settings once.
func tuning(r *config.Resolver, c config.Chain) Tuning {
	t := Tuning{TTL: setTTL.Get(r, c), Loop: setLoop.Get(r, c), Retry: setRetry.Get(r, c), MaxLag: setMaxLag.Get(r, c), Retained: setRetained.Get(r, c), Strict: setStrict.Get(r, c), Failsafe: setFailsafe.Get(r, c), Fresh: setFresh.Get(r, c),
		Watchdog: setWatchdog.Get(r, c), VoterImage: setVoterImage.Get(r, config.Instance), ProxyImage: setProxyImage.Get(r, config.Instance), VoterMemory: setVoterMemory.Get(r, c), ProxyMemory: setProxyMemory.Get(r, c),
		Beat: setVoterBeat.Get(r, c), Idle: setProxyIdle.Get(r, c), Check: setProxyCheck.Get(r, c), Conns: setProxyConns.Get(r, c), StartTimeout: setStart.Get(r, c)}
	t.TTL = max(t.TTL, t.Loop+2*t.Retry) // Patroni's own rule: with less, one missed round trip is a failover
	return t
}

// fixed is a hash of what is written into the containers and stays until the
// group is arranged again. The rest is told to the running group (configure).
func (t Tuning) fixed() string {
	t.TTL, t.Loop, t.Retry, t.MaxLag, t.Retained, t.Strict, t.Failsafe, t.StartTimeout = 0, 0, 0, 0, 0, false, false, 0
	b, _ := json.Marshal(t)
	return sum(b)
}

// imageFor is the members' image of a Postgres version.
func imageFor(tpl string, major int) string {
	return strings.ReplaceAll(strings.TrimSpace(tpl), "{major}", strconv.Itoa(major))
}
