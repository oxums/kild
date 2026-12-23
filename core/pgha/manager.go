// Package pgha turns a Postgres database into a high-availability group and
// back (D360): Patroni in every member, etcd voters, and a proxy with the
// address that never changes.
//
// A group is made of ordinary resources (domain.HAPart), each an ordinary
// deployment, so machines, volumes, logs and limits work as everywhere. What
// decides about a failover runs in the group itself: it does not wait for
// Kild and goes on without it. Kild makes the group, changes it, watches it
// and says honestly what it survives.
//
// Every change that has to be sure who the primary is goes the same way
// (seat.go): new voters, an authority and a password of their own, one member
// that starts from its data and takes the lead there, the others after it.
// What is left of the old group, on a machine nobody can reach, belongs to
// another cluster then.
package pgha

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

// Host is what the server does for a group: the project, deployments, machines.
type Host interface {
	// Commit writes a revision and deploys from it, in one transaction with
	// Change.After. What the edit takes out of the project is stopped.
	Commit(ctx context.Context, c Change) error
	// Stop pauses what runs of a resource and cancels what is on its way.
	// Nothing to stop is fine, and so is a machine that does not answer: it
	// stops it when it is back.
	Stop(ctx context.Context, envID, resID string) error
	// Start resumes deployment depID ("": the paused one) and waits until it
	// serves or waits for its machine.
	Start(ctx context.Context, envID, resID, depID string) error
	// StartsEmpty says why a deployment would be refused because a changed
	// setting has it look for its volume where the data is not. "": it would not.
	StartsEmpty(ctx context.Context, envID, resID string) (string, error)
	Nodes() []placement.Node
}

// Change is one revision of an environment.
type Change struct {
	EnvironmentID, By, Message string
	Edit                       func(tx store.Tx, doc *domain.Document) error // nil: deploy what the project says
	Deploy                     []string
	Reload                     []string          // only rewrite the files of what runs; one that can't stays as it is and is not in After's answer
	Rollback                   map[string]string // resource → the deployment to run again as it was
	// After gets the deployment of each resource in Deploy, and of those in Reload that were rewritten.
	After func(tx store.Tx, deployments map[string]string) error
}

// World is the containers of a group: tests have one in memory.
type World interface {
	// Facts asks the database as it runs before a conversion.
	Facts(ctx context.Context, envID, resID string) (*Facts, error)
	// Image looks into the group's image, on the machine of the database.
	Image(ctx context.Context, envID, resID, image string, f *Facts) (*ImageFacts, error)
	// Backup starts a backup (id "") or asks how it is.
	Backup(ctx context.Context, envID, resID, id string) (newID string, done bool, err error)
	// SQL runs statements in a member as the superuser, through its own socket.
	SQL(ctx context.Context, envID, member, sql string) (string, error)
	// Inside runs a script of this package in a member's running container.
	Inside(ctx context.Context, envID, member, script string, env map[string]string) (string, error)
	// Lines is how to connect to ports inside members and voters.
	Lines(ctx context.Context, envID string, parts []string) (Dial, error)
	// Hurry finds a running single Postgres. What it returns waits until that is
	// told to stop, and has it end its clients' connections then.
	Hurry(ctx context.Context, envID, resID, dataDir string) (func(context.Context), error)
	// Gone makes sure that nothing of a stopped resource runs any more.
	Gone(ctx context.Context, envID, resID string) error
	// Volume runs a script of this package on a stopped member's volume, in the group's image.
	Volume(ctx context.Context, envID string, member Part, image, script string, env map[string]string) (string, error)
	// DropVolumes deletes the data of volumes that nothing uses any more.
	DropVolumes(ctx context.Context, envID, resID string, volumes []string) error
}

// Dial connects to a port inside a part of a group.
type Dial func(ctx context.Context, part string, port uint32) (net.Conn, error)

// Options wire a Manager.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Host    Host
	World   World
	Backups *backup.Service // nil only in tests
	Logger  *slog.Logger
	// Notify tells people. Event is database.failover or database.ha.degraded.
	Notify func(ctx context.Context, n Notice)
	// Publish sends a group's new state to who looks at it.
	Publish func(envID, resID string, st *State)
}

// Notice is something people should know about a group.
type Notice struct {
	Event, Title, Body                   string
	Bad                                  bool
	ProjectID, EnvironmentID, ResourceID string
}

// Manager makes, changes and watches groups.
type Manager struct {
	Options
	mu    sync.Mutex
	seen  map[string]*sight // resource → what its members said last
	runs  map[string]bool   // operations this process drives
	heals map[string]bool   // parts the watch loop is starting
	tries map[string]time.Time
	sent  map[string]string // the state published last, as a hash
	wake  chan struct{}
	wg    sync.WaitGroup
	crash func(at string) error // tests: stop here as if the server had died
}

// New builds the manager.
func New(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	o.Logger = o.Logger.With("area", "pgha")
	m := &Manager{Options: o, seen: map[string]*sight{}, runs: map[string]bool{}, heals: map[string]bool{}, tries: map[string]time.Time{}, sent: map[string]string{}, wake: make(chan struct{}, 1)}
	if c, ok := o.World.(*Containers); ok && c.Grace == nil {
		c.Grace = func(ctx context.Context, projectID, envID string) time.Duration {
			return setStop.Get(o.Config, m.chain(ctx, projectID, envID))
		}
	}
	return m
}

