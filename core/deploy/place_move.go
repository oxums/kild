package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	volumev1 "github.com/oxums/kild/gen/kild/volume/v1"
)

// Moving a volume to another machine, with the service that uses it (D356).
//
//	copying    its files are copied while the service runs; the copy is closed
//	stopping   the leases are held, the router stops sending, the service stops,
//	           and the source is closed with a higher number: from here on
//	           nobody can write it, whatever starts by mistake
//	finishing  what changed since the first copy; both sides compare their sums
//	switching  the leases go to the target
//	starting   the service starts there, still without traffic
//	opening    the leases are ready and the router sends requests
//	done
//
// Until "opening" the source is the truth, so every failure undoes the move:
// the lease goes back with a higher number and the supervisor starts the service
// where it was. From "opening" on the target may have taken writes, and the move
// only goes forward. Every step looks at what is there before it does something,
// so a server that stops in the middle takes up the same step again.

// KindMove is the record kind of a move.
const KindMove = "volume.move"

const moveLive = "volume.move.live" // the scope of the ones on their way

// States of a move.
const (
	MoveCopying   = "copying"
	MoveStopping  = "stopping"
	MoveFinishing = "finishing"
	MoveSwitching = "switching"
	MoveStarting  = "starting"
	MoveOpening   = "opening"
	MoveUndoing   = "undoing"
	MoveDone      = "done"
	MoveFailed    = "failed" // undone: everything is where it was
)

// What a move takes for the data on the target.
const (
	DataCopy  = "copy"  // what is on the source now
	DataThere = "there" // a copy the target has already: an earlier move left it, or its machine came back
	DataEmpty = "empty" // nothing
)

var (
	setMoveTries = config.NewInt("placement.move.tries", 5, config.GroupOf("Placement"), config.Range(1, 100), config.IsAdvanced(),
		config.Desc("Tries per step of a move", "How often one step of moving a volume is tried before the move is undone and the service runs where it was."))
	setMoveProgress = config.NewDuration("placement.move.progress", time.Second, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(200, 60_000), config.IsAdvanced(),
		config.Desc("Progress of a move", "How often the progress of a volume being copied is written down and shown."))
	setRestoreWindow = config.NewDuration("placement.move.restore_window", time.Hour, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced(),
		config.Desc("Chosen node of a restore", "How long the node picked under Move to another node, From a backup counts for the next restore of that volume. Later restores go where the volume is."))
	setMoveStall = config.NewDuration("placement.move.stall_timeout", 15*time.Minute, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Give up on a silent copy after", "How long a volume being copied may send nothing before that try ends, as when a disk hangs. Raise it if a volume has so many files that looking through them takes longer."))
	setMoveSpeed = config.NewInt("placement.move.expected_speed", 50<<20, config.GroupOf("Placement"), config.UnitOf("bytes"), config.Range(1<<10, 1<<40), config.IsAdvanced(),
		config.Desc("Expected copy speed", "Bytes per second the estimate before a move is made with. The move itself is as fast as the network and the disks are."))
)

// MoveVolume is one volume that moves.
type MoveVolume struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Key   string `json:"-"`
	Bytes uint64 `json:"bytes" doc:"Used on the source when the move was planned."`
	Files uint64 `json:"files" doc:"0 until it is copied."`
	Sent  uint64 `json:"sent" doc:"Bytes sent so far."`
	Since int64  `json:"since,omitempty" doc:"When the first copy started, by the source's clock (ms)."`
	Wrote bool   `json:"wrote,omitempty" doc:"The target had no copy worth keeping, so what it has now is this move's."`
}

// Move is one volume, and the service with it, on its way to another machine.
type Move struct {
	ID            string       `json:"id"`
	ProjectID     string       `json:"projectId"`
	EnvironmentID string       `json:"environmentId"`
	VolumeID      string       `json:"volumeId" doc:"The volume it was asked for."`
	Volumes       []MoveVolume `json:"volumes" nullable:"false" doc:"All volumes of the service: they move together."`
	ServiceID     string       `json:"serviceId,omitempty"`
	Service       string       `json:"service,omitempty"`
	DeploymentID  string       `json:"deploymentId,omitempty" doc:"What was stopped on the source and starts on the target."`
	From          string       `json:"from"`
	FromName      string       `json:"fromName"`
	To            string       `json:"to"`
	ToName        string       `json:"toName"`
	Data          string       `json:"data" enum:"copy,there,empty"`
	State         string       `json:"state" enum:"copying,stopping,finishing,switching,starting,opening,undoing,done,failed"`
	Message       string       `json:"message" doc:"What happens now, or how it ended."`
	Error         string       `json:"error,omitempty" doc:"Why it was undone, or what the last try said."`
	Tries         int          `json:"tries"`
	Cancelled     bool         `json:"cancelled,omitempty"`
	Full          bool         `json:"full,omitempty" doc:"The sums differed once, so everything was compared again."`
	Shared        bool         `json:"shared,omitempty" doc:"Every machine reaches the volume's storage, or may, so nothing is copied and no old copy is left."`
	Off           bool         `json:"off,omitempty" doc:"A person made sure that the source is switched off."`
	Closed        bool         `json:"closed,omitempty" doc:"The source takes no more writes."`
	By            string       `json:"by,omitempty"`
	Rev           int          `json:"rev,omitempty" doc:"Counts every change, so two servers never write over each other's."`
	StartedAt     time.Time    `json:"startedAt"`
	StoppedAt     *time.Time   `json:"stoppedAt,omitempty" doc:"When the service stopped: the downtime starts here."`
	ServingAt     *time.Time   `json:"servingAt,omitempty" doc:"When it ran on the target: the downtime ends here."`
	FinishedAt    *time.Time   `json:"finishedAt,omitempty"`
}

// Live reports a move that is not over.
func (m *Move) Live() bool { return m.State != MoveDone && m.State != MoveFailed }

func (m *Move) keys() []string {
	var out []string
	for _, v := range m.Volumes {
		out = append(out, volumeKey(m.EnvironmentID, v.ID))
	}
	return out
}

// errMoveWaits: something else has to end first. It costs no try.
var errMoveWaits = errors.New("waits")

// errMoveTaken: this server was away longer than its job's lease, and another one goes on with the move.
var errMoveTaken = errors.New("another server goes on with this move")

// errMoveOver: trying again changes nothing.
var errMoveOver = errors.New("the move cannot go on")

func moveOver(format string, args ...any) error {
	return moveOverErr{fmt.Errorf(format, args...)}
}

type moveOverErr struct{ error }

func (moveOverErr) Is(err error) bool { return err == errMoveOver }

// ---- asking for a move ----

// MoveTarget is a machine a volume could go to.
type MoveTarget struct {
	Node string          `json:"node"`
	Name string          `json:"name"`
	Fits bool            `json:"fits"`
	Why  string          `json:"why,omitempty" doc:"Why it cannot take it."`
	Kept *placement.Kept `json:"kept,omitempty" doc:"A copy an earlier move left there."`
}

// MovePlan is what a move would do, before anything is done.
type MovePlan struct {
	VolumeID    string       `json:"volumeId"`
	Volumes     []MoveVolume `json:"volumes" nullable:"false" doc:"Everything that moves together: a service's volumes are always on one machine."`
	ServiceID   string       `json:"serviceId,omitempty"`
	Service     string       `json:"service,omitempty"`
	Running     bool         `json:"running" doc:"The service runs, so it has a downtime."`
	From        string       `json:"from"`
	FromName    string       `json:"fromName"`
	Lost        bool         `json:"lost" doc:"The machine it is on does not answer: its data cannot be copied."`
	Since       *time.Time   `json:"since,omitempty" doc:"Since when it does not answer."`
	Targets     []MoveTarget `json:"targets" nullable:"false"`
	Bytes       uint64       `json:"bytes"`
	CopySeconds int          `json:"copySeconds" doc:"About how long the copy takes while the service runs."`
	DownSeconds int          `json:"downSeconds" doc:"About how long the service is stopped."`
	KeepSeconds int64        `json:"keepSeconds" doc:"How long the old copy is kept."`
	CannotCopy  string       `json:"cannotCopy,omitempty" doc:"Why its data cannot be copied to another machine at all; a backup can still be restored there."`
	Shared      bool         `json:"shared,omitempty" doc:"Every machine reaches the volume's storage, so nothing is copied. A machine that does not answer may still write to it."`
	Move        *Move        `json:"move,omitempty" doc:"The move on its way."`

	d      *domain.Deployment
	snap   *Snapshot
	leases []store.VolumeLease
	driver string // the volume driver's name on every machine
	req    placement.Request
	nodes  []placement.Node // of Targets, in their order
	// unknown: no lease names one of the volumes, and nobody can tell which copy is the current one.
	unknown bool
}

// mounter is the deployment that uses a volume: the one that serves (or
// sleeps), and the one on its way, if any.
func (e *Engine) mounter(ctx context.Context, envID, volID string) (serving, coming *domain.Deployment, err error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, Unfinished: true}, store.Page{Limit: 500})
	if err != nil {
		return nil, nil, err
	}
	for _, d := range list.Items {
		snap := ReadSnapshot(d)
		if !slices.ContainsFunc(snap.Volumes, func(m Mount) bool { return m.VolumeID == volID }) {
			continue
		}
		switch {
		case pendingRank[d.State] > 0 || d.State == domain.DeployDraining:
			coming = d
		case serving == nil || d.State == domain.DeployActive:
			serving = d
		}
	}
	return serving, coming, nil
}

