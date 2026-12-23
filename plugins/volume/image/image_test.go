package image

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// fake is a Linux host whose mkfs only writes a mark, so everything but the
// real filesystem is tested on every OS.
type fake struct {
	host
	mkfs  func(path string) error
	calls [][]string
}

func newFake() *fake {
	f := &fake{}
	f.mkfs = func(path string) error {
		w, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = w.WriteString("ext4")
		return errors.Join(err, w.Close())
	}
	f.host = host{
		os: "linux",
		run: func(time.Duration) cow.Runner {
			return func(_ context.Context, name string, args ...string) ([]byte, error) {
				f.calls = append(f.calls, append([]string{name}, args...))
				if args[0] == "-V" {
					return nil, nil
				}
				return nil, f.mkfs(args[len(args)-1])
			}
		},
		free:      func(string) (uint64, bool) { return 100 << 30, true },
		allocated: func(os.FileInfo) (uint64, bool) { return 4096, true },
		truncate:  (*os.File).Truncate,
	}
	return f
}

func (f *fake) factory(env *sdk.Env) (*sdk.Plugin, error) { return newWith(env, f.host) }

type fixture struct {
	t    *testing.T
	root string
	c    volumev1connect.VolumeServiceClient
}

func start(t *testing.T, f *fake, root string, extra map[string]any) *fixture {
	t.Helper()
	p, err := f.factory(&sdk.Env{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(t.Context(), config(root, extra)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &fixture{t: t, root: root, c: volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL)}
}

// config is a full configuration, as the core sends it with the schema's defaults filled in.
func config(root string, extra map[string]any) json.RawMessage {
	m := map[string]any{"dir": root, "defaultSizeGiB": 1, "minSizeMiB": 16, "maxSizeGiB": 1024, "minFreeGiB": 1, "bytesPerInode": 16384, "mkfsPath": "mkfs.ext4", "commandTimeoutSeconds": 60}
	for k, v := range extra {
		m[k] = v
	}
	raw, _ := json.Marshal(m)
	return raw
}

func (x *fixture) create(id string, size uint64) (*volumev1.Volume, error) {
	r, err := x.c.Create(x.t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id, SizeBytes: size}}))
	if err != nil {
		return nil, err
	}
	return r.Msg.Volume, nil
}

func (x *fixture) mustCreate(id string, size uint64) *volumev1.Volume {
	x.t.Helper()
	v, err := x.create(id, size)
	if err != nil {
		x.t.Fatal(err)
	}
	return v
}

func (x *fixture) resize(id string, size uint64) (*volumev1.Volume, error) {
	r, err := x.c.Resize(x.t.Context(), connect.NewRequest(&volumev1.ResizeRequest{VolumeId: id, SizeBytes: size}))
	if err != nil {
		return nil, err
	}
	return r.Msg.Volume, nil
}

func (x *fixture) attach(id, workload string, takeOver bool) (*volumev1.Lease, error) {
	r, err := x.c.Attach(x.t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: id, WorkloadId: workload, TakeOver: takeOver}))
	if err != nil {
		return nil, err
	}
	return r.Msg.Lease, nil
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func wantErr(t *testing.T, err error, code connect.Code, parts ...string) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != code {
		t.Fatalf("got %v, want code %s", err, code)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not say %q", err, p)
		}
	}
}

