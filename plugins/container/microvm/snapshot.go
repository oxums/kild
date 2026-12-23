package microvm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
)

// Snapshots (D359). A VM's memory, devices and disk are written to a folder,
// and one or many VMs start from it. There are two kinds:
//
//   - A paused or saved workload. Its processes are in the memory. It goes on
//     as itself, or once as another workload that the core made a copy for.
//   - A template: a VM that has done everything up to the start of its workload,
//     and a warm-up. No process of a workload is in its memory, and nothing that
//     belongs to one: variables, files and keys are given to each copy after it
//     was resumed. So copies share nothing that a program thinks is its own.
//
// The memory is mapped from the file and read as it is used (MAP_PRIVATE), so a
// start costs what it touches and VMs of one template share the rest. The file
// must never change under them: files are written once, under another name, and
// only ever deleted.

// The files of a snapshot's folder.
const (
	snapMemory = "memory"
	snapState  = "state"    // Firecracker's: the devices and the processors
	snapDisk   = "disk"     // the writable disk of that moment
	snapRoot   = "root.img" // the image's disk: another name for the file, which stays while this one does
	snapMetaF  = "snapshot.json"
	snapSeen   = "checked.json" // checkedFile
	snapPages  = "pages.json"   // monitor: readAhead
	snapCopies = "copies"       // disks that wait for a start
	snapDone   = "saved.json"   // savedFile: the monitor has written everything
	snapBegun  = "begun"        // load.Mark: the workload went on from here, with the disk
)

const snapFormat = 1

// snapMeta describes a snapshot. A field that differs from what a VM would get
// now is a reason not to resume it.
type snapMeta struct {
	Format    int               `json:"format"`
	Handle    string            `json:"handle"` // the workload that was saved
	Owner     string            `json:"owner"`  // whose it is: nobody else starts from it
	Template  bool              `json:"template,omitempty"`
	HostKey   string            `json:"hostKey"`
	BuildKey  string            `json:"buildKey"`
	Image     string            `json:"image"` // the name of the image's disk, which is its content's
	VCPUs     int               `json:"vcpus"`
	MemoryMiB int               `json:"memoryMiB"`
	Network   bool              `json:"network"` // the VM has a network card
	Boot      bootFile          `json:"boot"`
	Volumes   []fileStamp       `json:"volumes,omitempty"`
	Used      string            `json:"used,omitempty"` // why its memory is of no use any more
	Sums      map[string]string `json:"sums"`           // of the files that a fault would go unnoticed in
}

// savedFile is what the monitor leaves when it is done.
type savedFile struct {
	Exit    bool        `json:"exit,omitempty"` // the VM ended with it: this is all there is of it
	Boot    string      `json:"boot,omitempty"` // the run of the machine that it was written in, perhaps only to its memory
	Volumes []fileStamp `json:"volumes,omitempty"`
}

// fileStamp tells whether a file was written to since.
type fileStamp struct {
	Inode    uint64 `json:"inode"`
	Size     int64  `json:"size"`
	ModNs    int64  `json:"modNs"`
	ChangeNs int64  `json:"changeNs"`
}

// checkedFile says that the files were read and were whole, in this run of the
// machine. What happens to them in memory or by hand shows in their stamps; what
// a disk does to them in years, at the next start of the machine.
type checkedFile struct {
	Boot  string               `json:"boot"`
	Files map[string]fileStamp `json:"files"`
}

