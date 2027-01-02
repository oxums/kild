package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Sandboxes on other machines (D350). A sandbox stays on the machine it started
// on for life: its files and saved memory are there. Which one that is comes
// from its backend's id (agent@<node>:gvisor), so nothing else is stored.

// NodeServer is the server's own machine in sandbox.node and SandboxCreate.Node; NodeAuto lets Kild pick.
const (
	NodeAuto   = "auto"
	NodeServer = nodes.ServerID
)

// nodeBackend is the gVisor instance every node runs (core/api makes it when the node is checked).
const nodeBackend = "gvisor"

var setNode = config.NewString("sandbox.node", NodeAuto,
	config.Desc("Node", "Which machine new sandboxes run on, once more than one is added: auto (the ready one with the most free memory), server (the server's own), or a node's name. "+
		"sandbox.backend, when set, wins. Dev boxes stay on the server unless a node is named, as their prebuilds are saved there."), scopes)

// Nodes are the machines that joined this Kild (*nodes.Service).
type Nodes interface {
	Exists() bool
	Has(id string) bool
	Name(id string) string
	Ready() []nodes.Ready
	Usable(ref string) (nodes.Ready, error)
	Reach(id string) error
	MayWake(id string) error
	Names() []nodes.Option
}

func nodeOf(backend string) string {
	node, _, _ := deploy.ParseAgentID(backend)
	return node
}

// place picks the backend, and so the machine, of a new sandbox. rec holds
// everything else about it already. node is what the request asked for.
func (m *Manager) place(ctx context.Context, rec *record, node string) (string, error) {
	env := rec.env()
	if m.o.Nodes == nil || node == NodeServer {
		return m.backend(ctx, env)
	}
	if node == "" {
		if id := setBackend.Get(m.cfg, env.chain()); id != "" {
			return id, errors.Join(m.usable(id), m.fitsNode(ctx, rec, id))
		}
		node = strings.TrimSpace(setNode.Get(m.cfg, env.chain()))
	}
	switch node {
	case NodeServer:
		return m.backend(ctx, env)
	case NodeAuto, "":
		return m.auto(ctx, rec)
	}
	n, err := m.o.Nodes.Usable(node)
	if err == nil {
		err = hasGVisor(n.Name, n.Arch)
	}
	if err != nil {
		return "", err
	}
	id := deploy.AgentID(n.ID, nodeBackend)
	return id, m.fitsNode(ctx, rec, id)
}

// hasGVisor refuses a node whose processor gVisor does not exist for (riscv64, D378).
func hasGVisor(name, arch string) error {
	if doctor.MissingOn(arch, "c/gvisor") == "" {
		return nil
	}
	return problem(409, "no_gvisor", "This node runs no sandboxes",
		fmt.Sprintf("Sandboxes and dev boxes on a node run in gVisor, which does not exist for the processor of %s (%s). Pick an x86-64 or arm64 machine.", name, arch))
}

// usable refuses a backend on a node that takes no new work.
func (m *Manager) usable(backend string) error {
	node := nodeOf(backend)
	if node == "" || m.o.Nodes == nil {
		return nil
	}
	_, err := m.o.Nodes.Usable(node)
	return err
}

// NodeFor is the node of something that stays on one machine and works best on
// the server's (a dev box): the one asked for, else the one sandbox.backend or
// sandbox.node names, else none, the server's own machine.
func (m *Manager) NodeFor(env Env, want string) (id, name string, err error) {
	if m.o.Nodes == nil {
		return "", "", nil
	}
	backend := ""
	if want == "" {
		if backend = setBackend.Get(m.cfg, env.chain()); backend != "" {
			want = nodeOf(backend)
		} else {
			want = strings.TrimSpace(setNode.Get(m.cfg, env.chain()))
		}
	}
	if want == "" || want == NodeAuto || want == NodeServer {
		return "", "", nil
	}
	n, err := m.o.Nodes.Usable(want)
	if err == nil && backend == "" { // a backend somebody chose need not be gVisor
		err = hasGVisor(n.Name, n.Arch)
	}
	return n.ID, n.Name, err
}

// OwnBackend is the instance on the server's own machine that sandboxes of env
// run on: the one sandbox.backend names, else the one Kild picks.
func (m *Manager) OwnBackend(ctx context.Context, env Env) (string, error) {
	return m.backend(ctx, env)
}

