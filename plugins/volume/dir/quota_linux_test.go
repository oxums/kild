//go:build linux

package dir

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// TestProjectQuota proves two volumes in one size group can't exceed the
// group's max together, on a loop-mounted filesystem with project quotas.
// Root only; set KILD_TEST_PRJQUOTA=xfs (needs xfsprogs) or ext4 (needs a
// kernel with CONFIG_QFMT_V2, which WSL's lacks).
func TestProjectQuota(t *testing.T) {
	fstype := os.Getenv("KILD_TEST_PRJQUOTA")
	if fstype == "" || os.Geteuid() != 0 {
		t.Skip("set KILD_TEST_PRJQUOTA=ext4|xfs and run as root")
	}
	base := "/var/lib/kild-runtime-quota-" + fstype
	img, mnt := base+"/disk.img", base+"/mnt"
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	if err := os.MkdirAll(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	var loopDev string
	t.Cleanup(func() {
		_ = exec.Command("umount", mnt).Run()
		if loopDev != "" {
			_ = exec.Command("losetup", "-d", loopDev).Run()
		}
		_ = os.RemoveAll(base)
	})
	run("truncate", "-s", "320M", img)
	if fstype == "xfs" {
		run("mkfs.xfs", "-q", img)
	} else {
		run("mkfs.ext4", "-q", "-O", "project,quota", img)
	}
	out, err := exec.Command("losetup", "--find", "--show", img).Output()
	if err != nil {
		t.Fatalf("losetup: %v", err)
	}
	loopDev = string(bytes.TrimSpace(out))
	run("mount", "-o", "prjquota", loopDev, mnt)

	d := &driver{env: &sdk.Env{Logger: slog.Default()}, opts: Options{ID: ID}, usage: map[string]usageEntry{}}
	cfg, _ := json.Marshal(map[string]any{"root": mnt + "/volumes", "minFreeGiB": 0, "usageCacheSeconds": 0})
	ctx := context.Background()
	if err := d.configure(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if pq, why := d.quota(d.root); pq == nil {
		t.Fatalf("project quotas not detected: %s", why)
	}
	const maxBytes = 8 << 20
	g, err := d.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: "media", MaxBytes: maxBytes}))
	if err != nil {
		t.Fatal(err)
	}
	if !g.Msg.Group.Enforced {
		t.Fatalf("group not enforced: %s", g.Msg.Group.EnforcementDetail)
	}
	// a joins after it was created (retag), b is created in the group.
	for _, id := range []string{"a", "b"} {
		spec := &volumev1.VolumeSpec{VolumeId: id}
		if id == "b" {
			spec.GroupId = "media"
		}
		if _, err := d.Create(ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: spec})); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(DataPath(d.root, "a"), "before-join"), bytes.Repeat([]byte{1}, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: "a", GroupId: "media"})); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(DataPath(d.root, "a"), "five"), bytes.Repeat([]byte{1}, 4<<20), 0o600); err != nil {
		t.Fatalf("a's 4 MiB should fit in the 8 MiB group: %v", err)
	}
	g2, _ := d.GetGroup(ctx, connect.NewRequest(&volumev1.GetGroupRequest{GroupId: "media"}))
	if used := g2.Msg.Group.UsedBytes; used < 5<<20 {
		t.Errorf("group uses %d bytes, want ≥ 5 MiB (a's pre-join file must count after retagging)", used)
	}
	f, err := os.Create(filepath.Join(DataPath(d.root, "b"), "fill"))
	if err != nil {
		t.Fatal(err)
	}
	back := dropSysResource(t)
	var wrote int
	chunk := bytes.Repeat([]byte{2}, 256<<10)
	for wrote < 8<<20 {
		n, werr := f.Write(chunk)
		wrote += n
		if werr == nil {
			werr = f.Sync() // ext4 may only refuse at writeback
		}
		if werr != nil {
			// XFS answers a full project with ENOSPC (so df on the directory
			// shows the limit), ext4 with EDQUOT. The disk itself has 300 MiB free.
			if !errors.Is(werr, syscall.EDQUOT) && !errors.Is(werr, syscall.ENOSPC) {
				_ = f.Close()
				t.Fatalf("b failed with %v, want EDQUOT or ENOSPC", werr)
			}
			break
		}
	}
	_ = f.Close()
	back()
	if wrote >= 8<<20 {
		t.Fatalf("b wrote %d bytes into an 8 MiB group already holding 5 MiB: not enforced", wrote)
	}
	t.Logf("b stopped at %.1f MiB: a+b ≤ 8 MiB", float64(wrote)/(1<<20))

	// Raising the max lets b write again; lowering it below usage is refused.
	if _, err := d.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: "media", MaxBytes: 1 << 20})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("max below usage: got %v, want InvalidArgument", err)
	}
	if _, err := d.PutGroup(ctx, connect.NewRequest(&volumev1.PutGroupRequest{GroupId: "media", MaxBytes: 64 << 20})); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(DataPath(d.root, "b"), "more"), bytes.Repeat([]byte{3}, 4<<20), 0o600); err != nil {
		t.Errorf("after raising the max to 64 MiB: %v", err)
	}
	// Leaving the group frees a from the quota.
	if _, err := d.SetVolumeGroup(ctx, connect.NewRequest(&volumev1.SetVolumeGroupRequest{VolumeId: "a"})); err != nil {
		t.Fatal(err)
	}
	g3, _ := d.GetGroup(ctx, connect.NewRequest(&volumev1.GetGroupRequest{GroupId: "media"}))
	if len(g3.Msg.Group.VolumeIds) != 1 {
		t.Errorf("after a left: members %v, want [b]", g3.Msg.Group.VolumeIds)
	}
}

// dropSysResource makes this goroutine's thread write as a container does: ext4
// lets a process with CAP_SYS_RESOURCE, such as root here, over any quota
// (ignore_hardlimit in the kernel's fs/quota/dquot.c), and containers never have it.
func dropSysResource(t *testing.T) (back func()) {
	t.Helper()
	runtime.LockOSThread()
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var had [2]unix.CapUserData
	if err := unix.Capget(&hdr, &had[0]); err != nil {
		t.Fatal(err)
	}
	less := had
	less[0].Effective &^= 1 << unix.CAP_SYS_RESOURCE
	if err := unix.Capset(&hdr, &less[0]); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := unix.Capset(&hdr, &had[0]); err != nil {
			t.Error(err)
		}
		runtime.UnlockOSThread()
	}
}
