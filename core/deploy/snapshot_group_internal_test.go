package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// machine is a volume driver that only notes what it was asked for.
type machine struct {
	volumeClient
	mu     sync.Mutex
	fail   bool
	silent bool
	snaps  []string
	gone   bool // the volume was deleted
}

func (m *machine) ListSnapshots(context.Context, *connect.Request[volumev1.ListSnapshotsRequest]) (*connect.Response[volumev1.ListSnapshotsResponse], error) {
	if m.silent {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("no answer"))
	}
	res := &volumev1.ListSnapshotsResponse{}
	for _, id := range m.snaps {
		res.Snapshots = append(res.Snapshots, &volumev1.VolumeSnapshot{SnapshotId: id})
	}
	return connect.NewResponse(res), nil
}

func (m *machine) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	return connect.NewResponse(&volumev1.GetResponse{Volume: &volumev1.Volume{VolumeId: req.Msg.VolumeId}}), nil
}

// Delete is that of v/zfs with deleteSnapshotsWithVolume: snapshots are part of
// a volume and go with it, unless who deletes it wants them kept.
func (m *machine) Delete(_ context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	if len(m.snaps) > 0 && req.Msg.KeepSnapshots {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("it has snapshots"))
	}
	m.snaps, m.gone = nil, true
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (m *machine) Detach(context.Context, *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

// drivers is the volume driver of each machine.
type drivers struct {
	Components
	on map[string]*machine
}

func (d drivers) Volume(id string) (volumev1connect.VolumeServiceClient, error) {
	node, _, _ := ParseAgentID(id)
	return d.on[node], nil
}

func (d drivers) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return nil, nil
}

// machines are those there are.
type machines struct {
	Machines
	on   map[string]*machine
	none string // this one runs no such driver
}

func (d machines) List() []placement.Node {
	out := []placement.Node{{ID: placement.Server}}
	for id := range d.on {
		if id != "" {
			out = append(out, placement.Node{ID: id})
		}
	}
	return out
}

func (d machines) Health([]string) map[string]placement.Health { return nil }
func (d machines) Reach(string) error                          { return nil }

func (d machines) Instance(_ context.Context, node, _, _ string) error {
	if node == d.none {
		return ErrNoComponent
	}
	return nil
}

// bookOf is an empty book of the machines volumes are on.
func bookOf(t *testing.T) *placement.Book {
	t.Helper()
	st, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: config.NewResolver(config.NewMemStore(), nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	book := placement.NewBook(st)
	if err := book.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	return book
}

func (m *machine) SnapshotGroup(_ context.Context, req *connect.Request[volumev1.SnapshotGroupRequest]) (*connect.Response[volumev1.SnapshotGroupResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return nil, connect.NewError(connect.CodeResourceExhausted, context.DeadlineExceeded)
	}
	res := &volumev1.SnapshotGroupResponse{}
	for _, s := range req.Msg.Snapshots {
		m.snaps = append(m.snaps, s.SnapshotId)
		res.Snapshots = append(res.Snapshots, &volumev1.VolumeSnapshot{SnapshotId: s.SnapshotId, VolumeId: s.VolumeId})
	}
	return connect.NewResponse(res), nil
}

func (m *machine) DeleteSnapshot(_ context.Context, req *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snaps = slices.DeleteFunc(m.snaps, func(id string) bool { return id == req.Msg.SnapshotId })
	return connect.NewResponse(&volumev1.DeleteSnapshotResponse{}), nil
}

// TestSnapshotGroupOverMachines: each machine is asked for its own volumes, the
// answer has the order of the question, and when one fails, none is left.
func TestSnapshotGroupOverMachines(t *testing.T) {
	ctx, book := t.Context(), bookOf(t)
	if _, err := book.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: "env/b", EnvironmentID: "env", ResourceID: "b", Node: "nd_a", State: placement.LeaseReady}, placement.LeaseDetail{Driver: "dir"}); err != nil {
		t.Fatal(err)
	}
	here, there := &machine{}, &machine{}
	c := &fleetVolumes{VolumeServiceClient: here, f: &Fleet{Book: book}, name: "dir", raw: func(string) (volumeClient, error) { return there, nil }}
	ask := func() (*connect.Response[volumev1.SnapshotGroupResponse], error) {
		return c.SnapshotGroup(ctx, connect.NewRequest(&volumev1.SnapshotGroupRequest{Snapshots: []*volumev1.SnapshotRequest{
			{VolumeId: "env/a", SnapshotId: "s1"}, {VolumeId: "env/b", SnapshotId: "s2"}, {VolumeId: "env/c", SnapshotId: "s3"}}}))
	}
	there.fail = true
	if _, err := ask(); connect.CodeOf(err) != connect.CodeResourceExhausted || len(here.snaps) != 0 {
		t.Fatalf("one machine failed: %v, and the other one kept %v", err, here.snaps)
	}
	there.fail = false
	res, err := ask()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range res.Msg.Snapshots {
		got = append(got, s.VolumeId+"="+s.SnapshotId)
	}
	if !slices.Equal(got, []string{"env/a=s1", "env/b=s2", "env/c=s3"}) || !slices.Equal(here.snaps, []string{"s1", "s3"}) || !slices.Equal(there.snaps, []string{"s2"}) || res.Msg.SpreadMs < 1 {
		t.Fatalf("answer %v with %d ms, here %v, there %v", got, res.Msg.SpreadMs, here.snaps, there.snaps)
	}
}