// BackendOn is what a sandbox of env runs on there. node "": the server's own machine.
func (m *Manager) BackendOn(ctx context.Context, env Env, node string) (string, error) {
	if node != "" {
		return deploy.AgentID(node, nodeBackend), nil
	}
	return m.backend(ctx, env)
}

// NodeUse says why nothing can start on a node now. fresh: something new,
// rather than something saved there.
func (m *Manager) NodeUse(id string, fresh bool) error {
	if m.o.Nodes == nil {
		return nil
	}
	if err := m.o.Nodes.Reach(id); err != nil {
		return err
	}
	if fresh {
		_, err := m.o.Nodes.Usable(id)
		return err
	}
	return m.o.Nodes.MayWake(id)
}

// auto is the ready machine with the most free memory. The server's own wins a
// tie, and when its memory cannot be read.
func (m *Manager) auto(ctx context.Context, rec *record) (string, error) {
	local, err := m.backend(ctx, rec.env())
	if !m.o.Nodes.Exists() {
		return local, err
	}
	ready := slices.DeleteFunc(m.o.Nodes.Ready(), func(n nodes.Ready) bool { return hasGVisor(n.Name, n.Arch) != nil })
	if rec.Network == NetPrivate { // it has to reach the environment's services
		ready = slices.DeleteFunc(ready, func(n nodes.Ready) bool { return m.path(n.ID) != nil })
	}
	if len(ready) == 0 {
		return local, err
	}
	best := slices.MaxFunc(ready, func(a, b nodes.Ready) int {
		switch {
		case a.MemoryFree > b.MemoryFree:
			return 1
		case a.MemoryFree < b.MemoryFree:
			return -1
		}
		return strings.Compare(b.ID, a.ID) // the older node, always the same one
	})
	if err == nil {
		free, ok := uint64(0), false
		if m.o.FreeMemory != nil {
			free, ok = m.o.FreeMemory()
		}
		if !ok || free >= best.MemoryFree {
			return local, nil
		}
	}
	// A gateway may not know that node yet: then the server's machine does it, whose own policy attach asks for.
	// shortcut: only the best node is asked; go down the list when one the gateway does not know keeps others idle.
	if why, werr := m.needsServer(ctx, rec, best.ID); werr != nil || why != "" {
		if err != nil {
			err = errors.Join(err, werr)
		}
		return local, err
	}
	return deploy.AgentID(best.ID, nodeBackend), nil
}

// needsServer is why a sandbox can only run on the server's own machine and not on this node, "" when it can run there.
func (m *Manager) needsServer(ctx context.Context, rec *record, node string) (string, error) {
	if rec.Network == NetNone || m.o.Egress == nil {
		return "", nil
	}
	p, err := m.o.Egress(deploy.OnNode(ctx, node), rec.ProjectID, rec.EnvironmentID)
	if err != nil {
		return "", problem(409, "egress", "The project's egress policy cannot be applied", err.Error())
	}
	if p.GetPath() != nil && p.GetPath().GetWireguard() == nil { // a tunnel starts on any machine
		return "This project's traffic leaves through a proxy (e/ts), which runs on the server's own machine.", nil
	}
	return "", nil
}

// fitsNode refuses a backend on another node for a sandbox that needs the server's machine.
func (m *Manager) fitsNode(ctx context.Context, rec *record, backend string) error {
	node := nodeOf(backend)
	if node == "" {
		return nil
	}
	if rec.Network == NetPrivate {
		if err := m.path(node); err != nil {
			return err
		}
	}
	why, err := m.needsServer(ctx, rec, node)
	if err != nil || why == "" {
		return err
	}
	return problem(409, "needs_server", "This sandbox cannot run on another node",
		why+" Create it with node \"server\" or network none, or pick a WireGuard gateway (e/gateway) in Project → Egress.")
}

// path is nil when a node and the server share a network (D353).
func (m *Manager) path(node string) error {
	if m.o.Path == nil {
		return problem(409, "needs_server", "This node shares no network with the server",
			"What runs there cannot reach the environment's services, and the router cannot reach it. Create the sandbox with node \"server\".")
	}
	return m.o.Path(node)
}

// ImagesOn are the images of the sandboxes on a node, for the registry nodes pull from.
func (m *Manager) ImagesOn(ctx context.Context, node string) ([]string, error) {
	recs, _, err := m.onNodes(ctx, node)
	var out []string
	for _, r := range recs {
		if nodeOf(r.Backend) == node && r.State != StateLost {
			out = append(out, r.Image)
		}
	}
	return out, err
}

