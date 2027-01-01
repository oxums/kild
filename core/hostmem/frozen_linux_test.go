//go:build linux

package hostmem

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

// diskProgram is a neighbour on the same disk: every 10 ms it reads 4 KiB from it and writes 4 KiB to it, and says
// once a second how long that took on average and at worst.
func diskProgram(name string) {
	const size = 64 * mib
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|unix.O_DIRECT, 0o600) //nolint:gosec // a test's own
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	b := mapped(1) // aligned, as O_DIRECT wants it
	for at := int64(0); at < size; at += mib {
		_, _ = f.WriteAt(b, at)
	}
	fmt.Println("ready")
	for i := int64(0); ; {
		var all, worst time.Duration
		n := 0
		for t := time.Now(); time.Since(t) < time.Second; time.Sleep(10 * time.Millisecond) {
			i = (i + 7919) % (size / 4096)
			at := time.Now()
			_, rerr := f.ReadAt(b[:4096], i*4096)
			_, werr := f.WriteAt(b[:4096], i*4096)
			if serr := unix.Fdatasync(int(f.Fd())); rerr != nil || werr != nil || serr != nil {
				fmt.Println(rerr, werr, serr)
				os.Exit(1)
			}
			took := time.Since(at)
			all, worst, n = all+took, max(worst, took), n+1
		}
		fmt.Println("disk", (all / time.Duration(n)).Microseconds(), worst.Microseconds())
	}
}

// answerProgram is a service: for every line it is sent it uses its hot memory, in no order, and answers. "all": the rest too.
func answerProgram(hot, cold []byte, ask func() (string, bool)) {
	for _, b := range [][]byte{hot, cold} { // half of it compresses well, as in most programs
		for i := 0; i < len(b); i += 4096 {
			clear(b[i+2048 : i+4096])
		}
	}
	fmt.Println("ready")
	for {
		l, ok := ask()
		if !ok {
			return
		}
		scattered(hot)
		if l == "all" {
			scattered(cold)
		}
		fmt.Println("answer")
	}
}

// scattered uses every page of b once, in an order that no readahead can guess.
func scattered(b []byte) {
	n := len(b) / 4096
	for i, at := 0, 0; i < n; i, at = i+1, (at+7919)%n { // a prime that no n here is a multiple of
		b[at*4096]++
	}
}

func (s *started) freeze(t *testing.T, on bool) {
	t.Helper()
	v := "0"
	if on {
		v = "1"
	}
	dir := cgroup.Root + s.dir
	if err := os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte(v), 0); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(200 * time.Microsecond) {
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.events")) //nolint:gosec // a test's own
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "frozen "+v) {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the kernel did not freeze it, or let it go on")
		}
	}
}

// F61: memory of a service that stands still goes to swap at the pace it is asked for, which counts as its own
// writes. Its wake ends that at once, and has all of it back soon (D467). What a neighbour on the same disk notices,
// and how long a first answer takes, differs too much between machines for a line, so it is in the log.
func TestFrozenGivesMemoryLive(t *testing.T) {
	needMemory(t)
	swapFile(t, 1024)
	const hot, cold, rate = 50, 250, 16 * mib
	other := run(t, "neighbour", nil, 0, "disk "+filepath.Join(t.TempDir(), "file"))
	s := run(t, "frozen", nil, 0, fmt.Sprintf("answer %d %d", hot, cold))

	// What the neighbour saw in the time that f takes, and for at least two seconds.
	meanwhile := func(f func()) string {
		select { // a line from before
		case <-other.out.c:
		default:
		}
		<-other.out.c
		done := make(chan struct{})
		go func() { f(); close(done) }()
		var all, worst int64
		n := int64(0)
		for over := false; !over || n < 2; n++ {
			var m, w int64
			if _, err := fmt.Sscanf(<-other.out.c, "disk %d %d", &m, &w); err != nil {
				t.Errorf("the neighbour: %v", err)
				return ""
			}
			all, worst = all+m, max(worst, w)
			select {
			case <-done:
				over = true
			default:
			}
		}
		return fmt.Sprintf("%s on average and %s at worst", time.Duration(all/n)*time.Microsecond, time.Duration(worst)*time.Microsecond)
	}
	// wake is how long its first answer takes to a request that came while it stood still.
	wake := func(what string) time.Duration {
		if _, err := s.in.Write([]byte(what + "\n")); err != nil {
			t.Fatal(err)
		}
		at := time.Now()
		s.freeze(t, false)
		go func() {
			if err := cgroup.BringBack(t.Context(), s.dir, 1<<30); err != nil {
				t.Error(err)
			}
		}()
		select {
		case <-s.out.c:
		case <-time.After(2 * time.Minute):
			t.Fatal("it did not answer")
		}
		return time.Since(at)
	}

	s.freeze(t, true)
	inMemory := wake("all")
	quiet := meanwhile(func() {})
	s.freeze(t, true)
	was, at := s.read(t), time.Now()
	moving := meanwhile(func() {
		if _, err := cgroup.Reclaim(t.Context(), s.dir, (hot+cold)*mib, rate); err != nil {
			t.Error(err)
		}
	})
	took, now := time.Since(at), s.read(t)
	moved, written := was.AnonBytes-min(now.AnonBytes, was.AnonBytes), now.IOWriteBytes-was.IOWriteBytes
	t.Logf("%s of %s went to swap in %s, and %s count as its writes. The neighbour's reads and writes took %s, and %s when nothing moved", Size(moved), Size(was.AnonBytes), took.Round(time.Millisecond), Size(written), moving, quiet)
	if moved < was.AnonBytes/5*4 || written < moved/2 {
		t.Error("the memory of a frozen service does not go to swap, or its writes are not its own")
	}
	if took < time.Duration(moved/rate)*time.Second/2 {
		t.Error("it went faster than asked for, which others on the disk feel")
	}
	first := wake("hot")
	all := wake("all")
	t.Logf("the first answer with all of it in swap took %s, and all of it was back %s later (%s in memory)", first, all, inMemory)
	if first+all > 6*time.Second { // page by page it was 10 to 13 s
		t.Error("its memory was not read back ahead of its use")
	}

	// A wake in the middle of it.
	s.freeze(t, true)
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan time.Time, 1)
	go func() {
		if _, err := cgroup.Reclaim(ctx, s.dir, (hot+cold)*mib, rate); err != nil {
			t.Errorf("the step: %v", err)
		}
		ended <- time.Now()
	}()
	time.Sleep(3 * time.Second)
	at = time.Now()
	stop()
	during := wake("hot")
	went := (<-ended).Sub(at)
	t.Logf("woken in the middle of it: the first answer took %s, and the step went on for %s", during, went)
	if went > time.Second {
		t.Error("a wake has to wait for the step that is under way")
	}
}
