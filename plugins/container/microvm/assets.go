package microvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// What a VM is started with: Firecracker and its jailer, the guest's kernel
// and kild-init. All of them come through core/helpers (pinned, checksummed,
// kept for machines without internet), into a folder of this component that
// only root can write to: the jailer runs as root, and the server's own helper
// folder belongs to the server's user.

const (
	helperFirecracker = "firecracker"
	helperKernel      = "kild-guest-kernel"
	helperInit        = "kild-init"
	guestHelp         = guide + "#the-kernel-and-kild-init"
)

type assets struct{ firecracker, jailer, kernel, init string }

func helperManager(stateDir string) *helpers.Manager {
	return helpers.New(helpers.Options{DataDir: stateDir})
}

// ready gets what VMs are made of, once. Everyone who needs it asks: a download
// that failed is tried again by the next start, and the one who downloads
// shows it (fetch, may be nil).
func (s *settings) ready(ctx context.Context, fetch func(what string, done, total int64)) error {
	select {
	case s.fetch <- struct{}{}:
		defer func() { <-s.fetch }()
	case <-ctx.Done():
		return fmt.Errorf("microVMs need Firecracker, a kernel and kild-init, and this machine is still getting them for the first time. Try again in a moment: %w", ctx.Err())
	}
	if s.initrd != "" {
		return nil
	}
	if fetch != nil {
		ctx = helpers.WithProgress(ctx, func(p helpers.Progress) {
			if p.Phase == helpers.PhaseDownload {
				fetch(p.Helper+" "+p.Version, p.Done, p.Total)
			}
		})
	}
	a, err := findAssets(ctx, helperManager(s.stateDir), s.c)
	if err != nil {
		return err
	}
	to := filepath.Join(s.stateDir, "initrd")
	if err := writeInitrd(a.init, to); err != nil {
		return err
	}
	s.a, s.initrd = a, to
	return nil
}

// getAssets starts getting them when the component starts. What fails soon
// (nothing pinned, no internet and nothing kept) stops the component and is
// what it says of itself; a slow download goes on while the component runs.
func (m *vms) getAssets(ctx context.Context, s *settings) error {
	got := make(chan error, 1)
	go func() { got <- s.ready(context.WithoutCancel(ctx), nil) }()
	wait := 5 * time.Second // without a deadline, which only tests have
	if t, ok := ctx.Deadline(); ok {
		wait = time.Until(t) / 2
	}
	select {
	case err := <-got:
		return err
	case <-time.After(wait):
		m.log.Info("getting Firecracker, the guest kernel and kild-init for the first time: the first microVM waits for them")
		return nil
	}
}

func findAssets(ctx context.Context, m *helpers.Manager, c Config) (assets, error) {
	if err := missingGuest(m, c); err != nil { // before the download, which would be for nothing
		return assets{}, err
	}
	fc, err := m.Ensure(ctx, helperFirecracker)
	if err != nil {
		return assets{}, offline(m, helperFirecracker, err)
	}
	a := assets{firecracker: fc, jailer: filepath.Join(filepath.Dir(fc), strings.Replace(filepath.Base(fc), helperFirecracker, "jailer", 1))}
	if a.kernel, err = findGuest(ctx, m, helperKernel, "kernel", c.Kernel); err != nil {
		return assets{}, err
	}
	if st, err := os.Stat(a.kernel); err == nil && st.Mode().Perm()&0o004 == 0 {
		return assets{}, fmt.Errorf("the guest kernel %s cannot be read by the users VMs run as, so none would start. Allow it: sudo chmod 644 %s", a.kernel, a.kernel)
	}
	a.init, err = findGuest(ctx, m, helperInit, "init", c.Init)
	return a, err
}

func offline(m *helpers.Manager, name string, err error) error {
	return fmt.Errorf("%w. For a machine without internet: run `kild helpers fetch %s --os linux --arch %s --data ./usb` on another one, and copy usb/helpers/%s into %s. A mirror is set for the agent with KILD_HELPERS_MIRROR in its environment (sudo systemctl edit kild-agent), not in the dashboard", err, name, runtime.GOARCH, name, m.Dir())
}

