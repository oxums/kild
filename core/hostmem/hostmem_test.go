package hostmem

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	mb = 1 << 20
	gb = 1 << 30
)

var t0 = time.Unix(1_800_000_000, 0)

func TestRead(t *testing.T) {
	dir := t.TempDir()
	put := func(name, s string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Read(dir); err == nil || !strings.Contains(err.Error(), "/proc/meminfo") {
		t.Errorf("without meminfo: %v", err)
	}
	put("meminfo", "MemTotal:        8000000 kB\nMemFree: 1 kB\nMemAvailable:    2000000 kB\nSwapTotal: 500 kB\nSwapFree: 400 kB\nActive(anon): 30 kB\nInactive(anon): 12 kB\nAnonPages: 99 kB\nHugePages_Total:       0\n")
	h, err := Read(dir)
	if err != nil || h.TotalBytes != 8_000_000<<10 || h.AvailableBytes != 2_000_000<<10 || h.SwapTotalBytes != 500<<10 || h.SwapFreeBytes != 400<<10 || h.AnonBytes != 42<<10 || h.PSI || h.ARCBytes != 0 {
		t.Errorf("read %+v, %v", h, err)
	}
	put("pressure/memory", "some avg10=1.50 avg60=0.20 avg300=0.00 total=1\nfull avg10=0.75 avg60=0.10 avg300=0.00 total=1\n")
	put("spl/kstat/zfs/arcstats", "13 1 0x01 147 39984 5 6\nname                            type data\nsize                            4    5000000000\nc_min                           4    1000000000\n")
	h, _ = Read(dir)
	if !h.PSI || h.PressureSome != 1.5 || h.PressureFull != 0.75 || h.ARCBytes != 5e9 || h.ARCMinBytes != 1e9 {
		t.Errorf("read %+v", h)
	}
	if got := h.Room(gb); got != 2_000_000<<10+4e9-gb {
		t.Errorf("room %d", got)
	}
	if (HostMemory{AvailableBytes: 5}).Room(10) != 0 {
		t.Error("the reserve can be more than there is")
	}
	put("12/status", "Name:\tjava\nVmRSS:\t 9000 kB\nRssAnon:\t    5000 kB\nRssShmem:\t 1000 kB\n")
	put("12/cgroup", "0::/system.slice/shop.service\n")
	put("13/status", "Name:\tpostgres\nRssAnon:\t    8000 kB\n")
	put("13/cgroup", "0::/kild/k-1\n")
	put("14/status", "Name:\tkthreadd\n")
	want := []Process{{PID: 13, Name: "postgres", Bytes: 8000 << 10, Cgroup: "/kild/k-1"}, {PID: 12, Name: "java", Bytes: 6000 << 10, Cgroup: "/system.slice/shop.service"}}
	if p := Programs(dir, 5); !slices.Equal(p, want) {
		t.Errorf("programs %+v", p)
	}
	if p := Programs(dir, 1); !slices.Equal(p, want[:1]) {
		t.Errorf("the biggest: %+v", p)
	}
}

// line makes readings of a 16 GiB machine, one every 2 s, the last at t0.
func line(n int, f func(i int, h *HostMemory)) []HostMemory {
	var hs []HostMemory
	for i := range n {
		h := HostMemory{At: t0.Add(time.Duration(i-n+1) * 2 * time.Second), TotalBytes: 16 * gb, AvailableBytes: 8 * gb, PSI: true}
		f(i, &h)
		hs = append(hs, h)
	}
	return hs
}

func TestDecide(t *testing.T) {
	low := uint64(600 * mb) // 344 MiB without the reserve, and 5% are 819
	for _, c := range []struct {
		name string
		hs   []HostMemory
		at   string
		want State
		act  bool
		says string
	}{
		{"nothing read yet", nil, "", Fine, false, ""},
		{"plenty", line(40, func(int, *HostMemory) {}), "", Fine, false, ""},
		{"little, and nobody waits", line(40, func(_ int, h *HostMemory) { h.AvailableBytes = low }), "", Tight, false, "nothing waits"},
		{"little, and somebody waits", line(40, func(_ int, h *HostMemory) { h.AvailableBytes, h.PressureSome = low, 12 }), "", Short, true, "waited for memory 12%"},
		{"the same for 20 s", line(11, func(_ int, h *HostMemory) { h.AvailableBytes, h.PressureSome = low, 12 }), "", Short, false, ""},
		{"it began 20 s ago", line(40, func(i int, h *HostMemory) {
			if i > 29 {
				h.AvailableBytes, h.PressureSome = low, 12
			}
		}), "", Short, false, ""},
		{"little for long, and somebody waits since 20 s", line(40, func(i int, h *HostMemory) {
			if h.AvailableBytes = low; i > 28 {
				h.PressureSome = 12
			}
		}), "", Short, false, "waited for memory"},
		{"the waiting is over, and its average fades", line(40, func(i int, h *HostMemory) {
			h.AvailableBytes, h.PressureSome = low, 60*math.Exp(-0.2*float64(max(0, i-32)))
		}), "", Tight, false, "nothing waits"},
		{"no pressure numbers", line(40, func(_ int, h *HostMemory) { h.AvailableBytes, h.PSI = low, false }), "", Short, true, "psi=1"},
		{"no pressure numbers, for a moment", line(5, func(_ int, h *HostMemory) { h.AvailableBytes, h.PSI = low, false }), "", Short, false, ""},
		{"TestARCIsRoom", line(40, func(_ int, h *HostMemory) {
			h.AvailableBytes, h.PressureSome, h.ARCBytes, h.ARCMinBytes = low, 12, 6*gb, gb
		}), "", Fine, false, ""},
		{"ZFS at its least", line(40, func(_ int, h *HostMemory) {
			h.AvailableBytes, h.PressureSome, h.ARCBytes, h.ARCMinBytes = low, 12, gb, gb
		}), "", Short, true, ""},
		{"all wait, with room, for a minute", line(40, func(_ int, h *HostMemory) { h.PressureFull = 25 }), "", Short, true, "although there is room"},
		{"all wait, with room, for 40 s", line(21, func(_ int, h *HostMemory) { h.PressureFull = 25 }), "", Tight, false, ""},
		{"it is one service's own limit", line(40, func(_ int, h *HostMemory) { h.PressureFull = 25 }), "shop", Fine, false, "shop is at its own memory limit"},
		{"little, and it is one service's own limit", line(40, func(_ int, h *HostMemory) { h.AvailableBytes, h.PressureSome = low, 60 }), "shop", Tight, false, "only shop waits for it"},
		{"little, one is at its limit, and it is gone in 20 s", line(40, func(i int, h *HostMemory) {
			h.AvailableBytes, h.PressureSome = uint64(700+(39-i)*40)*mb, 60 //nolint:gosec // small
		}), "shop", Short, true, "used up in"},
		{"critical", line(1, func(_ int, h *HostMemory) { h.AvailableBytes = 200 * mb }), "", Short, true, "end a program next"},
		{"critical, with swap to move to", line(1, func(_ int, h *HostMemory) { h.AvailableBytes, h.SwapFreeBytes = 200*mb, 2*gb }), "", Tight, false, ""},
		{"it falls and is gone in 20 s", line(40, func(i int, h *HostMemory) { h.AvailableBytes = uint64(700+(39-i)*40) * mb }), "", Short, true, "used up in"}, //nolint:gosec // small
		{"it falls into swap", line(40, func(i int, h *HostMemory) {
			h.AvailableBytes, h.SwapFreeBytes = low, uint64(1000+(39-i)*20)*mb //nolint:gosec // small
		}), "", Short, true, "used up in"},
		{"it falls and is gone in 20 s, since 6 s", line(40, func(i int, h *HostMemory) {
			if h.AvailableBytes = 1100 * mb; i > 35 {
				h.AvailableBytes = uint64(700+(39-i)*120) * mb //nolint:gosec // small
			}
		}), "", Short, false, "used up in"},
		{"it fell a little, for good", line(40, func(i int, h *HostMemory) {
			if h.AvailableBytes = 900 * mb; i > 20 {
				h.AvailableBytes = low
			}
		}), "", Tight, false, ""},
	} {
		v := Decide(c.hs, c.at, defaults)
		if v.State != c.want || v.Act != c.act || !strings.Contains(v.Reason, c.says) || (c.want == Fine && c.at == "") != (v.Reason == "") {
			t.Errorf("%s: %+v, want %s, act %v, saying %q", c.name, v, c.want, c.act, c.says)
		}
	}
	small := []HostMemory{{At: t0, TotalBytes: gb, AvailableBytes: 50 * mb, PSI: true}}
	if v := Decide(small, "", defaults); !v.Critical {
		t.Errorf("2%% of a small machine is next to nothing, so what counts as little does: %+v", v)
	}
	small[0].AvailableBytes = 60 * mb
	much := defaults
	much.Reserve = 4 * gb
	if v := Decide(small, "", much); v.Critical || v.State != Tight {
		t.Errorf("what is kept for Kild does not move the critical line: %+v", v)
	}
	rare := line(6, func(i int, h *HostMemory) { h.AvailableBytes = uint64(700+(5-i)*2000) * mb }) //nolint:gosec // small
	for i := range rare {
		rare[i].At = t0.Add(time.Duration(i) * 10 * time.Minute)
	}
	if v := Decide(rare, "", defaults); v.Left == 0 || defaults.Window(10*time.Minute) != 30*time.Minute {
		t.Errorf("a reading every 10 min shows it too: %+v", v)
	}
	if v := Decide([]HostMemory{{At: t0, TotalBytes: gb, AvailableBytes: 1, PressureFull: 90, PSI: true}}, "", Rules{}); v.State != Fine {
		t.Errorf("every line is off: %+v", v)
	}
}

// Free swap is room only for what may go there. A change of that is no pace.
func TestUsableSwap(t *testing.T) {
	for _, c := range []struct{ anon, stuck, want uint64 }{{12, 0, 0}, {12, 8, 0}, {12, 10, 2}, {12, 12, 4}, {12, 13, 4}, {1, 0, 3}} {
		if n := (HostMemory{SwapFreeBytes: 4, AnonBytes: c.anon}).Useless(c.stuck); n != c.want {
			t.Errorf("%d of 4 are useless with %d of %d stuck, want %d", n, c.stuck, c.anon, c.want)
		}
	}
	falls := func(stuck uint64) []HostMemory {
		return line(40, func(i int, h *HostMemory) {
			h.AvailableBytes, h.SwapFreeBytes, h.AnonBytes = uint64(250+(39-i)*20)*mb, 4*gb, 12*gb+uint64(i)*20*mb //nolint:gosec // small
			h.UselessBytes = h.Useless(stuck)
		})
	}
	if v := Decide(falls(gb), "", defaults); v.Critical || v.State != Short {
		t.Errorf("there is swap: %+v", v)
	}
	hs := falls(14 * gb)
	if v := Decide(hs, "", defaults); !v.Critical || hs[39].SwapFreeBytes != 4*gb || hs[39].UsableSwap() != 0 {
		t.Errorf("nobody may use it, and the readings stay as they are: %+v", v)
	}
	less := line(40, func(i int, h *HostMemory) {
		h.AvailableBytes, h.SwapFreeBytes, h.UselessBytes = gb, 4*gb, uint64(i)*100*mb //nolint:gosec // small
	})
	if v := Decide(less, "", defaults); v.Left != 0 {
		t.Errorf("nothing falls but what may go to swap: %+v", v)
	}
	fills := line(40, func(i int, h *HostMemory) { // a service with a limit leaks and pushes the others there, as far as they may
		h.AvailableBytes, h.SwapFreeBytes, h.UselessBytes = gb, 6*gb-uint64(i)*50*mb, 3*gb //nolint:gosec // small
	})
	if v := Decide(fills, "", defaults); v.Left == 0 {
		t.Errorf("swap fills up: %+v", v)
	}
}

func TestPace(t *testing.T) {
	var p Pace
	due := func(sec int, v Verdict) bool { return p.Due(t0.Add(time.Duration(sec)*time.Second), v, step) }
	for i, c := range []struct {
		sec  int
		v    Verdict
		want bool
	}{
		{0, Verdict{State: Tight}, true},
		{2, Verdict{State: Tight}, false},
		{4, Verdict{State: Short}, true}, // it got worse
		{6, Verdict{State: Short}, false},
		{14, Verdict{State: Short}, true},
		{16, Verdict{State: Short, Act: true}, true},
		{18, Verdict{State: Short, Act: true, Critical: true, Left: 8 * time.Second}, true},
		{19, Verdict{State: Short, Act: true, Critical: true, Left: 8 * time.Second}, false},
		{20, Verdict{State: Short, Act: true, Critical: true, Left: 8 * time.Second}, true}, // no time to lose
		{22, Verdict{State: Fine}, true},
	} {
		if got := due(c.sec, c.v); got != c.want {
			t.Errorf("%d: due %v", i, got)
		}
	}
}

// house is a machine of 16 GiB with the usual services, and what the ladder does with it.
type house struct {
	l    Ladder
	now  time.Time
	svcs []Service
	m    Means
	room uint64
	old  bool // nobody measured the services since
}

func (h *house) next(v Verdict) Do {
	h.now = h.now.Add(10 * time.Second)
	if h.m.Free = h.room; !h.old {
		h.m.At = h.now
	}
	return h.l.Next(h.now, v, h.svcs, h.m, defaultPlan(16*gb))
}

// slept is a sleep that worked: the service is gone, and its memory is back.
func (h *house) slept(s *Service) {
	h.room += s.Gain
	h.l.Slept(s.ID, h.now)
	h.svcs = slices.DeleteFunc(h.svcs, func(x Service) bool { return x.ID == s.ID })
}

func (h *house) find(id string) *Service {
	return &h.svcs[slices.IndexFunc(h.svcs, func(s Service) bool { return s.ID == id })]
}

func newHouse() *house {
	s := func(name string, class int, gain uint64) Service {
		return Service{ID: name, Name: name, Class: class, Gain: gain, Wakes: true, Pushed: class == 1}
	}
	db := s("db", -1, 4*gb)
	return &house{now: t0, room: gb, svcs: []Service{s("api", 2, 2*gb), s("web", 2, gb), s("report", 1, gb), db}}
}

var (
	short    = Verdict{State: Short, Reason: "little"}
	act      = Verdict{State: Short, Act: true, Reason: "little"}
	critical = Verdict{State: Short, Act: true, Critical: true, Reason: "almost none"}
)

func TestLadder(t *testing.T) {
	h := newHouse()
	h.m = Means{SwapFree: 2 * gb, Sandboxes: true}
	if do := h.next(Verdict{State: Tight}); !slices.Equal(do.Reclaim, []string{"report"}) || do.Harder || do.Sleep != nil {
		t.Errorf("tight takes from the least important only: %+v", do)
	}
	if do := h.next(short); !slices.Equal(do.Reclaim, []string{"report"}) || do.Harder {
		t.Errorf("first: %+v", do)
	}
	if do := h.next(short); !slices.Equal(do.Reclaim, []string{"report"}) || !do.Harder {
		t.Errorf("second: %+v", do)
	}
	if do := h.next(short); !do.Sandbox {
		t.Errorf("third: %+v", do)
	}
	if do := h.next(short); do.Sleep != nil || do.Tell {
		t.Errorf("it is not time yet: %+v", do)
	}
	if do := h.next(act); do.Sleep == nil || do.Sleep.ID != "report" {
		t.Errorf("low priority sleeps first: %+v", do)
	}
	h.slept(h.find("report"))
	if do := h.next(act); do.Sleep != nil || !do.Sandbox {
		t.Errorf("one sleep needs time to show, and another sandbox does not: %+v", do)
	}
	h.now = h.now.Add(time.Minute)
	if do := h.next(act); do.Sleep == nil || do.Sleep.ID != "api" {
		t.Errorf("then the one that frees most: %+v", do)
	}
	h = newHouse() // late, and nothing was tried: everything at once, and a sleep right after
	h.m = Means{SwapFree: 2 * gb, Sandboxes: true}
	if do := h.next(act); len(do.Reclaim) == 0 || !do.Sandbox || do.Sleep != nil {
		t.Errorf("late: %+v", do)
	}
	if do := h.next(act); do.Sleep == nil {
		t.Errorf("late, and it did not help: %+v", do)
	}
	h = newHouse()
	h.m.Sandboxes = true
	if do := h.next(critical); do.Sleep == nil || do.Sandbox {
		t.Errorf("TestFastDrop: %+v", do)
	}
}

func TestOrder(t *testing.T) {
	h := newHouse()
	order := func() (ids []string) {
		for _, s := range h.l.Order(h.now, h.svcs, defaultPlan(16*gb)) {
			ids = append(ids, s.ID)
		}
		return ids
	}
	is := func(why string, want ...string) {
		t.Helper()
		if got := order(); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", why, got, want)
		}
	}
	is("by class, then by what comes free", "report", "api", "web")
	h.find("web").Quiet = true
	is("nobody asks web for anything", "report", "web", "api")
	h.find("web").Wakes = false
	is("a person would have to start web", "report", "api", "web")
	h.find("web").Preview = true
	is("PR environments first", "report", "web", "api")
	h.find("web").Elsewhere = true
	is("web would stop on another machine too", "report", "api", "web")
	h.find("web").Elsewhere = false
	h.find("report").SpareUntil = h.now.Add(time.Minute) // TestNotTheSameAgain
	is("somebody woke report", "web", "api", "report")
	h.now = h.now.Add(time.Minute)
	is("that was a while ago", "report", "web", "api")
	h.find("api").Class = 0
	is("over its soft limit", "api", "report", "web")
	h.find("api").Class = -1
	is("it became critical", "report", "web")
}

