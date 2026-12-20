package statuspage

import (
	"encoding/xml"
	"strings"
	"testing"
	"time"
)

func TestEffective(t *testing.T) {
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	at := func(h int) *time.Time { v := now.Add(time.Duration(h) * time.Hour); return &v }
	for _, c := range []struct {
		name string
		in   Incident
		want string
	}{
		{"incident untouched", Incident{Status: Identified, EndsAt: at(-1)}, Identified},
		{"before the window", Incident{Kind: KindMaintenance, Status: Scheduled, StartsAt: at(1), EndsAt: at(2)}, Scheduled},
		{"inside the window", Incident{Kind: KindMaintenance, Status: Scheduled, StartsAt: at(-1), EndsAt: at(1)}, InProgress},
		{"after the window", Incident{Kind: KindMaintenance, Status: InProgress, StartsAt: at(-2), EndsAt: at(-1)}, Completed},
		{"completed early by hand", Incident{Kind: KindMaintenance, Status: Completed, StartsAt: at(-1), EndsAt: at(1)}, Completed},
		{"started early by hand", Incident{Kind: KindMaintenance, Status: InProgress, StartsAt: at(1), EndsAt: at(2)}, InProgress},
	} {
		if got := c.in.Effective(now); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestRaise(t *testing.T) {
	p := &Page{Items: []Item{
		{Key: "a", Health: Operational}, {Key: "b", Health: Degraded}, {Key: "c", Health: Paused}, {Key: "d", Health: Operational},
	}, Incidents: []Incident{
		{Impact: "major", Status: Identified, Affected: []string{"a", "gone"}},
		{Impact: "minor", Status: Identified, Affected: []string{"b"}},  // never lowers
		{Impact: "critical", Status: Resolved, Affected: []string{"d"}}, // closed: no effect
		{Kind: KindMaintenance, Status: InProgress, Affected: []string{"c", "d"}},
	}}
	p.Raise()
	want := []Health{PartialOutage, Degraded, Paused, Maintenance}
	for i, w := range want {
		if p.Items[i].Health != w {
			t.Errorf("item %s: got %s, want %s", p.Items[i].Key, p.Items[i].Health, w)
		}
	}
}

func TestAtom(t *testing.T) {
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	b, err := Atom(samplePage(now), "https://x.test/status", 2)
	if err != nil {
		t.Fatal(err)
	}
	var f atomFeed
	if err := xml.Unmarshal(b, &f); err != nil {
		t.Fatalf("not valid XML: %v\n%s", err, b)
	}
	if len(f.Entries) != 2 {
		t.Fatalf("limit: got %d entries", len(f.Entries))
	}
	e := f.Entries[0]
	if e.Title != "Identified: Deploys are slow" || e.ID != "https://x.test/status#inc-inc_1-1" || f.Updated != e.Updated {
		t.Errorf("newest entry first, stable ids: %+v (feed updated %s)", e, f.Updated)
	}
	if !strings.Contains(string(b), "&lt;script&gt;") {
		t.Error("bodies are escaped")
	}
}