// PlanMove looks at a volume and at every machine it could go to.
func (e *Engine) PlanMove(ctx context.Context, envID, volID string) (*MovePlan, error) {
	if !e.fleet.Several() {
		return nil, fmt.Errorf("%w: there is no other machine to move it to. Add one on Settings, Nodes", store.ErrInvalid)
	}
	if !e.fleet.Book.Loaded() {
		return nil, errNotLoaded
	}
	p := &MovePlan{VolumeID: volID, Volumes: []MoveVolume{}, Targets: []MoveTarget{}, KeepSeconds: int64(placement.SetKeepOld.Get(e.cfg, config.Instance).Seconds())}
	d, coming, err := e.mounter(ctx, envID, volID)
	if err != nil {
		return nil, err
	}
	if p.d = d; d == nil {
		p.d = coming // its first deployment waits, for example for a lost machine
	}
	key := volumeKey(envID, volID)
	mounts := []Mount{{VolumeID: volID, Name: volID}}
	p.driver = "dir"
	if p.d != nil {
		snap := ReadSnapshot(p.d)
		if _, name, ok := ParseAgentID(snap.Bindings[KindVolume]); ok {
			p.driver = name
		}
		p.snap, mounts = &snap, snap.Volumes
		p.ServiceID, p.Service, p.Running = p.d.ResourceID, resName(&snap), p.d.State == domain.DeployActive
	}
	if rev, err := e.st.GetRevision(ctx, envID, 0); err == nil && rev.Document != nil {
		if p.snap != nil && p.snap.Resource.InHA() { // D360
			of := p.snap.Resource.HA.Of
			return nil, fmt.Errorf("%w: %s is a part of a database's high-availability group, which decides about its machine. Move the group instead: drain the machine (kild nodes drain), then kild db ha %s --convert. If the primary is there, switch over first (--switchover)",
				store.ErrConflict, p.Service, firstOf(domain.EffectiveHostnames(rev.Document)[of], of))
		}
		if r := rev.Document.Resources[volID]; r != nil && r.Name != "" && len(mounts) == 1 {
			mounts[0].Name = r.Name
		}
	}
	for _, m := range mounts {
		if m.GroupID != "" {
			return nil, fmt.Errorf("%w: volume %s shares a size group, and a group's volumes stay on the server's own machine. Take it out of the group first (Volume, Settings)", store.ErrInvalid, m.Name)
		}
		k := volumeKey(envID, m.VolumeID)
		l, ok := e.fleet.Book.Lease(k)
		hold := ""
		if !ok && p.d != nil {
			if l, hold, err = e.findVolume(ctx, p.d, p.snap, m); err != nil {
				return nil, err
			} else if e.fleet.Book.Row(k).State == placement.LeaseGone {
				return nil, fmt.Errorf("%w: %s", store.ErrConflict, lowerFirst(hold))
			} else if hold != "" && k == key {
				p.Lost = true
			}
		}
		if l.Node == "" && k == key && !p.Lost {
			return nil, fmt.Errorf("%w: volume %s has no data yet, so there is nothing to move: it is made on the machine its service starts on. Choose that in the service's Settings, Resources, under Where it runs", store.ErrInvalid, m.Name)
		}
		if l.Node == "" {
			if hold == "" {
				continue // new: it is made where the service starts
			}
			p.unknown = true
		} else {
			p.leases = append(p.leases, l)
			if k == key {
				p.From = l.Node
				p.driver = firstOf(placement.ReadLease(l).Driver, p.driver)
			}
		}
		p.Volumes = append(p.Volumes, MoveVolume{ID: m.VolumeID, Name: m.Name, Key: k})
	}
	if p.From != "" { // a volume of the service on another machine stays there: this is how they get together again
		away := slices.DeleteFunc(slices.Clone(p.leases), func(l store.VolumeLease) bool { return l.Node == p.From })
		p.leases = slices.DeleteFunc(p.leases, func(l store.VolumeLease) bool { return l.Node != p.From })
		p.Volumes = slices.DeleteFunc(p.Volumes, func(v MoveVolume) bool {
			return slices.ContainsFunc(away, func(l store.VolumeLease) bool { return l.Volume == v.Key })
		})
	}
	if p.Move, err = LiveMove(ctx, e.st, envID, volID); err != nil {
		return nil, err
	}
	health := e.fleet.Health([]string{p.From})[p.From]
	p.FromName = e.nodeTitle(p.From)
	if health.Gone || health.Removed {
		p.Lost = true
		if !health.Since.IsZero() {
			p.Since = &health.Since
		}
	}
	ask := []string{p.From}
	if p.Lost {
		ask = ask[:0]
		for _, n := range e.fleet.List() {
			ask = append(ask, n.ID)
		}
	}
	caps, err := e.volumeCaps(ctx, p.driver, ask...)
	if err != nil {
		return nil, fmt.Errorf("ask the volume driver %s what it can do: %w", p.driver, err)
	}
	p.Shared = caps.GetShared()
	if !caps.GetTransfer() && !p.Shared {
		p.CannotCopy = fmt.Sprintf("The volume driver %s cannot send a volume to another machine. Take a backup and restore it there instead", p.driver)
	}
	if !p.Lost {
		for _, l := range p.leases {
			v, err := e.rawVolumes(l.Node, placement.ReadLease(l).Driver)
			if err != nil {
				continue
			}
			uctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
			u, err := v.Usage(uctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: l.Volume}))
			cancel()
			if j := slices.IndexFunc(p.Volumes, func(x MoveVolume) bool { return x.Key == l.Volume }); err == nil && j >= 0 {
				p.Volumes[j].Bytes = u.Msg.UsedBytes
				p.Bytes += u.Msg.UsedBytes
			}
		}
	}
	if !p.Shared {
		p.CopySeconds = int(p.Bytes / uint64(setMoveSpeed.Get(e.cfg, config.Instance))) //nolint:gosec // seconds
	}
	if p.Running {
		p.DownSeconds = e.downFor(ctx, p.d, p.snap)
	}
	return p, e.targets(ctx, p, mounts)
}

// downFor is about how long a service is stopped by a move: what stopping it
// took at most, and what its last start took.
func (e *Engine) downFor(ctx context.Context, d *domain.Deployment, snap *Snapshot) int {
	down := setSettle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)) + e.stopGrace(d, snap)
	ts, _ := e.st.ListDeploymentTransitions(ctx, d.ID) // without them the estimate is only shorter
	for i, t := range ts {
		if t.To == domain.DeployActive && i > 0 {
			down += min(t.At.Sub(ts[i-1].At), e.healthTimeout(snap))
			break
		}
	}
	return int(down.Seconds()) + 1
}

// targets asks core/placement about each machine alone.
func (e *Engine) targets(ctx context.Context, p *MovePlan, mounts []Mount) error {
	var req placement.Request
	var nodes []placement.Node
	if p.d != nil {
		r, ns, err := e.compare(ctx, p.d, p.snap, mounts, "")
		if err != nil {
			return err
		}
		r.Replicas, r.Regions, r.Nodes, r.Yield = 1, nil, nil, placement.ThisOnes // from then on it runs where its volume is, whatever its settings name
		req, nodes = r.Request, ns
	} else {
		req, nodes = placement.Request{Replicas: 1}, e.fleet.List()
		for i := range nodes {
			if n := &nodes[i]; n.ID != placement.Server && n.Out == "" {
				if err := e.fleet.Instance(ctx, n.ID, KindVolume, p.driver); err != nil {
					n.Lacks = sentence(why(err))
				}
			}
		}
	}
	p.req, p.nodes = req, nodes
	off := ""
	if p.Running {
		if off = e.startsWithout(p.snap); off != "" {
			off += ". Without it, pause the service first: its volume can move then"
		}
	}
	kept := map[string]placement.Kept{}
	for _, l := range p.leases {
		if l.ResourceID == p.VolumeID {
			for _, k := range placement.ReadLease(l).Kept {
				kept[k.Node] = k
			}
		}
	}
	for _, n := range nodes {
		t := MoveTarget{Node: n.ID, Name: firstOf(n.Name, n.ID)}
		if k, ok := kept[n.ID]; ok && !k.Open {
			t.Kept = &k
		}
		c := placement.Decide(req, []placement.Node{n})
		switch {
		case n.ID == p.From:
			t.Why = "It is there now"
		case off != "":
			t.Why = off
		case !p.Shared && t.Kept == nil && n.DiskFree > 0 && p.Bytes > n.DiskFree:
			t.Why = fmt.Sprintf("It has %s of disk free, and the volume uses %s", humanize.IBytes(n.DiskFree), humanize.IBytes(p.Bytes))
		case len(c) == 1 && c[0].Node != "":
			t.Fits = true
		case len(c) == 1 && len(c[0].Why.Looked) == 1:
			t.Why = c[0].Why.Looked[0].Reason
		}
		p.Targets = append(p.Targets, t)
	}
	return nil
}

// Best is the target core/placement picks among those that fit and that ok allows; -1: none.
func (p *MovePlan) Best(ok func(MoveTarget) bool) int {
	var nodes []placement.Node
	for i, t := range p.Targets {
		if t.Fits && ok(t) {
			nodes = append(nodes, p.nodes[i])
		}
	}
	c := placement.Decide(p.req, nodes)
	if len(c) == 0 || c[0].Node == "" {
		return -1
	}
	return slices.IndexFunc(p.Targets, func(t MoveTarget) bool { return t.Node == c[0].Node })
}

// MoveRequest asks for a move.
type MoveRequest struct {
	EnvironmentID, VolumeID string
	To                      string // by name or id; "": the best one
	Data                    string // "": copy
	Off                     bool   // a person made sure that the silent machine is switched off (shared storage)
	By                      string
}