// onSnapshotNode checks that the node a snapshot is on takes a new sandbox, and is the one asked for.
func (m *Manager) onSnapshotNode(snap *snapRecord, want string) error {
	node := nodeOf(snap.Backend)
	if m.o.Nodes == nil || node == "" && (want == "" || want == NodeAuto || want == NodeServer) {
		return nil
	}
	name := "the server's own machine"
	if node != "" {
		n, err := m.o.Nodes.Usable(node)
		if err != nil {
			return err
		}
		if name = "node " + n.Name; want == "" || want == NodeAuto || want == n.ID || want == n.Name {
			return nil
		}
	}
	return problem(409, "snapshot_elsewhere", "The snapshot is on another machine",
		fmt.Sprintf("Snapshot %s is saved on %s, and its memory and files are only there. Leave node empty to start it on %s, or start from the image to use %s.", snap.Name, name, name, want))
}

// NodeGone reports that a node was removed from Kild, false while that is not known.
func (m *Manager) NodeGone(id string) bool {
	return id != "" && m.o.Nodes != nil && !m.o.Nodes.Has(id)
}

func (m *Manager) showSnapshot(s *SandboxSnapshot) {
	if s.Node = nodeOf(s.Backend); s.Node != "" && m.o.Nodes != nil {
		if s.Lost = !m.o.Nodes.Has(s.Node); !s.Lost || s.NodeName == "" { // a removed node keeps the name it was saved with
			s.NodeName = m.o.Nodes.Name(s.Node)
		}
	}
}

// wakeable refuses to start something saved on a node that is being emptied.
func (m *Manager) wakeable(backend string) error {
	if node := nodeOf(backend); node != "" && m.o.Nodes != nil {
		return m.o.Nodes.MayWake(node)
	}
	return nil
}

// away reports whether a backend's node is out of reach just now, so a failed
// answer says nothing about what runs there.
func (m *Manager) away(backend string) bool {
	node := nodeOf(backend)
	return node != "" && m.o.Nodes != nil && m.o.Nodes.Reach(node) != nil
}

// ---- what is on a node, for core/nodes ----

// Work lists every sandbox and snapshot that is on a node, by node id.
func (m *Manager) Work(ctx context.Context) (map[string][]nodes.Work, error) {
	recs, snaps, err := m.onNodes(ctx, "")
	if err != nil {
		return nil, err
	}
	owner, err := m.owners(ctx, len(recs))
	if err != nil {
		return nil, err
	}
	out := map[string][]nodes.Work{}
	for _, r := range recs {
		kind, inUse := m.usedBy(owner, r)
		node := nodeOf(r.Backend)
		out[node] = append(out[node], nodes.Work{Kind: kind, ID: r.ID, Name: r.Name, ProjectID: r.ProjectID, State: r.State, Running: r.uses(), InUse: inUse})
	}
	for _, s := range snaps {
		node := nodeOf(s.Backend)
		out[node] = append(out[node], nodes.Work{Kind: "snapshot", ID: s.ID, Name: s.Name, ProjectID: s.ProjectID, State: "saved"})
	}
	return out, nil
}

// Placed lists the sandboxes on other machines: backend id, sandbox id, environment id.
func (m *Manager) Placed(ctx context.Context) (map[string]map[string]string, error) {
	recs, _, err := m.onNodes(ctx, "")
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	for _, r := range recs {
		if r.State == StateLost {
			continue
		}
		if out[r.Backend] == nil {
			out[r.Backend] = map[string]string{}
		}
		out[r.Backend][r.ID] = r.EnvironmentID
	}
	return out, nil
}

// onNodes are the sandboxes and snapshots on a node ("": on any but the server's).
func (m *Manager) onNodes(ctx context.Context, node string) ([]*record, []*SandboxSnapshot, error) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		return nil, nil, err
	}
	snaps, err := all[SandboxSnapshot](ctx, m.st, KindSnapshot, nil)
	if err != nil {
		return nil, nil, err
	}
	other := func(backend string) bool { n := nodeOf(backend); return n == "" || node != "" && n != node }
	return slices.DeleteFunc(recs, func(r *record) bool { return other(r.Backend) }),
		slices.DeleteFunc(snaps, func(s *SandboxSnapshot) bool { return other(s.Backend) }), nil
}

