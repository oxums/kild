package zfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/cow"
)

// runner records commands and answers from a table keyed by the command line.
type runner struct {
	cmds    []string
	answers map[string]string // command line → stdout
	errs    map[string]string // command line → stderr of a failure
}

func (r *runner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	r.cmds = append(r.cmds, line)
	if e, ok := r.errs[line]; ok {
		return nil, &cow.CmdError{Cmd: line, Stderr: e, Err: errors.New("exit status 1")}
	}
	return []byte(r.answers[line]), nil
}

const (
	listParent = "zfs list -H -p -t snapshot -o name,used,referenced,defer_destroy,clones -s createtxg -r tank/kild"
	listV1     = "zfs list -H -p -t snapshot -o name,used,referenced,defer_destroy,clones -s createtxg -d 1 tank/kild/v1"
	mountV1    = "zfs list -H -p -o mountpoint tank/kild/v1"
)

func newTest(deleteSnaps bool) (*backend, *runner) {
	r := &runner{answers: map[string]string{}, errs: map[string]string{}}
	b := newBackend(Config{ParentDataset: "tank/kild", DeleteSnapshotsWithVolume: deleteSnaps}, "/r", r.run)
	b.look = func(s string) (string, error) { return "/sbin/" + s, nil }
	b.fileExist = func(p string) bool { return p == "/sys/module/zfs" }
	b.readFile = func(string) ([]byte, error) { return nil, errors.New("none") }
	return b, r
}

func wantCmds(t *testing.T, r *runner, want ...string) {
	t.Helper()
	if strings.Join(r.cmds, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(r.cmds, "\n"), strings.Join(want, "\n"))
	}
}

func TestCreateResizeUsage(t *testing.T) {
	b, r := newTest(false)
	ctx := context.Background()
	r.answers["zfs list -H -p -o referenced tank/kild/v1"] = "12345\n"
	if err := b.CreateData(ctx, "v1", "/r/v1/data", 1<<30); err != nil {
		t.Fatal(err)
	}
	if err := b.SetSize(ctx, "v1", "/r/v1/data", 2<<30); err != nil {
		t.Fatal(err)
	}
	used, ok, err := b.Usage(ctx, "v1", "/r/v1/data")
	if err != nil || !ok || used != 12345 {
		t.Fatalf("Usage = %d %v %v, want 12345", used, ok, err)
	}
	wantCmds(t, r,
		"zfs create -o mountpoint=/r/v1/data -o refquota=1073741824 tank/kild/v1",
		"zfs set refquota=2147483648 tank/kild/v1",
		"zfs list -H -p -o referenced tank/kild/v1")
}

// TestMount: a dataset that is not mounted leaves an empty folder, which must not pass for the volume.
func TestMount(t *testing.T) {
	const asks, mount = "zfs list -H -p -o mounted tank/kild/v1", "zfs mount tank/kild/v1"
	empty, used := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		mounted, path string
		errs          map[string]string
		cmds          []string
		says          string
	}{
		"mounted":        {"yes\n", used, nil, []string{asks}, ""},
		"not mounted":    {"no\n", empty, nil, []string{asks, mount}, ""},
		"no folder":      {"no\n", filepath.Join(empty, "gone"), nil, []string{asks, mount}, ""},
		"meanwhile":      {"no\n", empty, map[string]string{mount: "cannot mount 'tank/kild/v1': filesystem already mounted"}, []string{asks, mount}, ""},
		"no key":         {"no\n", empty, map[string]string{mount: "cannot mount 'tank/kild/v1': encryption key not loaded"}, []string{asks, mount}, "zfs load-key -r tank/kild"},
		"written beside": {"no\n", used, nil, []string{asks}, "sudo mv " + used},
		"gone":           {"", empty, map[string]string{asks: "cannot open 'tank/kild/v1': dataset does not exist"}, []string{asks}, "restore a backup"},
	} {
		t.Run(name, func(t *testing.T) {
			b, r := newTest(false)
			r.answers[asks], r.errs = c.mounted, c.errs
			err := b.Mount(t.Context(), "v1", c.path)
			if (err == nil) != (c.says == "") || err != nil && (!strings.Contains(err.Error(), c.says) || connect.CodeOf(err) != connect.CodeFailedPrecondition) {
				t.Errorf("%v, want %q", err, c.says)
			}
			wantCmds(t, r, c.cmds...)
		})
	}
}