func TestLeakIsPicked(t *testing.T) {
	h := newHouse()
	h.svcs = append(h.svcs, Service{ID: "leaky", Name: "leaky", Class: 2, Gain: 100 * mb, Wakes: true})
	h.find("report").Class = -1
	h.next(short)
	h.find("leaky").Gain, h.room = 400*mb, h.room-300*mb
	h.next(short)
	if do := h.next(act); do.Sleep == nil || do.Sleep.ID != "leaky" {
		t.Errorf("the leak is small, and api is the largest: %+v", do.Sleep)
	}
}

// A leak in what may not sleep takes all that a sleep frees: one makes room for a
// while, then people are told, once, and nobody else is stopped for it.
func stuck(t *testing.T, grow func(h *house, by uint64)) {
	h := newHouse()
	var slept []string
	told := 0
	for i := range 40 { // over 6 min
		grow(h, 40*mb)
		h.room -= 40 * mb
		v := critical
		switch {
		case i < 4: // it is seen before it matters
			v = Verdict{State: Fine, Left: 4 * time.Minute}
		case i < 20:
			v = act
		}
		do := h.next(v)
		if do.Tell {
			told++
		}
		if do.Tell != (do.Tell && do.Outside) {
			t.Errorf("people are not told that it is something that may not sleep: %+v", do)
		}
		if do.Sleep != nil {
			slept = append(slept, do.Sleep.ID)
			h.slept(do.Sleep)
		}
	}
	if len(slept) != 1 || told != 1 {
		t.Errorf("slept %v, told %d times", slept, told)
	}
}

