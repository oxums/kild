package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Volumes on several machines (D356). A volume's lease row names the one
// machine whose copy may be written, with a number that only grows. The number
// goes to the driver with every attach, and a driver refuses one that is lower
// than what it has seen, so what matters is checked where the data is.
//
// Three rules keep data from being lost or written twice:
//   - a volume that held data once is never made again: if its machine says it is
//     not there, the start fails and says so;
//   - nothing starts with a volume on a machine before older copies of the
//     service there are stopped, whoever started them;
//   - who has a volume is only decided from an answer. No answer is no "no".

// pinned is the machine that has the volumes. node "" and why "": they are new,
// so any machine will do. node "" with a why: the service cannot run now.
func (e *Engine) pinned(ctx context.Context, d *domain.Deployment, snap *Snapshot, vols []Mount) (node, why string, err error) {
	if len(vols) == 0 {
		return "", "", nil
	}
	if at, _, ok := ParseAgentID(snap.Bindings[KindVolume]); !ok || at != "" {
		return placement.Server, fmt.Sprintf("Its volume driver (%s) only runs on the server's own machine", snap.Bindings[KindVolume]), nil
	}
	first := ""
	for _, m := range vols {
		l, ok := e.fleet.Book.Lease(volumeKey(d.EnvironmentID, m.VolumeID))
		if !ok {
			var hold string
			if l, hold, err = e.findVolume(ctx, d, snap, m); err != nil || hold != "" {
				return "", hold, err
			}
			if l.Node == "" {
				continue // new
			}
		}
		switch {
		case l.State == placement.LeaseHeld:
			return "", fmt.Sprintf("Volume %s is being moved to another machine. The service starts again when that is done.", m.Name), nil
		case node != "" && l.Node != node:
			return "", fmt.Sprintf("Volume %s is on %s and volume %s on %s, and one service cannot use both. Move one of them: kild volumes move %s --to %s",
				first, e.nodeTitle(node), m.Name, e.nodeTitle(l.Node), cmdArg(m.Name), cmdArg(e.nodeTitle(node))), nil
		}
		node, first = l.Node, m.Name
		why = fmt.Sprintf("Volume %s is on %s", m.Name, e.nodeTitle(node))
	}
	return node, why, nil
}

// nodeTitle is a machine's name in a sentence.
func (e *Engine) nodeTitle(node string) string {
	for _, n := range e.fleet.List() {
		if n.ID == node {
			return firstOf(n.Name, n.ID)
		}
	}
	if h := e.fleet.Health([]string{node})[node]; h.Name != "" {
		return h.Name
	}
	return node
}

// CmdArg is cmdArg for the messages of core/api.
func CmdArg(s string) string { return cmdArg(s) }

