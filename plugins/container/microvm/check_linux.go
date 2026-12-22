//go:build linux

package microvm

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

func thisHost() host {
	return host{os: runtime.GOOS, arch: runtime.GOARCH,
		read:    func(p string) string { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) },
		exists:  func(p string) bool { _, err := os.Stat(p); return err == nil },
		missing: func(r require.Requirement) bool { _, err := r.Find(); return err != nil },
		kvm:     tryKVM}
}

// tryKVM makes a VM without memory or processor, and drops it.
func tryKVM() error {
	const version, create = 0xAE00, 0xAE01 // KVM_GET_API_VERSION, KVM_CREATE_VM (linux/kvm.h)
	fd, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return &kvmError{"open", err}
	}
	defer func() { _ = unix.Close(fd) }()
	if v, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), version, 0); e != 0 || v != 12 {
		return &kvmError{"version", fmt.Errorf("version %d instead of 12 (%w)", v, e)}
	}
	vm, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), create, 0)
	if e != 0 {
		return &kvmError{"create", e}
	}
	return unix.Close(int(vm))
}

// probeNet joins a tap to an interface as for a workload, in a network
// namespace that nothing else sees and that ends with its thread.
func probeNet(ctx context.Context) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the runtime retires the thread
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			ch <- fmt.Errorf("make a network namespace: %w", err)
			return
		}
		for _, args := range []string{"link add eth0 type veth peer name eth1", "addr add 192.0.2.2/24 dev eth0", "link set eth0 up"} {
			if _, err := tool(ctx, "", "ip", strings.Fields(args)...); err != nil {
				ch <- err
				return
			}
		}
		_, err := makeNet(ctx, vmUser("probe"))
		ch <- err
	}()
	return <-ch
}

// testVM starts a VM with an empty image through the same runtime, jail and
// limits as every workload, up to where its workload would start, and deletes it.
func (s *settings) testVM(ctx context.Context) (took string, err error) {
	dir, err := os.MkdirTemp(s.stateDir, "test-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	handle := "kild-microvm-test-" + jailID(s.instance) // two instances may test at the same moment
	v := s.vmFile(handle, 0, s.c.OverheadMemoryMiB+64)
	v.Root, v.Disk, v.Cgroup = filepath.Join(dir, "root.ext4"), filepath.Join(dir, "disk"), filepath.Join("/", s.cgroupParent, handle)
	if err := emptyImage(v.Root); err != nil {
		return "", err
	}
	if err := s.makeDisk(ctx, v.Disk, 64<<20); err != nil {
		return "", err
	}
	if v.Configure, err = proto.Marshal(&guestv1.Configure{Hostname: "test", Args: []string{"/none"}, Cwd: "/"}); err != nil {
		return "", err
	}
	cfg := filepath.Join(dir, "vm.json")
	if err := errors.Join(writeJSON(cfg, v), writeJSON(filepath.Join(dir, "config.json"), specs.Spec{Annotations: map[string]string{annConfig: cfg}})); err != nil {
		return "", err
	}
	root := filepath.Join("/run/kild-microvm", s.instance)
	// Its creation ends with this process: then nobody would delete the VM (runMonitor sees that nobody waits).
	// The signal comes when the thread ends that started it, so this one stays.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	run := func(ctx context.Context, args ...string) error {
		// A file: the VM's monitor keeps it open for as long as the VM lives, and the end of a pipe would be waited for.
		out, err := os.Create(filepath.Join(dir, "out"))
		if err != nil {
			return err
		}
		defer func() { _ = out.Close() }()
		c := exec.CommandContext(ctx, s.wrapper, append([]string{"--root", root}, args...)...) //nolint:gosec // our own runtime
		c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		c.Stdout, c.Stderr = out, out
		if err = c.Run(); err != nil {
			b, _ := os.ReadFile(out.Name())
			if text := printable(string(b), 2000); text != "" {
				return errors.New(text)
			}
		}
		return err
	}
	remove := func() error { // also when the time is up
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), ms(s.c.UnmountTimeoutMs)+3*ms(s.c.GraceMs))
		defer cancel()
		return run(c, "delete", "--force", handle)
	}
	if err := remove(); err != nil { // of a component that was killed at this point
		return "", err
	}
	begun := time.Now()
	err = run(ctx, "create", "--bundle", dir, handle)
	took = time.Since(begun).Round(time.Millisecond).String()
	return took, errors.Join(err, remove())
}

func emptyImage(p string) error {
	var b bytes.Buffer
	if err := tar.NewWriter(&b).Close(); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o444) //nolint:gosec // the VM's user reads it, in its jail
	if err != nil {
		return err
	}
	return errors.Join(tar2ext4.ConvertTarToExt4(&b, f), f.Close())
}