// MoveVolume starts moving a volume, and everything its service has, to another machine.
func (e *Engine) MoveVolume(ctx context.Context, r MoveRequest) (*Move, error) {
	p, err := e.PlanMove(ctx, r.EnvironmentID, r.VolumeID)
	if err != nil {
		return nil, err
	}
	if r.Data = firstOf(r.Data, DataCopy); r.Data == DataCopy && p.Lost && p.Shared {
		r.Data = DataThere // the storage is no part of the lost machine
	}
	i := slices.IndexFunc(p.Targets, func(t MoveTarget) bool { return t.Node == r.To || t.Name == r.To })
	if r.To == "" { // never one with a copy that only a person may give up
		i = p.Best(func(t MoveTarget) bool {
			return t.Kept == nil || r.Data == DataThere || r.Data == DataCopy && !t.Kept.Until.IsZero()
		})
	}
	name := p.Volumes[max(0, slices.IndexFunc(p.Volumes, func(v MoveVolume) bool { return v.ID == r.VolumeID }))].Name
	switch {
	case p.Move != nil:
		return nil, fmt.Errorf("%w: volume %s is on its way to %s already. Wait for it, or cancel it: kild volumes move %s --cancel", store.ErrConflict, name, p.Move.ToName, cmdArg(name))
	case i < 0 && r.To == "":
		var why []string
		for _, t := range p.Targets {
			why = append(why, t.Name+": "+lowerFirst(firstOf(t.Why, "it still has another copy of the volume, which only a person deletes")))
		}
		return nil, fmt.Errorf("%w: no machine can take volume %s now. %s", store.ErrInvalid, name, strings.Join(why, "; "))
	case i < 0:
		return nil, fmt.Errorf("%w: there is no node %q. `kild nodes ls` lists them", store.ErrInvalid, r.To)
	}
	t := p.Targets[i]
	again := t.Node == p.From && r.Data == DataThere // the same machine, whose copy has a number the server forgot
	switch {
	case !t.Fits && !again:
		return nil, fmt.Errorf("%w: volume %s cannot go to %s: %s", store.ErrInvalid, name, t.Name, lowerFirst(t.Why))
	case r.Data == DataCopy && p.Lost:
		return nil, fmt.Errorf("%w: %s does not answer, so the data of volume %s cannot be copied from it. Bring it back, or start from a backup on %s (--from-backup)", store.ErrInvalid, p.FromName, name, t.Name)
	case r.Data == DataThere && p.Lost && (p.Shared || p.CannotCopy != "") && !r.Off && t.Node != p.From: // a driver that cannot copy may be on shared storage without knowing it (v/nfs)
		return nil, fmt.Errorf("%w: %s does not answer Kild, but it may still be running and writing to the storage volume %s is on, which other machines may share; two writers would damage the data. "+
			"Switch that machine off, at its provider or by hand, and then say so (--source-is-off, or \"sourceIsOff\": true)", store.ErrInvalid, p.FromName, name)
	case r.Data == DataCopy && p.CannotCopy != "":
		return nil, fmt.Errorf("%w: volume %s cannot be copied: %s", store.ErrInvalid, name, lowerFirst(p.CannotCopy))
	case r.Data == DataEmpty && t.Kept != nil:
		return nil, fmt.Errorf("%w: %s still has a copy of volume %s from %s. Use that (--use-copy), or delete it first", store.ErrInvalid, t.Name, name, t.Kept.At.Format("2006-01-02 15:04 UTC"))
	}
	m := &Move{ID: domain.NewID("mov"), EnvironmentID: r.EnvironmentID, VolumeID: r.VolumeID, Volumes: p.Volumes, ServiceID: p.ServiceID, Service: p.Service,
		From: p.From, FromName: p.FromName, To: t.Node, ToName: t.Name, Data: r.Data, State: MoveCopying, Off: r.Off, By: r.By, StartedAt: time.Now().UTC()}
	if env, err := e.st.GetEnvironment(ctx, r.EnvironmentID); err == nil {
		m.ProjectID = env.ProjectID
	}
	if m.Shared = p.Shared || p.CannotCopy != ""; r.Data != DataCopy || m.Shared {
		m.State = MoveStopping // nothing to copy
	}
	for _, v := range m.Volumes {
		switch {
		case r.Data == DataThere: // it has to be there, and all of it
			err = e.checkCopy(ctx, p.driver, m, v)
		case r.Data == DataCopy && !m.Shared:
			l, _ := e.fleet.Book.Lease(v.Key)
			if err = e.mayOverwrite(ctx, p.driver, m, v, placement.ReadLease(l)); errors.Is(err, errMoveOver) {
				err = fmt.Errorf("%w: %w", store.ErrConflict, err)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	busy := func(st store.Ops) error { // travel_seam.go
		return e.travelling(ctx, st, m.EnvironmentID, firstOf(m.ServiceID, m.VolumeID))
	}
	if p.unknown {
		if err := busy(e.st); err != nil {
			return nil, err
		}
		return e.adopt(ctx, p, m)
	}
	m.Message = "Copying from " + m.FromName + " to " + m.ToName + " while it runs"
	return m, e.st.Tx(ctx, func(tx store.Tx) error {
		if err := busy(tx); err != nil {
			return err
		}
		// Asked again, now that nothing comes in between. On a database that lets two through, the lease decides (claim).
		for _, v := range m.Volumes {
			if other, err := LiveMove(ctx, tx, m.EnvironmentID, v.ID); err != nil {
				return err
			} else if other != nil {
				return fmt.Errorf("%w: volume %s is on its way to %s already", store.ErrConflict, v.Name, other.ToName)
			}
		}
		if err := e.putMove(ctx, tx, m); err != nil {
			return err
		}
		return e.queueMove(ctx, tx, m.ID)
	})
}

// adopt notes where volumes are that no lease names, because a person said so:
// the server's database was restored from an older backup, or two machines have
// an open copy. Nothing runs with them, so nothing has to be stopped or copied.
func (e *Engine) adopt(ctx context.Context, p *MovePlan, m *Move) (*Move, error) {
	now := time.Now().UTC()
	var names []string
	for _, v := range m.Volumes {
		key := volumeKey(m.EnvironmentID, v.ID)
		if _, ok := e.fleet.Book.Lease(key); ok {
			continue
		}
		next := store.VolumeLease{Volume: key, EnvironmentID: m.EnvironmentID, ResourceID: v.ID, Node: m.To, State: placement.LeaseReady}
		switch _, err := e.driverOn(ctx, m.To, p.driver, key); {
		case m.Data == DataCopy:
			return nil, fmt.Errorf("%w: Kild does not know which machine has the current data of volume %s, so it cannot be copied. Name the machine whose copy counts (--to <node> --use-copy)", store.ErrInvalid, v.Name)
		case m.Data == DataEmpty && err == nil:
			return nil, fmt.Errorf("%w: %s has data under the name of volume %s, so it would not start empty. Use that copy (--use-copy)", store.ErrInvalid, m.ToName, v.Name)
		case m.Data == DataEmpty && connect.CodeOf(err) != connect.CodeNotFound:
			return nil, fmt.Errorf("ask %s for volume %s: %w", m.ToName, v.Name, err)
		case m.Data == DataEmpty:
			next.State = placement.LeaseEmpty
		}
		detail := placement.LeaseDetail{Driver: p.driver}
		for _, n := range e.fleet.List() {
			next.Generation = max(next.Generation, e.seen(ctx, p.driver, key, n.ID)+1)
			if got, err := e.driverOn(ctx, n.ID, p.driver, key); err == nil && n.ID != m.To && !m.Shared {
				detail.Kept = append(detail.Kept, placement.Kept{Node: n.ID, At: now, Open: !got.GetClosed()}) // only a person deletes it
			}
		}
		for i := range detail.Kept {
			detail.Kept[i].Fence = next.Generation
		}
		if _, err := e.fleet.Book.Take(ctx, store.VolumeLease{}, next, detail); err != nil {
			return nil, err
		}
		names = append(names, v.Name)
	}
	m.State, m.FinishedAt = MoveDone, &now
	m.Message = "From now on " + strings.Join(names, ", ") + " is what " + m.ToName + " has"
	if err := e.st.Tx(ctx, func(tx store.Tx) error { return e.putMove(ctx, tx, m) }); err != nil {
		return nil, err
	}
	e.moveSaid(ctx, m, strings.Join(names, ", ")+" is on "+m.ToName, false)
	return m, nil
}

// checkCopy makes sure the target has a whole copy to start from.
func (e *Engine) checkCopy(ctx context.Context, driver string, m *Move, v MoveVolume) error {
	got, err := e.driverOn(ctx, m.To, driver, volumeKey(m.EnvironmentID, v.ID))
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		return fmt.Errorf("%w: %s has no copy of volume %s", store.ErrInvalid, m.ToName, v.Name)
	case err != nil:
		return fmt.Errorf("ask %s for its copy of volume %s: %w", m.ToName, v.Name, err)
	case got.GetArriving():
		return fmt.Errorf("%w: the copy of volume %s on %s is not complete: the move that made it stopped half way", store.ErrInvalid, v.Name, m.ToName)
	}
	return nil
}

// mayOverwrite says why the target's own copy of a volume must stay as it is:
// it is open, or nobody ever said that it is worth nothing.
func (e *Engine) mayOverwrite(ctx context.Context, driver string, m *Move, v MoveVolume, detail placement.LeaseDetail) error {
	got, err := e.driverOn(ctx, m.To, driver, volumeKey(m.EnvironmentID, v.ID))
	switch i := slices.IndexFunc(detail.Kept, func(k placement.Kept) bool { return k.Node == m.To }); {
	case connect.CodeOf(err) == connect.CodeNotFound:
		return nil
	case err != nil:
		return fmt.Errorf("ask %s whether it has volume %s: %w", m.ToName, v.Name, err)
	case got.GetArriving(): // half a copy
		return nil
	case i < 0 || detail.Kept[i].Until.IsZero():
	case got.GetClosed(): // deleted soon anyway
		return nil
	default:
		return fmt.Errorf("%w: the copy of volume %s that the last move left on %s is not closed yet. Kild does that within %s (placement.recheck)", store.ErrConflict, v.Name, m.ToName, placement.SetRecheck.Get(e.cfg, config.Instance))
	}
	return moveOver("%s has a copy of volume %s that may hold data nothing else has, so nothing is copied over it. Go on with that copy (kild volumes move %s --to %s --use-copy), "+
		"or delete it first: kild volumes delete-copy %s %s", m.ToName, v.Name, cmdArg(v.Name), cmdArg(m.ToName), cmdArg(v.Name), cmdArg(m.ToName))
}

// volumeCaps is what the volume driver of these machines can do: the first
// one that answers says it. No answer is an error and never a "no": taking
// shared storage for a machine's own would close or delete the only data.
func (e *Engine) volumeCaps(ctx context.Context, driver string, nodes ...string) (*volumev1.Capabilities, error) {
	last := errors.New("no machine answers")
	for _, node := range nodes {
		v, err := e.rawVolumes(node, driver)
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
			var res *connect.Response[volumev1.GetCapabilitiesResponse]
			res, err = v.GetCapabilities(cctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
			cancel()
			if err == nil {
				return res.Msg.GetCapabilities(), nil
			}
		}
		last = err
	}
	return nil, last
}

// seen is the highest number the drivers of these machines have for a volume.
// It is above the lease's only after the server's database went back in time.
func (e *Engine) seen(ctx context.Context, driver, key string, nodes ...string) (n uint64) {
	for _, node := range nodes {
		if v, err := e.driverOn(ctx, node, driver, key); err == nil { // a silent one refuses the lower number itself, later
			n = max(n, v.GetFence())
		}
	}
	return n
}

// above is a number above everything the drivers of both machines have seen of a
// volume. When theirs are higher, the server's database went back in time, and
// what it says about the copies may be old: copying could put old data over the
// newest, so a move that copies ends there.
func (e *Engine) above(ctx context.Context, m *Move, v MoveVolume, l store.VolumeLease, detail placement.LeaseDetail) (uint64, error) {
	n := l.Generation
	for _, node := range []string{m.From, m.To} {
		got, err := e.driverOn(ctx, node, detail.Driver, l.Volume)
		if err != nil || got.GetFence() <= l.Generation {
			continue // one that is silent refuses the lower number itself, later
		}
		n = max(n, got.GetFence())
		off := got.GetClosed() || got.GetArriving()
		switch {
		case m.Data != DataCopy || m.Shared:
		case node == m.From && off:
			if err := e.fleet.Book.Drop(ctx, l.Volume); err != nil {
				return 0, err
			}
			return 0, moveOver("volume %s left %s after the backup that Kild's database was restored from, so the copy there is old. Deploy the service again: Kild then looks for the volume on every machine", v.Name, m.FromName)
		case node == m.To && !off:
			return 0, moveOver("volume %s was used on %s after the backup that Kild's database was restored from, so nothing is copied over it. If that is the right data, go on with it: kild volumes move %s --to %s --use-copy", v.Name, m.ToName, cmdArg(v.Name), cmdArg(m.ToName))
		}
	}
	return n, nil
}

// CancelMove undoes a move that is not past the point where the target took over.
func (e *Engine) CancelMove(ctx context.Context, envID, volID string) (*Move, error) {
	m, err := LiveMove(ctx, e.st, envID, volID)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("%w: nothing moves this volume", store.ErrConflict)
	}
	return m, e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := e.readMove(ctx, tx, m.ID)
		switch {
		case err != nil:
			return err
		case cur.State == MoveFailed: // it ended a moment ago, as asked
			*m = *cur
			return nil
		case cur.State == MoveOpening || cur.State == MoveDone:
			return fmt.Errorf("%w: it runs on %s already. Move it back instead", store.ErrConflict, cur.ToName)
		}
		cur.Cancelled = true
		*m = *cur
		return e.putMove(ctx, tx, cur)
	})
}