func names(t *testing.T, root string) []string {
	t.Helper()
	es, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestRequirementLint(t *testing.T) {
	for _, p := range require.Lint([]require.Requirement{E2fsprogs}) {
		t.Error(p)
	}
}

func TestImageVolumeGrow(t *testing.T) {
	f := newFake()
	x := start(t, f, t.TempDir(), nil)
	x.mustCreate("v", 64<<20)
	disk := DiskPath(x.root, "v")
	if _, err := x.attach("v", "w", false); err != nil {
		t.Fatal(err)
	}
	made := len(f.calls)
	v, err := x.resize("v", 128<<20+1) // while attached
	if err != nil {
		t.Fatal(err)
	}
	if v.SizeBytes != 129<<20 || fileSize(t, disk) != 129<<20 {
		t.Errorf("grown to %d, file %d, want 129 MiB (whole MiB)", v.SizeBytes, fileSize(t, disk))
	}
	if v.Lease.GetWorkloadId() != "w" {
		t.Errorf("growing lost the lease: %v", v.Lease)
	}
	if b, _ := os.ReadFile(disk); string(b[:4]) != "ext4" {
		t.Error("growing changed the data")
	}
	if len(f.calls) != made {
		t.Errorf("growing ran a program on a disk that a guest has written: %v", f.calls[made:])
	}
	_, err = x.resize("v", 64<<20)
	wantErr(t, err, connect.CodeInvalidArgument, "only grow", "129 MiB", "copy the data")
	_, err = x.resize("v", 2<<40)
	wantErr(t, err, connect.CodeInvalidArgument, "2 TiB", "maxSizeGiB")
	if fileSize(t, disk) != 129<<20 {
		t.Error("a refused resize changed the file")
	}
}

// Create and Resize must never cut the file down to a size that only meta.json knows.
func TestGrowInterrupted(t *testing.T) {
	x := start(t, newFake(), t.TempDir(), nil)
	x.mustCreate("v", 64<<20)
	disk := DiskPath(x.root, "v")
	if err := os.Truncate(disk, 256<<20); err != nil { // grown, and the crash came before meta.json
		t.Fatal(err)
	}
	_, err := x.resize("v", 128<<20)
	wantErr(t, err, connect.CodeInvalidArgument, "256 MiB")
	if v := x.mustCreate("v", 128<<20); v.SizeBytes != 256<<20 {
		t.Errorf("size %d, want the file's", v.SizeBytes)
	}
	if fileSize(t, disk) != 256<<20 {
		t.Fatal("the disk was cut off")
	}
}

func TestCreateIdempotent(t *testing.T) {
	f := newFake()
	x := start(t, f, t.TempDir(), nil)
	v := x.mustCreate("v", 0)
	if v.SizeBytes != 1<<30 || v.Kind != "block" {
		t.Errorf("got %v, want the default size and kind block", v)
	}
	args := f.calls[len(f.calls)-1]
	if !slices.Contains(args, "-m") || !strings.HasSuffix(args[len(args)-1], diskName) {
		t.Errorf("mkfs arguments %v", args)
	}
	x.mustCreate("v", 64<<20) // smaller: the volume stays
	x.mustCreate("v", 0)
	if v := x.mustCreate("v", 2<<30); v.SizeBytes != 2<<30 { // larger: it grows
		t.Errorf("size %d", v.SizeBytes)
	}
	if n := len(f.calls); n != 2 { // -V, then one mkfs
		t.Errorf("mkfs ran again: %v", f.calls)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(DiskPath(x.root, "v")); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode())
		}
	}
}

// TestCreateHoldsNobody: a slow mkfs keeps other volumes from nothing.
func TestCreateHoldsNobody(t *testing.T) {
	f := newFake()
	x := start(t, f, t.TempDir(), nil)
	x.mustCreate("ready", 64<<20)
	begun, done := make(chan struct{}), make(chan struct{})
	mkfs := f.mkfs
	f.mkfs = func(p string) error { close(begun); <-done; return mkfs(p) }
	made := make(chan error, 1)
	go func() { _, err := x.create("slow", 64<<20); made <- err }()
	<-begun
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := x.c.Attach(ctx, connect.NewRequest(&volumev1.AttachRequest{VolumeId: "ready", WorkloadId: "w"})); err != nil {
		t.Error(err)
	}
	_, err := x.c.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: "slow"}))
	wantErr(t, err, connect.CodeNotFound) // not half made
	close(done)
	if err := <-made; err != nil {
		t.Fatal(err)
	}
	if v := x.mustCreate("slow", 0); v.SizeBytes != 64<<20 {
		t.Error(v)
	}
}

func TestCrashLeftovers(t *testing.T) {
	root := t.TempDir()
	x := start(t, newFake(), root, nil)
	x.mustCreate("keep", 64<<20)
	for _, n := range []string{".creating-v-1", ".deleting-v-2"} {
		if err := os.MkdirAll(filepath.Join(root, n), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, n, diskName), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := x.c.List(t.Context(), connect.NewRequest(&volumev1.ListRequest{}))
	if err != nil || len(l.Msg.Volumes) != 1 {
		t.Fatalf("list %v, %v: want only keep", l, err)
	}
	x = start(t, newFake(), root, nil) // the restart after the crash
	if got := names(t, root); !slices.Equal(got, []string{"keep"}) {
		t.Errorf("left after a restart: %v", got)
	}
	x.mustCreate("v", 64<<20)
}

// A disk that is gone must not be replaced by an empty one without a word; deleting still works.
func TestDiskGone(t *testing.T) {
	x := start(t, newFake(), t.TempDir(), nil)
	x.mustCreate("v", 64<<20)
	if _, err := x.attach("v", "w", false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(DiskPath(x.root, "v")); err != nil {
		t.Fatal(err)
	}
	_, err := x.create("v", 64<<20)
	wantErr(t, err, connect.CodeDataLoss, "backup")
	if _, err := x.c.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: "v", WorkloadId: "w"})); err != nil {
		t.Fatal(err)
	}
	if _, err := x.c.Delete(t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: "v"})); err != nil {
		t.Fatal(err)
	}
}