func TestCriticalLeak(t *testing.T) {
	stuck(t, func(h *house, by uint64) { h.find("db").Gain += by })
}

func TestForeignEater(t *testing.T) { stuck(t, func(*house, uint64) {}) }

func TestNoSleepHelps(t *testing.T) {
	h := newHouse()
	h.svcs = []Service{{ID: "a", Class: 2, Gain: 10 * mb}, {ID: "b", Class: 2, Gain: 20 * mb}, {ID: "db", Class: -1, Gain: 12 * gb}}
	if do := h.next(act); do.Sleep != nil || !do.Tell {
		t.Errorf("30 MiB would not help: %+v", do)
	}
	if do := h.next(act); do.Tell {
		t.Error("told twice")
	}
	h.next(Verdict{State: Fine})
	h.now = h.now.Add(cooldown)
	h.next(Verdict{State: Tight})
	if do := h.next(act); do.Tell {
		t.Error("told again after two minutes")
	}
	h.now = h.now.Add(10 * time.Minute)
	if do := h.next(act); !do.Tell {
		t.Error("it is still so, and nobody was told")
	}
	h = newHouse() // many small ones together do help
	h.svcs = nil
	for i := range 50 {
		h.svcs = append(h.svcs, Service{ID: string(rune('A' + i)), Class: 2, Gain: 100 * mb})
	}
	h.svcs[0].Gain = 2 * mb
	h.svcs[0].Class = 1
	if do := h.next(act); do.Sleep == nil || do.Sleep.Gain != 100*mb {
		t.Errorf("5 GiB in small services: %+v", do)
	}
}

