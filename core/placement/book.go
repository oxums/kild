package placement

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/store"
)

// States of a placement.
const (
	StatePlaced  = "placed"  // it has a machine
	StateWaiting = "waiting" // none can take it now

	// Only services with a replica that belongs to a node have these.
	StateLeftOut = "left_out" // its node can never run it, and nobody waits for it: one of each node, or one on standby
	StateLive    = "live"     // of a version that goes from node to node: this replica has taken over
	StateYielded = "yielded"  // of the version it replaces: stopped, because the new replica has taken over there
	StateStandby = "standby"  // its image is there and it is stopped on purpose (D519)
)

// States of a volume lease.
const (
	LeaseNew   = "new"   // the machine was picked, and nothing was written there yet
	LeaseReady = "ready" // its data is there
	LeaseEmpty = "empty" // a person decided it starts over there: from a backup, or with nothing
	// LeaseHeld: someone is deciding or moving. What uses it stays stopped.
	LeaseHeld = "held"
	LeaseGone = store.LeaseGone
)

// Detail is Placement.Detail.
type Detail struct {
	Why
	Region string    `json:"region,omitempty"`
	From   string    `json:"from,omitempty"` // the machine it was on before
	At     time.Time `json:"at,omitzero"`
	// GPU is what it has of the machine's GPUs for itself alone: reserved from the decision until the row is gone.
	GPU gpu.Request `json:"gpu,omitzero"`
	// Place is where the replica's number belongs, as in Spec.Replicas. "": an older Kild placed it.
	Place string `json:"place,omitempty"`
}

// Kept is a copy of a volume's data left on a machine it moved away from.
type Kept struct {
	Node  string    `json:"node"`
	Fence uint64    `json:"fence"` // the number it was closed with
	At    time.Time `json:"at"`    // how old the data is
	Until time.Time `json:"until"` // deleted then; zero: only by a person
	// Open: its machine was away when the volume moved, so its driver does not know yet. Closed when it is back.
	Open bool `json:"open,omitempty"`
}

// LeaseDetail is VolumeLease.Detail.
type LeaseDetail struct {
	Driver string `json:"driver,omitempty"` // the instance's name on its machine, "dir"
	Kept   []Kept `json:"kept,omitempty"`
	// The one move that may touch it, that it gave it to the target already, and that it starts with nothing there.
	Move     string `json:"move,omitempty"`
	Switched bool   `json:"switched,omitempty"`
	Empty    bool   `json:"empty,omitempty"`
	Was      string `json:"was,omitempty"` // the state before the move when nothing was in it yet: new or empty
	// The machine the next restore of the volume puts its data on, and how long that counts.
	RestoreTo string    `json:"restoreTo,omitempty"`
	RestoreBy time.Time `json:"restoreBy,omitzero"`
	// A deleted volume: the copies that are left don't go before their snapshots do.
	KeepSnapshots bool `json:"keepSnapshots,omitempty"`
}

// ReadDetail reads why a workload is where it is.
func ReadDetail(p store.Placement) Detail {
	var d Detail
	_ = json.Unmarshal(p.Detail, &d) // an older format says less
	if d.Looked == nil {
		d.Looked = []Look{}
	}
	return d
}

// ReadLease reads what is noted about a volume.
func ReadLease(l store.VolumeLease) LeaseDetail {
	var d LeaseDetail
	_ = json.Unmarshal(l.Detail, &d)
	return d
}

func raw(v any) json.RawMessage {
	b, _ := json.Marshal(v) // plain structs
	return b
}

// Ops is the part of the store the book uses.
type Ops interface {
	Placements(ctx context.Context) ([]store.Placement, error)
	PutPlacement(ctx context.Context, p *store.Placement, was uint64) error
	DeletePlacements(ctx context.Context, workloads ...string) error
	VolumeLeases(ctx context.Context) ([]store.VolumeLease, error)
	PutVolumeLease(ctx context.Context, l *store.VolumeLease, was uint64) error
	DeleteVolumeLease(ctx context.Context, volume string, was uint64) error
}