// uses: it takes the machine's processor and memory (a paused one only takes disk).
func (r *record) uses() bool {
	switch r.State {
	case StateCreating, StateRunning, StatePausing, StateResuming:
		return true
	}
	return false
}

type ownerOf func(metadata map[string]string) (kind string, busy bool)

func (m *Manager) owners(ctx context.Context, n int) (ownerOf, error) {
	if n == 0 || m.o.Owners == nil {
		return func(map[string]string) (string, bool) { return "", false }, nil
	}
	return m.o.Owners(ctx)
}

// usedBy says what a sandbox belongs to, and whether someone or something is
// using it now: a session, a command, a hold, Run forever, its owner's work, or activity a moment ago.
func (m *Manager) usedBy(owner ownerOf, r *record) (kind string, inUse bool) {
	kind, inUse, _ = m.usedWithin(owner, r, link.SetDrainIdle.Get(m.cfg, config.Instance))
	return kind, inUse
}

// usedWithin is usedBy with its own length of a moment, and for how long nobody used it.
func (m *Manager) usedWithin(owner ownerOf, r *record, moment time.Duration) (kind string, inUse bool, quiet time.Duration) {
	kind = "sandbox"
	if k, busy := owner(r.Metadata); k != "" {
		kind, inUse = k, busy
	}
	if !r.uses() || inUse {
		return kind, inUse && r.uses(), 0
	}
	if r.State != StateRunning {
		return kind, true, 0 // half-way through something
	}
	now := m.o.Now()
	c := m.clockAt(r, now)
	quiet = time.Duration(c.BaseMs-c.BaseLeftMs) * time.Millisecond // the base refills with every use, so this is at most the time since
	m.mu.Lock()
	busy := m.attached[r.ID] > 0 || m.commands[r.ID] > 0
	m.mu.Unlock()
	return kind, busy || c.Held || r.RunForever || quiet < moment, quiet
}

// LongestIdle finds the sandbox on a node ("": the server's own machine) that nobody has used
// for longest, at least idle, and how to pause it if that is still so (D418). One
// whose timeout deletes it, or that somebody gave more time, is left alone. nil: there is none.
func (m *Manager) LongestIdle(ctx context.Context, node string, idle time.Duration) (name string, pause func(context.Context) error) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		m.log.Warn("sandbox: listing sandboxes", "err", err)
		return "", nil
	}
	recs = slices.DeleteFunc(recs, func(r *record) bool { return r.State != StateRunning || nodeOf(r.Backend) != node })
	free := func(owner ownerOf, r *record) (bool, time.Duration) {
		_, inUse, quiet := m.usedWithin(owner, r, idle)
		return r.State == StateRunning && !inUse && !r.DeleteOnTimeout && m.clockAt(r, m.o.Now()).ExtraLeftMs == 0 && m.checkpoints(ctx, r.Backend), quiet
	}
	owner, err := m.owners(ctx, len(recs))
	if err != nil {
		m.log.Warn("sandbox: asking whose the sandboxes are", "err", err)
		return "", nil
	}
	var best *record
	var longest time.Duration
	for _, r := range recs {
		if ok, quiet := free(owner, r); ok && quiet >= longest {
			best, longest = r, quiet
		}
	}
	if best == nil {
		return "", nil
	}
	return best.Name, func(ctx context.Context) error {
		unlock, ok := m.tryLock(best.ID)
		if !ok {
			return problem(409, "conflict", "It is in use", "Something else is done with this sandbox now.")
		}
		defer unlock()
		rec, err := m.load(ctx, m.st, best.ID)
		if err != nil {
			return err
		}
		if ok, _ := free(owner, rec); !ok {
			return problem(409, "conflict", "It is in use", "Somebody used this sandbox a moment ago.")
		}
		return m.pause(ctx, rec)
	}
}

// ClearNode pauses what runs on a node: what nobody uses, or with force
// everything. It says what it did, one line each.
func (m *Manager) ClearNode(ctx context.Context, node string, force bool) ([]string, error) {
	recs, _, err := m.onNodes(ctx, node)
	if err != nil {
		return nil, err
	}
	owner, err := m.owners(ctx, len(recs))
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	did := []string{}
	err = m.each(recs, func(r *record) error {
		line, err := m.clear(ctx, owner, r.ID, force)
		if line != "" {
			mu.Lock()
			did = append(did, line)
			mu.Unlock()
		}
		return err
	})
	return did, err
}