func TestReclaimBacksOff(t *testing.T) {
	h := newHouse()
	h.m.SwapFree = 2 * gb
	tight := Verdict{State: Tight}
	from := func(why string, want ...string) {
		t.Helper()
		if do := h.next(tight); !slices.Equal(do.Reclaim, want) {
			t.Errorf("%s: %v, want %v", why, do.Reclaim, want)
		}
	}
	from("nobody waits", "report")
	h.find("report").Stall = 1.5
	from("report waits for memory", "api", "web")
	h.find("report").Stall = 0
	h.find("report").Refaults = 40 * mb
	from("report needed again what was taken", "api", "web")
	h.now = h.now.Add(2 * time.Minute)
	from("that was a while ago", "report")
	h.find("report").Fixed = true
	from("a database", "api", "web")
	h.find("api").Keep = 2 * gb
	from("api's memory is protected", "web")
	h.m.SwapFree = 10 * mb
	from("swap is full")
}

func TestFailedSleep(t *testing.T) {
	h := newHouse()
	first := h.next(act).Sleep
	h.l.Failed(first.ID)
	h.find(first.ID).Class = -1 // the engine leaves it alone for a while
	do := h.next(act)
	if do.Sleep == nil || do.Sleep.ID == first.ID {
		t.Fatalf("the next one is due at once: %+v", do)
	}
	h.slept(do.Sleep)
	h.now = h.now.Add(cooldown)
	third := h.next(act).Sleep
	h.l.Failed(third.ID)
	if h.l.pick.who != do.Sleep.ID || !h.l.pick.done || h.l.pick.at.IsZero() {
		t.Errorf("it is as before that one was picked: %+v", h.l.pick)
	}

	h = newHouse() // what grows may not sleep, and the first that was to make room could not either
	h.next(Verdict{State: Fine, Left: time.Minute})
	h.find("db").Gain, h.room = 5*gb, 0
	first = h.next(critical).Sleep
	h.l.Failed(first.ID)
	h.find(first.ID).Class = -1
	if do := h.next(critical); do.Sleep == nil || !do.Outside {
		t.Errorf("nobody made room yet, so the next one does: %+v", do)
	}
}