func TestDeleteRefusedWithSnapshots(t *testing.T) {
	b, r := newTest(false)
	r.answers[mountV1] = "/r/v1/data\n"
	r.answers[listV1] = "tank/kild/v1@s1\t100\t200\toff\t-\ntank/kild/v1@s2\t100\t200\ton\ttank/kild/c1\n"
	err := b.DeleteData(context.Background(), "v1", "/r/v1/data", false)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "s1") || strings.Contains(err.Error(), "s2") {
		t.Fatalf("Delete with a live snapshot: %v, want FailedPrecondition naming s1 only (s2 is deferred)", err)
	}
	wantCmds(t, r, mountV1, listV1)

	b, r = newTest(true) // who asks for it keeps them, whatever a person set for volumes they delete
	r.answers[mountV1], r.answers[listV1] = "/r/v1/data\n", "tank/kild/v1@s1\t100\t200\toff\t-\n"
	if err := b.DeleteData(context.Background(), "v1", "/r/v1/data", true); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "s1") || strings.Contains(err.Error(), "deleteSnapshotsWithVolume") {
		t.Fatalf("Delete that keeps snapshots: %v", err)
	}
	wantCmds(t, r, mountV1, listV1)
}

func TestDeletePromotesNewestClone(t *testing.T) {
	b, r := newTest(false)
	r.answers[mountV1] = "/r/v1/data\n"
	// s1 and s2 deferred (deleted while clones depend on them); c2 hangs off the newer one.
	r.answers[listV1] = "tank/kild/v1@s1\t1\t2\ton\ttank/kild/c1\ntank/kild/v1@s2\t1\t2\ton\ttank/kild/c2a,tank/kild/c2b\n"
	if err := b.DeleteData(context.Background(), "v1", "/r/v1/data", false); err != nil {
		t.Fatal(err)
	}
	wantCmds(t, r, mountV1, listV1, "zfs promote tank/kild/c2b", "zfs destroy -r tank/kild/v1")
}

func TestDeleteWithSnapshotsWhenAllowed(t *testing.T) {
	b, r := newTest(true)
	r.answers[mountV1] = "/r/v1/data\n"
	r.answers[listV1] = "tank/kild/v1@s1\t1\t2\toff\t\n"
	if err := b.DeleteData(context.Background(), "v1", "/r/v1/data", false); err != nil {
		t.Fatal(err)
	}
	wantCmds(t, r, mountV1, listV1, "zfs destroy -r tank/kild/v1")
}

func TestDeleteLeavesForeignDataset(t *testing.T) {
	b, r := newTest(true)
	r.answers[mountV1] = "/srv/important\n"
	if err := b.DeleteData(context.Background(), "v1", "/r/v1/data", false); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Delete of a dataset mounted elsewhere: %v, want FailedPrecondition", err)
	}
	wantCmds(t, r, mountV1)
	r.cmds = nil
	r.errs[mountV1] = "cannot open 'tank/kild/v1': dataset does not exist"
	if err := b.DeleteData(context.Background(), "v1", "/r/v1/data", false); err != nil {
		t.Fatalf("Delete of a missing dataset: %v, want success (idempotent)", err)
	}
}

func TestSnapshotsLiveAndDelete(t *testing.T) {
	b, r := newTest(false)
	ctx := context.Background()
	// s1 moved to r1 by a Restore's promote; s2 deferred; s9 not ours (pool-wide recursive snapshot).
	r.answers[listParent] = "tank/kild/r1@s1\t10\t20\toff\t-\ntank/kild/v1@s2\t1\t2\ton\ttank/kild/c1\ntank/kild@s9\t0\t0\toff\t-\n"
	recs := []*cow.Record{{SnapshotID: "s1"}, {SnapshotID: "s2"}, {SnapshotID: "s9"}, {SnapshotID: "s3"}}
	live, err := b.Live(ctx, recs)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live["s1"] != (cow.Sizes{Used: 10, Referenced: 20}) {
		t.Fatalf("Live = %v, want only s1 with its sizes", live)
	}
	for _, id := range []string{"s1", "s2", "s3"} {
		if err := b.DeleteSnapshot(ctx, id, "tank/kild/v1@"+id); err != nil {
			t.Fatal(err)
		}
	}
	wantCmds(t, r, listParent, listParent, "zfs destroy -d tank/kild/r1@s1", listParent, listParent)
}

// TestSnapshotGroup: one command, because ZFS takes everything one command names in one step.
func TestSnapshotGroup(t *testing.T) {
	b, r := newTest(false)
	ctx := context.Background()
	recs := []*cow.Record{{SnapshotID: "s1", VolumeID: "v1"}, {SnapshotID: "s2", VolumeID: "v2"}}
	if err := b.SnapshotGroup(ctx, recs); err != nil || recs[0].Ref != "tank/kild/v1@s1" || recs[1].Ref != "tank/kild/v2@s2" {
		t.Fatalf("SnapshotGroup: %v, references %s and %s", err, recs[0].Ref, recs[1].Ref)
	}
	wantCmds(t, r, "zfs snapshot tank/kild/v1@s1 tank/kild/v2@s2")
}

