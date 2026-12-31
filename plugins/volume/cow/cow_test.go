package cow_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

func copyDriver() sdk.Factory {
	return cow.New(cow.Options{ID: "v/cow-copy", DisplayName: "Copy", Schema: cow.Schema("Copy", "root", ""),
		Open: func(_ context.Context, _ *sdk.Env, c cow.Common, _ json.RawMessage) (cow.Backend, error) {
			return cow.Copy{Root: c.Root}, nil
		}})
}

// The whole volume suite against the driver with the Copy backend.
func TestConformance(t *testing.T) {
	cfg, _ := json.Marshal(map[string]any{"root": t.TempDir()})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "volume", Config: cfg,
		Definition: component.Definition{ID: "v/cow-copy", Mode: component.ModeInProc, Factory: copyDriver()}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// failing wraps Copy and fails the named calls.
type failing struct {
	cow.Copy
	fail map[string]bool
	live map[string]bool // nil: Copy's answer
}

var errBoom = errors.New("boom")

func (f *failing) Mount(context.Context, string, string) error {
	if f.fail["mount"] {
		return errBoom
	}
	return nil
}

func (f *failing) CreateData(ctx context.Context, id, path string, size uint64) error {
	if f.fail["create"] {
		_ = os.Mkdir(path, 0o755) // a backend that made something, then failed
		return errBoom
	}
	return f.Copy.CreateData(ctx, id, path, size)
}

func (f *failing) Clone(ctx context.Context, rec *cow.Record, id, path string, size uint64, ind bool) error {
	if f.fail["clone"] {
		return errBoom
	}
	return f.Copy.Clone(ctx, rec, id, path, size, ind)
}

func (f *failing) Live(ctx context.Context, recs []*cow.Record) (map[string]cow.Sizes, error) {
	if f.live == nil {
		return f.Copy.Live(ctx, recs)
	}
	out := map[string]cow.Sizes{}
	for _, r := range recs {
		if f.live[r.SnapshotID] {
			out[r.SnapshotID] = cow.Sizes{Used: 1, Referenced: 2}
		}
	}
	return out, nil
}

func (f *failing) Snapshot(ctx context.Context, id, path, snapID string) (string, error) {
	if f.fail["snapshot "+id] {
		return "", errBoom
	}
	return f.Copy.Snapshot(ctx, id, path, snapID)
}

func newDriver(t *testing.T, be cow.Backend) (*cow.Driver, string) {
	t.Helper()
	root := t.TempDir()
	d := cow.NewDriver(cow.Options{ID: "v/test", Open: func(context.Context, *sdk.Env, cow.Common, json.RawMessage) (cow.Backend, error) { return be, nil }},
		&sdk.Env{Logger: slog.New(slog.DiscardHandler)})
	raw, _ := json.Marshal(map[string]any{"root": root, "defaultSizeGiB": 1})
	if err := d.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	return d, root
}

func create(d *cow.Driver, id string) error {
	_, err := d.Create(context.Background(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id}}))
	return err
}

func TestFailedCreateLeavesNothingAndRerunWorks(t *testing.T) {
	f := &failing{fail: map[string]bool{"create": true}}
	d, root := newDriver(t, f)
	f.Root = root
	if err := create(d, "v1"); err == nil {
		t.Fatal("Create succeeded with a failing backend")
	}
	if _, err := os.Stat(filepath.Join(root, "v1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed Create left %s behind: %v", filepath.Join(root, "v1"), err)
	}
	// A crash mid-Create: the directory exists without meta.json.
	if err := os.MkdirAll(filepath.Join(root, "v1", "data", "junk"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.fail = nil
	if err := create(d, "v1"); err != nil {
		t.Fatalf("Create over a half-made volume: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v1", "data", "junk")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the half-made volume's data survived into the new volume")
	}
}

// TestNotMounted: a volume whose data is not there is neither used nor copied.
func TestNotMounted(t *testing.T) {
	f := &failing{}
	d, root := newDriver(t, f)
	f.Root = root
	if err := create(d, "v1"); err != nil {
		t.Fatal(err)
	}
	attach := func() error {
		_, err := d.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "v1", WorkloadId: "w"}))
		return err
	}
	f.fail = map[string]bool{"mount": true}
	if err := attach(); !errors.Is(err, errBoom) {
		t.Errorf("attached: %v", err)
	}
	if err := d.Export(t.Context(), connect.NewRequest(&volumev1.ExportRequest{VolumeId: "v1"}), nil); !errors.Is(err, errBoom) {
		t.Errorf("copied: %v", err)
	}
	f.fail = nil
	if err := attach(); err != nil {
		t.Errorf("mounted again: %v", err)
	}
}

