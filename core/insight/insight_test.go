package insight

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Fixtures in testdata are metric series in the shape the store answers
// Gather's queries (per-step peaks), generated once and kept so every rule is
// pinned against the same numbers.

const mib = 1 << 20

type fixture struct {
	Now    int64                   `json:"now"`
	StepMs int64                   `json:"stepMs"`
	Memory [][2]float64            `json:"memory"`
	CPU    map[string][][2]float64 `json:"cpu"`
	Size   float64                 `json:"size"`
	Used   [][2]float64            `json:"used"`
}

func load(t *testing.T, name string) fixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func pts(raw [][2]float64) []Point {
	out := make([]Point, len(raw))
	for i, r := range raw {
		out[i] = Point{T: int64(r[0]), V: r[1]}
	}
	return out
}

func (f fixture) params() Params {
	p := DefaultParams(time.UnixMilli(f.Now))
	if f.StepMs > 0 {
		p.Step = time.Duration(f.StepMs) * time.Millisecond
	}
	return p
}

func (f fixture) usage() Usage {
	u := Usage{Memory: pts(f.Memory), CPU: map[string][]Point{}}
	for r, s := range f.CPU {
		u.CPU[r] = pts(s)
	}
	return u
}

func find(sgs []Suggestion, dim string) *Suggestion {
	for i := range sgs {
		if sgs[i].Dimension == dim {
			return &sgs[i]
		}
	}
	return nil
}

func svc(kind string, mem float64) Service {
	return Service{ID: "res_1", Name: "api", Kind: kind, MemoryLimit: mem, Replicas: 1}
}

// 1. A service younger than the window, or with gaps: not enough data.
func TestCoverage(t *testing.T) {
	for _, name := range []string{"young", "gappy"} {
		f := load(t, name)
		sgs, note := Suggest(f.params(), "env_1", svc("service", 2048*mib), f.usage())
		if len(sgs) != 0 || note == nil || !strings.Contains(note.Text, "Not enough data") {
			t.Fatalf("%s: %+v %+v", name, sgs, note)
		}
	}
	f := load(t, "steady")
	if _, note := Suggest(f.params(), "env_1", svc("service", 2048*mib), f.usage()); note != nil {
		t.Fatalf("a full week reads as not enough: %s", note.Text)
	}
}

// 2. No limit: a limit is suggested and labelled new.
func TestNoLimit(t *testing.T) {
	f := load(t, "steady")
	sgs, _ := Suggest(f.params(), "env_1", svc("service", 0), f.usage())
	m := find(sgs, DimMemory)
	if m == nil || m.Direction != New || m.Current != 0 {
		t.Fatalf("%+v", sgs)
	}
	if m.Suggested < m.Evidence.Peak*1.15 || int64(m.Suggested)%(128*mib) != 0 {
		t.Fatalf("new limit %v under peak %v plus margin, or not on a 128 MiB step", m.Suggested, m.Evidence.Peak)
	}
	if !strings.Contains(m.Summary, "(new)") {
		t.Fatal(m.Summary)
	}
}

// 3. A job that spikes once a day: the peak decides, never the mean.
func TestSpikyWorkload(t *testing.T) {
	f := load(t, "spiky")
	sgs, _ := Suggest(f.params(), "env_1", svc("service", 4096*mib), f.usage())
	m := find(sgs, DimMemory)
	if m == nil || m.Direction != Lower {
		t.Fatalf("%+v", sgs)
	}
	if m.Evidence.Peak < 870*mib || m.Suggested < m.Evidence.Peak*1.15 {
		t.Fatalf("suggested %v MiB under the daily spike %v MiB plus margin", m.Suggested/mib, m.Evidence.Peak/mib)
	}
}