func TestDiskFull(t *testing.T) {
	f := newFake()
	free := uint64(100 << 30)
	f.free = func(string) (uint64, bool) { return free, true }
	x := start(t, f, t.TempDir(), nil)

	f.mkfs = func(string) error {
		free = 3 << 20
		return &cow.CmdError{Cmd: "mkfs.ext4", Stderr: "mkfs.ext4: No space left on device while writing out and closing file system", Err: errors.New("exit status 1")}
	}
	_, err := x.create("v", 64<<20)
	wantErr(t, err, connect.CodeResourceExhausted, "3 MiB free", "64 MiB", x.root)
	if got := names(t, x.root); len(got) != 0 {
		t.Errorf("a failed create left %v", got)
	}

	_, err = x.create("v", 64<<20)
	wantErr(t, err, connect.CodeResourceExhausted, "minFreeGiB", "3 MiB")

	free = 100 << 30
	r, err := x.c.Validate(t.Context(), connect.NewRequest(&volumev1.ValidateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "v", SizeBytes: 200 << 30}}))
	if err != nil || len(r.Msg.Diagnostics.Warnings) != 1 || r.Msg.Diagnostics.Warnings[0].Code != "overcommit" {
		t.Errorf("more than the disk has: %v, %v", r, err)
	}
}

func TestTooLargeForOneFile(t *testing.T) {
	f := newFake()
	f.truncate = func(w *os.File, size int64) error {
		if size > 1<<30 {
			return &fs.PathError{Op: "truncate", Path: w.Name(), Err: syscall.EFBIG}
		}
		return w.Truncate(size)
	}
	x := start(t, f, t.TempDir(), nil)
	_, err := x.create("big", 2<<30)
	wantErr(t, err, connect.CodeInvalidArgument, "2 GiB", "XFS")
	if got := names(t, x.root); len(got) != 0 {
		t.Errorf("left %v", got)
	}
	_, err = x.create("small", 1<<20)
	wantErr(t, err, connect.CodeInvalidArgument, "minSizeMiB", "16 MiB")
}

func TestLeaseSingleWriter(t *testing.T) {
	root := t.TempDir()
	x := start(t, newFake(), root, nil)
	x.mustCreate("v", 64<<20)
	l1, err := x.attach("v", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = x.attach("v", "b", false)
	wantErr(t, err, connect.CodeFailedPrecondition, "single writer", "workload a")
	_, err = x.attach("v", "", false)
	wantErr(t, err, connect.CodeInvalidArgument, "workload id")
	x = start(t, newFake(), root, nil) // the agent restarts
	l2, err := x.attach("v", "b", true)
	if err != nil || l2.Generation != l1.Generation+1 {
		t.Fatalf("take over: %v, %v", l2, err)
	}
	// What a backend checks before it opens the disk.
	m, err := dir.ReadMeta(root, "v")
	if err != nil || m.Lease == nil || m.Lease.WorkloadID != "b" || m.Lease.Generation != l2.Generation {
		t.Errorf("meta.json %+v, %v", m, err)
	}
}

// A volume that was given to another machine stays closed here until a newer decision reopens it.
func TestFence(t *testing.T) {
	x := start(t, newFake(), t.TempDir(), nil)
	x.mustCreate("v", 64<<20)
	attach := func(fence uint64, reopen bool) error {
		_, err := x.c.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "v", WorkloadId: "w", Fence: fence, Reopen: reopen}))
		return err
	}
	if err := attach(1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.c.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: "v", Fence: 2})); err != nil {
		t.Fatal(err)
	}
	wantErr(t, attach(1, true), connect.CodeFailedPrecondition, "is older than the last time")
	wantErr(t, attach(2, false), connect.CodeFailedPrecondition, "moved to another machine")
	_, err := x.resize("v", 128<<20)
	wantErr(t, err, connect.CodeFailedPrecondition, "moved to another machine")
	if v := x.mustCreate("v", 128<<20); v.SizeBytes != 64<<20 || !v.Closed {
		t.Errorf("a closed volume changed: %v", v)
	}
	if err := attach(3, true); err != nil {
		t.Fatal(err)
	}
}