// ---- its record ----

func (e *Engine) readMove(ctx context.Context, ops store.Ops, id string) (*Move, error) {
	rec, err := ops.GetRecord(ctx, KindMove, id)
	if err != nil {
		return nil, err
	}
	var m Move
	if err := json.Unmarshal(rec.Data, &m); err != nil {
		return nil, fmt.Errorf("move %s: %w", id, err)
	}
	return &m, nil
}

// Moves are an environment's moves, the newest first; live: only those on their way. envID "": every environment's.
func (e *Engine) Moves(ctx context.Context, envID string, live bool, limit int) ([]*Move, error) {
	return moves(ctx, e.st, envID, live, limit)
}

func moves(ctx context.Context, ops store.Ops, envID string, live bool, limit int) ([]*Move, error) {
	f := store.RecordFilter{Kind: KindMove}
	if live {
		f.Scope = moveLive
	}
	if envID != "" {
		f.ScopeIDs = []string{envID}
	}
	list, err := ops.ListRecords(ctx, f, store.Page{Limit: limit})
	if err != nil {
		return nil, err
	}
	out := []*Move{}
	for _, rec := range list.Items {
		var m Move
		if json.Unmarshal(rec.Data, &m) == nil {
			out = append(out, &m)
		}
	}
	slices.SortStableFunc(out, func(a, b *Move) int { return b.StartedAt.Compare(a.StartedAt) })
	return out, nil
}

// LiveMove is the move a volume is on its way with; nil: none.
func LiveMove(ctx context.Context, ops store.Ops, envID, volID string) (*Move, error) {
	list, err := moves(ctx, ops, envID, true, 100)
	if err != nil {
		return nil, err
	}
	for _, m := range list {
		if slices.ContainsFunc(m.Volumes, func(v MoveVolume) bool { return v.ID == volID }) {
			return m, nil
		}
	}
	return nil, nil
}

func (e *Engine) putMove(ctx context.Context, tx store.Tx, m *Move) error {
	scope := scopeDone
	if m.Live() {
		scope = moveLive
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: KindMove, ID: m.ID, Scope: scope, ScopeID: m.EnvironmentID, Data: raw}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(m.EnvironmentID), "volume.move.updated", m.ID, m))
}

// saveMove writes m down, keeping a cancellation that came in meanwhile.
func (e *Engine) saveMove(ctx context.Context, m *Move) error {
	return e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := e.readMove(ctx, tx, m.ID)
		if err != nil {
			return err
		}
		if cur.Rev != m.Rev {
			return errMoveTaken
		}
		m.Cancelled = m.Cancelled || cur.Cancelled
		next := *m
		next.Rev++
		if err := e.putMove(ctx, tx, &next); err != nil {
			return err
		}
		m.Rev = next.Rev
		return nil
	})
}

type moveArgs struct {
	ID string `json:"id"`
}

// queueMove has a job take the move on. One key: two servers never work on the same move.
func (e *Engine) queueMove(ctx context.Context, ops store.Ops, id string) error {
	_, err := jobs.Enqueue(ctx, ops, e.cfg, JobMove, moveArgs{id}, jobs.UniqueKey("move:"+id), jobs.MaxAttempts(1000))
	return err
}

// ---- doing it ----

