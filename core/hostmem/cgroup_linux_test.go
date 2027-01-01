//go:build linux

package hostmem

// Real cgroups, real swap and programs that really take memory. As root with
// KILD_TEST_MEMORY=1 (just test-root memory). They take a few hundred MiB; the
// recorder (record_linux_test.go) takes all of the machine.

import (
	"bufio"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

const testParent = "/kild-memory-test"

const mib = 1 << 20

// TestMain: the programs that take memory are this binary again.
func TestMain(m *testing.M) {
	if a := strings.Fields(os.Getenv("KILD_MEMORY_PROGRAM")); len(a) > 0 {
		program(a)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// mapped is n MiB of memory outside of Go's heap, written once.
func mapped(n int) []byte {
	b, err := unix.Mmap(-1, 0, n*mib, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		fmt.Println("mmap:", err)
		os.Exit(1)
	}
	page := make([]byte, 4096)
	_, _ = rand.Read(page)
	for i := 0; i < len(b); i += len(page) {
		copy(b[i:], page)
		b[i] = byte(i >> 12)
	}
	return b
}

// touch writes to every page of b once and says how long that took.
func touch(b []byte) time.Duration {
	t := time.Now()
	for i := 0; i < len(b); i += 4096 {
		b[i]++
	}
	return time.Since(t)
}

// program is one that takes memory: "<what> <numbers>".
func program(a []string) {
	n := func(i int) int { v, _ := strconv.Atoi(a[i]); return v }
	switch a[0] {
	case "serve": // cold and hot MiB: a service that keeps its hot part in use, and says how long its slowest round took
		cold, hot := mapped(n(1)), mapped(max(1, n(2)))
		fmt.Println("ready")
		for {
			var worst time.Duration
			for t := time.Now(); time.Since(t) < time.Second; time.Sleep(5 * time.Millisecond) {
				worst = max(worst, touch(hot))
			}
			fmt.Println("worst", worst.Microseconds())
			cold[0]++
		}
	case "leak": // MiB a second, after waiting some seconds, and the most
		fmt.Println("ready")
		time.Sleep(time.Duration(n(2)) * time.Second)
		var all [][]byte
		for t, got := time.Now(), 0; ; time.Sleep(20 * time.Millisecond) {
			for want := int(time.Since(t).Seconds() * float64(n(1))); got < min(want, n(3)); got += 4 {
				all = append(all, mapped(4))
			}
			_ = all
		}
	case "work": // MiB that it uses all the time
		b := mapped(n(1))
		fmt.Println("ready")
		for {
			touch(b)
		}
	case "hold": // MiB that it never uses again
		b := mapped(n(1))
		fmt.Println("ready")
		time.Sleep(time.Hour)
		runtime.KeepAlive(b)
	case "late": // MiB that it uses all the time, after some seconds
		fmt.Println("ready")
		time.Sleep(time.Duration(n(2)) * time.Second)
		var all [][]byte
		for got := 0; ; got += 64 {
			if got < n(1) {
				all = append(all, mapped(64))
			}
			for _, b := range all {
				touch(b)
			}
		}
	case "answer": // hot and cold MiB
		answerProgram(mapped(n(1)), mapped(n(2)), asked())
	case "disk": // a file
		diskProgram(a[1])
	case "read": // a file, again and again
		fmt.Println("ready")
		for {
			f, err := os.Open(a[1])
			if err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
			_, _ = io.Copy(io.Discard, onlyReader{f})
			_ = f.Close()
		}
	}
}

// asked reads what a program is sent, line by line.
func asked() func() (string, bool) {
	in := bufio.NewScanner(os.Stdin)
	return func() (string, bool) { ok := in.Scan(); return in.Text(), ok }
}

type onlyReader struct{ io.Reader }

// started is a program in a cgroup of its own.
type started struct {
	dir string
	cmd *exec.Cmd
	in  io.Writer
	out *lines
}

// lines keeps the last line that was written.
type lines struct{ c chan string }

func (l *lines) Write(b []byte) (int, error) {
	for s := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		select {
		case <-l.c:
		default:
		}
		l.c <- s
	}
	return len(b), nil
}

// start runs a program in the cgroup <testParent>/<name> with its limits. adj is who the kernel kills first.
func start(t *testing.T, name string, limits []cgroup.Limit, adj int, argv []string, env ...string) *started {
	t.Helper()
	s := &started{dir: testParent + "/" + name, out: &lines{c: make(chan string, 1)}}
	if err := cgroup.Make(s.dir, limits); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(cgroup.Root+s.dir, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	s.cmd = exec.Command(argv[0], argv[1:]...) //nolint:gosec // a test's own
	s.cmd.Env = append(os.Environ(), env...)
	s.cmd.Stdout, s.cmd.Stderr = s.out, os.Stderr
	s.cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: fd, Pdeathsig: syscall.SIGKILL}
	if s.in, err = s.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.cmd.Wait() }()
	_ = os.WriteFile(filepath.Join("/proc", strconv.Itoa(s.cmd.Process.Pid), "oom_score_adj"), []byte(strconv.Itoa(adj)), 0)
	t.Cleanup(func() {
		if err := cgroup.End(s.dir, 30*time.Second); err != nil {
			t.Error(err)
		}
	})
	return s
}

// run is start for one of the programs above; it waits until the memory is taken.
func run(t *testing.T, name string, limits []cgroup.Limit, adj int, what string) *started {
	t.Helper()
	s := start(t, name, limits, adj, []string{os.Args[0]}, "KILD_MEMORY_PROGRAM="+what)
	select {
	case l := <-s.out.c:
		if l != "ready" && !strings.HasPrefix(l, "worst") {
			t.Fatalf("%s: %s", name, l)
		}
	case <-time.After(3 * time.Minute):
		t.Fatalf("%s did not get its memory", name)
	}
	return s
}

func (s *started) read(t *testing.T) cgroup.Sample {
	t.Helper()
	x, err := cgroup.Read(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func needMemory(t *testing.T) {
	if os.Getenv("KILD_TEST_MEMORY") == "" {
		t.Skip("set KILD_TEST_MEMORY=1 to run with real cgroups (root, Linux): just test-root memory")
	}
}

// swapFile adds n MiB of swap for one test.
func swapFile(t *testing.T, n int) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "swap")
	for _, c := range [][]string{{"fallocate", "-l", strconv.Itoa(n) + "M", f}, {"chmod", "600", f}, {"mkswap", f}, {"swapon", f}} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil { //nolint:gosec // a test's own
			t.Fatalf("%v: %v %s", c, err, out)
		}
	}
	t.Cleanup(func() { _ = exec.Command("swapoff", f).Run() }) //nolint:gosec // a test's own
}