func (m *Manager) clear(ctx context.Context, owner ownerOf, id string, force bool) (string, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if errors.Is(err, store.ErrNotFound) || isGone(err) {
		return "", nil
	}
	if err != nil || rec.State != StateRunning {
		return "", err
	}
	if _, inUse := m.usedBy(owner, rec); inUse && !force {
		return "", nil
	}
	switch err := m.pause(ctx, rec); {
	case Ended(err):
		return rec.Name + " had already ended", nil
	case err != nil:
		return "", fmt.Errorf("pause %s: %w", rec.Name, err)
	}
	return "Paused " + rec.Name, nil
}

func isGone(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Status == 404
}

// DeleteNode deletes every sandbox and snapshot on a node.
func (m *Manager) DeleteNode(ctx context.Context, node string) error {
	recs, snaps, err := m.onNodes(ctx, node)
	if err != nil {
		return err
	}
	errRecs := m.each(recs, func(r *record) error {
		if err := m.Delete(ctx, r.ID); err != nil && !isGone(err) {
			return fmt.Errorf("sandbox %s: %w", r.Name, err)
		}
		return nil
	})
	for _, s := range snaps {
		if err := m.DeleteSnapshot(ctx, s.ID); err != nil && !isGone(err) {
			errRecs = errors.Join(errRecs, fmt.Errorf("snapshot %s: %w", s.Name, err))
		}
	}
	templates, err := all[template](ctx, m.st, KindTemplate, nil)
	errRecs = errors.Join(errRecs, err)
	for _, t := range templates {
		if nodeOf(t.Backend) == node {
			if _, err := m.DeleteTemplate(ctx, t.ID); err != nil && !isGone(err) {
				errRecs = errors.Join(errRecs, fmt.Errorf("the template of %s: %w", t.Image, err))
			}
		}
	}
	return errors.Join(errRecs, m.sweepNode(ctx, node))
}

// sweepNode deletes the sandboxes a node runs that Kild no longer knows, such as
// one taken off the list while its machine could not delete it.
func (m *Manager) sweepNode(ctx context.Context, node string) error {
	c, err := m.comps.Container(deploy.AgentID(node, nodeBackend))
	if err != nil {
		return err
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
	if connect.CodeOf(err) == connect.CodeNotFound || connect.CodeOf(err) == connect.CodeUnimplemented {
		return nil // this machine never got as far as running sandboxes
	}
	if err != nil {
		return fmt.Errorf("look for sandboxes left on the machine: %w", err)
	}
	for _, w := range res.Msg.Workloads {
		id := w.GetSpec().GetLabels()[LabelSandbox]
		if id == "" {
			continue
		}
		if _, err := m.load(ctx, m.st, id); !isGone(err) {
			continue // its own delete failed, and said why
		}
		if _, derr := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.GetHandle()})); derr != nil && connect.CodeOf(derr) != connect.CodeNotFound {
			err = errors.Join(err, fmt.Errorf("sandbox %s, which was no longer in Kild: %s", nodes.Clean(id, 64), cmsg(derr)))
		}
	}
	return err
}

// LoseNode marks every sandbox of a removed node as lost: it was not asked to
// stop them, so they may still run there. Nothing is deleted.
func (m *Manager) LoseNode(ctx context.Context, node string) error {
	recs, _, err := m.onNodes(ctx, node)
	if err != nil {
		return err
	}
	return m.each(recs, func(r *record) error {
		unlock := m.lock(r.ID)
		defer unlock()
		rec, err := m.load(ctx, m.st, r.ID)
		if isGone(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if rec.State == StateLost {
			return nil
		}
		rec.State, rec.PausedAt = StateLost, nil
		rec.Message = "Its node " + firstNonZero(rec.NodeName, node) + " was removed from Kild without stopping it, so it may still run on that machine. " +
			"To stop it, run there: sudo kild agent leave. Deleting it here only takes it off this list."
		return m.save(ctx, rec)
	})
}

// each runs f for every record, a few at a time, and joins the errors.
func (m *Manager) each(recs []*record, f func(*record) error) error {
	slots := make(chan struct{}, link.SetDrainParallel.Get(m.cfg, config.Instance))
	errs := make([]error, len(recs))
	var wg sync.WaitGroup
	for i, r := range recs {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			errs[i] = f(r)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