// moveJob takes a move all the way. A failed step is tried again a few times,
// then everything is put back. It waits in here and not between jobs: the job's
// lease is what keeps a second server's hands off the move.
func (e *Engine) moveJob(ctx context.Context, job *domain.Job) error {
	var a moveArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ctx = store.WithActor(ctx, "system")
	m, err := e.readMove(ctx, e.st, a.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !e.fleet.On() || !e.fleet.Book.Loaded() {
		return errNotLoaded // tried again by the job itself
	}
	for m.Live() {
		if m.Cancelled && m.State != MoveOpening && m.State != MoveUndoing {
			m.Error, m.State, m.Tries, m.Message = "It was cancelled", MoveUndoing, 0, goingBack(m)
			if err := e.saveMove(ctx, m); err != nil {
				return err
			}
		}
		was := m.State
		if err := e.callHook(ctx, "move."+was, m.DeploymentID); err != nil {
			return err
		}
		step, stop := e.untilCancelled(ctx, m)
		err := e.stepMove(step, m)
		stop()
		if ctx.Err() != nil {
			return ctx.Err() // the server stops; the job is taken up again
		}
		if err != nil && errors.Is(context.Cause(step), errMoveCancelled) {
			m.Cancelled = true
			continue
		}
		if err == nil {
			if err := e.callHook(ctx, "move."+was+".done", m.DeploymentID); err != nil {
				return err
			}
			if m.State != was {
				m.Tries, m.Error = 0, keepError(m)
			}
			if err := e.saveMove(ctx, m); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, errMoveWaits) {
			m.Tries++
			e.log.Warn("moving a volume", "move", m.ID, "state", m.State, "try", m.Tries, "err", err)
		}
		undone := m.Error // while undoing: why
		m.Error = sentence(why(err))
		if (m.Tries >= setMoveTries.Get(e.cfg, config.Instance) || errors.Is(err, errMoveOver)) && m.State != MoveOpening && m.State != MoveUndoing {
			m.State, m.Tries, m.Message = MoveUndoing, 0, goingBack(m)
			if err := e.saveMove(ctx, m); err != nil {
				return err
			}
			continue
		}
		m.Message = m.Error + ". Trying again"
		if errors.Is(err, errMoveWaits) {
			m.Message, m.Error = m.Error, ""
		}
		if m.State == MoveUndoing {
			m.Error = undone
		}
		if err := e.saveMove(ctx, m); err != nil {
			return err
		}
		wait := placement.SetRecheck.Get(e.cfg, config.Instance)
		if m.Tries > 0 {
			wait = min(wait, jobs.Backoff(e.cfg, m.Tries))
		}
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
	}
	return nil
}

var errMoveCancelled = errors.New("it was cancelled")

func goingBack(m *Move) string { return "Going back to " + m.FromName }

// untilCancelled is ctx for one step of a move, which ends when somebody cancels
// it. People cancel what hangs: a copy that sends nothing would be noticed only
// after placement.move.stall_timeout, and a service that never gets ready after
// its health timeout, stopped all the while. The other steps are short, and are
// not left half way.
func (e *Engine) untilCancelled(ctx context.Context, m *Move) (context.Context, func()) {
	if m.State != MoveCopying && m.State != MoveFinishing && m.State != MoveStarting {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	id, done := m.ID, make(chan struct{})
	go func() {
		defer close(done)
		for sleep(ctx, setMoveProgress.Get(e.cfg, config.Instance)) {
			if cur, err := e.readMove(ctx, e.st, id); err == nil && cur.Cancelled {
				cancel(errMoveCancelled)
				return
			}
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}

// keepError keeps why a move is undone; other steps start clean.
func keepError(m *Move) string {
	if m.State == MoveUndoing || m.State == MoveFailed {
		return m.Error
	}
	return ""
}

// resumeMoves queues moves whose job was lost.
func (e *Engine) resumeMoves(ctx context.Context) error {
	list, err := e.Moves(ctx, "", true, 500)
	if err != nil {
		return err
	}
	for _, m := range list {
		if err := e.queueMove(ctx, e.st, m.ID); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) stepMove(ctx context.Context, m *Move) error {
	if m.State == MoveCopying || m.State == MoveStopping {
		if err := e.claim(ctx, m); err != nil {
			return err
		}
	}
	switch m.State {
	case MoveCopying:
		return e.moveCopy(ctx, m)
	case MoveStopping:
		return e.moveStop(ctx, m)
	case MoveFinishing:
		return e.moveFinish(ctx, m)
	case MoveSwitching:
		return e.moveSwitch(ctx, m)
	case MoveStarting:
		return e.moveStart(ctx, m)
	case MoveOpening:
		return e.moveOpen(ctx, m)
	default:
		return e.moveUndo(ctx, m)
	}
}

// claim writes the move into the leases of its volumes before it touches
// anything. A lease changes by compare-and-swap, so of two moves one gets it.
func (e *Engine) claim(ctx context.Context, m *Move) error {
	for _, v := range m.Volumes {
		l, ok := e.fleet.Book.Lease(volumeKey(m.EnvironmentID, v.ID))
		detail := placement.ReadLease(l)
		switch {
		case !ok:
			return moveOver("volume %s was deleted meanwhile", v.Name)
		case detail.Move == m.ID:
			continue
		case detail.Move != "":
			other, err := e.readMove(ctx, e.st, detail.Move)
			if err != nil && !isNotFound(err) {
				return err
			}
			if err == nil && other.Live() {
				return moveOver("volume %s is on its way to %s already", v.Name, other.ToName)
			}
		}
		if l.Node != m.From {
			return moveOver("volume %s is on %s now, not on %s", v.Name, e.nodeTitle(l.Node), m.FromName)
		}
		if k := slices.IndexFunc(detail.Kept, func(k placement.Kept) bool { return k.Node == m.To }); k >= 0 && !detail.Kept[k].Until.IsZero() && time.Now().After(detail.Kept[k].Until) && !e.fleet.Health([]string{l.Node})[l.Node].Gone {
			return moveOver("the old copy of volume %s on %s is being deleted right now, as its time is over. Start the move again in a minute", v.Name, m.ToName)
		}
		detail.Move, detail.Switched, detail.Empty, detail.Was = m.ID, false, false, ""
		if l.State == placement.LeaseNew || l.State == placement.LeaseEmpty {
			detail.Was = l.State
		}
		if _, err := e.fleet.Book.Take(ctx, l, l, detail); err != nil {
			return err
		}
	}
	return nil
}

// myLease is a volume's lease as it is, also when it was deleted.
func (e *Engine) myLease(m *Move, v MoveVolume) (store.VolumeLease, placement.LeaseDetail) {
	l := e.fleet.Book.Row(volumeKey(m.EnvironmentID, v.ID))
	return l, placement.ReadLease(l)
}

// moveLease is a volume's lease while the move has it.
func (e *Engine) moveLease(m *Move, v MoveVolume) (store.VolumeLease, placement.LeaseDetail, error) {
	l, ok := e.fleet.Book.Lease(volumeKey(m.EnvironmentID, v.ID))
	detail := placement.ReadLease(l)
	switch {
	case !ok:
		return l, detail, moveOver("volume %s was deleted meanwhile", v.Name)
	case detail.Move != m.ID: // a restore put it somewhere else, for example
		return l, detail, moveOver("something else decided about volume %s meanwhile", v.Name)
	}
	return l, detail, nil
}

func (e *Engine) moveCopy(ctx context.Context, m *Move) error {
	for i := range m.Volumes {
		if err := e.copyVolume(ctx, m, &m.Volumes[i], 0, false); err != nil {
			return err
		}
	}
	m.State, m.Message = MoveStopping, "Stopping it on "+m.FromName+" to copy what changed since"
	if m.DeploymentID == "" && m.Service == "" {
		m.Message = "Copying what changed since"
	}
	return nil
}

// copyVolume sends one volume's files from the source to the target. since > 0:
// the content only of what changed since then. complete: the target compares its
// sum with the source's and may be used after that.
func (e *Engine) copyVolume(ctx context.Context, m *Move, v *MoveVolume, since int64, complete bool) error {
	l, detail, err := e.moveLease(m, *v)
	if err != nil || detail.Was != "" { // nothing is in it yet, so it starts with nothing there as well
		return err
	}
	src, err := e.rawVolumes(m.From, detail.Driver)
	if err != nil {
		return err
	}
	dst, err := e.rawVolumes(m.To, detail.Driver)
	if err != nil {
		return err
	}
	res, err := src.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: l.Volume}))
	if err != nil {
		return fmt.Errorf("read volume %s on %s: %w", v.Name, m.FromName, err)
	}
	if n, err := e.above(ctx, m, *v, l, detail); err != nil {
		return err
	} else if n > l.Generation {
		next := l
		next.Generation = n + 1
		if l, err = e.fleet.Book.Take(ctx, l, next, detail); err != nil {
			return err
		}
	}
	if !v.Wrote {
		if err := e.mayOverwrite(ctx, detail.Driver, m, *v, detail); err != nil {
			return err
		}
		v.Wrote = true
		if err := e.saveMove(ctx, m); err != nil { // known before the first byte is there: moveUndo deletes only what a move wrote
			return err
		}
		if m.Cancelled { // the last moment at which the copy that is there stays whole
			return errors.New("it was cancelled")
		}
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	stall := setMoveStall.Get(e.cfg, config.Instance)
	idle := time.AfterFunc(stall, func() {
		stop(fmt.Errorf("volume %s: nothing went from %s to %s for %s, so one of their disks may hang. Look at both (sudo dmesg | tail), or raise placement.move.stall_timeout", v.Name, m.FromName, m.ToName, stall))
	})
	defer idle.Stop()
	fail := func(format string, args ...any) error {
		if c := context.Cause(ctx); c != nil {
			return c
		}
		return fmt.Errorf(format, args...)
	}
	out, err := src.Export(ctx, connect.NewRequest(&volumev1.ExportRequest{VolumeId: l.Volume, ChangedSinceMs: since}))
	if err != nil {
		return fail("read volume %s on %s: %w", v.Name, m.FromName, err)
	}
	defer func() { _ = out.Close() }()
	in := dst.Import(ctx)
	spec := &volumev1.VolumeSpec{VolumeId: l.Volume, SizeBytes: res.Msg.GetVolume().GetSizeBytes(), Labels: res.Msg.GetVolume().GetLabels()}
	sendErr := in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Start{Start: &volumev1.ImportStart{Spec: spec, Fence: l.Generation, CreatedAtMs: res.Msg.GetVolume().GetCreatedAtMs()}}})
	var sum *volumev1.TreeSum
	started, sent, told := int64(0), uint64(0), time.Now()
	for sendErr == nil && out.Receive() {
		idle.Reset(stall)
		msg := out.Msg()
		if msg.StartedAtMs > 0 {
			started = msg.StartedAtMs
		}
		if msg.Sum != nil {
			sum = msg.Sum
		}
		if len(msg.Data) > 0 {
			sendErr = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: msg.Data}})
			sent += uint64(len(msg.Data))
		}
		if time.Since(told) >= setMoveProgress.Get(e.cfg, config.Instance) {
			told, v.Sent = time.Now(), sent
			if since == 0 && !complete {
				m.Message = fmt.Sprintf("Copying %s to %s while it runs: %s of about %s", v.Name, m.ToName, humanize.IBytes(sent), humanize.IBytes(v.Bytes))
			}
			if err := e.saveMove(ctx, m); err != nil {
				return err
			}
			if m.Cancelled {
				return errors.New("it was cancelled")
			}
		}
	}
	if sendErr == nil && out.Err() != nil {
		return fail("read volume %s on %s: %w", v.Name, m.FromName, out.Err())
	}
	if sendErr == nil && sum == nil {
		return fmt.Errorf("read volume %s on %s: it ended before all files were sent", v.Name, m.FromName)
	}
	if sendErr == nil {
		sendErr = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_End{End: &volumev1.ImportEnd{Complete: complete, Sum: sum}}})
	}
	if _, err := in.CloseAndReceive(); err != nil { // says more than what Send saw
		return fail("write volume %s on %s: %w", v.Name, m.ToName, err)
	} else if sendErr != nil {
		return fail("write volume %s on %s: %w", v.Name, m.ToName, sendErr)
	}
	v.Sent, v.Files = sent, sum.GetFiles()
	if since == 0 {
		v.Since = started
	}
	return nil
}

