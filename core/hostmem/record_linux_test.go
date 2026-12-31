//go:build linux

package hostmem

// Records the series in testdata: what a machine reads while something happens to
// it and nobody does anything about it. It takes all of the machine's memory, so
// it only ever runs on a machine that is for nothing else, as root:
//
//	go test -c ./core/hostmem && sudo KILD_RECORD_MEMORY=/mnt/series ./hostmem.test -test.v -test.run TestRecord/leak

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

// part is one service of a scenario: a program and how the policy sees it.
type part struct {
	name, priority string
	wakes          bool
	limit          int // MiB, held there by the kernel (memory.high), 0: none
	run            string
}

func TestRecord(t *testing.T) {
	out := os.Getenv("KILD_RECORD_MEMORY")
	if out == "" {
		t.Skip("set KILD_RECORD_MEMORY to a directory to record series. It takes all of the machine's memory: use a machine that is for nothing else")
	}
	h, err := Read("/proc")
	if err != nil {
		t.Fatal(err)
	}
	total := int(h.TotalBytes / mib)
	big := filepath.Join(out, "big")
	bigFile := func(gib int) {
		if b, err := exec.Command("dd", "if=/dev/urandom", "of="+big, "bs=4M", "count="+strconv.Itoa(gib*256)).CombinedOutput(); err != nil { //nolint:gosec // its own
			t.Fatalf("%v %s", err, b)
		}
	}
	more := filepath.Join(out, "swap") // 8 GiB, so that a machine can thrash for minutes without being full
	manySwap := func() {
		if b, err := exec.Command("sh", "-c", "fallocate -l 8G "+more+" && chmod 600 "+more+" && mkswap "+more+" && swapon "+more).CombinedOutput(); err != nil { //nolint:gosec // its own
			t.Fatalf("%v %s", err, b)
		}
	}
	swap := func(on bool) func() {
		return func() {
			if on {
				_ = exec.Command("swapon", "-a").Run()
				if h, _ := Read("/proc"); h.SwapTotalBytes == 0 {
					t.Error("this machine has no swap, so the series shows less than it says")
				}
				return
			}
			if b, err := exec.Command("swapoff", "-a").CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, b)
			}
		}
	}
	pct := func(p float64) int { return int(float64(total) * p / 100) }
	mb := strconv.Itoa
	usual := func(more ...part) []part { // what most scenarios have beside the part that makes the trouble
		return append([]part{
			{"api", "normal", true, 0, "serve " + mb(pct(6)) + " 40"},
			{"web", "normal", true, 0, "serve " + mb(pct(4)) + " 40"},
			{"worker", "low", false, 0, "serve " + mb(pct(3)) + " 20"},
		}, more...)
	}
	for _, sc := range []struct {
		name, about string
		needed      bool
		secs        int
		leave       float64 // how much of the machine's memory is available at the start, percent
		before      func()
		parts       []part
		during      []string // a command beside the services, as a build is
	}{
		{"quiet", "Services with little to do and half of the memory free.", false, 60, 50, swap(false), usual(), nil},
		{"full", "4% of the memory is left, for good, and nobody wants more.", false, 150, 4, swap(false), usual(), nil},
		{"build", "A Go program is compiled from nothing, and it fits.", false, 200, 19, swap(false), usual(),
			[]string{"sh", "-c", "GOCACHE=" + out + "/gocache go build -a -p 2 -o /dev/null ./cmd/kild"}},
		{"big-build", "The same with twice the processors, and it does not fit.", true, 200, 15, swap(false), usual(),
			[]string{"sh", "-c", "GOCACHE=" + out + "/gocache go build -a -o /dev/null ./cmd/kild"}},
		{"backup", "8 GiB of files are read and written with 4.5% left.", false, 130, 4.5, func() { swap(false)(); bigFile(8) }, usual(),
			[]string{"sh", "-c", "while :; do cp " + big + " " + big + ".copy; done"}},
		{"zfs", "ZFS holds what it read, so little looks available.", false, 130, 4, func() { swap(false)(); zfsCache(t, out) }, usual(), nil},
		{"own-limit", "One service needs more than its own limit, and the machine has room.", false, 120, 40, swap(false),
			usual(part{"greedy", "normal", true, 512, "late 640 10"}), nil},
		{"leak", "A service takes 60 MiB more every second.", true, 120, 14, swap(false), usual(part{"leaky", "normal", true, 0, "leak 60 10 99999"}), nil},
		{"leak-swap", "The same with swap.", true, 200, 14, swap(true), usual(part{"leaky", "normal", true, 0, "leak 60 10 99999"}), nil},
		{"slow-leak", "A service takes 4 MiB more every second.", true, 300, 7, swap(false), usual(part{"leaky", "normal", true, 0, "leak 4 10 99999"}), nil},
		{"thrash-full", "Services use more than there is, all the time, and it fills the swap.", true, 120, 20, swap(true),
			usual(part{"busy", "normal", true, 0, "late " + mb(pct(14)) + " 15"}, part{"busier", "low", true, 0, "late " + mb(pct(14)) + " 15"}), nil},
		{"settles", "Everybody waits for memory for half a minute, until what nobody uses is in swap. Then all is well.", true, 120, 20, manySwap,
			usual(part{"busy", "normal", true, 0, "late " + mb(pct(14)) + " 15"}, part{"busier", "low", true, 0, "late " + mb(pct(14)) + " 15"}), nil},
		{"thrash", "Services use more than there is, all the time, with a lot of swap.", true, 120, 20, manySwap,
			usual(part{"busy", "normal", true, 0, "late " + mb(pct(22)) + " 15"}, part{"busier", "low", true, 0, "late " + mb(pct(22)) + " 15"}), nil},
		{"drop", "A service takes all but 1% of the memory within seconds.", true, 90, 30, swap(false),
			usual(part{"sudden", "normal", true, 0, "leak 4000 20 " + mb(pct(29))}), nil},
		{"critical-leak", "A critical service takes 40 MiB more every second.", true, 150, 14, swap(false), usual(part{"shop", "critical", true, 0, "leak 40 10 99999"}), nil},
		{"foreign", "A program that is not Kild's takes 40 MiB more every second.", true, 150, 14, swap(false), usual(part{"outside", "", false, 0, "leak 40 10 99999"}), nil},
	} {
		t.Run(sc.name, func(t *testing.T) {
			sc.before()
			host, _, _ := strings.Cut(strings.TrimSpace(run1("uname", "-r")), "\n")
			s := Series{Name: sc.name, About: sc.about, Needed: sc.needed, Machine: runtime.GOARCH + ", " + strconv.Itoa(runtime.NumCPU()) + " processors, Linux " + host}
			var ps []*started
			for _, p := range sc.parts {
				var limits []cgroup.Limit
				if p.limit > 0 {
					limits = []cgroup.Limit{{File: "memory.high", Value: strconv.Itoa(p.limit * mib), Must: true}}
				}
				ps = append(ps, run(t, sc.name+"-"+p.name, limits, 600, p.run))
				s.Services = append(s.Services, SeriesService{Name: p.name, Priority: p.priority, Wakes: p.wakes, LimitBytes: uint64(p.limit) * mib}) //nolint:gosec // not negative
			}
			// A critical database takes the rest, up to what is to be left.
			h, _ := Read("/proc")
			rest := max(1, int(h.AvailableBytes/mib)-pct(sc.leave)) //nolint:gosec // MiB
			db := "serve " + mb(rest) + " 60"
			if strings.HasPrefix(sc.name, "thrash") || sc.name == "settles" {
				db = "work " + mb(rest) // nothing of it is cold, or it would go to swap and all would be well
			}
			ps = append(ps, run(t, sc.name+"-db", nil, 400, db))
			s.Services = append(s.Services, SeriesService{Name: "db", Priority: "critical"})
			if len(sc.during) > 0 {
				start(t, sc.name+"-beside", nil, 700, sc.during)
			}
			begun, kills := time.Now(), oomKills()
			for time.Since(begun) < time.Duration(sc.secs)*time.Second {
				next := time.Now().Add(2 * time.Second)
				h, err := Read("/proc")
				if err != nil {
					t.Fatal(err)
				}
				at := time.Since(begun).Seconds()
				r := SeriesReading{Seconds: float64(int(at*10)) / 10, Host: h}
				for _, p := range ps {
					x, _ := cgroup.Read(p.dir)
					r.Services = append(r.Services, [5]uint64{x.AnonBytes, x.FileBytes, x.SwapBytes, x.RefaultBytes, uint64(x.MemoryPressure * 100)})
				}
				s.Readings = append(s.Readings, r)
				if oomKills() > kills {
					s.KilledAt = r.Seconds
					break // what comes after is another story
				}
				time.Sleep(time.Until(next))
			}
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(out, sc.name+".json"), b, 0o644); err != nil { //nolint:gosec // not secret
				t.Fatal(err)
			}
			last := s.Readings[len(s.Readings)-1]
			t.Logf("%s: %d readings, the kernel killed at %.0f s; at the end %s available, some %.1f, full %.1f", sc.name, len(s.Readings), s.KilledAt, Size(last.Host.AvailableBytes), last.Host.PressureSome, last.Host.PressureFull)
		})
	}
}

