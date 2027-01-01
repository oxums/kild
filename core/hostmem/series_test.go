package hostmem

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Series is a machine's memory over some minutes while nobody does anything
// about it, recorded by record_linux_test.go.
type Series struct {
	Name     string          `json:"name"`
	About    string          `json:"about"`
	Machine  string          `json:"machine"`
	Needed   bool            `json:"needed"`   // without a sleep it ends badly
	KilledAt float64         `json:"killedAt"` // when the kernel killed something, in seconds; 0: it did not
	Services []SeriesService `json:"services"`
	Readings []SeriesReading `json:"readings"`
}

// SeriesService is a service as the policy sees it. Without a priority it is not Kild's.
type SeriesService struct {
	Name       string `json:"name"`
	Priority   string `json:"priority"`
	Wakes      bool   `json:"wakes"`
	LimitBytes uint64 `json:"limitBytes"`
}

// SeriesReading is one moment. Services are in their order: own memory, files, swap, came back, stall in hundredths of a percent.
type SeriesReading struct {
	Seconds  float64     `json:"s"`
	Host     HostMemory  `json:"host"`
	Services [][5]uint64 `json:"services"`
}

func series(t *testing.T) (out []Series) {
	files, err := filepath.Glob("testdata/*.json")
	if err != nil || len(files) == 0 {
		t.Fatal("no recorded series", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var s Series
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out = append(out, s)
	}
	return out
}

// at is the last reading at or before a moment, and the services then without those that sleep.
func (s *Series) at(sec float64, asleep map[string]bool) (HostMemory, []Service) {
	i, found := slices.BinarySearchFunc(s.Readings, sec, func(r SeriesReading, sec float64) int { return cmp.Compare(r.Seconds, sec) })
	if !found {
		i--
	}
	r := s.Readings[i]
	var svcs []Service
	for i, x := range s.Services {
		v := r.Services[i]
		class := map[string]int{"low": 1, "normal": 2, "critical": -1}[x.Priority] // as memory.pressure.order has them
		if x.Priority == "" || asleep[x.Name] {
			continue
		}
		svcs = append(svcs, Service{ID: x.Name, Name: x.Name, Class: class, Gain: v[0], Swap: v[2], Wakes: x.Wakes, Pushed: x.Priority == "low", Refaults: v[3],
			Stall: float64(v[4]) / 100, AtLimit: x.LimitBytes > 0 && float64(v[0]+v[1]) >= 0.9*float64(x.LimitBytes)})
	}
	return r.Host, svcs
}

// defaults are the settings as they come.
var (
	defaults = Rules{LowPercent: 5, CriticalPercent: 2, CriticalBytes: 128 << 20, Reserve: 256 << 20, SomePercent: 10, FullPercent: 20, Hold: 30 * time.Second, HoldFast: 10 * time.Second, StallHold: time.Minute, Lookahead: 10 * time.Minute}
	cooldown = time.Minute
	every    = 2 * time.Second
	step     = 10 * time.Second
)

func defaultPlan(total uint64) Plan {
	return Plan{MinGain: total / 100 * 5, Cooldown: cooldown, Critical: 15 * time.Second, Outside: 10 * time.Minute, Every: step, Step: 64 << 20, StallLimit: 1}
}

// slept is who was put to sleep, and when.
type slept struct {
	who []string
	at  []float64
}

func (s slept) first() float64 {
	if len(s.at) == 0 {
		return 0
	}
	return s.at[0]
}

// before is what Kild did before D417: too little memory available, or everybody
// waits, for 30 s, and the largest service of the least important class sleeps.
func (s *Series) before(from float64) (out slept) {
	asleep := map[string]bool{}
	since, last := -1.0, -1e9
	for t := from; t <= s.Readings[len(s.Readings)-1].Seconds; t += 10 {
		h, svcs := s.at(t, asleep)
		avail := h.AvailableBytes - min(defaults.Reserve, h.AvailableBytes)
		if avail*100 >= h.TotalBytes*5 && h.PressureFull < 20 {
			since = -1
			continue
		}
		if since < 0 {
			since = t
		}
		if t-since < 30 || t-last < cooldown.Seconds() {
			continue
		}
		svcs = slices.DeleteFunc(svcs, func(x Service) bool { return x.Class < 0 })
		if len(svcs) == 0 {
			continue
		}
		slices.SortStableFunc(svcs, func(a, b Service) int { return cmp.Or(a.Class-b.Class, cmp.Compare(b.Gain, a.Gain)) })
		last, asleep[svcs[0].ID] = t, true
		out.who, out.at = append(out.who, svcs[0].Name), append(out.at, t)
	}
	return out
}

// now is what Kild does. What the gentler steps free is not in a series, since
// nobody took them then. swap is some more that no service may use.
func (s *Series) now(from float64, swap uint64, rules Rules) (out slept) {
	asleep := map[string]bool{}
	var hs []HostMemory
	var l Ladder
	var pace Pace
	start := time.Unix(1_800_000_000, 0)
	for t := from; t <= s.Readings[len(s.Readings)-1].Seconds; t += every.Seconds() {
		h, svcs := s.at(t, asleep)
		h.At = start.Add(time.Duration(t * float64(time.Second)))
		h.SwapFreeBytes += swap
		h.UselessBytes = swap
		hs = append(hs, h)
		v := Decide(hs, "", rules)
		if at := AtLimit(svcs, rules); at != nil {
			v = Decide(hs, at.Name, rules)
		}
		if !pace.Due(h.At, v, step) {
			continue
		}
		if do := l.Next(h.At, v, svcs, Means{SwapFree: h.UsableSwap(), At: h.At, Free: h.Free() - swap}, defaultPlan(h.TotalBytes)); do.Sleep != nil {
			l.Slept(do.Sleep.ID, h.At)
			asleep[do.Sleep.ID] = true
			out.who, out.at = append(out.who, do.Sleep.Name), append(out.at, t)
		}
	}
	return out
}

// TestSeries is the proof of D417: over every recorded machine, the new rules put
// fewer services to sleep where none had to, and come no later where one had to.
// Each is played with the old check, every 10 s, at every second it could fall on.
func TestSeries(t *testing.T) {
	for _, swap := range []int{0, 10, 50} { // how much of the swap counts as room
		rules := defaults
		rules.SwapPercent = swap
		t.Run(fmt.Sprintf("swap %d%%", swap), func(t *testing.T) { played(t, rules) })
	}
}

func played(t *testing.T, rules Rules) {
	t.Logf("%-14s %-7s %-7s %-22s %-22s", "", "needed", "killed", "before: sleeps, first", "now: sleeps, first")
	for _, s := range series(t) {
		var was, is [2][]float64
		for from := 0.0; from < 10; from++ {
			b, n := s.before(from), s.now(math.Mod(from, every.Seconds()), 0, rules)
			was[0], was[1] = append(was[0], float64(len(b.at))), append(was[1], b.first())
			is[0], is[1] = append(is[0], float64(len(n.at))), append(is[1], n.first())
			switch {
			case !s.Needed && len(n.at) > 0:
				t.Errorf("%s, from %.0f s: %v slept at %v, and none had to (before: %v at %v)", s.Name, from, n.who, n.at, b.who, b.at)
			case s.Needed && len(n.at) == 0:
				t.Errorf("%s, from %.0f s: nobody slept, and one had to (before: %v at %v)", s.Name, from, b.who, b.at)
			case s.Needed && len(b.at) > 0 && n.at[0] > b.at[0]:
				t.Errorf("%s, from %.0f s: the first sleep is at %.0f s, and it was at %.0f s before", s.Name, from, n.at[0], b.at[0])
			case s.Needed && s.KilledAt > 0 && n.at[0] >= s.KilledAt:
				t.Errorf("%s, from %.0f s: the first sleep is at %.0f s, and the kernel killed at %.0f s", s.Name, from, n.at[0], s.KilledAt)
			}
			if x := s.now(math.Mod(from, every.Seconds()), 4*gb, rules); !slices.Equal(x.at, n.at) || !slices.Equal(x.who, n.who) { // 4 GiB of swap that none of them may use change nothing
				t.Errorf("%s, from %.0f s: with swap that nobody may use %v slept at %v, and without %v at %v", s.Name, from, x.who, x.at, n.who, n.at)
			}
		}
		t.Logf("%-14s %-7v %-7.0f %-22s %-22s %v", s.Name, s.Needed, s.KilledAt, span(was), span(is), s.now(0, 0, rules).who)
	}
}

func span(x [2][]float64) string {
	r := func(v []float64) string {
		if a, b := slices.Min(v), slices.Max(v); a != b {
			return fmt.Sprintf("%.0f to %.0f", a, b)
		}
		return fmt.Sprintf("%.0f", v[0])
	}
	if slices.Max(x[0]) == 0 {
		return "0"
	}
	return r(x[0]) + ", " + r(slices.DeleteFunc(slices.Clone(x[1]), func(at float64) bool { return at == 0 })) + " s" // 0: nobody slept that time
}