// moveStop makes sure nothing writes the source any more.
func (e *Engine) moveStop(ctx context.Context, m *Move) error {
	lost := e.fleet.Health([]string{m.From})[m.From]
	away := lost.Gone || lost.Removed
	mounter := func() (*domain.Deployment, error) {
		d, coming, err := e.mounter(ctx, m.EnvironmentID, m.VolumeID)
		if err != nil {
			return nil, err
		}
		if coming != nil && !away && slices.ContainsFunc(e.fleet.Book.Of(coming.ID), func(r store.Placement) bool { return r.Node != "" }) {
			return nil, fmt.Errorf("%w for the deployment on its way to end first", errMoveWaits)
		}
		return d, nil
	}
	if away && m.Data == DataCopy { // it may still write, and nobody can read what it wrote
		return fmt.Errorf("%s %s, so the rest of the data cannot be copied from it", m.FromName, goneSince(lost))
	}
	writes := moveOver("%s stopped answering, and it may still be writing to the storage volume %s is on, which other machines may share. Switch that machine off and start the move again with --source-is-off", m.FromName, m.Volumes[0].Name)
	if away && m.Shared && !m.Off && m.From != m.To {
		return writes
	}
	hold := func(state string) error {
		for _, v := range m.Volumes {
			l, detail, err := e.moveLease(m, v)
			if err != nil {
				return err
			}
			if l.State == state || state == placement.LeaseReady && l.State != placement.LeaseHeld {
				continue
			}
			next := l
			if next.State = state; state == placement.LeaseReady {
				next.State = firstOf(detail.Was, state)
			}
			n, err := e.above(ctx, m, v, l, detail)
			if err != nil {
				return err
			}
			next.Generation = n + 1
			if _, err := e.fleet.Book.Take(ctx, l, next, detail); err != nil {
				return err
			}
		}
		return nil
	}
	d, err := mounter() // before anything is held: what serves now keeps serving
	if err == nil {
		err = e.callHook(ctx, "move.holding", m.DeploymentID)
	}
	if err == nil {
		unlock := func() {}
		if d != nil { // a request may be waking it up, or waiting for this machine: that ends first, or finds the volume held
			if unlock, err = e.lockAwake(ctx, d.ID); err != nil {
				return err
			}
			err = e.settleLocked(ctx, d.ID, "its volume moves to "+m.ToName) // one that is paused still has it open (frozen.go)
		}
		if err == nil {
			err = hold(placement.LeaseHeld)
		}
		unlock()
		if err == nil {
			d, err = mounter() // one that started in between ends first, and is what moves then
		}
	}
	if errors.Is(err, errMoveWaits) { // it needs the volume to end
		m.StoppedAt = nil
		return errors.Join(err, hold(placement.LeaseReady))
	}
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if m.StoppedAt == nil {
		m.StoppedAt = &now
	}
	if m.DeploymentID == "" && d != nil && d.State == domain.DeployActive {
		m.DeploymentID = d.ID
	}
	if err := e.saveMove(ctx, m); err != nil { // what to start again is known before it is stopped
		return err
	}
	if d != nil {
		snap := ReadSnapshot(d)
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Moving to %s: stopping here", m.ToName)))
		if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil { // held volumes have no endpoints
			return fmt.Errorf("take it out of the routes: %w", err)
		}
		if !sleep(ctx, setSettle.Get(e.cfg, e.chain(snap.ProjectID, m.EnvironmentID))) {
			return ctx.Err()
		}
	}
	if !away {
		err := e.closeSource(ctx, m)
		if err != nil {
			if lost = e.fleet.Health([]string{m.From})[m.From]; m.Data == DataCopy || !lost.Gone {
				return err
			}
			if m.Shared && !m.Off {
				return writes
			}
		}
		m.Closed = err == nil
	}
	m.State, m.Message = MoveFinishing, "Copying what changed since the first copy"
	if m.Data != DataCopy {
		m.State = MoveSwitching
	}
	return nil
}

// closeSource stops what uses the volumes on the source, closes them with the
// lease's number and looks again: a supervisor may have started something in between.
func (e *Engine) closeSource(ctx context.Context, m *Move) error {
	keys := m.keys()
	for range 2 {
		other, err := e.stopWith(ctx, m.From, keys)
		if err != nil {
			return err
		}
		if other != "" {
			return fmt.Errorf("%w for %s, which uses the volume on %s", errMoveWaits, other, m.FromName)
		}
		for _, v := range m.Volumes {
			l, detail, err := e.moveLease(m, v)
			if err != nil {
				return err
			}
			if m.From == m.To {
				continue // the number its driver has seen is above ours: moveSwitch goes above that
			}
			if err := e.closeCopy(ctx, m.From, detail.Driver, l.Volume, l.Generation); err != nil {
				return fmt.Errorf("close volume %s on %s: %w", v.Name, m.FromName, err)
			}
		}
	}
	return nil
}

// closeCopy makes a copy on a machine refuse everything below fence.
func (e *Engine) closeCopy(ctx context.Context, node, driver, key string, fence uint64) error {
	v, err := e.rawVolumes(node, driver)
	if err != nil {
		return err
	}
	_, err = v.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: key, Fence: fence}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil // nothing there to write
	}
	return err
}

// stopWith stops and deletes the services' copies on a machine that mount one
// of the volumes. other names something that is not a service and has to end by
// itself: a cron run, a backup being read.
func (e *Engine) stopWith(ctx context.Context, node string, keys []string) (other string, err error) {
	err = e.stopOn(ctx, node, nil, func(w *containerv1.Workload) bool {
		if !slices.ContainsFunc(w.GetSpec().GetMounts(), func(m *containerv1.Mount) bool { return slices.Contains(keys, m.VolumeId) }) || stopped(w) && w.GetSpec().GetLabels()[LabelManaged] == "" {
			return false
		}
		l := w.GetSpec().GetLabels()
		if l[LabelManaged] == "" || l[LabelCron] != "" && !stopped(w) {
			other = firstOf(map[string]string{"cron": "a scheduled run", "predeploy": "a pre-deploy command"}[l[LabelTask]], w.WorkloadId)
			return false
		}
		return true
	})
	return other, err
}

func (e *Engine) moveFinish(ctx context.Context, m *Move) error {
	if m.Shared {
		m.State, m.Message = MoveSwitching, "Handing it over to "+m.ToName
		return nil
	}
	for i := range m.Volumes {
		v := &m.Volumes[i]
		l, detail, err := e.moveLease(m, *v)
		if err != nil {
			return err
		}
		if detail.Was != "" {
			continue
		}
		// Complete: an earlier try got this far and only its answer was lost.
		if got, err := e.driverOn(ctx, m.To, detail.Driver, l.Volume); err == nil && got.GetClosed() && !got.GetArriving() && got.GetFence() == l.Generation {
			continue
		}
		since := v.Since
		if m.Full {
			since = 0
		}
		err = e.copyVolume(ctx, m, v, since, true)
		if connect.CodeOf(err) == connect.CodeDataLoss && !m.Full {
			m.Full = true // the sums differ: read every file again, once
			err = e.copyVolume(ctx, m, v, 0, true)
		}
		if err != nil {
			return err
		}
	}
	m.State, m.Message = MoveSwitching, "Handing it over to "+m.ToName
	return nil
}

func (e *Engine) moveSwitch(ctx context.Context, m *Move) error {
	now := time.Now().UTC()
	for _, v := range m.Volumes {
		l, detail, err := e.moveLease(m, v)
		if err != nil {
			return err
		}
		if l.Node == m.To && detail.Move == m.ID && (m.From != m.To || detail.Switched) {
			continue
		}
		next := l
		next.Node = m.To
		empty := m.Data == DataEmpty || m.Data == DataCopy && detail.Was != ""
		detail.Empty = detail.Empty || empty
		if got, err := e.driverOn(ctx, m.To, detail.Driver, l.Volume); err == nil && empty {
			return fmt.Errorf("%s has data under the name of volume %s, so it would not start empty. Use that copy (--use-copy), or delete %s there first", m.ToName, v.Name, l.Volume)
		} else if err == nil {
			next.Generation = max(l.Generation, got.GetFence()) + 1 // above everything its driver has seen
		} else if connect.CodeOf(err) != connect.CodeNotFound || !empty {
			return fmt.Errorf("ask %s for volume %s: %w", m.ToName, v.Name, err)
		}
		detail.Switched = true
		detail.Kept = slices.DeleteFunc(detail.Kept, func(k placement.Kept) bool { return k.Node == m.To || k.Node == m.From })
		if m.From != m.To && !m.Shared {
			h := e.fleet.Health([]string{m.From})[m.From]
			k := placement.Kept{Node: m.From, Fence: l.Generation, At: now, Until: now.Add(placement.SetKeepOld.Get(e.cfg, config.Instance)), Open: !m.Closed}
			if m.Data != DataCopy { // it may be newer than what the service starts with: only a person deletes it
				k.Until = time.Time{}
				if (h.Gone || h.Removed) && !h.Since.IsZero() {
					k.At = h.Since
				}
			}
			detail.Kept = append(detail.Kept, k)
		}
		if m.Data != DataCopy { // what it starts with is not the newest there was, so an older copy may be worth something again
			for i := range detail.Kept {
				detail.Kept[i].Until = time.Time{}
			}
		}
		if _, err := e.fleet.Book.Take(ctx, l, next, detail); err != nil {
			return err
		}
	}
	m.State, m.Message = MoveStarting, "Starting it on "+m.ToName
	return nil
}

// moveKey lets the move itself start a service whose volumes it holds.
type moveKey struct{}

func moving(ctx context.Context) string { id, _ := ctx.Value(moveKey{}).(string); return id }