// One that takes long to stop is not picked a second time, and holds up nobody for longer than a sleep has to show.
func TestSlowSleep(t *testing.T) {
	h := newHouse()
	first := h.next(critical).Sleep
	for range 5 {
		if do := h.next(critical); do.Sleep != nil {
			t.Fatalf("it is on its way: %+v", do)
		}
	}
	second := h.next(critical).Sleep
	if second == nil || second.ID == first.ID {
		t.Fatalf("after a minute the next one: %+v", second)
	}
	h.l.Failed(first.ID)
	h.l.Failed(second.ID)
	h.now = h.now.Add(cooldown)
	if do := h.next(critical); do.Sleep == nil || do.Sleep.ID != first.ID {
		t.Errorf("both failed, and nobody else is in the way: %+v", do)
	}
}

// Somebody woke a leak. It is not spared, or its neighbours sleep for it one after
// another. What a service takes while it starts is no leak.
func TestWokenLeak(t *testing.T) {
	for _, awake := range []time.Duration{10 * time.Second, 5 * time.Minute} {
		h := newHouse()
		h.find("report").SpareUntil, h.find("report").Woke = t0.Add(time.Hour), t0.Add(-awake)
		for range 3 {
			h.find("report").Gain += 300 * mb
			h.room -= 300 * mb
			h.next(short)
		}
		if do := h.next(act); do.Sleep == nil || (do.Sleep.ID == "report") != (awake > time.Minute) {
			t.Errorf("awake for %s: %+v", awake, do.Sleep)
		}
	}
}

