package telemetry

import (
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/telemetry/cgroup"
)

// Counters are how much the disk and the network of this machine have done since it started (D514).
type Counters struct {
	Clock        time.Duration // since this process started
	DiskBusy     time.Duration // the busiest of the disks that dir is on
	KnowsDisk    bool
	DiskKind     string // ssd, hdd; "": not known
	Net          cgroup.NetCounters
	KnowsNetwork bool
	Mbits        uint64 // the network's speed; 0: not known
}

var started = time.Now()

// underEvery is how often it is looked up again which disks a folder is on: that takes many small
// files, and hardly ever changes.
const underEvery = 5 * time.Minute

var under struct {
	sync.Mutex
	dir, kind string
	disks     []string
	at        time.Time
}

func disksUnder(dir string) ([]string, string) {
	under.Lock()
	defer under.Unlock()
	if under.dir != dir || time.Since(under.at) > underEvery {
		disks, device := hostmem.Disks(os.DirFS("/"), dir)
		under.dir, under.disks, under.at, under.kind = dir, disks, time.Now(), ""
		switch device {
		case "nvme", "ssd":
			under.kind = "ssd"
		case "hdd":
			under.kind = "hdd"
		}
	}
	return under.disks, under.kind
}

// ReadCounters reads them for the disks that dir is on and the network that leads out.
func ReadCounters(dir string) Counters {
	root := os.DirFS("/")
	c := Counters{Clock: time.Since(started)}
	if !strings.Contains(read(root, "proc/1/environ"), "container=lxc") { // there it is the host's, which others use too
		var disks []string
		disks, c.DiskKind = disksUnder(dir)
		c.DiskBusy, c.KnowsDisk = diskBusy(read(root, "proc/diskstats"), disks)
	}
	if out := wayOut(read(root, "proc/net/route"), read(root, "proc/net/ipv6_route")); out != "" {
		c.Net, c.KnowsNetwork = cgroup.NetDevOf(read(root, "proc/net/dev"), out)
		if n, err := strconv.ParseInt(strings.TrimSpace(read(root, "sys/class/net/"+out+"/speed")), 10, 64); err == nil && n > 0 { // -1: it does not know
			c.Mbits = uint64(n)
		}
	}
	return c
}

func read(root fs.FS, name string) string {
	b, _ := fs.ReadFile(root, name) // one that is missing says nothing
	return string(b)
}

// diskBusy is how long the busiest of these disks had something to do: the 10th number behind a name
// in /proc/diskstats (docs.kernel.org/admin-guide/iostats.html). A disk that works on many requests at
// once can be busy all the time and still take more.
func diskBusy(stats string, disks []string) (most time.Duration, ok bool) {
	for line := range strings.Lines(stats) {
		w := strings.Fields(line)
		if len(w) < 14 {
			continue
		}
		for _, d := range disks {
			if w[2] != d {
				continue
			}
			if ms, err := strconv.ParseInt(w[12], 10, 64); err == nil {
				most, ok = max(most, time.Duration(ms)*time.Millisecond), true
			}
		}
	}
	return most, ok
}

// wayOut is the network card that leads to everywhere else: the one of the default route with the
// lowest metric, over IPv4 if there is one.
func wayOut(v4, v6 string) string {
	best, out := uint64(0), ""
	take := func(name, metric string, base int) {
		if n, err := strconv.ParseUint(metric, base, 64); err == nil && name != "lo" && (out == "" || n < best) {
			best, out = n, name
		}
	}
	for line := range strings.Lines(v4) { // Iface Destination Gateway Flags RefCnt Use Metric Mask …
		if w := strings.Fields(line); len(w) >= 8 && w[1] == "00000000" && w[7] == "00000000" {
			take(w[0], w[6], 10)
		}
	}
	if out != "" {
		return out
	}
	for line := range strings.Lines(v6) { // destination prefix source prefix next metric … name
		if w := strings.Fields(line); len(w) >= 10 && strings.Trim(w[0], "0") == "" && w[1] == "00" {
			take(w[9], w[5], 16)
		}
	}
	return out
}
