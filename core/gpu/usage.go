package gpu

import (
	"bufio"
	"cmp"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// How busy cards are. Nothing here opens a card, and nobody waits for one that hangs.
//
// NVIDIA's numbers come from one nvidia-smi that goes on by itself (-l) for as
// long as somebody asks: starting it anew for each answer costs a driver without
// persistence mode a second and more. Netdata does the same
// (https://github.com/netdata/netdata, go.d nvidia_smi, loop_mode).
// AMD's are files in /sys (https://docs.kernel.org/gpu/amdgpu/thermal.html).
// Intel's drivers only count for each program what it does on the card
// (https://docs.kernel.org/gpu/drm-usage-stats.html), so the programs of the
// container that has the card are added up.

// reading is what was last found out about a card.
type reading struct {
	at          time.Time
	percent     float64 // below 0: not known
	used, total uint64  // bytes; total 0: not known
	celsius     float64 // 0: not known
}

// meter has the readings of all cards of the machine, whichever backend asks.
type meter struct {
	mu      sync.Mutex
	cards   map[string]reading // by Device.UUID
	reading map[string]bool    // cards that are being read
	counted map[string]counts  // what the last reading of an Intel card counted

	smi struct {
		stop         context.CancelFunc // nil: none runs
		every        time.Duration
		asked, heard time.Time
		next         time.Time // not started again before
	}
}

var meters = &meter{cards: map[string]reading{}, reading: map[string]bool{}, counted: map[string]counts{}}

// patience is how long an answer waits for a card that is read at this moment. It takes far less, unless the card hangs.
const patience = 250 * time.Millisecond

// Use is how busy the devices of a container are, by their UUIDs as in Label.
// A device whose use nobody can tell is left out, such as a part of a card.
func (h *Host) Use(ctx context.Context, container string, uuids []string) []*containerv1.GpuStats {
	h.mu.Lock()
	s := h.last
	h.mu.Unlock()
	if s == nil { // nobody has looked since Kild started, and the container is older
		s, _ = h.now(ctx)
	}
	var out []*containerv1.GpuStats
	for _, d := range s.Devices {
		if !slices.Contains(uuids, d.UUID) {
			continue
		}
		if r, ok := meters.read(ctx, d, h.proc(), h.Cgroup(container), h.Settings); ok {
			out = append(out, &containerv1.GpuStats{Id: h.id(d), Percent: float32(r.percent), MemoryBytes: r.used, MemoryTotalBytes: cmp.Or(r.total, d.Memory), Temperature: float32(r.celsius)})
		}
	}
	return out
}

func (m *meter) read(ctx context.Context, d Device, proc, cgroup string, set Settings) (reading, bool) {
	every := set.metrics()
	m.mu.Lock()
	defer m.mu.Unlock()
	if d.Vendor == NVIDIA.Name {
		m.follow(every, set.Timeout())
	} else if !m.reading[d.UUID] && time.Since(m.cards[d.UUID].at) >= every {
		m.reading[d.UUID] = true
		before, done := m.counted[d.UUID], make(chan struct{})
		go func() {
			defer close(done)
			var r reading
			now := before
			if d.Vendor == AMD.Name {
				r = amdUse("/", d)
			} else {
				r, now = intelUse("/", proc, d, cgroup, before)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			r.at = time.Now()
			m.cards[d.UUID], m.counted[d.UUID] = r, now
			delete(m.reading, d.UUID)
		}()
		m.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		case <-time.After(patience):
		}
		m.mu.Lock()
	}
	r, ok := m.cards[d.UUID]
	return r, ok && time.Since(r.at) < 3*every+patience // else it hangs, and nobody knows
}

// ---- NVIDIA ----

const useFields = "uuid,utilization.gpu,memory.used,memory.total,temperature.gpu"

// follow sees to it that nvidia-smi runs. m.mu is held.
func (m *meter) follow(every, timeout time.Duration) {
	s := &m.smi
	s.asked = time.Now()
	if s.stop != nil {
		if every < s.every { // the next question starts one that says more
			s.stop()
			s.next = time.Time{}
		}
		return
	}
	if time.Now().Before(s.next) {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	s.stop, s.every, s.heard, s.next = stop, every, time.Now(), time.Now().Add(timeout)
	go func() {
		defer stop()
		m.listen(ctx, every)
		m.mu.Lock()
		defer m.mu.Unlock()
		s.stop = nil
	}()
	go func() { // ends it when nobody asks any more, or when it says nothing
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.mu.Lock()
				over := time.Since(s.asked) > 10*every || time.Since(s.heard) > 3*every+timeout
				m.mu.Unlock()
				if over {
					stop()
					return
				}
			}
		}
	}()
}

// listen runs nvidia-smi until ctx ends. One that hangs in the kernel holds this
// up until it ends, and no second one starts beside it.
func (m *meter) listen(ctx context.Context, every time.Duration) {
	exe, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return // the checklist says it
	}
	cmd := exec.CommandContext(ctx, exe, "--query-gpu="+useFields, "--format=csv,noheader,nounits", "-l", strconv.Itoa(max(1, int(every.Seconds())))) //nolint:gosec // the driver's own program, with fixed arguments
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return
	}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		m.hear(lines.Text())
	}
	_ = cmd.Wait()
}

// hear reads a line such as "GPU-…, 35, 1024, 24564, 61". What a card does not say is "[N/A]".
func (m *meter) hear(line string) {
	f := strings.Split(line, ",")
	if len(f) != 5 || !strings.HasPrefix(f[0], "GPU-") {
		return // a warning, or a card that does not answer
	}
	r := reading{at: time.Now(), percent: number(f[1]), used: uint64(max(0, number(f[2]))) << 20, total: uint64(max(0, number(f[3]))) << 20, celsius: max(0, number(f[4]))}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cards[f[0]], m.smi.heard = r, r.at
}