// findGuest finds one of the two programs the guest runs: the one a setting
// names, the pinned release, or a file next to kild or in the helper folder.
func findGuest(ctx context.Context, m *helpers.Manager, name, setting, path string) (string, error) {
	if path != "" {
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return "", fmt.Errorf("the setting %s of %s names %s, which is not a file that can be read. Correct it in %s, or empty it to use the one Kild brings", setting, ID, path, settingsAt)
		}
		return path, nil
	}
	if _, ok := m.Manifest().Get(name); ok {
		p, err := m.Ensure(ctx, name)
		if err != nil {
			return "", offline(m, name, err)
		}
		return p, nil
	}
	if p := localGuest(m, name); p != "" {
		return p, nil
	}
	return "", guestAbsent(m, name)
}

// missingGuest names every file that has to be brought, not one after the other.
func missingGuest(m *helpers.Manager, c Config) error {
	var names []string
	for name, path := range map[string]string{helperKernel: c.Kernel, helperInit: c.Init} {
		if _, pinned := m.Manifest().Get(name); path == "" && !pinned && localGuest(m, name) == "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	return guestAbsent(m, names...)
}

func guestAbsent(m *helpers.Manager, names ...string) error {
	files := make([]string, len(names))
	for i, n := range names {
		files[i] = filepath.Join(m.Dir(), n+"-"+runtime.GOARCH)
	}
	what, are, them, name := "two files", "are not", "them", "those names"
	if len(files) == 1 {
		what, are, them, name = "a file", "is not", "it", "that name"
	}
	return fmt.Errorf("%s that every microVM starts with %s on this machine, and this version of Kild cannot download %s: %s. Where to get %s, or how to build %s: %s. "+
		"Put %s there under exactly %s, then run: sudo systemctl restart kild-agent", what, are, them, strings.Join(files, " and "), them, them, guestHelp, them, name)
}

// localGuest is the file for this machine next to kild or in the helper folder; "": neither.
func localGuest(m *helpers.Manager, name string) string {
	file := name + "-" + runtime.GOARCH
	dirs := []string{m.Dir()}
	if exe, err := os.Executable(); err == nil {
		dirs = append([]string{filepath.Dir(exe)}, dirs...)
	}
	for _, d := range dirs {
		p := filepath.Join(d, file)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// initrd is kild-init as the kernel takes its first program: a cpio archive
// (the "newc" format of the kernel's Documentation/driver-api/early-userspace/
// buffer-format.rst) with one file, /init, and the device for its first words.
func initrd(program []byte) []byte {
	var b bytes.Buffer
	ino := 0
	add := func(name string, mode, major, minor int, data []byte) {
		ino++
		links := 1
		if name == "TRAILER!!!" {
			ino, links = 0, 1
		}
		fmt.Fprintf(&b, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X", ino, mode, 0, 0, links, 0, len(data), 0, 0, major, minor, len(name)+1, 0)
		b.WriteString(name + "\x00")
		pad := func() {
			for b.Len()%4 != 0 {
				b.WriteByte(0)
			}
		}
		pad()
		b.Write(data)
		pad()
	}
	add("dev", 0o040755, 0, 0, nil)
	add("dev/console", 0o020600, 5, 1, nil)
	add("init", 0o100755, 0, 0, program)
	add("TRAILER!!!", 0, 0, 0, nil)
	return b.Bytes()
}

// writeInitrd keeps the archive in the state directory, and answers its path.
func writeInitrd(program, to string) error {
	b, err := os.ReadFile(program)
	if err != nil {
		return fmt.Errorf("read kild-init: %w", err)
	}
	if !bytes.HasPrefix(b, []byte("\x7fELF")) {
		return fmt.Errorf("%s is not a Linux program", program)
	}
	want := initrd(b)
	if have, err := os.ReadFile(to); err == nil && bytes.Equal(have, want) {
		return nil
	}
	// A new file under the old name: VMs that boot now have the old one open.
	tmp := to + ".tmp"
	if err := errors.Join(os.WriteFile(tmp, want, 0o444), os.Chmod(tmp, 0o444)); err != nil { //nolint:gosec // every VM's user reads it, in its jail
		return err
	}
	return os.Rename(tmp, to)
}