// 4. A runtime that sizes itself to the limit: flagged, lower confidence.
func TestSelfSizingRuntime(t *testing.T) {
	f := load(t, "selfsizing")
	s := svc("service", 1024*mib)
	s.SelfSizing = "GOMEMLIMIT is set"
	sgs, _ := Suggest(f.params(), "env_1", s, f.usage())
	m := find(sgs, DimMemory)
	if m == nil || m.Confidence != Low || len(m.Warnings) == 0 || !strings.Contains(m.Warnings[0], "GOMEMLIMIT") {
		t.Fatalf("%+v", sgs)
	}
	s.SelfSizing = ""
	sgs, _ = Suggest(f.params(), "env_1", s, f.usage())
	if m := find(sgs, DimMemory); m == nil || m.Confidence != High {
		t.Fatalf("without self-sizing the confidence stays high: %+v", sgs)
	}
}

// 5. An out-of-memory kill after "dismiss for good": the raise shows anyway.
func TestOOMOverridesDismiss(t *testing.T) {
	f := load(t, "young") // too little data for anything else: the kill alone raises
	u := f.usage()
	kill := f.Now - 3600_000
	u.OOMs = []int64{kill}
	sgs, note := Suggest(f.params(), "env_1", svc("service", 256*mib), u)
	m := find(sgs, DimMemory)
	if note != nil || m == nil || !m.OOM || m.Direction != Raise || m.Suggested < 256*mib+100*mib {
		t.Fatalf("%+v %+v", sgs, note)
	}
	now := time.UnixMilli(f.Now)
	before := &Dismissal{At: kill - 1000} // for good, before the kill
	if Hidden(*m, before, now) {
		t.Fatal("a kill after dismiss-for-good stayed hidden")
	}
	after := &Dismissal{At: kill + 1000}
	if !Hidden(*m, after, now) {
		t.Fatal("dismissing after the kill does not hide it")
	}
	plain := Suggestion{Evidence: Evidence{}}
	if !Hidden(plain, &Dismissal{At: 1, Until: now.Add(time.Hour).UnixMilli()}, now) || Hidden(plain, &Dismissal{At: 1, Until: now.Add(-time.Hour).UnixMilli()}, now) {
		t.Fatal("a timed dismissal does not hide, or outlives its time")
	}
}

// OOMTimes turns kill counters into kill times; a restarted container counts from zero.
func TestOOMTimes(t *testing.T) {
	start, step := int64(1_000_000), int64(60_000)
	got := OOMTimes([]Point{{start + step, 2}, {start + 2*step, 2}, {start + 3*step, 3}, {start + 4*step, 1}}, start, step)
	if len(got) != 2 || got[0] != start+3*step || got[1] != start+4*step {
		t.Fatalf("%v: the old kills of a container older than the window count, or a reset is missed", got)
	}
	if got := OOMTimes([]Point{{start + 10*step, 1}}, start, step); len(got) != 1 {
		t.Fatalf("a container born in the window with one kill: %v", got)
	}
}

// 7. A staged suggestion and new data: recomputed, the staged mark kept.
func TestStagedUntouched(t *testing.T) {
	f := load(t, "steady")
	s := []Service{svc("service", 2048*mib)}
	first := Compute(f.params(), "env_1", s, map[string]*Usage{"res_1": ptr(f.usage())}, nil)
	m := find(first.Suggestions, DimMemory)
	if m == nil {
		t.Fatal("no suggestion")
	}
	staged := &Staged{ChangesetID: "chg_1", Value: m.Suggested, At: 1}
	first.Staged = map[string]*Staged{m.ID: staged}
	u := f.usage() // new data: a higher week
	for i := range u.Memory {
		u.Memory[i].V *= 1.5
	}
	second := Compute(f.params(), "env_1", s, map[string]*Usage{"res_1": &u}, first)
	m2 := find(second.Suggestions, DimMemory)
	if m2 == nil || m2.Suggested == m.Suggested {
		t.Fatalf("not recomputed: %+v", m2)
	}
	if m2.Staged == nil || m2.Staged.Value != staged.Value || m2.Staged.ChangesetID != "chg_1" {
		t.Fatalf("the staged mark changed: %+v", m2.Staged)
	}
}

