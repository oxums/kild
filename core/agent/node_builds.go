package agent

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// Builds of the server this machine joined (docs/36 `buildnodes`, D412). They are
// offered on the connection to that server only, never on this agent's own socket.

var (
	setNodeBuildsIn = config.NewString("agent.builds.dir", "", config.NeedsRestart(),
		config.Desc("Where a node builds", "A folder on a disk with room, for the images this machine builds for its server and their caches. A folder for them is made in it, and deleted when the machine leaves. Empty: beside the agent state directory, in /var/lib."))
	setNodeBuildsUID = config.NewInt("agent.builds.first_uid", 4_000_000_000, config.NeedsRestart(), config.Range(65_536, 4_227_792_896), config.IsAdvanced(),
		config.Desc("First user of a node's builds", "Builds run as users without rights that nothing else on the machine has: 65,536 of them from this number on, for each build that may run at once. Change it only when something here uses those numbers."))
	setNodeBuildsStart = config.NewDuration("agent.builds.start_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced(),
		config.Desc("Starting a node's builder", "How long the builder may take to answer once a node started it. Then the build goes to another machine."))
	setNodeBuildsLook = config.NewDuration("agent.builds.watch_interval", time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
		config.Desc("Watching a node's build", "How often a node looks at the memory a running build uses, at the disk, which must not run full, and whether a line to the server that broke is back."))
	setNodeBuildsCheck = config.NewDuration("agent.builds.check_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 86_400_000), config.IsAdvanced(),
		config.Desc("Whether a node can build", "How often a machine on which builds do not start tries again whether they do."))
)

// BuildInitArg is the hidden command that starts a build's processes (buildhost.Init).
const BuildInitArg = "build-init"

// nodeBuilds is what this machine builds for its server.
type nodeBuilds struct {
	*buildhost.Host
	cfg *config.Resolver
	log *slog.Logger

	mu     sync.Mutex
	code   string // why it cannot (kild.builder.v1.BuildProblem)
	detail string
	tried  time.Time
	trying chan struct{} // closed when it is known; nil: it does not look now
}

func buildsIn(cfg *config.Resolver) string {
	state := StateDir(cfg)
	return filepath.Join(cmp.Or(setNodeBuildsIn.Get(cfg, config.Instance), filepath.Dir(state)), filepath.Base(state)+"-builds")
}

func newNodeBuilds(cfg *config.Resolver, a *Agent, server http.RoundTripper) *nodeBuilds {
	of := func(s config.DurationSetting) func() time.Duration {
		return func() time.Duration { return s.Get(cfg, config.Instance) }
	}
	return &nodeBuilds{cfg: cfg, log: a.log, code: buildhost.Checking, Host: buildhost.New(buildhost.Options{
		Dir: buildsIn(cfg), Cgroup: cgroup.BuildDir(UnitName()), Server: server, Log: a.log,
		Init: []string{a.o.Exe, "agent", BuildInitArg}, Builder: append([]string{a.o.Exe}, a.o.Args...),
		FirstUID: func() uint32 { return uint32(setNodeBuildsUID.Get(cfg, config.Instance)) }, //nolint:gosec // bounded above
		Stop:     of(setBuildStop), Start: of(setNodeBuildsStart), Look: of(setNodeBuildsLook), Peer: peerUser})}
}

// state is what the server hears with every heartbeat. A machine that cannot
// build tries it again now and then, as somebody may have repaired it, and every
// one does when the server asks (now), which then gets what came of it.
func (b *nodeBuilds) state(ctx context.Context, now bool) *nodev1.NodeBuilds {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.trying == nil && (now || b.code != "" && time.Since(b.tried) > setNodeBuildsCheck.Get(b.cfg, config.Instance)) {
		done := make(chan struct{})
		b.trying = done
		go func() {
			defer close(done)
			code, detail := b.Check()
			b.mu.Lock()
			defer b.mu.Unlock()
			if code != b.code && code != "" {
				b.log.Warn("no images can be built on this machine", "why", code, "detail", detail)
			}
			b.code, b.detail, b.tried, b.trying = code, detail, time.Now(), nil
		}()
	}
	if now {
		looks := b.trying
		b.mu.Unlock()
		select {
		case <-looks:
		case <-ctx.Done():
		}
		b.mu.Lock()
	}
	return &nodev1.NodeBuilds{Problem: b.code, Detail: b.detail, DiskFree: buildhost.Free(buildsIn(b.cfg))}
}