// cmdArg is a name as a shell takes it, for the commands in messages.
func cmdArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t'\"$`\\&|;<>()*?#!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// findVolume looks for a volume without a lease row: one made while the server
// was the only machine, or one whose row is lost because the server's database
// was restored from an older backup. A zero lease: no machine has it, it is new.
func (e *Engine) findVolume(ctx context.Context, d *domain.Deployment, snap *Snapshot, m Mount) (store.VolumeLease, string, error) {
	_, driver, _ := ParseAgentID(snap.Bindings[KindVolume])
	key := volumeKey(d.EnvironmentID, m.VolumeID)
	if l := e.fleet.Book.Row(key); l.State == placement.LeaseGone { // what machines still have of it is no volume any more (dropOldCopies)
		var on []string
		for _, k := range placement.ReadLease(l).Kept {
			on = append(on, e.nodeTitle(k.Node))
		}
		return store.VolumeLease{}, fmt.Sprintf("Volume %s was deleted, and a copy of it is still to be deleted on %s. The service starts with a new, empty one after that. If that machine is off for good, remove it: kild nodes remove <node>", m.Name, firstOf(strings.Join(on, ", "), "another machine")), nil
	}
	var found []store.VolumeLease
	silent, closed, fence := "", "", uint64(0) // fence: the highest number any machine has seen; above 0, a lease existed once
	for _, n := range e.fleet.List() {
		if n.ID != placement.Server {
			if err := e.fleet.Instance(ctx, n.ID, KindVolume, driver); errors.Is(err, ErrNoComponent) {
				continue
			} else if err != nil {
				silent = n.Name
				continue
			}
		}
		v, err := e.driverOn(ctx, n.ID, driver, key)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
		case err != nil && n.ID == placement.Server:
			return store.VolumeLease{}, "", fmt.Errorf("ask the volume driver for volume %q: %w", m.Name, err)
		case err != nil:
			silent = n.Name
		case v.GetClosed():
			closed, fence = firstOf(closed, n.Name), max(fence, v.GetFence())
		default:
			fence = max(fence, v.GetFence())
			found = append(found, store.VolumeLease{Volume: key, EnvironmentID: d.EnvironmentID, ResourceID: m.VolumeID, Node: n.ID, State: placement.LeaseReady})
		}
	}
	if len(found) > 1 {
		caps, err := e.volumeCaps(ctx, driver, found[0].Node)
		if err != nil {
			return store.VolumeLease{}, "", fmt.Errorf("ask the volume driver %s what it can do: %w", driver, err)
		}
		if caps.GetShared() { // every machine reports the same one
			for _, l := range found[1:] {
				if err := e.stopHolders(ctx, nodeID(l.Node), key, ""); err != nil {
					return store.VolumeLease{}, "", fmt.Errorf("an older copy of the service on %s still uses volume %q: %w", e.nodeTitle(l.Node), m.Name, err)
				}
			}
			found = found[:1]
		}
	}
	used := false
	if len(found) == 0 && silent != "" || len(found) == 1 && found[0].Node != placement.Server { // the two cases it decides about
		var err error
		if used, err = e.usedBefore(ctx, d, m); err != nil {
			return store.VolumeLease{}, "", err
		}
	}
	switch {
	case silent != "" && len(found) > 0 && (fence > 0 || found[0].Node != placement.Server):
		return store.VolumeLease{}, fmt.Sprintf("Kild forgot which machine writes volume %s (its database may be from an older backup). %s has it, but %s does not answer and may have newer data. "+
			"Bring that machine back or remove it, or go on with that copy: kild volumes move %s --to %s --use-copy", m.Name, e.nodeTitle(found[0].Node), silent, cmdArg(m.Name), cmdArg(e.nodeTitle(found[0].Node))), nil
	case len(found) == 0 && closed != "":
		text := fmt.Sprintf("The only copy of volume %s is an old, closed one on %s, left there when the volume moved away, and no machine that answers has the current one. ", m.Name, closed)
		if silent != "" {
			text += silent + " does not answer, so it may be there. "
		}
		return store.VolumeLease{}, text + "Bring its machine back, or go on with the old copy: kild volumes move " + cmdArg(m.Name) + " --to " + cmdArg(closed) + " --use-copy", nil
	case len(found) > 1:
		return store.VolumeLease{}, fmt.Sprintf("Volume %s is on %s and on %s, and Kild does not know which copy is the right one. Choose it: kild volumes move %s --to <node> --use-copy",
			m.Name, e.nodeTitle(found[0].Node), e.nodeTitle(found[1].Node), cmdArg(m.Name)), nil
	case len(found) == 1 && found[0].Node != placement.Server && !used: // a node may say anything
		return store.VolumeLease{}, fmt.Sprintf("%[1]s says that it has volume %[2]s, but no deployment Kild knows of ever used the volume, so its word alone is not enough. If Kild's database is from an older backup and that is the right data, "+
			"say so: kild volumes move %[3]s --to %[4]s --use-copy. Otherwise start over: kild volumes move %[3]s --to <another node> --empty", e.nodeTitle(found[0].Node), m.Name, cmdArg(m.Name), cmdArg(e.nodeTitle(found[0].Node))), nil
	case len(found) == 1:
		found[0].Generation = fence + 1
		l, err := e.fleet.Book.Take(ctx, store.VolumeLease{}, found[0], placement.LeaseDetail{Driver: driver})
		return l, "", err
	case silent != "" && used:
		return store.VolumeLease{}, fmt.Sprintf("Volume %s was used before and is on no machine that answers. %s does not answer, so it may be there. The service waits: with a new, empty volume it would look like its data is gone.", m.Name, silent), nil
	}
	return store.VolumeLease{}, "", nil
}

// usedBefore reports whether something ran with the volume before: an earlier
// deployment, of whichever service, or this one, if it is not on its way for
// the first time (it slept, or its copy is gone).
func (e *Engine) usedBefore(ctx context.Context, d *domain.Deployment, m Mount) (bool, error) {
	for page := (store.Page{Limit: 100}); ; {
		old, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID}, page)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(old.Items, func(o *domain.Deployment) bool {
			return (o.ID != d.ID || pendingRank[d.State] == 0) && slices.ContainsFunc(ReadSnapshot(o).Volumes, func(x Mount) bool { return x.VolumeID == m.VolumeID })
		}) {
			return true, nil
		}
		if page.After = old.Next; page.After == "" {
			return false, nil
		}
	}
}

// driverOn asks one machine's driver about a volume, wherever the lease is.
func (e *Engine) driverOn(ctx context.Context, node, driver, key string) (*volumev1.Volume, error) {
	v, err := e.rawVolumes(node, driver)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	res, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: key}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Volume, nil
}