// 8. A database: no sleep, no fewer replicas, and a lower memory limit warns.
func TestDatabaseRules(t *testing.T) {
	f := load(t, "replicas_idle")
	db := Service{ID: "res_db", Name: "db", Kind: "database", MemoryLimit: 4096 * mib, Replicas: 3, Web: true}
	zero := 0.0
	u := f.usage()
	u.Requests = &zero
	p := f.params()
	sgs, _ := Suggest(p, "env_1", db, u)
	if find(sgs, DimSleep) != nil || find(sgs, DimReplicas) != nil {
		t.Fatalf("a database got sleep or fewer replicas: %+v", sgs)
	}
	m := find(sgs, DimMemory)
	if m == nil || m.Direction != Lower || len(m.Warnings) == 0 || !strings.Contains(m.Warnings[0], "cache") {
		t.Fatalf("%+v", sgs)
	}
	web := db
	web.Kind, web.Name = "service", "web"
	sgs, _ = Suggest(p, "env_1", web, u)
	if find(sgs, DimSleep) == nil || find(sgs, DimReplicas) == nil {
		t.Fatalf("the same numbers on a web service suggest sleep and fewer replicas: %+v", sgs)
	}
}

// 9. One hot replica among idle ones: no fewer replicas.
func TestHotReplica(t *testing.T) {
	f := load(t, "replicas_hot")
	s := svc("service", 1024*mib)
	s.Replicas = 3
	sgs, _ := Suggest(f.params(), "env_1", s, f.usage())
	if r := find(sgs, DimReplicas); r != nil {
		t.Fatalf("fewer replicas with a hot one: %+v", r)
	}
	idle := load(t, "replicas_idle")
	sgs, _ = Suggest(idle.params(), "env_1", s, idle.usage())
	if r := find(sgs, DimReplicas); r == nil || r.Suggested != 2 || len(r.Evidence.Replicas) != 3 {
		t.Fatalf("all idle: one fewer, with each replica's evidence: %+v", sgs)
	}
}

// Cron jobs: runs count instead of time, the peak of the runs decides, no CPU.
func TestCronJob(t *testing.T) {
	f := load(t, "cron")
	s := svc("cron", 2048*mib)
	s.CPULimit = 4
	sgs, note := Suggest(f.params(), "env_1", s, f.usage())
	m := find(sgs, DimMemory)
	if note != nil || m == nil || m.Suggested < 210*mib*1.15 || find(sgs, DimCPU) != nil || m.Evidence.Runs != 168 {
		t.Fatalf("%+v %+v", sgs, note)
	}
}

// CPU follows its percentile and never drops under the peak; a busy one is raised.
func TestCPU(t *testing.T) {
	f := load(t, "steady")
	s := svc("service", 0)
	s.CPULimit = 2
	sgs, _ := Suggest(f.params(), "env_1", s, f.usage())
	c := find(sgs, DimCPU)
	if c == nil || c.Direction != Lower || c.Suggested < c.Evidence.Peak {
		t.Fatalf("%+v", c)
	}
	s.CPULimit = 0.06
	sgs, _ = Suggest(f.params(), "env_1", s, f.usage())
	if c := find(sgs, DimCPU); c == nil || c.Direction != Raise || c.Suggested <= 0.06 {
		t.Fatalf("%+v", c)
	}
}

