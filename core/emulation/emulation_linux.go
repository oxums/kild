package emulation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Here is Look, and where the list cannot be seen, what the kernel does all the
// same: inside LXC the handlers of the machine around it work without being listed.
func Here(dir string) map[string]Handler {
	out := Look(dir)
	if _, err := os.Stat(filepath.Join(dir, "status")); err == nil || dir != Dir {
		return out
	}
	for _, a := range Others() {
		if Works(context.Background(), "", a) == nil {
			out[a] = Handler{Enabled: true, Fix: true}
		}
	}
	return out
}

// Blocked says why this machine cannot emulate, nil when nothing is in the way.
// It loads the kernel's module and mounts its list where that was not done yet.
func Blocked(dir string) *Problem {
	if os.Geteuid() != 0 {
		return &Problem{Code: NotRoot}
	}
	if inContainer() {
		return &Problem{Code: Container}
	}
	if before48() {
		return &Problem{Code: OldKernel}
	}
	register := filepath.Join(dir, "register")
	if _, err := os.Stat(register); err != nil {
		if _, err := os.Stat(dir); err != nil {
			_ = exec.Command("modprobe", "binfmt_misc").Run() // what is wrong shows below
		}
		if err := unix.Mount("binfmt_misc", dir, "binfmt_misc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV) {
				return &Problem{NoKernel, fmt.Errorf("mount binfmt_misc at %s: %w", dir, err)}
			}
			return &Problem{Refused, fmt.Errorf("mount binfmt_misc at %s: %w", dir, err)}
		}
	}
	f, err := os.OpenFile(register, os.O_WRONLY, 0) //nolint:gosec // the kernel's own file
	switch {
	case err == nil:
		_ = f.Close()
		return nil
	case errors.Is(err, unix.EROFS):
		return &Problem{ReadOnly, err}
	case errors.Is(err, fs.ErrNotExist):
		return &Problem{NoKernel, err}
	}
	return &Problem{Refused, err}
}

// inContainer: what is registered here would count for the whole machine
// around it, or for nobody. WSL starts like a container and has its own kernel.
func inContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	kind, _ := os.ReadFile("/run/systemd/container")
	if len(kind) == 0 {
		env, _ := os.ReadFile("/proc/1/environ")
		for v := range bytes.SplitSeq(env, []byte{0}) {
			if k, ok := bytes.CutPrefix(v, []byte("container=")); ok {
				kind = k
			}
		}
	}
	kind = bytes.TrimSpace(kind)
	return len(kind) > 0 && !bytes.HasPrefix(kind, []byte("wsl"))
}

// Register adds Kild's handler for arch, in place of an older one of its own.
// Programs that run keep the emulator they started with.
func Register(dir, arch, interpreter string) error {
	if err := Unregister(dir, arch); err != nil {
		return err
	}
	now := time.Now()
	_ = os.Chtimes(dir, now, now) // some kernels show a new entry only after this (amazonlinux/amazon-linux-2023#479)
	err := write(filepath.Join(dir, "register"), line(arch, interpreter))
	if err == nil {
		return nil
	}
	return &Problem{Refused, fmt.Errorf("register %s: %w", Name(arch), err)}
}

// Unregister removes Kild's handler for arch. Another's has another name.
func Unregister(dir, arch string) error {
	err := write(filepath.Join(dir, Name(arch)), "-1")
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return &Problem{Refused, fmt.Errorf("remove %s: %w", Name(arch), err)}
}

// write is one write without O_CREATE: the kernel reads each as a command.
func write(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // the kernel's own files
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

func before48() bool {
	var u unix.Utsname
	var major, minor int
	if unix.Uname(&u) != nil {
		return false
	}
	_, _ = fmt.Sscanf(unix.ByteSliceToString(u.Release[:]), "%d.%d", &major, &minor)
	return major < 4 || major == 4 && minor < 8
}

// Works starts a tiny program of arch in an empty folder, where nothing but the
// kernel can find its emulator, as in a container. tmp is where that folder is
// made ("": the system's), and has to allow programs to run.
func Works(ctx context.Context, tmp, arch string) error {
	if len(qemu[arch].exit42) == 0 {
		return &Problem{Proof, fmt.Errorf("there is no program for %q", arch)}
	}
	dir, err := os.MkdirTemp(tmp, "emulation-")
	if err != nil {
		return &Problem{Proof, err}
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "proof"), program(arch), 0o755); err != nil { //nolint:gosec // it is started
		return &Problem{Proof, err}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for try := 0; ; try++ {
		cmd := exec.CommandContext(ctx, "/proof")
		cmd.Env, cmd.Dir = []string{}, "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: dir}
		err = cmd.Run()
		// Another program that starts at this moment can hold the new file open for an instant (golang/go#22315).
		if errors.Is(err, unix.ETXTBSY) && try < 5 {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		break
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 42 {
		return nil
	}
	if err == nil {
		err = errors.New("it ended with 0 and not with 42")
	}
	return &Problem{Proof, fmt.Errorf("a test program for %s did not run: %w", arch, err)}
}
