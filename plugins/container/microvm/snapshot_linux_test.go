package microvm

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/plugins/volume/cow"
)

// TestSaveGivenUp: Firecracker cannot be told to stop writing. Until it is done,
// the VM is not taken for one that can go on, and its files are left alone.
func TestSaveGivenUp(t *testing.T) {
	if os.Getuid() != 0 && os.Getuid() != os.Getgid() {
		t.Skip("cannot give a file to the group with this user's number")
	}
	dir := t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "api"))
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan struct{})
	var one sync.Mutex // it answers one call at a time
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		one.Lock()
		defer one.Unlock()
		if r.URL.Path == "/snapshot/create" {
			<-written
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	p := exec.Command("sleep", "60")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Process.Kill(); _ = p.Wait() })
	snap := filepath.Join(dir, "snap")
	if err := os.Mkdir(snap, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &firecracker{v: &vmFile{SnapDir: snap, UID: uint32(os.Getuid()), MemoryMiB: 1, SaveMs: 30_000}, cmd: p, gone: make(chan struct{}), api: newFCAPI(filepath.Join(dir, "api"))}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	c := make(chan error, 1)
	go func() { c <- f.Save(ctx, true) }()
	select {
	case err := <-c:
		t.Fatalf("given up while it is written: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	if !exists(filepath.Join(snap, snapMemory)) {
		t.Fatal("deleted while it is written")
	}
	close(written)
	if err := <-c; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(snap); len(es) != 0 {
		t.Fatalf("%v stay", es)
	}
}

// sparse writes a file of 4 MiB with three parts in it, one of them zeros.
func sparse(t *testing.T, p string) []byte {
	t.Helper()
	want := make([]byte, 4<<20)
	_, _ = rand.Read(want[1<<20 : 1<<20+100_000])
	_, _ = rand.Read(want[3<<20+5000 : 3<<20+9000])
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, part := range [][2]int{{1 << 20, 100_000}, {2 << 20, 200_000}, {3<<20 + 4096, 8192}} {
		if _, err := f.WriteAt(want[part[0]:part[0]+part[1]], int64(part[0])); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Truncate(int64(len(want))); err != nil {
		t.Fatal(err)
	}
	return want
}

func TestCopySparse(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	want := sparse(t, a)
	if err := copySparse(t.Context(), a, b); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(b)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("the copy differs", err)
	}
	if used(b) > 1<<20 {
		t.Fatalf("the copy takes %d bytes: its holes were written", used(b))
	}
}

// TestSumFile: digging holes changes neither what is in the file nor its checksum; one changed bit does.
func TestSumFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "memory")
	want := sparse(t, p)
	before, err := sumFile(t.Context(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	full := used(p)
	dug, err := sumFile(t.Context(), p, true)
	if err != nil || dug != before {
		t.Fatal(dug, before, err)
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, want) {
		t.Fatal("digging holes changed the file")
	}
	if used(p) >= full {
		t.Fatalf("%d bytes used before and %d after", full, used(p))
	}
	after, err := sumFile(t.Context(), p, false)
	if err != nil || after != before {
		t.Fatal(after, before, err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteAt([]byte{1}, 2<<20+7); err != nil {
		t.Fatal(err)
	}
	if got, _ := sumFile(t.Context(), p, false); got == before {
		t.Fatal("a changed bit was not seen")
	}
}

// TestSumFileLayout: the same bytes have the same checksum wherever the file has
// its holes, since a filesystem may lay them out anew when it writes the file out.
func TestSumFileLayout(t *testing.T) {
	const page, size = 4 << 10, 20<<20 + 5*4<<10
	want := make([]byte, size)
	for at := range want { // every third page, so that no block begins or ends where its data does
		if at/page%3 == 1 && at>>20%4 != 2 {
			want[at] = byte(at/page + at)
		}
	}
	sums := map[string]int{}
	for _, part := range []int{page, 3 * page, 16 * page, 17 * page, size} {
		p := filepath.Join(t.TempDir(), "memory")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		for at := 0; at < size; at += part {
			if b := want[at:min(at+part, size)]; len(bytes.Trim(b, "\x00")) > 0 {
				if _, err := f.WriteAt(b, int64(at)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := errors.Join(f.Truncate(size), f.Sync(), f.Close()); err != nil {
			t.Fatal(err)
		}
		for _, dig := range []bool{false, true, false} {
			sum, err := sumFile(t.Context(), p, dig)
			if err != nil {
				t.Fatal(err)
			}
			sums[sum]++
		}
		if got, _ := os.ReadFile(p); !bytes.Equal(got, want) {
			t.Fatalf("written %d bytes at a time: digging holes changed the file", part)
		}
	}
	if len(sums) != 1 {
		t.Fatalf("one content has %d checksums: %v", len(sums), sums)
	}
}

// snapSettings are a component's with one template in it.
func snapSettings(t *testing.T) (s *settings, dir string, in container.VMInput, v *vmFile) {
	t.Helper()
	state := t.TempDir()
	s = &settings{stateDir: state, fetch: make(chan struct{}, 1), initrd: "initrd", images: &rootfs{dir: filepath.Join(state, "images"), free: cow.StatfsFree}, tend: tending{busy: map[string]bool{}, bad: map[string]string{}}}
	s.c.SaveTimeoutMs = 10_000
	s.a.firecracker = "firecracker-v1.19.0"
	dir = filepath.Join(state, "checkpoints", "tpl")
	for _, d := range []string{dir, s.vmDir(), s.images.dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	host, build := s.keys()
	meta := snapMeta{Format: snapFormat, Handle: "k-a", Owner: "shop", Template: true, HostKey: host, BuildKey: build, Image: "abc-v1.ext4", VCPUs: 1, MemoryMiB: 256, Sums: map[string]string{}}
	for _, name := range []string{snapMemory, snapState, snapDisk, snapRoot} {
		sparse(t, filepath.Join(dir, name))
		if name != snapRoot {
			sum, err := sumFile(t.Context(), filepath.Join(dir, name), false)
			if err != nil {
				t.Fatal(err)
			}
			meta.Sums[name] = sum
		}
	}
	if err := writeJSON(filepath.Join(dir, snapMetaF), meta); err != nil {
		t.Fatal(err)
	}
	in = container.VMInput{Handle: "k-b", Spec: &containerv1.WorkloadSpec{Labels: map[string]string{"kild.sandbox.environment": "shop"}}, Log: func(string) {}}
	v = &vmFile{Handle: "k-b", Root: filepath.Join(s.images.dir, "abc-v1.ext4"), Disk: s.disk("k-b"), VCPUs: 1, MemoryMiB: 256}
	return s, dir, in, v
}

// TestSnapshotFits: every reason not to go on from memory here, a project's own first (docs/35).
func TestSnapshotFits(t *testing.T) {
	s, dir, in, v := snapSettings(t)
	meta, err := readSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.unfit(meta, v, in.Spec); err != nil {
		t.Fatal(err)
	}
	for want, change := range map[string]func(m *snapMeta, v *vmFile, spec *containerv1.WorkloadSpec){
		"another environment": func(_ *snapMeta, _ *vmFile, spec *containerv1.WorkloadSpec) {
			spec.Labels["kild.sandbox.environment"] = "bank"
		},
		"belongs to another":       func(m *snapMeta, _ *vmFile, spec *containerv1.WorkloadSpec) { m.Owner, spec.Labels = "", nil }, // nobody's is not everybody's
		"is now":                   func(m *snapMeta, _ *vmFile, _ *containerv1.WorkloadSpec) { m.HostKey = "Linux 5.4" },
		"has a network":            func(_ *snapMeta, v *vmFile, _ *containerv1.WorkloadSpec) { v.Netns = "/run/netns/x" },
		"the image changed":        func(_ *snapMeta, v *vmFile, _ *containerv1.WorkloadSpec) { v.Root = "/x/def-v1.ext4" },
		"1 processors and 256 MiB": func(_ *snapMeta, v *vmFile, _ *containerv1.WorkloadSpec) { v.MemoryMiB = 512 },
		"with volumes":             func(_ *snapMeta, v *vmFile, _ *containerv1.WorkloadSpec) { v.Volumes = []vmDisk{{Name: "data"}} },
	} {
		m, vm, spec := meta, *v, &containerv1.WorkloadSpec{Labels: map[string]string{"kild.sandbox.environment": "shop"}}
		change(&m, &vm, spec)
		if err := s.unfit(m, &vm, spec); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// TestSnapshotCorrupt: a changed file is found before a VM starts from it, once
// per start of the machine by reading it and in between by its times.
func TestSnapshotCorrupt(t *testing.T) {
	for _, name := range []string{snapMemory, snapState, snapDisk} {
		s, dir, _, _ := snapSettings(t)
		meta, _ := readSnapshot(dir)
		if err := s.damaged(t.Context(), dir, meta); err != nil {
			t.Fatal(err)
		}
		if !exists(filepath.Join(dir, snapSeen)) {
			t.Fatal("it is read at every start")
		}
		time.Sleep(20 * time.Millisecond) // file times move in steps of up to 10 ms, and it was written just now
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("changed!"), 1<<20+3); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if err := s.damaged(t.Context(), dir, meta); err == nil || !strings.Contains(err.Error(), "its file "+name+" is not what was written") {
			t.Fatal(name, err)
		}
		// The core hears of it: the first look reads the files, the next answer says what it found.
		want, why := []container.VMTemplate{{ID: "tpl", Dir: dir}}, ""
		for range 500 {
			if why = s.tendTo(want, nil)[0].Error; why != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !strings.Contains(why, "is not what was written") {
			t.Fatal(name, why)
		}
	}
}

// TestTemplateDisksLeaveRoom: copies made ahead only save time, so they never fill the disk.
func TestTemplateDisksLeaveRoom(t *testing.T) {
	s, dir, _, _ := snapSettings(t)
	s.cc.PullMinFreeGiB = 1
	left := uint64(1<<30) + 1<<20 + used(filepath.Join(dir, snapDisk))
	s.images.free = func(string) (uint64, bool) { left -= 1 << 20; return left, true } // each copy takes some
	copies := func() int { m, _ := filepath.Glob(filepath.Join(dir, snapCopies, "*.disk")); return len(m) }
	if err := s.fill(t.Context(), dir, 5); err == nil || copies() != 1 {
		t.Fatalf("%d copies with room for one: %v", copies(), err)
	}
}

// TestTemplateDisks: a start takes a copy that waits, and makes its own when there is none.
func TestTemplateDisks(t *testing.T) {
	s, dir, _, v := snapSettings(t)
	if err := s.fill(t.Context(), dir, 2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, snapCopies, "making"), nil, 0o600); err != nil { // cut off
		t.Fatal(err)
	}
	copies := func() int { m, _ := filepath.Glob(filepath.Join(dir, snapCopies, "*")); return len(m) }
	if err := s.fill(t.Context(), dir, 2); err != nil || copies() != 2 {
		t.Fatal(copies(), err)
	}
	want, _ := os.ReadFile(filepath.Join(dir, snapDisk))
	seen := map[uint64]bool{}
	for i := range 3 {
		if err := s.takeDisk(t.Context(), dir, v.Disk); err != nil {
			t.Fatal(err)
		}
		st, err := stamp(v.Disk)
		if err != nil || seen[st.Inode] && i < 2 {
			t.Fatal("two starts got one disk", err)
		}
		seen[st.Inode] = true
		if got, _ := os.ReadFile(v.Disk); !bytes.Equal(got, want) {
			t.Fatal("the disk is not the template's")
		}
		if n := copies(); n != max(0, 1-i) {
			t.Fatalf("%d copies wait after %d starts", n, i+1)
		}
		if err := os.Rename(v.Disk, v.Disk+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.fill(t.Context(), dir, 0); err != nil || copies() != 0 {
		t.Fatal(copies(), err)
	}
}

// TestSnapshotOutlivesItself: a VM keeps the image's disk of a snapshot that is deleted while it runs.
func TestSnapshotOutlivesItself(t *testing.T) {
	s, dir, _, v := snapSettings(t)
	meta, _ := readSnapshot(dir)
	if err := s.resume(v, dir, meta); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v.Root); err != nil || v.Image != "abc-v1.ext4" || !v.Load.Template {
		t.Fatal(v.Root, err)
	}
}

// paused makes the snapshot of snapSettings a paused workload's, with a volume, as Save left it.
func paused(t *testing.T) (m *vms, s *settings, dir string, v vmFile) {
	t.Helper()
	s, dir, _, vm := snapSettings(t)
	m = &vms{log: slog.New(slog.DiscardHandler)}
	m.s.Store(s)
	vol := filepath.Join(s.stateDir, "data.img")
	sparse(t, vol)
	st, err := stamp(vol)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := readSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.Handle, meta.Template, meta.Volumes = vm.Handle, false, []fileStamp{st}
	vm.Volumes, vm.SnapDir = []vmDisk{{Path: vol, Name: "data"}}, s.snaps(vm.Handle)
	if err := errors.Join(os.MkdirAll(vm.SnapDir, 0o700), saveJSON(filepath.Join(dir, snapMetaF), meta), writeJSON(s.config(vm.Handle), vm)); err != nil {
		t.Fatal(err)
	}
	return m, s, dir, *vm
}

// TestResumeKeepsTheDisk: a paused workload's disk is moved, so there is one of
// it. Wherever a resume stops, it is in the snapshot or on its way back to it.
func TestResumeKeepsTheDisk(t *testing.T) {
	m, s, dir, v := paused(t)
	disk := filepath.Join(dir, snapDisk)
	want, err := os.ReadFile(disk)
	if err != nil {
		t.Fatal(err)
	}
	is := func(p, when string) {
		t.Helper()
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s the disk is not at %s: %v", when, p, err)
		}
	}
	if err := os.WriteFile(filepath.Join(v.SnapDir, snapDone), []byte(`{"exit":true}`), 0o600); err != nil { // of a save whose last step was cut off
		t.Fatal(err)
	}
	undo, err := m.Resume(t.Context(), v.Handle, dir)
	if err != nil {
		t.Fatal(err)
	}
	is(v.Disk, "resumed:")
	if m.Saved(v.Handle) {
		t.Fatal("the next save would count as done before it began")
	}
	undo()
	is(disk, "undone:")

	// The component ended in the middle, before the workload went on: the same again works.
	for range 2 {
		if _, err := m.Resume(t.Context(), v.Handle, dir); err != nil {
			t.Fatal(err)
		}
	}
	is(v.Disk, "resumed twice:")

	// It could not note what it does: nothing was moved.
	undoAll := func() { m.Remove(v.Handle); _ = writeJSON(s.config(v.Handle), v) }
	undoAll()
	is(disk, "the workload was deleted, and its snapshot was not:")
	if err := os.Mkdir(s.config(v.Handle)+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resume(t.Context(), v.Handle, dir); err == nil {
		t.Fatal("it resumed without its settings")
	}
	is(disk, "refused:")
	_ = os.Remove(s.config(v.Handle) + ".tmp")

	// It went on, and then the machine stopped: its memory is older than its disk now.
	if _, err := m.Resume(t.Context(), v.Handle, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, snapBegun), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resume(t.Context(), v.Handle, dir); err == nil || !strings.HasSuffix(err.Error(), filesKept) || !strings.Contains(err.Error(), "do not fit together") {
		t.Fatalf("old memory goes on with a newer disk: %v", err)
	}
	m.Sweep(func(string) bool { return false })
	is(disk, "swept:")

	// The core heard that it runs and deleted the snapshot: now the disk is the VM's.
	_ = os.Remove(filepath.Join(dir, snapBegun))
	if err := writeJSON(s.config(v.Handle), v); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resume(t.Context(), v.Handle, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if m.Remove(v.Handle); exists(v.Disk) || exists(s.config(v.Handle)) {
		t.Fatal("a deleted workload's files stay")
	}
}

// TestResumeRefused: what its memory needs is not as it was. Each time the disk stays where it is, and the answer says so.
func TestResumeRefused(t *testing.T) {
	for want, change := range map[string]func(t *testing.T, dir string, v *vmFile, meta *snapMeta){
		"the volume data was changed": func(t *testing.T, _ string, v *vmFile, _ *snapMeta) {
			f, err := os.OpenFile(v.Volumes[0].Path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteAt([]byte("x"), 9)
			if err := errors.Join(err, f.Close(), os.Chtimes(v.Volumes[0].Path, time.Now(), time.Now().Add(time.Minute))); err != nil {
				t.Fatal(err)
			}
		},
		"its volumes are not":           func(_ *testing.T, _ string, v *vmFile, _ *snapMeta) { v.Volumes = nil },
		"is now":                        func(_ *testing.T, _ string, _ *vmFile, m *snapMeta) { m.HostKey = "Linux 5.4" },
		"this machine stopped while":    func(_ *testing.T, _ string, _ *vmFile, m *snapMeta) { m.Used = "this machine stopped while" },
		"another release of Kild wrote": func(_ *testing.T, _ string, _ *vmFile, m *snapMeta) { m.Format = 99 },
		"is not what was written": func(t *testing.T, dir string, _ *vmFile, _ *snapMeta) {
			if err := os.WriteFile(filepath.Join(dir, snapMemory), []byte("zeros"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		m, s, dir, v := paused(t)
		meta, _ := readSnapshot(dir)
		change(t, dir, &v, &meta)
		if err := errors.Join(saveJSON(filepath.Join(dir, snapMetaF), meta), writeJSON(s.config(v.Handle), v)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Resume(t.Context(), v.Handle, dir); err == nil || !strings.Contains(err.Error(), want) || !strings.HasSuffix(err.Error(), filesKept) {
			t.Errorf("%s: %v", want, err)
		}
		if !exists(filepath.Join(dir, snapDisk)) || exists(v.Disk) {
			t.Errorf("%s: the disk was moved", want)
		}
		// And the files start whatever is wrong with the memory.
		in := container.VMInput{Handle: "k-c", Spec: &containerv1.WorkloadSpec{Labels: map[string]string{"kild.sandbox.environment": "shop"}, Snapshot: &containerv1.SnapshotUse{FilesOnly: true}}}
		c := &vmFile{Handle: "k-c", Disk: s.disk("k-c")}
		if err := s.from(t.Context(), c, in, dir); err != nil || !exists(c.Disk) || !exists(c.Root) || c.Load != nil {
			t.Errorf("%s: from its files: %v", want, err)
		}
	}
}

// TestFinishAfterRestart: the machine stopped after a VM had saved itself and
// before that was put away. Its files are kept, and its memory, of which nobody
// knows how much reached the disk, is not trusted.
func TestFinishAfterRestart(t *testing.T) {
	for _, boot := range []string{bootID(), "another"} {
		m, s, dir, v := paused(t)
		v.Root, v.SaveMs = filepath.Join(dir, snapRoot), 1000
		to := filepath.Join(s.stateDir, "checkpoints", "next")
		for _, name := range []string{snapMemory, snapState, snapDisk} {
			if err := os.Rename(filepath.Join(dir, name), filepath.Join(v.SnapDir, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(writeJSON(s.config(v.Handle), v), saveJSON(filepath.Join(v.SnapDir, snapDone), savedFile{Exit: true, Boot: boot})); err != nil {
			t.Fatal(err)
		}
		spec := &containerv1.WorkloadSpec{Labels: map[string]string{"kild.sandbox.environment": "shop"}}
		if _, err := m.Save(t.Context(), v.Handle, to, spec, true); err != nil {
			t.Fatal(err)
		}
		meta, err := readSnapshot(to)
		if err != nil || !exists(filepath.Join(to, snapDisk)) || (meta.Used == "") != (boot == bootID()) {
			t.Fatalf("saved in the run %q: %+v %v", boot, meta, err)
		}
	}
}

// TestSweepKeepsSavedImages: the image's disk of a snapshot counts as used. Deleting it would free nothing, and the next start from the image would write it again.
func TestSweepKeepsSavedImages(t *testing.T) {
	d := t.TempDir()
	r := &rootfs{dir: filepath.Join(d, "images")}
	p, saved := filepath.Join(r.dir, "old-v1.ext4"), filepath.Join(d, snapRoot)
	old := time.Now().Add(-time.Hour)
	if err := errors.Join(os.Mkdir(r.dir, 0o700), os.WriteFile(p, []byte("disk"), 0o600), os.Link(p, saved), os.Chtimes(p, old, old)); err != nil {
		t.Fatal(err)
	}
	if n := r.sweep(nil, time.Minute, false); n != 0 || !exists(p) {
		t.Fatalf("%d bytes were deleted that a snapshot needs", n)
	}
	if err := os.Remove(saved); err != nil {
		t.Fatal(err)
	}
	if n := r.sweep(nil, time.Minute, false); n != 4 || exists(p) {
		t.Fatalf("freed %d", n)
	}
}

// TestNoRoom: the error of a snapshot that does not fit says how much is free and what to do.
func TestNoRoom(t *testing.T) {
	err := noRoom(t.TempDir(), errors.New("firecracker refused PUT /snapshot/create: No space left on device (os error 28)"))
	if !strings.Contains(err.Error(), "are free") || !strings.Contains(err.Error(), "Free space, or delete snapshots") {
		t.Fatal(err)
	}
	if other := noRoom("/", unix.EIO); !errors.Is(other, unix.EIO) || other.Error() != unix.EIO.Error() {
		t.Fatal(other)
	}
}

func TestTouched(t *testing.T) {
	p := filepath.Join(t.TempDir(), "memory")
	if err := os.WriteFile(p, make([]byte, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	m, err := unix.Mmap(int(f.Fd()), 0, 4<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Munmap(m) }()
	if err := unix.Madvise(m, unix.MADV_RANDOM); err != nil { // no read-ahead
		t.Fatal(err)
	}
	m[2<<20] = 1 // written: the VM's own page now
	pid, err := hostPid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	parts, err := touched(pid, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range parts {
		if part[0] <= 2<<20 && part[0]+part[1] > 2<<20 {
			return
		}
	}
	t.Fatalf("the page is not among %v", parts)
}