// A suggestion is a value its field accepts, whatever the rounding settings
// say, never under the peak, and none when that leaves nothing to change.
func TestFitsTheField(t *testing.T) {
	f := load(t, "steady")
	p := f.params()
	p.CPUStep, p.CPUMin, p.MemStep, p.MemMin = 0.05, 0.05, 1<<20, 1<<20
	s := svc("service", 2048*mib)
	s.CPULimit, s.CPURange, s.MemoryRange = 2, Range{Min: 0.25, Max: 32, Step: 0.25}, Range{Min: 512 * mib, Max: 16384 * mib, Step: 1}
	sgs, _ := Suggest(p, "env_1", s, f.usage())
	if c := find(sgs, DimCPU); c == nil || c.Suggested < c.Evidence.Peak || c.Suggested < 0.25 || math.Mod(c.Suggested, 0.25) != 0 {
		t.Fatalf("CPU: %+v", c)
	}
	if m := find(sgs, DimMemory); m == nil || m.Suggested != 512*mib {
		t.Fatalf("memory under the field's minimum: %+v", m)
	}
	s.CPULimit, s.MemoryLimit = 0.25, 512*mib
	sgs, _ = Suggest(p, "env_1", s, f.usage())
	if len(sgs) != 0 {
		t.Fatalf("nothing is left to lower: %+v", sgs)
	}
	s.MemoryLimit, s.MemoryRange.Max, s.MemoryRange.Min = 320*mib, 320*mib, 64*mib // at the maximum and full
	u := f.usage()
	u.OOMs = []int64{f.Now - 1000}
	sgs, _ = Suggest(p, "env_1", s, u)
	if m := find(sgs, DimMemory); m != nil {
		t.Fatalf("a raise over the field's maximum: %+v", m)
	}
}

// Within the hysteresis: no suggestion at all.
func TestHysteresis(t *testing.T) {
	f := load(t, "steady") // peak about 310 MiB: 310×1.15 rounds to 384 MiB
	sgs, _ := Suggest(f.params(), "env_1", svc("service", 448*mib), f.usage())
	if m := find(sgs, DimMemory); m != nil {
		t.Fatalf("a change inside the hysteresis: %+v", m)
	}
}

// 10. Limits above the node's capacity: over 100%, never clamped; a fit then refuses.
func TestOvercommit(t *testing.T) {
	n := BuildNode("local", "This server", false, 4, 4096*mib, []Workload{
		{Memory: 1000 * mib, MemoryLimit: 3072 * mib, CPU: 1, CPULimit: 4},
		{Memory: 500 * mib, MemoryLimit: 3072 * mib, CPU: 0.5, CPULimit: 2},
		{Memory: 200 * mib, MemoryLimit: 0, CPU: 0.1}, // no limit: its use is what it promises
	})
	if n.Memory.LimitsPct != 150 || n.CPU.LimitsPct != 150 || n.Memory.Free >= 0 || n.Memory.Unlimited != 1 {
		t.Fatalf("%+v", n)
	}
	f := FitOn(n, []Spec{{Memory: 64 * mib, CPU: 0.1}})
	if f.Fits || len(f.Blocking) == 0 || f.MemoryAfterPct <= 100 {
		t.Fatalf("%+v", f)
	}
	roomy := BuildNode("n", "n", true, 8, 16384*mib, []Workload{{Memory: 100 * mib, MemoryLimit: 1024 * mib, CPU: 7.5}})
	f = FitOn(roomy, []Spec{{Memory: 512 * mib, CPU: 1, Replicas: 2}})
	if !f.Fits || len(f.Warnings) == 0 {
		t.Fatalf("memory fits, CPU only warns: %+v", f)
	}
	if f := FitOn(roomy, []Spec{{Memory: 8192 * mib, Replicas: 2}}); f.Fits {
		t.Fatal("16 GiB of kill lines fit in 15 GiB")
	}
}

// 11. A cleanup that frees half the disk: the line is fitted after it.
func TestForecastAfterDrop(t *testing.T) {
	f := load(t, "disk_cleanup")
	fc := ForecastDisk(pts(f.Used), f.Size, fparams(f))
	if !fc.Enough || !fc.Growing {
		t.Fatalf("%+v", fc)
	}
	// After the cleanup it grows 2 GiB a day (1 GiB before): a fit across it would read less.
	if fc.BytesPerDay < 1.9*1024*mib || fc.BytesPerDay > 2.1*1024*mib || fc.Days > 6.1 {
		t.Fatalf("%.2f GiB/day over %.1f days", fc.BytesPerDay/1024/mib, fc.Days)
	}
	if fc.DaysLeft <= 0 || fc.FullAt <= f.Now {
		t.Fatalf("%+v", fc)
	}
}

