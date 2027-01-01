package insight

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