// Looks can be minutes apart, and some services not answer.
func TestRareLooks(t *testing.T) {
	for _, part := range []bool{false, true} {
		var l Ladder
		p := defaultPlan(16 * gb)
		p.Every = 5 * time.Minute
		svcs := []Service{{ID: "a", Class: 1, Gain: gb}}
		for i := range 3 {
			at := t0.Add(time.Duration(i) * p.Every)
			l.Next(at, short, svcs, Means{At: at, Free: uint64(3-i) * gb, Part: part}, p) //nolint:gosec // small
		}
		if id, other := l.grows(); id != "" || other == part {
			t.Errorf("part %t: it blames %q, other %t", part, id, other)
		}
	}
}

// A service that is only paused while it sleeps serves nobody. It goes after cold
// memory and before everything that somebody could notice, and on the critical line first.
func TestPausedFirst(t *testing.T) {
	nap := func(id string, since time.Duration) Service {
		return Service{ID: id, Class: -1, Gain: 300 * mb, Paused: t0.Add(-since)}
	}
	fresh := func() *house {
		h := newHouse()
		h.m = Means{SwapFree: 2 * gb, Sandboxes: true}
		h.svcs = append(h.svcs, nap("an hour", time.Hour), nap("a day", 24*time.Hour))
		return h
	}
	is := func(why string, do Do, stop ...string) {
		t.Helper()
		if !slices.Equal(do.Stop, stop) || len(stop) > 0 && (do.Sandbox || do.Harder || do.Sleep != nil || do.Tell) {
			t.Fatalf("%s: %+v", why, do)
		}
	}
	stopped := func(h *house, ids ...string) {
		h.l.Stopped(h.now)
		h.svcs = slices.DeleteFunc(h.svcs, func(s Service) bool { return slices.Contains(ids, s.ID) })
	}

	h := fresh()
	is("tight stops nobody", h.next(Verdict{State: Tight}))
	is("cold memory first", h.next(short))
	is("the longest paused one", h.next(short), "a day")
	if do := h.next(short); do.Harder || do.Sandbox {
		t.Errorf("it is on its way: %+v", do)
	}
	stopped(h, "a day")
	is("one at a time", h.next(short), "an hour")
	stopped(h, "an hour")
	if do := h.next(short); !do.Harder {
		t.Errorf("then what the others need less: %+v", do)
	}
	if do := h.next(short); !do.Sandbox {
		t.Errorf("then a sandbox: %+v", do)
	}
	h.svcs = append(h.svcs, nap("new", 0))
	is("one fell asleep meanwhile", h.next(act), "new")
	stopped(h, "new")
	if do := h.next(act); do.Sleep == nil {
		t.Errorf("only then one that runs: %+v", do)
	}

	h = fresh()
	do := h.next(act)
	is("late, and a row of small ones holds up nobody", do, "a day", "an hour")
	if len(do.Reclaim) == 0 {
		t.Errorf("late: %+v", do)
	}

	h = fresh()
	is("critical", h.next(critical), "a day", "an hour")
	for range 5 {
		if do := h.next(critical); do.Sleep != nil || len(do.Stop) > 0 {
			t.Fatalf("they are on their way: %+v", do)
		}
	}
	stopped(h, "a day", "an hour")
	h.l.Stopped(h.now.Add(11 * time.Second)) // after the next reading was taken
	if do := h.next(critical); do.Sleep != nil {
		t.Errorf("that reading is older than what they freed: %+v", do)
	}
	if do := h.next(critical); do.Sleep == nil {
		t.Errorf("it was not enough: %+v", do)
	}

	h = fresh() // one that does not stop
	h.next(critical)
	h.now = h.now.Add(cooldown)
	is("nobody waits for it longer than for a sleep", h.next(critical), "a day", "an hour")

	swapped := func(system bool) Do { // the longest paused one is nearly all in swap
		h := fresh()
		h.m = Means{NoSwap: system}
		h.find("a day").Gain, h.find("a day").Swap = 50*mb, gb
		return h.next(critical)
	}
	is("its swap is room for others", swapped(false), "a day")
	is("the system manages the swap, and the verdict counts on none of it", swapped(true), "a day", "an hour")
}