// 12. Flat or shrinking usage: not growing, no date. Under min_days: says so.
func TestForecastFlat(t *testing.T) {
	f := load(t, "disk_flat")
	fc := ForecastDisk(pts(f.Used), f.Size, fparams(f))
	if !fc.Enough || fc.Growing || fc.FullAt != 0 || !strings.Contains(fc.Text, "Not growing") {
		t.Fatalf("%+v", fc)
	}
	short := pts(f.Used)[len(f.Used)-24:]
	if fc := ForecastDisk(short, f.Size, fparams(f)); fc.Enough || !strings.Contains(fc.Text, "Not enough data") {
		t.Fatalf("one day of data: %+v", fc)
	}
}

// 13. Categories on one filesystem: one date for the disk, a share each.
func TestSharedFilesystem(t *testing.T) {
	sh := Shares(100, []Share{{Category: "volumes", Bytes: 40, Measured: true}, {Category: "registry", Bytes: 10, Measured: true}, {Category: "telemetry", Note: "measuring"}})
	if len(sh) != 4 || sh[3].Category != "other" || sh[3].Bytes != 50 || sh[0].Pct != 40 || sh[2].Measured {
		t.Fatalf("%+v", sh)
	}
	var sum float64
	for _, s := range sh {
		sum += s.Pct
	}
	if sum != 100 {
		t.Fatalf("shares add to %v%%", sum)
	}
}

// 14. A reset in the usage series (a zero, a dip that comes straight back): ignored.
func TestCounterReset(t *testing.T) {
	f := load(t, "disk_reset")
	fc := ForecastDisk(pts(f.Used), f.Size, fparams(f))
	if fc.Days < 13 || fc.BytesPerDay < 0.95*1024*mib || fc.BytesPerDay > 1.05*1024*mib {
		t.Fatalf("the reset was read as a cleanup: %.1f days, %.2f GiB/day", fc.Days, fc.BytesPerDay/1024/mib)
	}
}

func fparams(f fixture) ForecastParams {
	return ForecastParams{Now: time.UnixMilli(f.Now), MinDays: 3, Drop: 0.2, Flat: mib}
}

// 15. The list's query count does not grow with the number of services.
func TestQueriesConstant(t *testing.T) {
	for _, n := range []int{1, 50} {
		m := &countingStore{services: n}
		p := DefaultParams(time.Now())
		p.RequestMetrics = true
		u, err := Gather(context.Background(), m, p, "env_1")
		if err != nil {
			t.Fatal(err)
		}
		if m.calls != 4 || len(u) != n {
			t.Fatalf("%d services: %d queries, %d usages", n, m.calls, len(u))
		}
		for _, r := range m.reqs {
			if r.GetStepMs() <= 0 || !strings.Contains(r.GetQuery(), "environment=env_1") {
				t.Fatalf("unbounded or unscoped query %+v", r)
			}
		}
	}
}

type countingStore struct {
	services int
	calls    int
	reqs     []*telemetryv1.QueryMetricsRequest
}

func (c *countingStore) QueryMetrics(_ context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	c.calls++
	c.reqs = append(c.reqs, r)
	out := &telemetryv1.QueryMetricsResponse{}
	for i := range c.services {
		out.Series = append(out.Series, &telemetryv1.Series{Labels: map[string]string{"service": "res_" + string(rune('a'+i%26)) + string(rune('a'+i/26)), "replica": "0"},
			Points: []*telemetryv1.Point{{TimeMs: r.GetEndMs(), Value: 1}}})
	}
	return out, nil
}

func ptr[T any](v T) *T { return &v }

// A 90-day window at one minute would ask for 129600 points per series: the step coarsens.
func TestStepForBounded(t *testing.T) {
	r := config.NewResolver(nil, nil)
	if got := StepFor(r, 90*24*time.Hour, time.Minute); got != 90*24*time.Hour/10_000 {
		t.Fatalf("step %s", got)
	}
	if got := StepFor(r, 7*24*time.Hour, 5*time.Minute); got != 5*time.Minute {
		t.Fatalf("a short window keeps its step: %s", got)
	}
}