func (e *Engine) moveStart(ctx context.Context, m *Move) error {
	if m.DeploymentID == "" {
		m.State = MoveOpening
		return nil
	}
	d, err := e.st.GetDeployment(ctx, m.DeploymentID)
	if err != nil {
		return err
	}
	if d.State != domain.DeployActive { // stopped or put to sleep meanwhile: it starts there next time
		m.State = MoveOpening
		return nil
	}
	snap := ReadSnapshot(d)
	if specOf(snap.Resource).Config.CronSchedule != "" { // its next run starts there; starting it now would run its command at the wrong time
		m.State = MoveOpening
		return nil
	}
	ctx = context.WithValue(ctx, moveKey{}, m.ID)
	first := e.firstOf(d.ID)
	wid := workloadID(d.ID, first)
	if r, ok := e.fleet.Book.At(wid); !ok || r.Node != m.To {
		c := placement.Choice{Replica: first, Node: m.To, Why: placement.Why{Reason: "Its volume was moved there from " + m.FromName + ".", Looked: []placement.Look{}}}
		for _, n := range e.fleet.List() {
			if n.ID == m.To {
				c.Region = n.Region
			}
		}
		unlock := e.lockCards(&snap)
		defer unlock()
		no := e.startsWithout(&snap)
		if no == "" {
			if c.GPU, no, err = e.cardOn(ctx, d, &snap, m.To); err != nil {
				return err
			}
		}
		if no != "" { // somebody was quicker while its data was copied, or the right was taken away
			m.State, m.Message, m.Error = MoveUndoing, goingBack(m), fmt.Sprintf("It did not start on %s: %s", m.ToName, lowerFirst(no))
			return nil
		}
		if err := e.assign(ctx, d, &snap, snap.Volumes, wid, c, m.From); err != nil {
			return err
		}
		unlock()
		if node := nodeID(m.From); node != "" {
			e.fleet.Names(ctx, node, wid, nil)
		}
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Starting on "+m.ToName))
	if err := e.applyReplica(ctx, c, d, &snap, first); err != nil {
		return err
	}
	to, msg, err := e.waitReady(ctx, c, d, &snap, []int{first})
	if err != nil {
		return err
	}
	if to != domain.DeployActive {
		m.State, m.Message, m.Error = MoveUndoing, goingBack(m), fmt.Sprintf("It did not start on %s: %s", m.ToName, msg)
		return nil
	}
	now := time.Now().UTC()
	m.ServingAt = &now
	m.State, m.Message = MoveOpening, "Runs on "+m.ToName+": switching traffic" // written down before the first request reaches it
	return nil
}

func (e *Engine) moveOpen(ctx context.Context, m *Move) error {
	for _, v := range m.Volumes {
		l, detail := e.myLease(m, v)
		if detail.Move != m.ID {
			continue // done by an earlier try
		}
		next := l
		if l.State == placement.LeaseGone { // deleted meanwhile
			detail.Move = ""
			if _, err := e.fleet.Book.Take(ctx, l, next, detail); err != nil {
				return err
			}
			continue
		}
		next.State, detail.Move, detail.Switched, detail.Was = placement.LeaseReady, "", false, ""
		if m.ServingAt == nil && detail.Empty {
			next.State = placement.LeaseEmpty // nothing made it yet
		}
		detail.Empty = false
		if _, err := e.fleet.Book.Take(ctx, l, next, detail); err != nil {
			return err
		}
	}
	e.routes.request()
	now := time.Now().UTC()
	m.State, m.FinishedAt = MoveDone, &now
	m.Message = "Moved from " + m.FromName + " to " + m.ToName
	if m.StoppedAt != nil && m.ServingAt != nil {
		m.Message += ", stopped for " + m.ServingAt.Sub(*m.StoppedAt).Round(time.Second).String()
	}
	e.moveSaid(ctx, m, firstOf(m.Service, m.Volumes[0].Name)+" was moved to "+m.ToName, false)
	return nil
}

// moveUndo gives the volumes back to the source. It asks no machine for
// anything it cannot do without: the numbers in the leases lock the target out,
// and the supervisor starts the service where it was.
func (e *Engine) moveUndo(ctx context.Context, m *Move) error {
	if err := e.stopTarget(ctx, m); err != nil && m.Shared {
		return err // both would write the same files
	} else if err != nil {
		e.log.Warn("stopping what a failed move started (the next look at the node does it)", "move", m.ID, "node", m.To, "err", err)
	}
	now := time.Now().UTC()
	for _, v := range m.Volumes {
		l, detail := e.myLease(m, v)
		if detail.Move != m.ID && (detail.Move != "" || !v.Wrote || l.Volume == "" || l.Node == m.To || slices.ContainsFunc(detail.Kept, func(k placement.Kept) bool { return k.Node == m.To })) {
			continue // never this move's, or given back by an earlier try
		}
		next := l
		if l.State == placement.LeaseGone { // deleted meanwhile, so every copy goes (dropOldCopies)
			if v.Wrote && !slices.ContainsFunc(detail.Kept, func(k placement.Kept) bool { return k.Node == m.To }) {
				detail.Kept = append(detail.Kept, placement.Kept{Node: m.To, Fence: l.Generation, At: now, Open: true})
			}
			for i := range detail.Kept {
				detail.Kept[i].Until = now
			}
		} else {
			detail.Kept = e.keptAfterUndo(ctx, m, v, l, detail, now)
			if detail.Move == m.ID {
				next.Node, next.State = m.From, firstOf(detail.Was, placement.LeaseReady)
			}
		}
		detail.Move, detail.Switched, detail.Empty, detail.Was = "", false, false, ""
		if _, err := e.fleet.Book.Take(ctx, l, next, detail); err != nil {
			return err
		}
	}
	there, known := false, true // another server may have finished the move while this one was away
	for _, k := range m.keys() {
		l, ok := e.fleet.Book.Lease(k)
		there, known = there || ok && l.Node != m.From, known && ok
	}
	if m.DeploymentID != "" && !there {
		wid := workloadID(m.DeploymentID, e.firstOf(m.DeploymentID))
		if r, ok := e.fleet.Book.At(wid); ok && r.Node != m.From {
			r.Node = m.From
			back := placement.Detail{Why: placement.Why{Reason: "Its volume is on " + m.FromName + ": moving it to " + m.ToName + " was undone.", Looked: []placement.Look{}}, From: m.To, At: now}
			unlock := func() {}
			if d, err := e.st.GetDeployment(ctx, m.DeploymentID); err == nil {
				snap := ReadSnapshot(d)
				unlock = e.lockCards(&snap)
				no := ""
				if back.GPU, no, err = e.cardOn(ctx, d, &snap, m.From); err == nil && no != "" { // another one has it by now: it waits for the next, where its volume is
					r.Node, back.GPU, back.Reason = "", gpu.Request{}, back.Reason+" "+no
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			_, err := e.fleet.Book.Place(ctx, r, back)
			unlock()
			if err != nil {
				return err
			}
			if node := nodeID(m.To); node != "" {
				e.fleet.Names(ctx, node, wid, nil)
			}
		}
	}
	e.routes.request()
	m.State, m.FinishedAt = MoveFailed, &now
	m.Message = "Nothing was moved: " + lowerFirst(strings.TrimSuffix(firstOf(m.Error, "it did not work"), "."))
	if known && !there {
		m.Message += ". It is on " + m.FromName + " as before, with its data"
	}
	e.moveSaid(ctx, m, firstOf(m.Service, m.Volumes[0].Name)+" stays on "+m.FromName, !m.Cancelled)
	return nil
}

// keptAfterUndo is which copies of a volume stay somewhere once its move is
// undone. The target's is deleted only if the move made it: by copying onto a
// machine that had nothing worth keeping, or by starting empty.
func (e *Engine) keptAfterUndo(ctx context.Context, m *Move, v MoveVolume, l store.VolumeLease, detail placement.LeaseDetail, now time.Time) []placement.Kept {
	var out []placement.Kept
	var had *placement.Kept
	for _, k := range detail.Kept {
		switch k.Node {
		case m.To:
			had = &k
		case m.From:
		default:
			out = append(out, k)
		}
	}
	k := placement.Kept{Node: m.To, Fence: l.Generation, At: now, Until: now, Open: true}
	switch {
	case m.Shared || m.From == m.To:
		return out // the one copy there is belongs to the source
	case detail.Switched && (v.Wrote || detail.Empty): // it may have run there, and written something
		k.Until = now.Add(placement.SetKeepOld.Get(e.cfg, config.Instance))
	case m.Data == DataThere: // it was there before, and stays
		k.At, k.Until = m.StartedAt, time.Time{}
	case v.Wrote:
		if had == nil {
			break
		}
		if got, err := e.driverOn(ctx, m.To, detail.Driver, l.Volume); err != nil || !got.GetArriving() && got.GetFence() < l.Generation {
			return append(out, *had) // not one byte of the new copy got there, as far as anybody knows
		}
	case had != nil:
		return append(out, *had)
	default:
		return out
	}
	return append(out, k)
}

// stopTarget stops what a move started on the target, when it answers.
func (e *Engine) stopTarget(ctx context.Context, m *Move) error {
	if m.DeploymentID == "" || m.From == m.To {
		return nil
	}
	if m.To != placement.Server && e.fleet.Reach(m.To) != nil {
		_, detail := e.myLease(m, m.Volumes[0])
		if m.Shared && detail.Switched && !e.fleet.Health([]string{m.To})[m.To].Removed {
			return fmt.Errorf("%w for %s to answer: the service was started there, and both machines would write to the same storage. If that machine is off for good, remove it: kild nodes remove %s", errMoveWaits, m.ToName, m.ToName)
		}
		return nil
	}
	_, err := e.stopWith(ctx, m.To, m.keys())
	return err
}

// moveSaid tells everybody how a move ended.
func (e *Engine) moveSaid(ctx context.Context, m *Move, title string, bad bool) {
	if m.DeploymentID != "" {
		if d, err := e.st.GetDeployment(ctx, m.DeploymentID); err == nil {
			snap := ReadSnapshot(d)
			e.logs(d.ResourceID, d.ID, "system", logmark.Step(m.Message))
			if err := e.say(ctx, d, &snap, title, m.Message, bad); err != nil {
				e.log.Warn("saying how a move ended", "move", m.ID, "err", err)
			}
			return
		}
	}
	if err := e.st.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, m.ProjectID, activity.Entry{Kind: activity.DeployMoved, EnvironmentID: m.EnvironmentID, ResourceID: m.VolumeID, ActorID: "system", Text: title, Message: m.Message}))
	}); err != nil {
		e.log.Warn("saying how a move ended", "move", m.ID, "err", err)
	}
}

// ---- copies left behind ----