// hostKey is what saved memory needs to run again: the same processor, the same
// kernel and the same Firecracker (its docs/snapshotting/versioning.md and
// snapshot-support.md: other ones are not refused, they fail somewhere later).
func hostKey(cpuinfo, kernel, firecracker, cpuTemplate string) string {
	keep := []string{"vendor_id", "cpu family", "model", "model name", "stepping", "flags", // amd64
		"CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision", "Features"} // arm64
	var name string
	h := sha256.New()
	first, _, _ := strings.Cut(cpuinfo, "\n\n") // the first processor stands for all
	for line := range strings.SplitSeq(first, "\n") {
		k, v, _ := strings.Cut(line, ":")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !slices.Contains(keep, k) {
			continue
		}
		if k == "model name" || k == "CPU part" {
			name = v
		}
		_, _ = fmt.Fprintf(h, "%s=%s\n", k, v)
	}
	_, _ = fmt.Fprintf(h, "%s\n%s\n%s", kernel, firecracker, cpuTemplate)
	release, _, _ := strings.Cut(kernel, " ")
	return fmt.Sprintf("%s, Linux %s, %s, %s", name, release, firecracker, hex.EncodeToString(h.Sum(nil)[:6]))
}

// buildKey is what else a new template would be made of.
func (s *settings) buildKey() string {
	h := sha256.New()
	for _, p := range []string{s.a.kernel, s.initrd} {
		if f, err := os.Open(p); err == nil {
			_, _ = io.Copy(h, f)
			_ = f.Close()
		}
	}
	_, _ = fmt.Fprintf(h, "%d %d %d %v %d %d %d %d", snapFormat, protoVersion, s.c.OverheadMemoryMiB, s.c.Balloon, s.c.MaxMapCount, s.cc.NoFile, s.cc.ShmSizeMiB, s.cc.DefaultPids)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// keys are known once the assets are there.
func (s *settings) keys() (host, build string) {
	s.keysOnce.Do(func() {
		cpu, _ := os.ReadFile("/proc/cpuinfo")
		kernel, _ := kernelID()
		s.hostKey, s.guestKey = hostKey(string(cpu), kernel, filepath.Base(s.a.firecracker), s.c.CPUTemplate), s.buildKey()
	})
	return s.hostKey, s.guestKey
}

func (m *vms) warmPool() *containerv1.WarmPool {
	s, err := m.settings()
	if err != nil {
		return nil
	}
	if !s.warm.Load() { // later the lock only says that something starts just now
		select {
		case s.fetch <- struct{}{}:
		default: // still downloading what VMs are made of
			return nil
		}
		defer func() { <-s.fetch }()
		if s.initrd == "" {
			return nil
		}
	}
	host, build := s.keys()
	s.warm.Store(true)
	return &containerv1.WarmPool{HostKey: host, BuildKey: build}
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// sumFile is a checksum of what is in a file and where. A hole and zeros are
// the same. dig makes holes of the zeros on the way: a VM's memory is mostly those.
func sumFile(ctx context.Context, p string, dig bool) (string, error) {
	flag := os.O_RDONLY
	if dig {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(p, flag, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	const block = 64 << 10
	var zeros [block]byte
	sum := crc32.New(castagnoli)
	buf := make([]byte, 1<<20)
	next, zeroFrom := int64(0), int64(-1)
	flush := func(to int64) error {
		if from := zeroFrom; from >= 0 && dig {
			zeroFrom = -1
			return punch(f, from, to-from)
		}
		zeroFrom = -1
		return nil
	}
	err = extents(ctx, f, st.Size(), func(at, n int64) error {
		// Blocks are counted from the file's start and each is read once, wherever
		// holes begin and end: a filesystem moves those when it writes a file out.
		end := min((at+n+block-1)/block*block, st.Size())
		for at = max(at-at%block, next); at < end; {
			n, err := f.ReadAt(buf[:min(int64(len(buf)), end-at)], at)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if n == 0 {
				return io.ErrUnexpectedEOF
			}
			for i := 0; i < n; i += block {
				b := buf[i:min(i+block, n)]
				if string(b) == string(zeros[:len(b)]) {
					if zeroFrom < 0 {
						zeroFrom = at + int64(i)
					}
					continue
				}
				if err := flush(at + int64(i)); err != nil {
					return err
				}
				_, _ = sum.Write(strconv.AppendInt(nil, at+int64(i), 16))
				_, _ = sum.Write(b)
			}
			at += int64(n)
			next = at
		}
		return flush(at)
	})
	return fmt.Sprintf("%d-%08x", st.Size(), sum.Sum32()), err
}

// snaps is where a VM leaves what it is saved as, until finish takes it.
func (s *settings) snaps(handle string) string { return filepath.Join(s.vmDir(), handle+".snap") }

// finish makes a snapshot of what the monitor saved for a VM.
func (s *settings) finish(ctx context.Context, v *vmFile, boot bootFile, spec *containerv1.WorkloadSpec, dir string) error {
	var done savedFile
	if err := readJSON(filepath.Join(v.SnapDir, snapDone), &done); err != nil {
		return err
	}
	host, build := s.keys()
	meta := snapMeta{Format: snapFormat, Handle: v.Handle, Owner: container.Owner(spec), Template: v.Hold, HostKey: host, BuildKey: build, Image: filepath.Base(v.Root), VCPUs: v.VCPUs, MemoryMiB: v.MemoryMiB,
		Network: v.Netns != "", Boot: boot, Volumes: done.Volumes, Sums: map[string]string{}}
	if done.Boot != bootID() {
		meta.Used = "this machine stopped while its memory was written to the disk"
	}
	if v.Image != "" { // it came from a snapshot itself
		meta.Image = v.Image
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root := filepath.Join(dir, snapRoot)
	if err := os.Remove(root); err != nil && !isMissing(err) {
		return err
	}
	if err := os.Link(v.Root, root); err != nil {
		return fmt.Errorf("keep the image's disk for the snapshot: %w", err)
	}
	var files []string
	for _, name := range []string{snapMemory, snapState, snapDisk} {
		p := filepath.Join(dir, name)
		if err := os.Rename(filepath.Join(v.SnapDir, name), p); err != nil && (!isMissing(err) || !exists(p)) { // moved by a try that was cut off
			return err
		}
		files = append(files, p)
		if name == snapDisk && !meta.Template {
			continue // it can be large, and is only used once or twice
		}
		sum, err := sumFile(ctx, p, name == snapMemory)
		if err != nil {
			return fmt.Errorf("read what was saved: %w", err)
		}
		meta.Sums[name] = sum
	}
	// The VMs' users read them, through their jails: the folder is private.
	for _, name := range []string{snapMemory, snapState} {
		if err := os.Chmod(filepath.Join(dir, name), 0o444); err != nil { //nolint:gosec // see above
			return err
		}
	}
	if err := syncAll(files...); err != nil {
		return fmt.Errorf("write the snapshot to the disk: %w", err)
	}
	if err := saveJSON(filepath.Join(dir, snapMetaF), meta); err != nil {
		return err
	}
	s.noteChecked(dir, meta)
	return os.Remove(filepath.Join(v.SnapDir, snapDone))
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (s *settings) noteChecked(dir string, meta snapMeta) {
	c := checkedFile{Boot: bootID(), Files: map[string]fileStamp{}}
	for name := range meta.Sums {
		st, err := stamp(filepath.Join(dir, name))
		if err != nil {
			return
		}
		c.Files[name] = st
	}
	_ = writeJSON(filepath.Join(dir, snapSeen), c) // without it they are read again
}

// damaged reads a snapshot's files, unless that was done since the machine
// started, and says what is wrong with them.
func (s *settings) damaged(ctx context.Context, dir string, meta snapMeta) error {
	var c checkedFile
	fresh := readJSON(filepath.Join(dir, snapSeen), &c) == nil && c.Boot != "" && c.Boot == bootID()
	for name, want := range meta.Sums {
		p := filepath.Join(dir, name)
		if st, err := stamp(p); err != nil {
			return fmt.Errorf("its file %s cannot be read: %w", name, err)
		} else if fresh && c.Files[name] == st {
			continue
		}
		fresh = false
		sum, err := sumFile(ctx, p, false)
		if err != nil {
			return fmt.Errorf("its file %s cannot be read: %w", name, err)
		}
		if sum != want {
			return fmt.Errorf("its file %s is not what was written (checksum %s instead of %s): the disk, or somebody, changed it", name, sum, want)
		}
	}
	if !fresh {
		s.noteChecked(dir, meta)
	}
	return nil
}

var (
	errDamaged = errors.New("the snapshot is damaged")
	// Saved memory holds what its workload knew, a template what its warm-up fetched.
	errOwner = errors.New("it belongs to another environment")
)

// readMeta reads a snapshot's description, which is written last. Whichever
// release wrote it, its owner, its image and its two disks can be relied on.
func readMeta(dir string) (snapMeta, error) {
	var meta snapMeta
	if err := readJSON(filepath.Join(dir, snapMetaF), &meta); err != nil {
		if isMissing(err) {
			return meta, errors.New("it is not on this machine any more")
		}
		return meta, fmt.Errorf("%w: %w", errDamaged, err)
	}
	return meta, nil
}

// readSnapshot is readMeta for who wants its memory too.
func readSnapshot(dir string) (snapMeta, error) {
	meta, err := readMeta(dir)
	if err == nil && meta.Format != snapFormat {
		return meta, fmt.Errorf("another release of Kild wrote it (format %d, this one reads %d)", meta.Format, snapFormat)
	}
	return meta, err
}

// of reports whether a snapshot is of the environment of spec. What belongs to nobody starts nobody's.
func (m snapMeta) of(spec *containerv1.WorkloadSpec) bool {
	return m.Owner != "" && m.Owner == container.Owner(spec)
}

// unfit says why the memory of a snapshot cannot go on here; nil: it can.
func (s *settings) unfit(meta snapMeta, v *vmFile, spec *containerv1.WorkloadSpec) error {
	host, _ := s.keys()
	switch {
	case !meta.of(spec):
		return errOwner
	case meta.HostKey != host:
		return fmt.Errorf("it was saved on %s, and this machine is now %s: memory only goes on under the same processor, kernel and Firecracker", meta.HostKey, host)
	case meta.Network != (v.Netns != ""):
		return errors.New("one of the two has a network and the other has not")
	case !meta.Template:
		return nil // its size comes from the snapshot, and its image too
	case meta.Image != filepath.Base(v.Root):
		return errors.New("the image changed since it was made")
	case meta.VCPUs != v.VCPUs || meta.MemoryMiB != v.MemoryMiB:
		return fmt.Errorf("it has %d processors and %d MiB, and this workload gets %d and %d", meta.VCPUs, meta.MemoryMiB, v.VCPUs, v.MemoryMiB)
	case len(v.Volumes) > 0:
		return errors.New("a workload with volumes cannot start from a template: its disks would be other ones")
	}
	return nil
}

// newID is a machine id: 32 hex digits (machine-id(5)).
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return hex.EncodeToString(b[:])
}

func newUUID() string {
	h := newID()
	return h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:]
}

// from sets a VM up to start from the snapshot in dir, or says why it cannot.
func (s *settings) from(ctx context.Context, v *vmFile, in container.VMInput, dir string) error {
	if in.Spec.GetSnapshot().GetFilesOnly() {
		meta, err := readMeta(dir)
		if err != nil {
			return err
		}
		if !meta.of(in.Spec) {
			return errOwner
		}
		return errors.Join(s.takeRoot(v, dir, meta), s.takeDisk(ctx, dir, v.Disk))
	}
	meta, err := readSnapshot(dir)
	if err != nil {
		return err
	}
	if v.Root, err = s.images.path(ctx, in.Image); err != nil {
		return err
	}
	if err := s.unfit(meta, v, in.Spec); err != nil {
		return err
	}
	if !meta.Template && len(meta.Volumes)+len(v.Volumes) > 0 {
		return errors.New("the snapshot is of a workload with volumes, whose disks are not in it: its memory can only go on with those. Start from its files instead")
	}
	if err := s.damaged(ctx, dir, meta); err != nil {
		if ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", errDamaged, err)
			if meta.Template { // nothing of anybody's is in it, and a new one is made
				_ = os.RemoveAll(dir)
			}
		}
		return err
	}
	if err := s.takeDisk(ctx, dir, v.Disk); err != nil {
		return fmt.Errorf("copy the snapshot's disk: %w", err)
	}
	if err := s.resume(v, dir, meta); err != nil {
		return err
	}
	v.Load.Machine, v.Load.BootID = newID(), newUUID()
	if meta.Template && !in.Spec.GetSnapshot().GetNoPrefetch() {
		v.Load.Pages = filepath.Join(dir, snapPages)
	}
	return nil
}

// resume makes v start from the memory in dir.
func (s *settings) resume(v *vmFile, dir string, meta snapMeta) error {
	if err := s.takeRoot(v, dir, meta); err != nil {
		return err
	}
	v.VCPUs, v.MemoryMiB = meta.VCPUs, meta.MemoryMiB
	v.Load = &load{Memory: filepath.Join(dir, snapMemory), State: filepath.Join(dir, snapState), Template: meta.Template, Boot: meta.Boot}
	return nil
}

// takeRoot gives v the image's disk of a snapshot, under a name of its own: the
// snapshot can be deleted while v runs, and v be saved after that.
func (s *settings) takeRoot(v *vmFile, dir string, meta snapMeta) error {
	v.Root, v.Image = s.root(v.Handle), meta.Image
	if err := os.Remove(v.Root); err != nil && !isMissing(err) {
		return err
	}
	if err := os.Link(filepath.Join(dir, snapRoot), v.Root); err != nil {
		return fmt.Errorf("take the image's disk from the snapshot: %w", err)
	}
	return nil
}

// root is a VM's own name for the image's disk that came with its snapshot.
func (s *settings) root(handle string) string { return filepath.Join(s.vmDir(), handle+".root") }

// takeDisk gives a VM a copy of a snapshot's disk: one that waits, or a new one.
func (s *settings) takeDisk(ctx context.Context, dir, to string) error {
	if err := os.Remove(to); err != nil && !isMissing(err) {
		return err
	}
	es, _ := os.ReadDir(filepath.Join(dir, snapCopies))
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".disk") && os.Rename(filepath.Join(dir, snapCopies, e.Name()), to) == nil {
			return nil // of several starts that see it, one gets it
		}
	}
	return copySparse(ctx, filepath.Join(dir, snapDisk), to)
}

// tending is what is being done to templates, by their folder.
type tending struct {
	mu   sync.Mutex
	busy map[string]bool
	bad  map[string]string // what is wrong with one
}

// spare is what templates leave free on the disk. They only save time, so they
// stop where pulls do, and never take the room that databases and pauses need.
func (s *settings) spare() uint64 { return uint64(s.cc.PullMinFreeGiB * (1 << 30)) }

// fill makes copies of a template's disk until n wait, and drops what is too many.
func (s *settings) fill(ctx context.Context, dir string, n int) error {
	at := filepath.Join(dir, snapCopies)
	es, err := os.ReadDir(at)
	if err != nil && !isMissing(err) {
		return err
	}
	have := 0
	for _, e := range es {
		p := filepath.Join(at, e.Name())
		if !strings.HasSuffix(p, ".disk") || have >= n { // half a copy, or one too many
			_ = os.Remove(p)
			continue
		}
		have++
	}
	if have < n {
		if err := os.MkdirAll(at, 0o700); err != nil {
			return err
		}
	}
	for ; have < n; have++ {
		if free, ok := s.images.free(s.stateDir); ok && free < used(filepath.Join(dir, snapDisk))+s.spare() {
			return fmt.Errorf("%s are free, too little for another copy", sizeText(free))
		}
		tmp := filepath.Join(at, "making")
		if err := copySparse(ctx, filepath.Join(dir, snapDisk), tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(at, newID()+".disk")); err != nil {
			return err
		}
	}
	return nil
}

// usedBy counts the running VMs whose memory is that of a snapshot.
func (s *settings) usedBy() map[string]int {
	out := map[string]int{}
	es, _ := os.ReadDir(s.vmDir())
	for _, e := range es {
		h, ok := strings.CutSuffix(e.Name(), ".json")
		var v vmFile
		if ok && readJSON(filepath.Join(s.vmDir(), e.Name()), &v) == nil && v.Load != nil && alive(s.run(h)) {
			out[filepath.Dir(v.Load.Memory)]++
		}
	}
	return out
}

// Tend keeps the templates in wishes and says how they are. It answers at once:
// copies are made, and files read, behind it.
func (m *vms) Tend(wishes []container.VMTemplate, rest []string) ([]*containerv1.TemplateState, error) {
	s, err := m.settings()
	if err != nil {
		return nil, err
	}
	return s.tendTo(wishes, rest), nil
}

func (s *settings) tendTo(wishes []container.VMTemplate, rest []string) []*containerv1.TemplateState {
	inUse := s.usedBy()
	for _, dir := range rest {
		if inUse[dir] == 0 {
			_ = os.RemoveAll(dir) // else the next time
		}
	}
	var out []*containerv1.TemplateState
	for _, w := range wishes {
		meta, err := readSnapshot(w.Dir)
		st := &containerv1.TemplateState{CheckpointId: w.ID, SizeBytes: snapshotSize(w.Dir), InUse: uint32(inUse[w.Dir])} //nolint:gosec // a count
		es, _ := os.ReadDir(filepath.Join(w.Dir, snapCopies))
		for _, e := range es {
			if strings.HasSuffix(e.Name(), ".disk") {
				st.Copies++
			}
		}
		host, build := s.keys()
		s.tend.mu.Lock()
		if why := s.tend.bad[w.Dir]; why != "" && err == nil {
			err = errors.New(why)
		}
		switch {
		case err != nil:
		case meta.HostKey != host:
			err = fmt.Errorf("it was saved on %s, and this machine is now %s", meta.HostKey, host)
		case meta.BuildKey != build:
			err = errors.New("the guest that Kild ships, or a setting of the microVMs, changed since it was made")
		case !s.tend.busy[w.Dir]:
			s.tend.busy[w.Dir] = true
			go s.look(w, meta)
		}
		s.tend.mu.Unlock()
		if err != nil {
			st.Error = err.Error()
		}
		out = append(out, st)
	}
	return out
}

// look checks one template's files and makes its copies.
func (s *settings) look(w container.VMTemplate, meta snapMeta) {
	ctx, cancel := context.WithTimeout(context.Background(), ms(s.c.SaveTimeoutMs))
	defer cancel()
	why := ""
	if err := s.damaged(ctx, w.Dir, meta); err != nil && ctx.Err() == nil && exists(w.Dir) {
		why = err.Error()
	} else if err == nil {
		_ = s.fill(ctx, w.Dir, int(w.Copies)) // too few copies: a start makes its own, which only takes longer
	}
	s.tend.mu.Lock()
	defer s.tend.mu.Unlock()
	delete(s.tend.busy, w.Dir)
	if delete(s.tend.bad, w.Dir); why != "" {
		s.tend.bad[w.Dir] = why
	}
}

// snapshotSize is what a snapshot takes on the disk. The image's disk is shared.
func snapshotSize(dir string) uint64 {
	var n uint64
	for _, name := range []string{snapMemory, snapState, snapDisk} {
		n += used(filepath.Join(dir, name))
	}
	copies, _ := filepath.Glob(filepath.Join(dir, snapCopies, "*"))
	for _, p := range copies {
		n += used(p)
	}
	return n
}

// Save writes a VM's memory and disk into dir. It can be asked again after an
// answer got lost: what the monitor has written by then is used. CodeAborted: the
// monitor is still at it, or may be.
func (m *vms) Save(ctx context.Context, handle, dir string, spec *containerv1.WorkloadSpec, exit bool) (uint64, error) {
	s, err := m.settings()
	if err != nil {
		return 0, err
	}
	if meta, err := readSnapshot(dir); err == nil && meta.Handle == handle && !alive(s.run(handle)) {
		return snapshotSize(dir), nil // done, and only the answer got lost
	}
	var v vmFile
	if err := readJSON(s.config(handle), &v); err != nil {
		return 0, fmt.Errorf("read the VM's settings: %w", err)
	}
	if v.SnapDir == "" {
		return 0, errors.New("this workload was started by an older release of Kild, whose VMs cannot be saved. Restart it once, then try again")
	}
	var boot bootFile
	if err := readJSON(s.run(handle).boot(), &boot); err != nil && !m.Saved(handle) { // gone when the machine restarted since: finish says that the memory is of no use then
		return 0, fmt.Errorf("read what the VM said when it started: %w", err)
	}
	if !m.Saved(handle) {
		need, why := uint64(v.MemoryMiB)<<20, "" //nolint:gosec // a memory size
		if spec.GetSnapshot().GetHold() {
			need += s.spare()
			why = fmt.Sprintf(". A template leaves %s of that free (pullMinFreeGiB in %s)", sizeText(s.spare()), settingsAt)
		}
		n, ok := s.images.free(s.stateDir)
		if ok && n < need && s.sweep(false, s.justPicked()) > 0 {
			n, ok = s.images.free(s.stateDir)
		}
		if ok && n < need {
			return 0, fmt.Errorf("a snapshot of this workload takes up to %s, and %s are free on the disk that holds %s%s. Free space, or delete snapshots that nobody needs", sizeText(uint64(v.MemoryMiB)<<20), sizeText(n), s.stateDir, why) //nolint:gosec // a memory size
		}
		limit := ms(v.SaveMs)
		if d, ok := ctx.Deadline(); ok {
			limit = max(time.Millisecond, min(limit, time.Until(d)*3/4)) // the rest is for its last steps, and for the answer to get there
		}
		// It is waited for even when whoever asked is gone: only then is it known what became of the VM.
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit+ms(v.SaveMs)+2*ms(v.GraceMs))
		err := askMonitor(wait, s.run(handle), request{Op: "save", Exit: exit, Limit: int(limit.Milliseconds())})
		cancel()
		switch {
		case err == nil || m.Saved(handle): // it may end before it could answer
		case errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(err.Error(), errBusy.Error()):
			return 0, connect.NewError(connect.CodeAborted, err)
		default:
			return 0, err
		}
	}
	if err := s.finish(context.WithoutCancel(ctx), &v, boot, spec, dir); err != nil {
		return 0, err
	}
	return snapshotSize(dir), nil
}