// TestTotal: what is free is a part of the pool, or of what a quota on Kild's dataset leaves of it.
func TestTotal(t *testing.T) {
	const asks = "zfs list -H -p -o used,available tank tank/kild"
	for name, c := range map[string]struct {
		answer string
		want   uint64
	}{
		"the pool":                {"300\t700\n100\t700\n", 1000},
		"a quota":                 {"300\t700\n100\t50\n", 150},
		"a quota that is used up": {"300\t700\n100\t0\n", 100},
		"no numbers":              {"-\t-\n", 0},
		"no answer":               {"", 0},
	} {
		t.Run(name, func(t *testing.T) {
			b, r := newTest(false)
			if r.answers[asks] = c.answer; c.answer == "" {
				r.errs[asks] = "cannot open 'tank': no such pool"
			}
			if n := b.Total(t.Context()); n != c.want {
				t.Errorf("%d bytes, want %d", n, c.want)
			}
			wantCmds(t, r, asks)
		})
	}
}

func TestCloneAndRestore(t *testing.T) {
	b, r := newTest(false)
	ctx := context.Background()
	r.answers[listParent] = "tank/kild/v1@s1\t1\t2\toff\t-\n"
	rec := &cow.Record{SnapshotID: "s1"}
	if err := b.Clone(ctx, rec, "c1", "/r/c1/data", 1<<20, false); err != nil {
		t.Fatal(err)
	}
	if err := b.Clone(ctx, rec, "r1", "/r/r1/data", 1<<20, true); err != nil {
		t.Fatal(err)
	}
	r.errs["zfs promote tank/kild/r2"] = "cannot promote: out of space"
	if err := b.Clone(ctx, rec, "r2", "/r/r2/data", 1<<20, true); err == nil || !strings.Contains(err.Error(), "out of space") {
		t.Fatalf("Restore with a failing promote: %v", err)
	}
	wantCmds(t, r,
		listParent, "zfs clone -o mountpoint=/r/c1/data -o refquota=1048576 tank/kild/v1@s1 tank/kild/c1",
		listParent, "zfs clone -o mountpoint=/r/r1/data -o refquota=1048576 tank/kild/v1@s1 tank/kild/r1", "zfs promote tank/kild/r1",
		listParent, "zfs clone -o mountpoint=/r/r2/data -o refquota=1048576 tank/kild/v1@s1 tank/kild/r2", "zfs promote tank/kild/r2", "zfs destroy tank/kild/r2")
	if err := b.Clone(ctx, &cow.Record{SnapshotID: "gone"}, "c2", "/r/c2/data", 1, false); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Clone of a snapshot ZFS lost: %v, want NotFound", err)
	}
}

func TestSetupErrors(t *testing.T) {
	ctx := context.Background()
	b, _ := newTest(false)
	b.fileExist = func(string) bool { return false }
	b.readFile = func(p string) ([]byte, error) {
		if p == "/proc/sys/kernel/osrelease" {
			return []byte("5.15.90.1-microsoft-standard-WSL2+\n"), nil
		}
		return []byte("nodev\tproc\n"), nil
	}
	if err := b.setup(ctx, false); err == nil || !strings.Contains(err.Error(), "WSL2") {
		t.Fatalf("setup on WSL without zfs: %v", err)
	}
	b, _ = newTest(false)
	b.look = func(string) (string, error) { return "", errors.New("not found") }
	if err := b.setup(ctx, false); err == nil || !strings.Contains(err.Error(), hostreq.ZFS.Fix()) {
		t.Fatalf("setup without zfs tools: %v", err)
	}
	b, r := newTest(false)
	r.errs["zfs list -H -p -o name tank/kild"] = "cannot open 'tank/kild': dataset does not exist"
	if err := b.setup(ctx, false); err == nil || !strings.Contains(err.Error(), "sudo zfs create -p tank/kild") {
		t.Fatalf("setup without the parent: %v", err)
	}
	r.cmds = nil
	if err := b.setup(ctx, true); err != nil {
		t.Fatalf("setup with createParent: %v", err)
	}
	wantCmds(t, r, "zfs list -H -p -o name tank/kild", "zfs create -p tank/kild")
	b.parent = ""
	if err := b.setup(ctx, true); err == nil || !strings.Contains(err.Error(), "parentDataset is empty") {
		t.Fatalf("setup without parentDataset: %v", err)
	}
}