func run1(name string, args ...string) string {
	b, _ := exec.Command(name, args...).Output() //nolint:gosec // a test's own
	return string(b)
}

func oomKills() (n uint64) {
	b, _ := os.ReadFile("/proc/vmstat")
	numbers(string(b), func(k string, v uint64) {
		if k == "oom_kill" {
			n = v
		}
	})
	return n
}

// zfsCache reads a large file from a pool of its own until ZFS' cache holds it.
// The cache gives way as slowly as it does by default before ZFS 2.3 (zfs_arc_shrinker_limit
// in module/os/linux/zfs/arc_os.c: 10000 up to 2.2, 0 since).
func zfsCache(t *testing.T, dir string) {
	img, pool := filepath.Join(dir, "zfs.img"), "kildmem"
	for _, c := range []string{"modprobe zfs", "echo 10000 > /sys/module/zfs/parameters/zfs_arc_shrinker_limit", "truncate -s 9G " + img, "zpool create -O compression=off -O mountpoint=" + dir + "/pool " + pool + " " + img,
		"dd if=/dev/urandom of=" + dir + "/pool/f bs=4M count=1500",
		"for i in 1 2 3; do cat " + dir + "/pool/f > /dev/null; done"} {
		if b, err := exec.Command("sh", "-c", c).CombinedOutput(); err != nil { //nolint:gosec // a test's own
			t.Fatalf("%s: %v %s", c, err, b)
		}
	}
	t.Cleanup(func() { _ = exec.Command("zpool", "destroy", "-f", pool).Run() })
}