func TestSymlinkRefused(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	x := start(t, newFake(), root, nil)
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.mustCreate("disk", 64<<20)
	if err := os.Remove(DiskPath(root, "disk")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, DiskPath(root, "disk")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	_, err := x.resize("disk", 1<<30)
	wantErr(t, err, connect.CodeInternal, "follows no links")

	// A whole volume elsewhere.
	x.mustCreate("real", 64<<20)
	moved := filepath.Join(outside, "moved")
	if err := os.Rename(filepath.Join(root, "real"), moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, filepath.Join(root, "real")); err != nil {
		t.Fatal(err)
	}
	_, err = x.create("real", 128<<20)
	wantErr(t, err, connect.CodeInternal, "follows no links")
	_, err = x.attach("real", "w", false)
	wantErr(t, err, connect.CodeInternal, "follows no links")
	if fileSize(t, victim) != 4 || fileSize(t, filepath.Join(moved, diskName)) != 64<<20 {
		t.Error("a file outside the volume directory was changed")
	}
}

func TestUsageSparse(t *testing.T) {
	x := start(t, newFake(), t.TempDir(), nil)
	x.mustCreate("v", 64<<20)
	u, err := x.c.Usage(t.Context(), connect.NewRequest(&volumev1.UsageRequest{VolumeId: "v"}))
	if err != nil || u.Msg.UsedBytes != 4096 || u.Msg.SizeBytes != 64<<20 || u.Msg.FreeBytes != 100<<30 {
		t.Errorf("usage %v, %v: want the blocks it takes, not its length", u, err)
	}
}

func TestConfigureRefuses(t *testing.T) {
	for _, c := range []struct {
		name  string
		host  func(*fake)
		extra map[string]any
		want  string
	}{
		{"not Linux", func(f *fake) { f.os = "darwin" }, nil, "v/dir"},
		{"no mkfs", func(f *fake) {
			f.run = func(time.Duration) cow.Runner {
				return func(context.Context, string, ...string) ([]byte, error) { return nil, exec.ErrNotFound }
			}
		}, nil, "mkfsPath"},
		{"no sparse files", func(f *fake) { f.allocated = func(fi os.FileInfo) (uint64, bool) { return uint64(fi.Size()), true } }, nil, "no sparse files"},
		{"relative", nil, map[string]any{"dir": "volumes"}, "absolute path"},
		{"default over the largest", nil, map[string]any{"maxSizeGiB": 0.5}, "defaultSizeGiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, root := newFake(), t.TempDir()
			if c.host != nil {
				c.host(f)
			}
			p, err := f.factory(&sdk.Env{Logger: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Configure(t.Context(), config(root, c.extra)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
			if got := names(t, root); len(got) != 0 {
				t.Errorf("left %v", got)
			}
		})
	}
}

// The real mkfs.ext4, where there is one: a valid ext4 that takes nearly no
// space. Only this test reads a filesystem, one no guest has touched.
func TestRealMkfs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs Linux")
	}
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("needs mkfs.ext4 (e2fsprogs)")
	}
	f := &fake{host: host{os: runtime.GOOS, run: cow.Exec, free: cow.StatfsFree, allocated: allocated, truncate: (*os.File).Truncate}}
	x := start(t, f, t.TempDir(), map[string]any{"minFreeGiB": 0})
	x.mustCreate("v", 10<<30)
	b := make([]byte, 2)
	r, err := os.Open(DiskPath(x.root, "v"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := r.ReadAt(b, 1024+0x38); err != nil || b[0] != 0x53 || b[1] != 0xef { // s_magic
		t.Errorf("no ext4 superblock: %x, %v", b, err)
	}
	u, err := x.c.Usage(t.Context(), connect.NewRequest(&volumev1.UsageRequest{VolumeId: "v"}))
	if err != nil {
		t.Fatal(err)
	}
	if u.Msg.UsedBytes == 0 || u.Msg.UsedBytes > 32<<20 {
		t.Errorf("a new volume of 10 GiB takes %d bytes, want a few MiB", u.Msg.UsedBytes)
	}
	t.Logf("a new volume of 10 GiB takes %d KiB", u.Msg.UsedBytes>>10)
}