// What is paused gives its memory before it has to stop: as long as there is swap, it is asked for all of it. One
// that has next to nothing left in memory frees nothing when it stops, and is spared then.
func TestPausedGivesFirst(t *testing.T) {
	for _, v := range []Verdict{{State: Tight}, short, act} {
		h := newHouse()
		h.m = Means{SwapFree: 2 * gb}
		h.svcs = append(h.svcs, Service{ID: "nap", Class: -1, Gain: 20 * mb, Swap: gb, Paused: t0})
		if do := h.next(v); !slices.Equal(do.Reclaim, []string{"nap"}) {
			t.Errorf("%+v: %+v", v, do)
		}
		for _, left := range []uint64{10 * mb, 2 * mb} { // too little to ask for, so its stop is not worth it either: it loses a gigabyte of work
			h.find("nap").Gain = left
			for range 3 {
				h.now = h.now.Add(cooldown)
				if do := h.next(v); slices.Contains(do.Stop, "nap") {
					t.Errorf("%+v: it is stopped for %d MiB", v, left/mb)
					break
				}
			}
		}
	}
	h := newHouse() // swap is what is missing
	h.m = Means{SwapFree: 10 * mb}
	h.svcs = append(h.svcs, Service{ID: "nap", Class: -1, Swap: gb, Paused: t0})
	if do := h.next(act); !slices.Equal(do.Stop, []string{"nap"}) {
		t.Errorf("it holds the swap that others need: %+v", do)
	}
}

// A service that is paused keeps its memory: nobody else took it. And what it took before is no leak that goes on.
func TestPausedIsNoLeak(t *testing.T) {
	h := newHouse()
	h.next(short)
	h.find("api").Paused, h.find("api").Class = t0, -1
	h.next(short)
	if id, other := h.l.grows(); id != "" || other {
		t.Errorf("it blames %q, other %t", id, other)
	}
	h.find("api").Gain += gb
	h.room -= gb
	h.next(short)
	if id, other := h.l.grows(); id != "" || other {
		t.Errorf("it took more before it was paused: %q, other %t", id, other)
	}
}

// An unused sandbox goes before a service, and one service does not wait for all of them.
func TestSandboxFirst(t *testing.T) {
	h := newHouse()
	h.next(act)
	h.slept(h.find("report"))
	h.now = h.now.Add(cooldown)
	h.m.Sandboxes = true
	if do := h.next(act); !do.Sandbox || do.Sleep != nil {
		t.Errorf("it has a step to show: %+v", do)
	}
	if do := h.next(act); do.Sleep == nil {
		t.Errorf("it was not enough: %+v", do)
	} else {
		h.slept(do.Sleep)
	}
	h.now = h.now.Add(cooldown)
	soon := act
	soon.Left = 5 * time.Second
	if do := h.next(soon); !do.Sandbox || do.Sleep == nil {
		t.Errorf("there is no time: %+v", do)
	}
}