// Saved reports whether a VM ended after it had saved itself, and nobody took that yet.
func (m *vms) Saved(handle string) bool {
	s, err := m.settings()
	var done savedFile
	return err == nil && readJSON(filepath.Join(s.snaps(handle), snapDone), &done) == nil && done.Exit
}

// filesKept ends every refusal that leaves the disk whole. The dashboard looks
// for "from its files instead" and then offers that (web/src/sandboxes/logic.ts).
const filesKept = ". Start it from its files instead: they are all there, and only what was running is lost"

// Resume prepares a paused workload to go on from the snapshot in dir. The disk
// is moved, not copied. undo puts it back when the VM did not start. The monitor
// leaves a mark right before the workload goes on: from then on its memory and
// its disk are not of the same moment any more, and only the disk is of use.
func (m *vms) Resume(ctx context.Context, handle, dir string) (undo func(), err error) {
	s, err := m.settings()
	if err != nil {
		return nil, err
	}
	var v vmFile
	if err := readJSON(s.config(handle), &v); err != nil {
		return nil, fmt.Errorf("read the VM's settings: %w", err)
	}
	if alive(s.run(handle)) {
		return nil, errors.New("an earlier VM of it has not ended yet. Try again in a moment")
	}
	if err := v.giveBack(); err != nil { // of a try that was cut off
		return nil, fmt.Errorf("put the disk back into the snapshot: %w", err)
	}
	meta, err := readSnapshot(dir)
	if err != nil {
		if meta.Owner != "" { // another release's
			err = fmt.Errorf("%w%s", err, filesKept)
		}
		return nil, err
	}
	if err := s.ready(ctx, nil); err != nil {
		return nil, err
	}
	mark := filepath.Join(dir, snapBegun)
	if exists(mark) {
		meta.Used = "an earlier try to resume it was cut off after it had gone on, so its memory and its files do not fit together any more"
	}
	if meta.Used != "" {
		return nil, errors.New(meta.Used + filesKept)
	}
	if host, _ := s.keys(); meta.HostKey != host {
		return nil, fmt.Errorf("its memory was saved on %s, and this machine is now %s: memory only goes on under the same processor, kernel and Firecracker%s", meta.HostKey, host, filesKept)
	}
	if len(meta.Volumes) != len(v.Volumes) {
		return nil, errors.New("its volumes are not the ones it was paused with" + filesKept)
	}
	for i, d := range v.Volumes {
		if st, err := stamp(d.Path); err != nil || st.Inode != meta.Volumes[i].Inode || st.Size != meta.Volumes[i].Size || st.ModNs != meta.Volumes[i].ModNs {
			return nil, fmt.Errorf("the volume %s was changed since it was paused, and what its memory knows of it is not true any more%s", d.Name, filesKept)
		}
	}
	if err := s.damaged(ctx, dir, meta); err != nil {
		return nil, fmt.Errorf("%w: %w%s", errDamaged, err, filesKept)
	}
	now := s.vmFile(handle, 0, 0)
	v.Firecracker, v.Jailer, v.Kernel, v.Initrd = now.Firecracker, now.Jailer, now.Kernel, now.Initrd
	v.SnapDir, v.SaveMs, v.Hold = s.snaps(handle), s.c.SaveTimeoutMs, false
	if err := s.resume(&v, dir, meta); err != nil {
		return nil, err
	}
	v.Load.Mark = mark
	if err := os.Remove(filepath.Join(v.SnapDir, snapDone)); err != nil && !isMissing(err) { // of a save whose last step was cut off: it would count as the next one's
		return nil, err
	}
	// Written before the disk moves: giveBack finds the way back in it.
	if err := saveJSON(s.config(handle), v); err != nil {
		return nil, fmt.Errorf("write the VM's settings: %w", err)
	}
	if err := os.Rename(filepath.Join(dir, snapDisk), v.Disk); err != nil {
		return nil, fmt.Errorf("take the disk from the snapshot: %w", err)
	}
	return func() {
		if err := v.giveBack(); err != nil {
			m.log.Warn("the disk of a paused VM could not be put back into its snapshot", "vm", handle, "snapshot", dir, "err", err)
		}
	}, nil
}