func TestSnapshotsHiddenWhenBackendLostThem(t *testing.T) {
	f := &failing{}
	d, root := newDriver(t, f)
	f.Root = root
	ctx := context.Background()
	if err := create(d, "v1"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		if _, err := d.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "v1", SnapshotId: id})); err != nil {
			t.Fatal(err)
		}
	}
	f.live = map[string]bool{"s2": true} // s1 kept alive only for clones (ZFS destroy -d), or gone
	res, err := d.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Msg.Snapshots; len(got) != 1 || got[0].SnapshotId != "s2" || got[0].UsedBytes != 1 || got[0].ReferencedBytes != 2 {
		t.Fatalf("ListSnapshots = %v, want only s2 with the backend's sizes", got)
	}
	_, err = d.Clone(ctx, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: "s1", Spec: &volumev1.VolumeSpec{VolumeId: "c1"}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Clone of a hidden snapshot: %v, want NotFound", err)
	}
	// Its id is free again.
	if _, err := d.Snapshot(ctx, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: "v1", SnapshotId: "s1"})); err != nil {
		t.Fatalf("Snapshot reusing a vanished snapshot's id: %v", err)
	}
	f.fail = map[string]bool{"clone": true}
	f.live = nil
	_, err = d.Restore(ctx, connect.NewRequest(&volumev1.RestoreRequest{SnapshotId: "s2", Spec: &volumev1.VolumeSpec{VolumeId: "r1"}}))
	if err == nil {
		t.Fatal("Restore succeeded with a failing backend")
	}
	if _, err := os.Stat(filepath.Join(root, "r1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a failed Restore left its volume directory behind")
	}
	_, err = d.Restore(ctx, connect.NewRequest(&volumev1.RestoreRequest{SnapshotId: "s2", Spec: &volumev1.VolumeSpec{VolumeId: "r1", SizeBytes: 1}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Restore smaller than the snapshot's volume: %v, want InvalidArgument", err)
	}
}

func TestGroupsNeedDir(t *testing.T) {
	d, _ := newDriver(t, cow.Copy{})
	_, err := d.Create(context.Background(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "v1", GroupId: "g"}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Create in a group: %v, want InvalidArgument", err)
	}
}

func TestDamagedMetaIsNeverCleared(t *testing.T) {
	d, root := newDriver(t, cow.Copy{})
	keep := filepath.Join(root, "v1", "data", "precious")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "v1", "meta.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := create(d, "v1"); err == nil {
		t.Fatal("Create over a volume with a damaged meta.json succeeded")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("Create deleted the data of a volume whose meta.json is damaged: %v", err)
	}
}

// together is a backend that takes several volumes in one step, as ZFS does.
type together struct{ cow.Copy }

func (together) SnapshotGroup(context.Context, []*cow.Record) error { return nil }

// TestSnapshotAtomic: a database with several volumes needs them from one
// moment, so a driver that takes one after the other does not say it can.
func TestSnapshotAtomic(t *testing.T) {
	for be, want := range map[cow.Backend]bool{&failing{}: false, together{}: true} {
		d, _ := newDriver(t, be)
		res, err := d.GetCapabilities(context.Background(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if c := res.Msg.Capabilities; !c.SnapshotGroup || c.SnapshotAtomic != want {
			t.Errorf("%T: %v, want snapshotAtomic %v", be, c, want)
		}
	}
}

// TestSnapshotGroupAllOrNone: when the second volume can't be copied, the first one's snapshot goes too.
func TestSnapshotGroupAllOrNone(t *testing.T) {
	f := &failing{fail: map[string]bool{"snapshot v2": true}}
	d, root := newDriver(t, f)
	f.Root = root
	for _, id := range []string{"v1", "v2"} {
		if err := create(d, id); err != nil {
			t.Fatal(err)
		}
	}
	group := func() (*connect.Response[volumev1.SnapshotGroupResponse], error) {
		return d.SnapshotGroup(context.Background(), connect.NewRequest(&volumev1.SnapshotGroupRequest{Snapshots: []*volumev1.SnapshotRequest{
			{VolumeId: "v1", SnapshotId: "s1"}, {VolumeId: "v2", SnapshotId: "s2"}}}))
	}
	if _, err := group(); err == nil {
		t.Fatal("a group whose second snapshot fails succeeded")
	}
	left, err := os.ReadDir(cow.SnapshotsDir(root))
	if err != nil && !errors.Is(err, os.ErrNotExist) || len(left) != 0 {
		t.Fatalf("a failed group left %v (%v)", left, err)
	}
	f.fail = nil
	res, err := group()
	if err != nil || len(res.Msg.Snapshots) != 2 || res.Msg.SpreadMs < 1 {
		t.Fatalf("the same group again: %v, %v; want two snapshots and a spread, because this backend takes one after the other", res, err)
	}
}
