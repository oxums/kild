package swapfile_test

// A real kernel and a program that really has its memory in the file. As root
// with KILD_TEST_MEMORY=1 (just test-root memory). It takes 600 MiB of disk and
// of memory for some seconds.

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/swapfile"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

const (
	filled   = 500 * int(mib)
	pageSize = 4096
)

// TestMain: the program that fills the swap, and the agent that is killed, are this binary again.
func TestMain(m *testing.M) {
	dir := os.Getenv("KILD_SWAPFILE_AGENT")
	switch {
	case os.Getenv("KILD_SWAPFILE_FILL") != "":
		fill()
	case dir != "":
		a := realAgent(context.Background(), dir)
		go a.Run()
		fmt.Println("asked", a.Remove(0))
		select {}
	default:
		os.Exit(m.Run())
	}
}

// fill takes memory, and looks through all of it for every line it is given.
func fill() {
	b := make([]byte, filled)
	for i := 0; i < len(b); i += pageSize {
		b[i], b[i+1], b[i+2] = byte(i>>12), byte(i>>20), 1
	}
	fmt.Println("full")
	for in := bufio.NewScanner(os.Stdin); in.Scan(); {
		bad := 0
		for i := 0; i < len(b); i += pageSize {
			if b[i] != byte(i>>12) || b[i+1] != byte(i>>20) || b[i+2] != 1 {
				bad++
			}
		}
		fmt.Println("bad", bad)
	}
}

// realAgent has its folder behind a link, as a machine whose /var is on another disk.
func realAgent(ctx context.Context, dir string) *swapfile.Manager {
	return swapfile.New(ctx, swapfile.Options{Note: filepath.Join(dir, "swap.json"), Dir: func() string { return filepath.Join(dir, "link", "kild-swap") },
		Check: func() time.Duration { return 50 * time.Millisecond }, Retry: func() time.Duration { return time.Second },
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil)), Machine: swapfile.Here()})
}

// TestKilledAgentLive: the agent is killed while swapoff reads a program's memory
// back. That swapoff only looks for signals between two programs, so the next
// agent finds it still at work. The file goes, and the program's memory is right.
func TestKilledAgentLive(t *testing.T) {
	if os.Getenv("KILD_TEST_MEMORY") == "" {
		t.Skip("set KILD_TEST_MEMORY=1 to run with a real swap file (root, Linux): just test-root memory")
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sh := func(argv ...string) {
		t.Helper()
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil { //nolint:gosec // a test's own
			t.Fatalf("%v: %v %s", argv, err, out)
		}
	}
	dir := realName(t.TempDir())
	ok(os.Mkdir(filepath.Join(dir, "disk"), 0o700))
	ok(os.Symlink("disk", filepath.Join(dir, "link")))
	file, note := filepath.Join(dir, "disk", "kild-swap", "swapfile"), filepath.Join(dir, "swap.json")
	on := func() bool {
		raw, err := os.ReadFile("/proc/swaps")
		ok(err)
		return strings.Contains(string(raw), file)
	}
	t.Cleanup(func() {
		if on() {
			_ = exec.Command("swapoff", file).Run() //nolint:gosec // a test's own
		}
	})
	done := func(m *swapfile.Manager) swapfile.State {
		t.Helper()
		for end := time.Now().Add(3 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
			if s := m.State(); s.Doing == "" {
				return s
			} else if time.Now().After(end) {
				t.Fatalf("it never ends: %+v", s)
			}
		}
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	m := realAgent(ctx, dir)
	ok(m.Add(uint64(filled)+100*mib, 0))
	s := done(m)
	if !s.On || !on() {
		t.Fatalf("%+v", s)
	}
	if s.Path != file {
		t.Errorf("it is called %s, and the kernel lists %s", s.Path, file)
	}
	stop()
	sh("swapoff", file) // and on again before all other swap of this machine, so that the program's memory goes there
	sh("swapon", "-p", "32767", file)

	const group = "/kild-swapfile-test"
	ok(cgroup.Make(group, []cgroup.Limit{{File: "memory.max", Value: "67108864", Must: true}}))
	t.Cleanup(func() {
		if err := cgroup.End(group, 30*time.Second); err != nil {
			t.Error(err)
		}
	})
	fd, err := os.Open(cgroup.Root + group)
	ok(err)
	defer func() { _ = fd.Close() }()
	program := exec.Command(os.Args[0]) //nolint:gosec // a test's own
	program.Env = append(os.Environ(), "KILD_SWAPFILE_FILL=1")
	program.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(fd.Fd()), Pdeathsig: syscall.SIGKILL} //nolint:gosec // a small number
	in, err := program.StdinPipe()
	ok(err)
	out, err := program.StdoutPipe()
	ok(err)
	ok(program.Start())
	defer func() { _ = program.Process.Kill(); _ = program.Wait() }()
	said := bufio.NewScanner(out)
	if !said.Scan() || said.Text() != "full" {
		t.Fatalf("the program says %q %v", said.Text(), said.Err())
	}
	ok(os.WriteFile(filepath.Join(cgroup.Root+group, "memory.max"), []byte("max"), 0)) // there is room for it again
	if s = m.State(); s.Used < 300*mib {
		t.Fatalf("too little of the program is in the file: %+v", s)
	}

	agent := exec.Command(os.Args[0]) //nolint:gosec // a test's own
	agent.Env, agent.Stderr = append(os.Environ(), "KILD_SWAPFILE_AGENT="+dir), os.Stderr
	first, err := agent.StdoutPipe()
	ok(err)
	ok(agent.Start())
	if l := bufio.NewScanner(first); !l.Scan() || l.Text() != "asked <nil>" {
		t.Errorf("the agent says %q", l.Text())
	}
	for end := time.Now().Add(10 * time.Second); exec.Command("pgrep", "-f", "swapoff .*"+filepath.Base(dir)).Run() != nil && on() && time.Now().Before(end); { //nolint:gosec // a test's own
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	ok(agent.Process.Kill())
	_ = agent.Wait()
	t.Logf("the agent is gone, and the file is still listed: %v", on()) // false: this disk was faster than the test

	next := realAgent(t.Context(), dir)
	go next.Run()
	gone := func() bool { _, err := os.Lstat(note); return os.IsNotExist(err) }
	for end := time.Now().Add(time.Minute); !gone() && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(3 * time.Second) // some tries later
	if s = done(next); s.Size != 0 || on() || !gone() {
		t.Errorf("the file was to go: %+v, on: %v", s, on())
	}
	if _, err := os.Lstat(filepath.Dir(file)); !os.IsNotExist(err) {
		t.Errorf("its folder stays: %v", err)
	}
	_, err = in.Write([]byte("\n"))
	ok(err)
	if !said.Scan() || said.Text() != "bad 0" {
		t.Errorf("the program's memory: %q", said.Text())
	}
}