// F53: the kernel takes a service's cold memory to swap when it is asked, and
// the part that is in use stays, so the service goes on as fast as before.
func TestReclaimColdLive(t *testing.T) {
	needMemory(t)
	swapFile(t, 1024)
	s := run(t, "cold", nil, 0, "serve 300 20")
	worst := func(secs int) int { // of the middle second: one slow read of a disk that others use too says nothing
		w := make([]int, secs)
		for i := range w {
			w[i], _ = strconv.Atoi(strings.TrimPrefix(<-s.out.c, "worst "))
		}
		slices.Sort(w)
		return w[secs/2]
	}
	worst(2)
	quiet, was := worst(3), s.read(t)
	var freed uint64
	for range 8 {
		n, err := cgroup.Reclaim(t.Context(), s.dir, 32*mib, 0)
		if err != nil {
			t.Fatal(err)
		}
		freed += n
		time.Sleep(200 * time.Millisecond)
	}
	during, now := worst(3), s.read(t)
	t.Logf("256 MiB asked for, %s came back: in memory %s, then %s; in swap %s; the slowest round of a usual second took %d µs before and %d µs then; it stalled %.2f%%",
		Size(freed), Size(was.AnonBytes), Size(now.AnonBytes), Size(now.SwapBytes), quiet, during, now.MemoryPressure)
	if freed < 200*mib || now.AnonBytes > was.AnonBytes-200*mib || now.SwapBytes < 200*mib {
		t.Error("its cold memory did not go to swap")
	}
	if during > max(20*quiet, 50_000) {
		t.Errorf("a round took %d µs, and %d µs before", during, quiet)
	}
}