// rawVolumes is one machine's own volume driver. The server's comes unwrapped too.
func (e *Engine) rawVolumes(node, driver string) (volumeClient, error) {
	v, err := e.comps.Volume(AgentID(nodeID(node), driver))
	if f, ok := v.(*fleetVolumes); ok {
		return f.VolumeServiceClient, nil
	}
	return v, err
}

// takeNew gives volumes no machine has yet to the one the service starts on.
func (e *Engine) takeNew(ctx context.Context, d *domain.Deployment, snap *Snapshot, vols []Mount, node string) error {
	_, driver, ok := ParseAgentID(snap.Bindings[KindVolume])
	if !ok {
		return nil // a driver only the server has
	}
	for _, m := range vols {
		key := volumeKey(d.EnvironmentID, m.VolumeID)
		if _, ok := e.fleet.Book.Lease(key); ok {
			continue
		}
		if _, err := e.fleet.Book.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: key, EnvironmentID: d.EnvironmentID, ResourceID: m.VolumeID, Node: node, State: placement.LeaseNew},
			placement.LeaseDetail{Driver: driver}); err != nil {
			return fmt.Errorf("give volume %q to %s: %w", m.Name, e.nodeTitle(node), err)
		}
	}
	return nil
}

// mayWrite is the lease a workload attaches a volume with; zero while there are
// no other machines. It refuses a workload on any machine but the volume's.
func (e *Engine) mayWrite(ctx context.Context, d *domain.Deployment, snap *Snapshot, wid string, m Mount, key string) (store.VolumeLease, error) {
	if e.fleet == nil {
		return store.VolumeLease{}, nil
	}
	node, err := e.nodeFor(wid)
	if err != nil {
		return store.VolumeLease{}, err
	}
	l, ok := e.fleet.Book.Lease(key)
	if at, _, agent := ParseAgentID(snap.Bindings[KindVolume]); !ok && node == "" && agent && at == "" && e.fleet.Several() {
		// Made before there were other machines, or the server's database is older than the move that took it away: then an empty one here would look like its data is gone.
		var hold string
		if l, hold, err = e.findVolume(ctx, d, snap, m); err != nil {
			return l, err
		} else if hold != "" {
			return l, connect.NewError(connect.CodeUnavailable, errors.New(hold))
		}
		if l.Node == "" {
			if err := e.takeNew(ctx, d, snap, []Mount{m}, placement.Server); err != nil {
				return l, err
			}
		}
		l, ok = e.fleet.Book.Lease(key)
	}
	switch {
	case !ok && node == "":
		return l, nil // a driver only the server has, or no other machine
	case ok && nodeID(l.Node) != node: // it moved after this replica was placed: the next try places it again
		return l, connect.NewError(connect.CodeUnavailable, fmt.Errorf("volume %q is on %s now, not on %s, where this replica was placed", m.Name, e.nodeTitle(l.Node), e.nodeTitle(nodeName(node))))
	case !ok:
		return l, fmt.Errorf("volume %q is not on %s, where this replica was placed", m.Name, e.nodeTitle(nodeName(node)))
	case l.State == placement.LeaseHeld && moving(ctx) != placement.ReadLease(l).Move:
		return l, connect.NewError(connect.CodeUnavailable, fmt.Errorf("volume %q is being moved", m.Name))
	}
	if node != "" {
		if err := e.stopHolders(ctx, node, key, wid); err != nil {
			return l, fmt.Errorf("an older copy of the service on %s still uses volume %q: %w", e.nodeTitle(node), m.Name, err)
		}
	}
	if l.State == placement.LeaseReady || l.State == placement.LeaseHeld && !placement.ReadLease(l).Empty {
		v, err := e.driverOn(ctx, l.Node, placement.ReadLease(l).Driver, key)
		if connect.CodeOf(err) == connect.CodeNotFound {
			return l, fmt.Errorf("volume %q is gone from %s: its driver has nothing under %s. It is not made again, because the service would start without its data. "+
				"If the machine's disk was replaced, restore a backup or start over on purpose: kild volumes move %s --to <node> --from-backup, or --empty", m.Name, e.nodeTitle(l.Node), key, cmdArg(m.Name))
		}
		if err != nil {
			return l, err
		}
		if v.GetFence() > l.Generation { // the server's database is older than what happened to the volume
			if v.GetClosed() {
				if l.State == placement.LeaseReady {
					if err := e.fleet.Book.Drop(ctx, key); err != nil {
						return l, err
					}
				}
				return l, fmt.Errorf("volume %q left %s after the backup that Kild's database was restored from, so the copy there is old. Deploy the service again: Kild then looks for the volume on every machine", m.Name, e.nodeTitle(l.Node))
			}
			next := l
			next.Generation = v.GetFence() + 1
			return e.fleet.Book.Take(ctx, l, next, placement.ReadLease(l))
		}
	}
	return l, nil
}