// dropOldCopies closes copies that were left open because their machine was
// away, and deletes those whose time is over. A copy is only deleted after the
// machine that has the volume now said that it has it: else it may be all there is.
func (e *Engine) dropOldCopies(ctx context.Context) error {
	now := time.Now()
	var errs []error
	for _, l := range append(e.fleet.Book.Leases(func(l store.VolumeLease) bool { return len(placement.ReadLease(l).Kept) > 0 }), e.fleet.Book.Gone()...) {
		detail := placement.ReadLease(l)
		if detail.Move != "" {
			continue // the move decides about them
		}
		var kept []placement.Kept
		changed, stale := false, false
		for _, k := range detail.Kept {
			if e.fleet.Book.Row(l.Volume).Generation != l.Generation { // a move back began while others were asked
				stale = true
				break
			}
			health := e.fleet.Health([]string{l.Node, k.Node})
			if health[k.Node].Removed { // its machine is no part of this Kild any more
				changed = true
				continue
			}
			due := !k.Until.IsZero() && now.After(k.Until) && l.Node != k.Node && !health[l.Node].Gone
			if !k.Open && !due || k.Node != placement.Server && e.fleet.Reach(k.Node) != nil {
				kept = append(kept, k)
				continue
			}
			if err := e.dropCopy(ctx, l, detail.Driver, &k, due); err != nil {
				if !errors.Is(err, errSnapshots) {
					errs = append(errs, fmt.Errorf("the old copy of volume %s on %s: %w", l.Volume, e.nodeTitle(k.Node), err))
				}
				kept = append(kept, k)
				continue
			}
			changed = true
			if k.Node != "" {
				kept = append(kept, k)
			}
		}
		if stale {
			continue
		}
		if len(kept) == 0 && l.State == placement.LeaseGone {
			errs = append(errs, e.fleet.Book.Drop(ctx, l.Volume))
			continue
		}
		if !changed {
			continue
		}
		detail.Kept = kept
		if _, err := e.fleet.Book.Take(ctx, l, l, detail); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// errSnapshots: a copy stays for now, because its snapshots are part of it (ZFS).
var errSnapshots = errors.New("it has snapshots")

// dropCopy closes one copy, and deletes it when due. A deleted one has no Node.
// It looks at the copies first: when the server's database went back in time,
// what it calls the old copy may be the one in use, or the only one.
func (e *Engine) dropCopy(ctx context.Context, l store.VolumeLease, driver string, k *placement.Kept, due bool) error {
	gone := l.State == placement.LeaseGone // the volume was deleted, so nothing of it is worth keeping
	got, err := e.driverOn(ctx, k.Node, driver, l.Volume)
	if connect.CodeOf(err) == connect.CodeNotFound {
		k.Node = ""
		return nil
	}
	if err != nil {
		return err
	}
	keep := func(why string) error {
		e.log.Warn("an old copy of a volume is kept until a person deletes it", "volume", l.Volume, "node", k.Node, "why", why)
		k.Open, k.Until = false, time.Time{}
		return nil
	}
	if gone {
		k.Open, k.Fence = true, max(k.Fence, got.GetFence())
	} else if got.GetFence() > k.Fence {
		return keep("it was used after it was left behind")
	}
	if k.Open {
		if other, err := e.stopWith(ctx, k.Node, []string{l.Volume}); err != nil {
			return err
		} else if other != "" {
			return fmt.Errorf("%s still uses it", other)
		}
		if err := e.closeCopy(ctx, k.Node, driver, l.Volume, k.Fence); err != nil {
			return err
		}
		k.Open = false
	}
	if !due {
		return nil
	}
	if !gone {
		cur, err := e.driverOn(ctx, l.Node, driver, l.Volume)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			return keep("the volume is not on " + e.nodeTitle(l.Node) + ", where it should be")
		case err != nil:
			return err
		case cur.GetArriving() || cur.GetClosed() && cur.GetFence() > l.Generation:
			return keep("the copy on " + e.nodeTitle(l.Node) + " is an old one too")
		}
	}
	v, err := e.rawVolumes(k.Node, driver)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance)) // a large one takes longer, and is gone at a later look
	defer cancel()
	// Snapshots go with a volume that somebody deleted, when the driver is set to that, and never with one that only moved.
	keepSnapshots := !gone || placement.ReadLease(l).KeepSnapshots
	if _, err := v.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: l.Volume, KeepSnapshots: keepSnapshots})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			if s, lerr := v.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{VolumeId: l.Volume})); lerr == nil && len(s.Msg.Snapshots) > 0 {
				return errSnapshots
			}
		}
		return err
	}
	e.log.Info("deleted the old copy of a moved volume", "volume", l.Volume, "node", k.Node)
	k.Node = ""
	return nil
}

// VolumeLost says why a volume's data cannot be read now and will not be soon,
// "" when it can: its machine is unreachable or was removed.
func (e *Engine) VolumeLost(envID, volID string) string {
	if !e.fleet.On() {
		return ""
	}
	l, ok := e.fleet.Book.Lease(volumeKey(envID, volID))
	if !ok {
		return ""
	}
	if h := e.fleet.Health([]string{l.Node})[l.Node]; h.Gone || h.Removed {
		return e.nodeTitle(l.Node) + " " + goneSince(h)
	}
	return ""
}

// DropCopy has the copy of a volume on one machine deleted now.
func (e *Engine) DropCopy(ctx context.Context, envID, volID, node string) error {
	for _, n := range e.fleet.List() {
		if n.Name == node {
			node = n.ID
		}
	}
	l, ok := e.fleet.Book.Lease(volumeKey(envID, volID))
	if !ok {
		return fmt.Errorf("%w: %s has no old copy of this volume", store.ErrNotFound, e.nodeTitle(node))
	}
	detail := placement.ReadLease(l)
	if detail.Move != "" {
		return fmt.Errorf("%w: the volume is being moved. Delete old copies when that is done", store.ErrConflict)
	}
	if l.Node == node {
		return fmt.Errorf("%w: what %s has is the volume itself, not an old copy", store.ErrConflict, e.nodeTitle(node))
	}
	if caps, err := e.volumeCaps(ctx, detail.Driver, l.Node, node); err != nil {
		return fmt.Errorf("ask the volume driver %s whether machines share its storage: %w", detail.Driver, err)
	} else if caps.GetShared() || !caps.GetTransfer() {
		return fmt.Errorf("%w: volumes of the driver %s may be on storage that every machine reaches, so what %s has can be the volume itself. Nothing was deleted", store.ErrConflict, detail.Driver, e.nodeTitle(node))
	}
	if cur, err := e.driverOn(ctx, l.Node, detail.Driver, l.Volume); connect.CodeOf(err) == connect.CodeNotFound || err == nil && (cur.GetArriving() || cur.GetClosed() && cur.GetFence() > l.Generation) {
		return fmt.Errorf("%w: %s does not have the volume, so the copy on %s may be all that is left of it. Go on with that copy first (kild volumes move <volume> --to %s --use-copy), or delete the volume itself",
			store.ErrConflict, e.nodeTitle(l.Node), e.nodeTitle(node), cmdArg(e.nodeTitle(node)))
	} // no answer: it is asked again before anything is deleted
	i := slices.IndexFunc(detail.Kept, func(k placement.Kept) bool { return k.Node == node })
	got, err := e.driverOn(ctx, node, detail.Driver, l.Volume)
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound && i < 0:
		return fmt.Errorf("%w: %s has no old copy of this volume", store.ErrNotFound, e.nodeTitle(node))
	case err != nil && i < 0:
		return fmt.Errorf("ask %s for its copy: %w", e.nodeTitle(node), err)
	case err == nil && got.GetFence() > l.Generation && !got.GetClosed() && !got.GetArriving():
		return fmt.Errorf("%w: the copy on %s was in use after the backup that Kild's database was restored from, so it may be the right one. Go on with it (kild volumes move <volume> --to %s --use-copy)", store.ErrConflict, e.nodeTitle(node), cmdArg(e.nodeTitle(node)))
	case i < 0: // one that no move noted: its machine was removed and joined again, for example
		detail.Kept, i = append(detail.Kept, placement.Kept{Node: node, At: time.Now().UTC(), Open: true}), len(detail.Kept)
	}
	if err == nil {
		detail.Kept[i].Fence = max(detail.Kept[i].Fence, got.GetFence())
	}
	detail.Kept[i].Until = time.Now().UTC()
	_, err = e.fleet.Book.Take(ctx, l, l, detail)
	return err
}

// RestoreTo picks the machine the next restore of a volume makes its new copy on.
func (e *Engine) RestoreTo(ctx context.Context, envID, volID, node string) error {
	p, err := e.PlanMove(ctx, envID, volID)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(p.Targets, func(t MoveTarget) bool { return t.Node == node || t.Name == node })
	if i < 0 {
		return fmt.Errorf("%w: there is no node %q. `kild nodes ls` lists them", store.ErrInvalid, node)
	}
	if t := p.Targets[i]; !t.Fits && t.Node != p.From {
		return fmt.Errorf("%w: the volume cannot go to %s: %s", store.ErrInvalid, t.Name, lowerFirst(t.Why))
	}
	for _, l := range p.leases {
		if l.ResourceID != volID {
			continue
		}
		detail := placement.ReadLease(l)
		detail.RestoreTo, detail.RestoreBy = p.Targets[i].Node, time.Now().UTC().Add(setRestoreWindow.Get(e.cfg, config.Instance))
		if _, err := e.fleet.Book.Take(ctx, l, l, detail); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("%w: nothing is known about this volume yet", store.ErrInvalid)
}

// RestoreNode is the machine a restore of a volume puts its data on: the one
// that was chosen, else where the volume is.
func (e *Engine) RestoreNode(ctx context.Context, envID, volID string) (string, error) {
	l, ok := e.fleet.Book.Lease(volumeKey(envID, volID))
	if !ok {
		return placement.Server, nil
	}
	if d := placement.ReadLease(l); d.RestoreTo != "" && time.Now().Before(d.RestoreBy) {
		return d.RestoreTo, nil
	}
	if h := e.fleet.Health([]string{l.Node})[l.Node]; h.Gone || h.Removed {
		return "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("the volume is on %s, which %s. Choose another machine for the restored data: open the volume, Move to another node, From a backup", e.nodeTitle(l.Node), goneSince(h)))
	}
	return l.Node, nil
}

// heldVolume reports a service whose volumes a move holds: nothing starts it and nothing is sent to it.
func (e *Engine) heldVolume(envID string, vols []Mount) bool {
	if e.fleet == nil || len(vols) == 0 {
		return false
	}
	return slices.ContainsFunc(vols, func(m Mount) bool {
		l, _ := e.fleet.Book.Lease(volumeKey(envID, m.VolumeID))
		return l.State == placement.LeaseHeld
	})
}