// Asking for more than there is ends at once, with what there was. The kernel
// says EAGAIN then, for which Go's own files wait for ever.
func TestReclaimTooMuchLive(t *testing.T) {
	needMemory(t)
	swapFile(t, 256)
	for name, limits := range map[string][]cgroup.Limit{"may swap": nil, "may not swap": {{File: "memory.swap.max", Value: "0"}}} {
		s := run(t, strings.ReplaceAll(name, " ", "-"), limits, 0, "hold 40")
		type answer struct {
			n   uint64
			err error
		}
		got, start := make(chan answer, 1), time.Now()
		go func() {
			n, err := cgroup.Reclaim(t.Context(), s.dir, 1<<30, 0)
			got <- answer{n, err}
		}()
		select {
		case a := <-got:
			t.Logf("%s: 1 GiB asked for, %s came back in %s", name, Size(a.n), time.Since(start))
			if a.err != nil || a.n > 60*mib || limits == nil && a.n == 0 { // how much of it is the kernel's choice
				t.Errorf("%s: %s came back, %v", name, Size(a.n), a.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the call did not end", name)
		}
	}
}

// F54: what may not go to swap is read from the kernel, for every cgroup and not
// only for services.
func TestStuckLive(t *testing.T) {
	needMemory(t)
	was := cgroup.Stuck(cgroup.Root)
	grew := func(what string, want uint64) {
		t.Helper()
		start := time.Now()
		n := cgroup.Stuck(cgroup.Root)
		took := time.Since(start)
		groups := 0
		_ = filepath.WalkDir(cgroup.Root, func(_ string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				groups++
			}
			return nil
		})
		t.Logf("%s: %s are stuck, %s before. Asking %d cgroups took %s", what, Size(n), Size(was), groups, took)
		if n < was+want-min(want, 40*mib) || n > was+want+40*mib {
			t.Errorf("%s: %s are stuck, want %s more than %s", what, Size(n), Size(want), Size(was))
		}
	}
	run(t, "swaps", nil, 0, "work 200")
	grew("one that may swap", 0)
	run(t, "stuck", []cgroup.Limit{{File: "memory.swap.max", Value: "0"}}, 0, "work 200")
	grew("and one that may not", 200*mib)
}

// F56: files that a service reads are told apart from its own memory, which is
// all that comes free when it stops. Whether they count as memory in use depends
// on the kernel: with the multi-generational LRU they do not, however often they are read.
func TestGainIsNotCacheLive(t *testing.T) {
	needMemory(t)
	f := filepath.Join(t.TempDir(), "file")
	if out, err := exec.Command("dd", "if=/dev/urandom", "of="+f, "bs=1M", "count=300").CombinedOutput(); err != nil { //nolint:gosec // a test's own
		t.Fatalf("%v %s", err, out)
	}
	unix.Sync()
	_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("1"), 0) // or the pages belong to dd's cgroup
	s := run(t, "reader", nil, 0, "read "+f)
	time.Sleep(4 * time.Second)
	x := s.read(t)
	t.Logf("a reader of a 300 MiB file: %s in use as graphs show it, %s of files, %s of its own", Size(x.MemoryBytes), Size(x.FileBytes), Size(x.AnonBytes))
	if x.FileBytes < 250*mib || x.AnonBytes > 60*mib {
		t.Error("its files and its own memory are not told apart")
	}
}

// F54: a swap limit changes while a service runs. Lowered below what is there, the
// kernel keeps it there until it is used, and nothing breaks (edge case 3).
func TestLowerSwapLive(t *testing.T) {
	needMemory(t)
	swapFile(t, 512)
	if !cgroup.CanLimitSwap() {
		t.Fatal("this kernel limits no swap")
	}
	s := run(t, "lower", nil, 0, "hold 200")
	reclaim := func(n uint64) uint64 {
		t.Helper()
		if _, err := cgroup.Reclaim(t.Context(), s.dir, n, 0); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		return s.read(t).SwapBytes
	}
	limit := func(n int64) {
		t.Helper()
		if err := cgroup.LimitSwap(s.dir, n); err != nil {
			t.Fatal(err)
		}
	}
	limit(64 * mib)
	if in := reclaim(150 * mib); in > 64*mib || in < 32*mib {
		t.Errorf("%s are in swap, and 64 MiB may be", Size(in))
	}
	limit(-1)
	in := reclaim(150 * mib)
	if in < 100*mib {
		t.Errorf("without a limit only %s are in swap", Size(in))
	}
	limit(16 * mib)
	time.Sleep(time.Second)
	now := s.read(t)
	t.Logf("lowered to 16 MiB: %s were in swap, %s are", Size(in), Size(now.SwapBytes))
	if now.SwapBytes < in/2 {
		t.Error("the kernel took it back at once")
	}
	if after := reclaim(16 * mib); after > now.SwapBytes+mib {
		t.Errorf("more went there above the limit: %s, then %s", Size(now.SwapBytes), Size(after))
	}
	if err := s.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("it does not run any more: %v", err)
	}
}