// written notes that a new volume exists now, so nobody ever makes it again.
func (e *Engine) written(ctx context.Context, l store.VolumeLease) (store.VolumeLease, error) {
	for l.State == placement.LeaseNew || l.State == placement.LeaseEmpty {
		next := l
		next.State = placement.LeaseReady
		got, err := e.fleet.Book.Take(ctx, l, next, placement.ReadLease(l))
		if !errors.Is(err, placement.ErrMoved) {
			return got, err
		}
		// Often only something was noted meanwhile, such as an old copy on another machine that is closed now.
		now, ok := e.fleet.Book.Lease(l.Volume)
		if !ok || now.Node != l.Node || now.State == placement.LeaseHeld {
			return l, connect.NewError(connect.CodeUnavailable, err) // the next try places it again
		}
		l = now
	}
	return l, nil
}

// stopHolders stops what still runs with a volume on a node and has no place
// there any more: its row went while the machine was away.
func (e *Engine) stopHolders(ctx context.Context, node, key, wid string) error {
	return e.stopStale(ctx, node, func(w *containerv1.Workload) bool {
		return w.WorkloadId != wid && slices.ContainsFunc(w.GetSpec().GetMounts(), func(m *containerv1.Mount) bool { return m.VolumeId == key })
	})
}

// stopStale stops the copies on a machine that no row puts there: only those
// also matches; nil: all of them.
func (e *Engine) stopStale(ctx context.Context, node string, also func(*containerv1.Workload) bool) error {
	return e.stopOn(ctx, node, map[string]string{LabelManaged: "1"}, func(w *containerv1.Workload) bool {
		return e.fleet.Node(w.WorkloadId) != node && (also == nil || also(w))
	})
}

// stopOn stops and deletes what match says of everything with these labels on
// one machine, and returns once it is gone. It asks the machine itself, so it
// finds copies no list has any more.
func (e *Engine) stopOn(ctx context.Context, node string, labels map[string]string, match func(*containerv1.Workload) bool) error {
	node = nodeID(node)
	instances, err := e.comps.Instances(ctx, KindContainer)
	if err != nil {
		return err
	}
	stale := func(ws []*containerv1.Workload) []*containerv1.Workload {
		return slices.DeleteFunc(slices.Clone(ws), func(w *containerv1.Workload) bool { return !match(w) })
	}
	for _, ci := range instances {
		at, name, ok := ParseAgentID(ci.ID)
		if !ok || at != "" {
			continue
		}
		if node != "" {
			if err := e.fleet.Instance(ctx, node, KindContainer, name); errors.Is(err, ErrNoComponent) {
				continue
			} else if err != nil {
				return fmt.Errorf("%s did not say what runs there: %w", e.nodeTitle(node), err)
			}
		}
		c, err := e.comps.Container(AgentID(node, name))
		if err != nil {
			return err
		}
		if f, ok := c.(*fleetContainers); ok {
			c = f.ContainerServiceClient // the server's own, with the copies its list leaves out
		}
		list := func() ([]*containerv1.Workload, error) {
			cctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
			defer cancel()
			res, err := c.List(cctx, connect.NewRequest(&containerv1.ListRequest{Labels: labels}))
			if err != nil {
				return nil, err
			}
			return stale(res.Msg.Workloads), nil
		}
		old, err := list()
		if err != nil {
			return err
		}
		if len(old) == 0 {
			continue
		}
		// Rows are read again first: another server may have placed these a moment ago.
		if err := e.fleet.Book.Load(ctx); err != nil {
			return err
		}
		old = stale(old)
		grace := setStopGrace.Get(e.cfg, config.Instance)
		deadline := time.Now().Add(grace)
		for _, w := range old {
			e.log.Info("stopping a copy that has no place here", "node", nodeName(node), "workload", w.WorkloadId)
			if !stopped(w) {
				if _, err := c.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: uint32(grace.Milliseconds())})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
					return err
				}
			}
		}
		for deadline = deadline.Add(setPoll.Get(e.cfg, config.Instance) * 4); len(old) > 0; {
			for _, w := range old {
				if stopped(w) {
					if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
						return err
					}
				}
			}
			if old, err = list(); err != nil {
				return err
			}
			if len(old) > 0 && time.Now().After(deadline) {
				return fmt.Errorf("%s did not stop within its grace period", old[0].WorkloadId)
			}
			if len(old) > 0 && !sleep(ctx, setPoll.Get(e.cfg, config.Instance)) {
				return ctx.Err()
			}
		}
	}
	return nil
}