// Book is both tables in memory. The database decides: a change that lost
// against someone else's is refused there, and the book reads itself again.
type Book struct {
	st Ops

	wmu sync.Mutex // one change at a time; taken before mu

	mu     sync.RWMutex
	loaded bool
	rows   map[string]store.Placement
	of     map[string]map[string]bool // deployment → its workloads
	leases map[string]store.VolumeLease
	away   int // rows and leases on other machines
}

// NewBook makes a Book. Nothing is known before Load.
func NewBook(st Ops) *Book { return &Book{st: st} }

// Load reads both tables. Until it worked once Loaded is false, and nothing may
// be taken for running on the server because it has no row.
func (b *Book) Load(ctx context.Context) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	return b.load(ctx)
}

func (b *Book) load(ctx context.Context) error {
	rows, err := b.st.Placements(ctx)
	if err != nil {
		return err
	}
	leases, err := b.st.VolumeLeases(ctx)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rows, b.of, b.leases, b.loaded = map[string]store.Placement{}, map[string]map[string]bool{}, map[string]store.VolumeLease{}, true
	for _, r := range rows {
		b.put(r)
	}
	for _, l := range leases {
		b.leases[l.Volume] = l
	}
	b.count()
	return nil
}

// put and drop change a row in memory. Callers hold mu.
func (b *Book) put(p store.Placement) {
	b.drop(p.Workload)
	b.rows[p.Workload] = p
	if b.of[p.DeploymentID] == nil {
		b.of[p.DeploymentID] = map[string]bool{}
	}
	b.of[p.DeploymentID][p.Workload] = true
}

func (b *Book) drop(workload string) {
	if r, ok := b.rows[workload]; ok {
		delete(b.rows, workload)
		if delete(b.of[r.DeploymentID], workload); len(b.of[r.DeploymentID]) == 0 {
			delete(b.of, r.DeploymentID)
		}
	}
}

// count refreshes away. Callers hold mu.
func (b *Book) count() {
	b.away = 0
	for _, r := range b.rows {
		if elsewhere(r.Node) {
			b.away++
		}
	}
	for _, l := range b.leases {
		if elsewhere(l.Node) {
			b.away++
		}
	}
}

func elsewhere(node string) bool { return node != "" && node != Server }

// Loaded reports whether the tables were read.
func (b *Book) Loaded() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.loaded
}

// Away reports whether anything is placed on another machine than the server.
// While it is not, everything works as if there were no nodes.
func (b *Book) Away() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.away > 0 || !b.loaded
}

// Rows reports whether there is any row at all.
func (b *Book) Rows() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.rows)+len(b.leases) > 0
}

// At is where a workload is.
func (b *Book) At(workload string) (store.Placement, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	r, ok := b.rows[workload]
	return r, ok
}

func (b *Book) pick(f func(store.Placement) bool) []store.Placement {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out []store.Placement
	for _, r := range b.rows {
		if f(r) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, inOrder)
	return out
}

func inOrder(a, b store.Placement) int {
	return cmp.Or(cmp.Compare(a.DeploymentID, b.DeploymentID), cmp.Compare(a.Replica, b.Replica), cmp.Compare(a.Workload, b.Workload))
}

// All is every placement.
func (b *Book) All() []store.Placement { return b.pick(func(store.Placement) bool { return true }) }

// Of are a deployment's placements, replicas in order.
func (b *Book) Of(deployment string) []store.Placement {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]store.Placement, 0, len(b.of[deployment]))
	for w := range b.of[deployment] {
		out = append(out, b.rows[w])
	}
	slices.SortFunc(out, inOrder)
	return out
}

// On is what is placed on a machine.
func (b *Book) On(node string) []store.Placement {
	return b.pick(func(r store.Placement) bool { return r.Node == node })
}

// Lease is a volume's.
func (b *Book) Lease(volume string) (store.VolumeLease, bool) {
	l := b.Row(volume)
	if l.State == LeaseGone {
		return store.VolumeLease{}, false
	}
	return l, l.Volume != ""
}

// Row is Lease, also of a deleted volume.
func (b *Book) Row(volume string) store.VolumeLease {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.leases[volume]
}

// Leases are all of them that f wants, in order.
func (b *Book) Leases(f func(store.VolumeLease) bool) []store.VolumeLease {
	return b.list(func(l store.VolumeLease) bool { return l.State != LeaseGone && f(l) })
}

