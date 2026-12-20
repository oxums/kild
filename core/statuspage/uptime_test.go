package statuspage

import (
	"testing"
	"time"
)

var th = Thresholds{Weight: 0.3, PartialMin: 20, MajorMin: 60, NoiseSec: 120}

func TestDayCode(t *testing.T) {
	day := int64(86400)
	for _, c := range []struct {
		name string
		c    Counts
		want byte
	}{
		{"nothing sampled", Counts{30}, CodeNone},
		{"clean", Counts{day}, CodeOK},
		{"one sample of degraded is noise", Counts{day - 60, 60}, CodeOK},
		{"two samples of degraded", Counts{day - 120, 120}, CodeDegraded},
		{"partial weighted 18 min: minor", Counts{day - 3600, 0, 3600}, CodeDegraded},
		{"partial weighted 21 min", Counts{day - 4200, 0, 4200}, CodePartial}, // 21 min
		{"major an hour", Counts{day - 3600, 0, 0, 3600}, CodeMajor},
		{"maintenance counts as up", Counts{day - 7200, 0, 0, 0, 7200}, CodeOK},
		{"mostly paused", Counts{3600, 0, 0, 0, 0, day - 3600}, CodePaused},
		{"paused but an outage too", Counts{0, 0, 0, 3600, 0, day - 3600}, CodeMajor},
	} {
		if got := DayCode(c.c, th); got != c.want {
			t.Errorf("%s: got %c, want %c", c.name, got, c.want)
		}
	}
}

func TestPercent(t *testing.T) {
	if Percent([]Counts{{}, {}}, 0.3) != nil {
		t.Fatal("no data: no percent")
	}
	if p := Percent([]Counts{{86400}}, 0.3); *p != 100 {
		t.Fatalf("clean: %v", *p)
	}
	if p := Percent([]Counts{{86400 - 1, 0, 0, 1}}, 0.3); *p != 99.99 {
		t.Fatalf("a second of outage never reads 100: %v", *p)
	}
	if p := Percent([]Counts{{43200, 0, 0, 43200}}, 0.3); *p != 50 {
		t.Fatalf("half down: %v", *p)
	}
	if p := Percent([]Counts{{43200, 0, 0, 0, 0, 43200}}, 0.3); *p != 100 {
		t.Fatalf("paused counts neither way: %v", *p)
	}
}

func TestMergeAndWindow(t *testing.T) {
	m := Merge(map[string]Counts{"a": {100}, "b": {50}}, map[string]Counts{"a": {80, 30}, "c": {10}})
	if m["a"] != (Counts{80, 30}) || m["b"] != (Counts{50}) || m["c"] != (Counts{10}) {
		t.Fatalf("merge keeps the fullest record per item: %v", m)
	}
	today := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	u, h := Window(map[string]Counts{"2026-12-20": {86400}, "2026-12-19": {86400 - 3600, 0, 0, 3600}}, today, 3, th)
	if h.Start != "2026-12-18" || h.Days != "nxo" || u.ObservedDays != 2 || len(h.Disruptions) != 1 || h.Disruptions[0].MajorSeconds != 3600 {
		t.Fatalf("window: %+v %+v", u, h)
	}
	if *u.Percent != 97.91 {
		t.Fatalf("percent over two observed days: %v", *u.Percent)
	}
	if k := Key("svc", "e/r"); k != Key("svc", "e/r") || Key("svc", "e/r") == Key("component", "e/r") || len(Key("svc", "x")) != 10 {
		t.Fatal("keys are stable, kind-scoped, 10 hex characters")
	}
}

func TestFromDeploymentPaused(t *testing.T) {
	if h, ok := FromDeployment("paused"); !ok || h != Paused {
		t.Fatalf("paused is its own state: %v", h)
	}
	p := Page{Items: []Item{{Health: Paused}, {Health: Operational}}}
	p.Finish()
	if p.Overall != Operational {
		t.Fatalf("a paused service does not raise the verdict: %v", p.Overall)
	}
	p = Page{Items: []Item{{Health: Maintenance}, {Health: Operational}}}
	p.Finish()
	if p.Overall != Maintenance || p.Summary != "Maintenance in progress" {
		t.Fatalf("maintenance verdict: %+v", p)
	}
}