// TestSnapshotOnEveryMachine: a volume that moved away leaves its snapshots, on
// a machine that may hold no volume any more. One that does not answer may have
// what is missing; one without the driver has nothing.
func TestSnapshotOnEveryMachine(t *testing.T) {
	ctx := t.Context()
	m := map[string]*machine{"": {snaps: []string{"s1"}}, "nd_a": {snaps: []string{"s2"}}, "nd_b": {silent: true}}
	c := func(none string) *fleetVolumes {
		return &fleetVolumes{VolumeServiceClient: m[""], f: &Fleet{Book: bookOf(t), Machines: machines{on: m, none: none}, Config: config.NewResolver(config.NewMemStore(), nil)}, name: "zfs", raw: drivers{on: m}.Volume}
	}
	res, err := c("nd_b").ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{}))
	if err != nil || len(res.Msg.Snapshots) != 2 {
		t.Fatalf("%v %v", res, err)
	}
	for _, x := range []struct{ id, none, on, says string }{
		{"s1", "", "", ""}, {"s2", "", "nd_a", ""}, {"s2", "nd_b", "nd_a", ""}, {"s3", "nd_b", "", ""}, {"s3", "", "", "one did not"},
	} {
		_, on, err := c(x.none).withSnapshot(ctx, x.id)
		if on != x.on || (err == nil) != (x.says == "") || err != nil && (!strings.Contains(err.Error(), x.says) || connect.CodeOf(err) != connect.CodeUnavailable) {
			t.Errorf("%+v is on %q: %v", x, on, err)
		}
	}
	removed := c("")
	removed.raw = func(id string) (volumeClient, error) {
		if node, _, _ := ParseAgentID(id); node == "nd_b" {
			return nil, fmt.Errorf("its node was removed from Kild: %w", component.ErrNotFound)
		}
		return drivers{on: m}.Volume(id)
	}
	if _, on, err := removed.withSnapshot(ctx, "s3"); on != "" || err != nil {
		t.Errorf("what was on a machine that is no part of Kild any more is looked for on %q: %v", on, err)
	}
}