// Gone are the deleted volumes that still have copies somewhere, or a move that made one.
func (b *Book) Gone() []store.VolumeLease {
	return b.list(func(l store.VolumeLease) bool { return l.State == LeaseGone })
}

func (b *Book) list(f func(store.VolumeLease) bool) []store.VolumeLease {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out []store.VolumeLease
	for _, l := range b.leases {
		if f(l) {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b store.VolumeLease) int { return cmp.Compare(a.Volume, b.Volume) })
	return out
}

// Place records a new decision about a workload, with the next generation. Its
// state follows from whether it has a machine, unless p says more than that.
func (b *Book) Place(ctx context.Context, p store.Placement, why Detail) (store.Placement, error) {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	was, _ := b.At(p.Workload)
	p.Detail = raw(why)
	switch {
	case p.Node == "" && p.State != StateLeftOut:
		p.State = StateWaiting
	case p.Node != "" && p.State != StateLive && p.State != StateYielded && p.State != StateStandby:
		p.State = StatePlaced
	}
	return b.write(ctx, p, was)
}

// Mark changes only the state of a workload that has a machine. One without a row is left alone: it ended meanwhile.
func (b *Book) Mark(ctx context.Context, workload, state string) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	was, ok := b.At(workload)
	if !ok || was.State == state {
		return nil
	}
	p := was
	p.State = state
	_, err := b.write(ctx, p, was)
	return err
}

// write saves p over was. Callers hold wmu.
func (b *Book) write(ctx context.Context, p, was store.Placement) (store.Placement, error) {
	p.Generation = was.Generation + 1
	if err := b.st.PutPlacement(ctx, &p, was.Generation); err != nil {
		return p, b.lost(ctx, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.put(p)
	b.count()
	return p, nil
}

// Forget drops placements whose workloads are gone.
func (b *Book) Forget(ctx context.Context, workloads ...string) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	b.mu.RLock()
	workloads = slices.DeleteFunc(slices.Clone(workloads), func(w string) bool { _, ok := b.rows[w]; return !ok })
	b.mu.RUnlock()
	if len(workloads) == 0 {
		return nil
	}
	if err := b.st.DeletePlacements(ctx, workloads...); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range workloads {
		b.drop(w)
	}
	b.count()
	return nil
}

// ErrMoved: someone else decided about the volume since l was read.
var ErrMoved = errors.New("the volume's machine was changed by someone else meanwhile")

// Take gives a volume to a machine, or notes something about it. was is the
// lease the decision was made on (zero: there was none). The volume gets a
// higher generation every time: every other machine and every older decision is
// locked out by it. It is the only way a lease changes. A next.Generation that
// is higher still is kept: what a driver has seen, after the server's database
// went back in time.
func (b *Book) Take(ctx context.Context, was, next store.VolumeLease, d LeaseDetail) (store.VolumeLease, error) {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if old := b.Row(next.Volume); was.Generation == 0 && old.State == LeaseGone { // made again under its old id
		was = old
		d.Kept = append(slices.Clone(d.Kept), ReadLease(old).Kept...)
	}
	next.Detail = raw(d)
	next.Generation = max(next.Generation, was.Generation+1)
	if err := b.st.PutVolumeLease(ctx, &next, was.Generation); err != nil {
		if err = b.lost(ctx, err); errors.Is(err, store.ErrConflict) {
			err = ErrMoved
		}
		return next, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.leases[next.Volume] = next
	b.count()
	return next, nil
}

// Drop forgets a volume that was deleted.
func (b *Book) Drop(ctx context.Context, volume string) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	l := b.Row(volume)
	if l.Volume == "" {
		return nil
	}
	if err := b.st.DeleteVolumeLease(ctx, volume, l.Generation); err != nil {
		return b.lost(ctx, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.leases, volume)
	b.count()
	return nil
}

// lost reads the tables again after a conflict, so the next decision is made on
// what is really there. Callers hold wmu.
func (b *Book) lost(ctx context.Context, err error) error {
	if errors.Is(err, store.ErrConflict) {
		err = errors.Join(err, b.load(ctx))
	}
	return err
}