// Every line can be 0 and nobody be there to sleep.
func TestNobodyToSleep(t *testing.T) {
	var l Ladder
	for _, svcs := range [][]Service{nil, {{ID: "db", Class: -1, Gain: gb}}} {
		if do := l.Next(t0, critical, svcs, Means{}, Plan{}); do.Sleep != nil {
			t.Errorf("%+v", do)
		}
	}
	if do := l.Next(t0, critical, []Service{{ID: "a", Class: 1}}, Means{}, Plan{}); do.Sleep == nil {
		t.Error("a may sleep, however little that frees")
	}
}

// What little a low priority service holds is no reason to stop a normal one,
// when a few of them together free enough.
func TestClassByClass(t *testing.T) {
	low := func(n, gain int) (svcs []Service) {
		for i := range n {
			svcs = append(svcs, Service{ID: string(rune('a' + i)), Class: 1, Gain: uint64(gain) * mb}) //nolint:gosec // small
		}
		return append(svcs, Service{ID: "api", Class: 2, Gain: 4 * gb})
	}
	for _, c := range []struct {
		n, gain int
		want    string
	}{{4, 300, "a"}, {2, 300, "api"}, {1, 900, "a"}} { // 819 MiB are enough
		h := newHouse()
		h.svcs = low(c.n, c.gain)
		if do := h.next(act); do.Sleep == nil || do.Sleep.ID != c.want {
			t.Errorf("%d low ones with %d MiB: %+v, want %s", c.n, c.gain, do.Sleep, c.want)
		}
	}
	h := newHouse()
	h.svcs = low(4, 300)
	for i := range 4 {
		h.svcs[i].SpareUntil = t0.Add(time.Hour)
	}
	if do := h.next(act); do.Sleep == nil || do.Sleep.ID != "api" {
		t.Errorf("somebody woke them: %+v", do.Sleep)
	}
}

// A backend that hangs says nothing new. What the machine lost since is then no
// sign that it went to something else.
func TestOldNumbers(t *testing.T) {
	h := newHouse()
	h.next(short)
	h.old = true
	for range 4 {
		h.room -= 200 * mb
		h.next(short)
	}
	if id, other := h.l.grows(); id != "" || other {
		t.Errorf("it blames %q, other %t", id, other)
	}
	h.now = h.now.Add(2 * time.Minute)
	h.m.SwapFree = 2 * gb
	if do := h.next(act); do.Sleep == nil || do.Outside { // and with no numbers at all
		t.Errorf("%+v", do)
	}
}

// A machine that goes back and forth between short and tight still gets to a sleep.
func TestBackAndForth(t *testing.T) {
	h := newHouse()
	h.m = Means{SwapFree: 2 * gb, Sandboxes: true}
	h.next(act)
	h.next(Verdict{State: Tight})
	if do := h.next(act); do.Sleep == nil {
		t.Errorf("the gentle steps start over: %+v", do)
	}
	h.next(Verdict{State: Tight})
	h.now = h.now.Add(cooldown)
	h.next(Verdict{State: Tight})
	if do := h.next(short); len(do.Reclaim) == 0 || do.Sandbox {
		t.Errorf("after a calm minute they do: %+v", do)
	}

	h = newHouse()
	h.m = Means{SwapFree: 2 * gb, Sandboxes: true}
	for range 3 {
		h.next(short)
	}
	h.now = h.now.Add(cooldown)
	h.next(Verdict{State: Tight})
	h.m.Sandboxes = false
	h.next(act)
	h.m.Sandboxes = true
	if do := h.next(act); !do.Sandbox || do.Sleep != nil {
		t.Errorf("a sleep waits for a sandbox again: %+v", do)
	}
}

func TestAtLimit(t *testing.T) {
	svcs := []Service{{ID: "a"}, {ID: "b", Stall: 60, AtLimit: true}, {ID: "c", AtLimit: true}}
	if s := AtLimit(svcs, defaults); s == nil || s.ID != "b" {
		t.Errorf("b waits at its limit: %+v", s)
	}
	svcs[0].Stall = 30
	if s := AtLimit(svcs, defaults); s != nil {
		t.Errorf("a waits too, and is not at its limit: %+v", s)
	}
	if s := AtLimit(svcs[1:], Rules{FullPercent: 50}); s == nil || s.ID != "b" {
		t.Errorf("with one of the two lines off: %+v", s)
	}
	if s := AtLimit(svcs[2:], Rules{}); s != nil {
		t.Errorf("c does not wait: %+v", s)
	}
}