// giveBack returns the disk that a resume took from a snapshot, as long as that
// is there: until the core has heard that the workload runs, it is all there is of it.
func (v *vmFile) giveBack() error {
	if v.Load == nil || v.Load.Mark == "" {
		return nil
	}
	disk := filepath.Join(filepath.Dir(v.Load.Mark), snapDisk)
	if exists(disk) {
		return nil
	}
	if err := os.Rename(v.Disk, disk); err != nil && !isMissing(err) {
		return err
	}
	return nil
}

// Claim gives a VM that waits its workload and starts it.
func (m *vms) Claim(ctx context.Context, in container.VMInput) error {
	s, err := m.settings()
	if err != nil {
		return err
	}
	var v vmFile
	if err := readJSON(s.config(in.Handle), &v); err != nil {
		return fmt.Errorf("read the VM's settings: %w", err)
	}
	if err := s.describe(&v, in); err != nil {
		return err
	}
	v.Hold, v.Warmup = false, nil
	if err := writeJSON(s.config(in.Handle), v); err != nil {
		return fmt.Errorf("write the VM's settings: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, ms(v.PrepareMs)+ms(v.HookMs)+ms(v.SaveMs))
	defer cancel()
	return askMonitor(ctx, s.run(in.Handle), request{Op: "claim"})
}