// number is -1 for what is none.
func number(s string) float64 {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// ---- AMD and Intel ----

func amdUse(root string, d Device) reading {
	dir := filepath.Join(root, pciDir, d.bus)
	r := reading{percent: number(line(dir, "gpu_busy_percent")), celsius: celsius(dir, "temp1_input")}
	if r.percent < 0 && line(dir, "power/runtime_status") == "suspended" {
		r.percent = 0 // it sleeps, and asking does not wake it
	}
	r.used, _ = strconv.ParseUint(line(dir, "mem_info_vram_used"), 10, 64)
	r.total, _ = strconv.ParseUint(line(dir, "mem_info_vram_total"), 10, 64)
	return r
}

// celsius is a temperature of a card, 0 when it does not say.
func celsius(dir, sensor string) float64 {
	list, _ := filepath.Glob(filepath.Join(dir, "hwmon/hwmon*", sensor))
	for _, name := range list {
		return max(0, number(line(name))/1000)
	}
	return 0
}

// counts is how far the drivers of Intel's cards have counted.
type counts struct {
	at    time.Time
	busy  map[[2]string]uint64 // by kind of engine and client
	total map[string]uint64    // xe: what an engine would have if it never rested, by kind; i915 counts in nanoseconds
}

// intelUse adds up what the programs in a container do on its card. Each way a
// program has the card open is a client of the driver, and one client can be open
// under many numbers and in many programs.
func intelUse(root, proc string, d Device, cgroup string, before counts) (reading, counts) {
	now := counts{at: time.Now(), busy: map[[2]string]uint64{}, total: map[string]uint64{}}
	r, engines := reading{}, map[string]float64{}
	seen := map[string]bool{}
	list, _ := os.ReadDir(proc)
	for _, e := range list {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !inside(proc, pid, cgroup) {
			continue
		}
		for _, fd := range cardFiles(filepath.Join(proc, e.Name(), "fd")) {
			f := map[string]string{}
			for l := range strings.Lines(line(proc, e.Name(), "fdinfo", fd)) {
				k, v, _ := strings.Cut(l, ":")
				f[k] = strings.TrimSpace(v)
			}
			client := f["drm-client-id"]
			if f["drm-pdev"] != d.bus || seen[client] {
				continue
			}
			seen[client] = true
			for k, v := range f {
				switch kind, what := engine(k); what {
				case "capacity":
					engines[kind] = max(1, number(v))
				case "busy":
					n, _, _ := strings.Cut(v, " ") // "1234 ns"
					now.busy[[2]string{kind, client}], _ = strconv.ParseUint(n, 10, 64)
					engines[kind] = max(1, engines[kind])
				case "total":
					now.total[kind], _ = strconv.ParseUint(v, 10, 64)
				case "memory":
					r.used += size(v)
				}
			}
		}
	}
	dir := filepath.Join(root, pciDir, d.bus)
	if r.celsius = celsius(dir, "temp2_input"); r.celsius == 0 { // xe has the whole card's there, i915 in the first one
		r.celsius = celsius(dir, "temp1_input")
	}
	if len(seen) > 0 && len(engines) == 0 || before.at.IsZero() {
		r.percent = -1 // this driver does not count, or there is nothing to compare with yet
		return r, now
	}
	for kind, several := range engines { // as with NVIDIA's: one that is busy is enough
		var did float64
		for k, n := range now.busy {
			if last := before.busy[k]; k[0] == kind && n > last { // a driver may take back a little of what it had counted
				did += float64(n - last)
			}
		}
		of := float64(now.at.Sub(before.at).Nanoseconds())
		if t, ok := now.total[kind]; ok {
			of = float64(t) - float64(before.total[kind])
		}
		if of > 0 {
			r.percent = max(r.percent, min(100, did/of/several*100))
		}
	}
	return r, now
}

// cardFiles are the numbers under which a program has cards open.
func cardFiles(dir string) (out []string) {
	f, err := os.Open(dir)
	if err != nil {
		return nil // it ended
	}
	defer func() { _ = f.Close() }() // read side
	names, _ := f.Readdirnames(maxFiles)
	for _, n := range names {
		if at, _ := os.Readlink(filepath.Join(dir, n)); strings.Contains(at, "/renderD") {
			out = append(out, n)
		}
	}
	return out
}

// maxFiles is how many open files of a program are looked at.
// shortcut: a program that has more may have its card further back, and then its use is too low. Raise it when one does.
const maxFiles = 4096

// engine takes the name of a count apart.
func engine(key string) (kind, what string) {
	for _, x := range [][2]string{{"drm-engine-capacity-", "capacity"}, {"drm-engine-", "busy"}, {"drm-cycles-", "busy"}, {"drm-total-cycles-", "total"},
		{"drm-resident-vram", "memory"}, {"drm-resident-local", "memory"}} {
		if kind, ok := strings.CutPrefix(key, x[0]); ok {
			return kind, x[1]
		}
	}
	return "", ""
}

// size reads "1234 KiB".
func size(s string) uint64 {
	n, unit, _ := strings.Cut(s, " ")
	v, _ := strconv.ParseUint(n, 10, 64)
	switch strings.TrimSpace(unit) {
	case "KiB":
		return v << 10
	case "MiB":
		return v << 20
	}
	return v
}
