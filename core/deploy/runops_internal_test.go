package deploy

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestParseKillAt(t *testing.T) {
	const lim = 1 << 30
	for in, want := range map[string]uint64{"+25%": 1342177280, "+100%": 2 << 30, "1.5GiB": 1610612736, "1536MiB": 1610612736, "2g": 2 << 30, "1000000": 1000000} {
		if got, err := ParseKillAt(in, lim); err != nil || got != want {
			t.Errorf("ParseKillAt(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "lots", "+0%", "+2000%", "25%", "-1GiB"} {
		if _, err := ParseKillAt(bad, lim); err == nil {
			t.Errorf("ParseKillAt(%q) accepted", bad)
		}
	}
}

func TestHostMemoryParsers(t *testing.T) {
	var h HostMemory
	parseMeminfo("MemTotal:        8000000 kB\nMemFree: 1 kB\nMemAvailable:    2000000 kB\n", &h)
	parsePSI("some avg10=1.50 avg60=0.20 avg300=0.00 total=1\nfull avg10=0.75 avg60=0.10 avg300=0.00 total=1\n", &h)
	if h.TotalBytes != 8000000*1024 || h.AvailableBytes != 2000000*1024 || h.PressureSome != 1.5 || h.PressureFull != 0.75 {
		t.Errorf("parsed %+v", h)
	}
}

func TestOrderCandidates(t *testing.T) {
	c := func(prio string, use uint64, preview, over bool) pressureCandidate {
		return pressureCandidate{plan: memoryPlan{Priority: prio}, use: use, preview: preview, overSoft: over}
	}
	got := orderCandidates([]pressureCandidate{
		c(PriorityNormal, 900, false, false),
		c(PriorityLow, 100, false, false),
		c(PriorityCritical, 5000, false, false), // never chosen
		c(PriorityLow, 300, false, false),
		c(PriorityLow, 50, true, false),
		c(PriorityNormal, 10, false, true), // over its soft limit: first
	}, pressureOrder("over_limit, low, normal, critical"))
	var uses []uint64
	for _, x := range got {
		uses = append(uses, x.use)
	}
	want := []uint64{10, 50, 300, 100, 900}
	if len(uses) != len(want) {
		t.Fatalf("order %v, want %v", uses, want)
	}
	for i := range want {
		if uses[i] != want[i] {
			t.Fatalf("order %v, want %v", uses, want)
		}
	}
}

func TestDeployDiffSharedFiles(t *testing.T) {
	doc := func(content string) *domain.Document {
		return &domain.Document{
			SharedFiles: map[string]domain.SharedFile{"ca.pem": {Content: content}},
			Resources: map[string]*domain.Resource{
				"a": {Name: "api", Files: []domain.FileMount{{ID: "f1", Path: "/etc/ca.pem", Shared: "ca.pem"}}},
				"b": {Name: "web", Files: []domain.FileMount{{ID: "f1", Path: "/ca.pem", Shared: "ca.pem"}}},
				"c": {Name: "db"},
			},
		}
	}
	if d := DeployDiff(doc("x"), doc("x")); len(d.Resources) != 0 {
		t.Errorf("no change redeploys %+v", d.Resources)
	}
	d := DeployDiff(doc("x"), doc("y"))
	if len(d.Resources) != 2 || d.Resources[0].ID != "a" || d.Resources[1].ID != "b" {
		t.Errorf("a shared file edit redeploys %+v, want api and web", d.Resources)
	}
}

func TestWithoutReloadable(t *testing.T) {
	r := func(content, on string) *domain.Resource {
		return &domain.Resource{Files: []domain.FileMount{{ID: "f1", Path: "/x", Content: content, OnChange: on}}}
	}
	if string(withoutReloadable(r("1", "signal"))) != string(withoutReloadable(r("2", "signal"))) {
		t.Error("reloadable content changes count as a resource change")
	}
	if string(withoutReloadable(r("1", ""))) == string(withoutReloadable(r("2", ""))) {
		t.Error("a redeploy-on-change file's content was ignored")
	}
}