// TestOldCopyWithSnapshots: what a move left behind stays while it has snapshots,
// which is no error, and goes after them.
func TestOldCopyWithSnapshots(t *testing.T) {
	ctx, book := t.Context(), bookOf(t)
	on := map[string]*machine{"": {}, "nd_a": {snaps: []string{"s1"}}, "nd_b": {}}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	e := &Engine{comps: drivers{on: on}, cfg: cfg, log: slog.New(slog.DiscardHandler), fleet: &Fleet{Book: book, Machines: machines{on: on}, Config: cfg}}
	if _, err := book.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: "env/a", EnvironmentID: "env", ResourceID: "a", Node: "nd_b", State: placement.LeaseReady},
		placement.LeaseDetail{Driver: "zfs", Kept: []placement.Kept{{Node: "nd_a", Until: time.Now().Add(-time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	kept := func() int {
		if err := e.dropOldCopies(ctx); err != nil {
			t.Fatal(err)
		}
		l, _ := book.Lease("env/a")
		return len(placement.ReadLease(l).Kept)
	}
	if n := kept(); n != 1 || on["nd_a"].gone {
		t.Fatalf("%d are kept, deleted: %t", n, on["nd_a"].gone)
	}
	on["nd_a"].snaps = nil
	if n := kept(); n != 0 || !on["nd_a"].gone || on["nd_b"].gone {
		t.Fatalf("%d are kept: %+v", n, on)
	}
}

// TestDeletedVolumeKeepsOldSnapshots: a volume had moved, and the snapshots of
// points are on the machine it came from. Who deletes it and wants them kept
// gets that there too, also when that machine is away just then. The rest of the
// volume goes after them. A person's deletion follows the driver's option.
func TestDeletedVolumeKeepsOldSnapshots(t *testing.T) {
	for _, keep := range []bool{true, false} {
		for _, away := range []bool{false, true} {
			ctx, book := t.Context(), bookOf(t)
			on := map[string]*machine{"": {}, "nd_a": {snaps: []string{"s1"}}, "nd_b": {}}
			cfg := config.NewResolver(config.NewMemStore(), nil)
			fleet := &Fleet{Book: book, Machines: machines{on: on}, Config: cfg}
			e := &Engine{comps: drivers{on: on}, cfg: cfg, log: slog.New(slog.DiscardHandler), fleet: fleet}
			if _, err := book.Take(ctx, store.VolumeLease{}, store.VolumeLease{Volume: "env/a", EnvironmentID: "env", ResourceID: "a", Node: "nd_b", State: placement.LeaseReady},
				placement.LeaseDetail{Driver: "zfs", Kept: []placement.Kept{{Node: "nd_a"}}}); err != nil {
				t.Fatal(err)
			}
			silent := away
			c := &fleetVolumes{VolumeServiceClient: on[""], f: fleet, name: "zfs", raw: func(id string) (volumeClient, error) {
				if node, _, _ := ParseAgentID(id); silent && node == "nd_a" {
					return nil, connect.NewError(connect.CodeUnavailable, errors.New("no answer"))
				}
				return drivers{on: on}.Volume(id)
			}}
			if _, err := c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: "env/a", KeepSnapshots: keep})); err != nil || !on["nd_b"].gone {
				t.Fatalf("deleted: %t, %v", on["nd_b"].gone, err)
			}
			look := func() {
				t.Helper()
				for from := time.Now().Round(0); !time.Now().Round(0).After(from); { // its time to stay is over with the next tick of the clock
					time.Sleep(time.Millisecond)
				}
				if err := e.dropOldCopies(ctx); err != nil {
					t.Fatal(err)
				}
			}
			silent = false
			look()
			if on["nd_a"].gone == keep || len(on["nd_a"].snaps) == 0 == keep || len(book.Gone()) == 0 == keep {
				t.Fatalf("keep them %t, away %t: the old copy is gone: %t, with the snapshots %q, noted %+v", keep, away, on["nd_a"].gone, on["nd_a"].snaps, book.Gone())
			}
			if on["nd_a"].snaps = nil; keep { // the points are gone
				look()
			}
			if !on["nd_a"].gone || len(book.Gone()) != 0 {
				t.Fatalf("away %t: left of it: %+v", away, book.Gone())
			}
		}
	}
}