func (m *Manager) chain(ctx context.Context, projectID, envID string) config.Chain {
	if m.Backups != nil {
		if c, err := m.Backups.Chain(ctx, projectID, envID); err == nil {
			return c
		}
	}
	return config.Chain{{Scope: config.ScopeInstance}}
}

func (m *Manager) chainOf(ctx context.Context, g *Group) config.Chain {
	return m.chain(ctx, g.ProjectID, g.EnvironmentID)
}

// poke makes the loop look now.
func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run watches every group and drives its operations until ctx ends. An
// operation the last run of the server did not finish goes on.
func (m *Manager) Run(ctx context.Context) {
	defer m.wg.Wait()
	for {
		m.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-time.After(setPoll.Get(m.Config, config.Instance)):
		}
	}
}

func (m *Manager) pass(ctx context.Context) {
	groups, err := m.all(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.Logger.Error("the groups could not be read", "err", err)
		}
		return
	}
	var wg sync.WaitGroup
	for _, g := range groups {
		if g.Op != nil {
			m.start(ctx, g.ResourceID)
		}
		if !g.Ready {
			if g.Op == nil && len(g.Trash) > 0 && m.again("sweep:"+g.ResourceID, sweepAgain) {
				wg.Go(func() {
					if err := m.sweep(ctx, g); err != nil && ctx.Err() == nil {
						m.Logger.Warn("volumes of a former group are not deleted yet", "resource", g.ResourceID, "err", err)
					}
				})
			}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.watch(ctx, g)
		}()
	}
	wg.Wait()
}

// start drives a group's operation, unless this process does already.
func (m *Manager) start(ctx context.Context, resID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runs[resID] {
		return
	}
	m.runs[resID] = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			delete(m.runs, resID)
			m.mu.Unlock()
		}()
		m.drive(ctx, resID)
	}()
}

// ---- what other parts of Kild ask ----

// InGroup says whether a database is a group, or about to be.
func (m *Manager) InGroup(ctx context.Context, resID string) (bool, error) {
	g, err := m.get(ctx, m.Store, resID)
	return g != nil && (g.Ready || g.Op != nil), err
}

// Members are the names of a group's members; nil when the database is no group.
func (m *Manager) Members(ctx context.Context, resID string) ([]string, error) {
	g, err := m.get(ctx, m.Store, resID)
	if g == nil || !g.Ready || err != nil {
		return nil, err
	}
	var out []string
	for _, p := range g.Members {
		out = append(out, p.Name)
	}
	return out, nil
}

// Primary is the member that takes the writes, the database's own resource
// when nobody knows (backup.Options.Primary).
func (m *Manager) Primary(ctx context.Context, _ *domain.Document, resID string) string {
	g, err := m.get(ctx, m.Store, resID)
	if err != nil || g == nil || !g.Ready {
		return resID
	}
	if s := m.sight(resID); s != nil && s.gen == g.Gen && g.member(s.primary) != nil {
		return s.primary
	}
	return cmp.Or(g.Primary, resID)
}

// Failover waits until a group has a primary and says whether it is another
// one, or the same one started again, since a moment (backup.Options.Failover).
func (m *Manager) Failover(ctx context.Context, _, resID string, since time.Time) bool {
	g, err := m.get(ctx, m.Store, resID)
	if g == nil || !g.Ready || err != nil {
		return false
	}
	t := tuning(m.Config, m.chainOf(ctx, g))
	for end := time.Now().Add(2*t.TTL + time.Minute); time.Now().Before(end); {
		if g, err = m.get(ctx, m.Store, resID); err != nil || g == nil {
			return false
		}
		if s := m.look(ctx, g); s != nil && s.primary != "" {
			m.note(ctx, g, s)
			if g, err = m.get(ctx, m.Store, resID); err != nil || g == nil {
				return false
			}
			return g.MovedAt.After(since) || s.started.After(since)
		}
		if !pause(ctx, time.Second) {
			return false
		}
	}
	return false
}

// KeepSlot makes a replication slot follow the primary, or stops that. Patroni
// removes slots it was not told about.
func (m *Manager) KeepSlot(ctx context.Context, _, resID, slot string, keep bool) error {
	g, err := m.change(ctx, resID, func(_ store.Tx, g *Group) (bool, error) {
		done := edited(&g.Shape, slot, keep)
		if g.Next != nil {
			done = edited(g.Next, slot, keep) || done
		}
		return done, nil
	})
	if err != nil {
		if g == nil { // not a group (any more): Postgres keeps every slot
			return nil
		}
		return err
	}
	if !g.Ready {
		return nil
	}
	return m.configure(ctx, g)
}

func edited(s *Shape, slot string, keep bool) bool {
	n := len(s.Slots)
	var out []string
	for _, x := range s.Slots {
		if x != slot {
			out = append(out, x)
		}
	}
	if keep {
		if len(out) != n { // it was there
			return false
		}
		out = append(out, slot)
	}
	s.Slots = out
	return len(out) != n
}

// Forget drops the record of a group whose database was deleted, in the transaction that deletes it.
func (m *Manager) Forget(ctx context.Context, tx store.Tx, resID string) error {
	g, err := m.get(ctx, tx, resID)
	if g == nil || err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.seen, resID)
	m.mu.Unlock()
	return tx.DeleteRecord(ctx, kindGroup, resID)
}

// pause sleeps; false: ctx ended.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
