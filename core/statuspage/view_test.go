package statuspage

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func samplePage(now time.Time) *Page {
	resolved := now.Add(-26 * time.Hour)
	p := &Page{Title: "Acme status", UpdatedAt: now, Items: []Item{
		{Key: "k1", Name: "api", Group: "Acme · production", Kind: "service", Health: Operational},
		{Key: "k2", Name: "postgres", Group: "Acme · production", Kind: "database", Health: Paused},
		{Key: "k3", Name: "builder", Group: "Platform", Kind: "component", Health: Operational},
	}, Incidents: []Incident{
		{ID: "inc_1", Title: "Deploys are slow", Impact: "major", Status: Identified, CreatedAt: now.Add(-time.Hour),
			Updates: []Update{{At: now.Add(-10 * time.Minute), Status: Identified, Body: "See https://example.com/x. <script>alert(1)</script>"}, {At: now.Add(-time.Hour), Status: Investigating, Body: "Looking."}}},
		{ID: "inc_0", Title: "Old one", Impact: "minor", Status: Resolved, CreatedAt: resolved.Add(-72 * time.Minute), ResolvedAt: &resolved,
			Updates: []Update{{At: resolved, Status: Resolved, Body: "Fixed."}}},
	}}
	th := Thresholds{Weight: 0.3, PartialMin: 20, MajorMin: 60, NoiseSec: 120}
	today := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)
	for i := range p.Items {
		u, h := Window(map[string]Counts{now.Format(time.DateOnly): {86000, 0, 0, 400}}, today, 90, th)
		p.Items[i].Uptime, p.Items[i].History = &u, &h
	}
	p.Finish()
	return p
}

func TestRender(t *testing.T) {
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	p := samplePage(now)
	r, err := Render(p, Options{Path: "/status", Theme: "auto", Motion: "full", Uptime: "bars_percent", CollapseGroups: "platform", MaxWidth: 720,
		Refresh: 60, HistoryDays: 14, UptimeDays: 90, PoweredBy: true, Weight: 0.3, Now: now, Accent: "#123456"})
	if err != nil {
		t.Fatal(err)
	}
	html := string(r.HTML)
	for _, want := range []string{
		`id="banner" class="banner s-partial_outage" href="#inc-inc_1"`, // the open incident raises the verdict and links it
		"Deploys are slow · updated 10 min ago",
		`<a href="https://example.com/x" rel="nofollow noopener noreferrer" target="_blank">https://example.com/x</a>`,
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		`class="row s-paused"`, ">Paused<", // paused is its own word
		`aria-label="database"`,
		`<details class="group" id="g-1" data-rev=`, // Platform last, folded while calm
		"resolved after 1 h 12 min",
		"No other incidents in the last 14 days.",
		`cal-sans.woff2?v=` + FontVersion,
		"--accent-l:#123456",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, `id="g-1" data-rev="`+"x") || strings.Count(html, `<details class="group"`) != 2 {
		t.Error("two groups")
	}
	if i := strings.Index(html, `id="g-1"`); strings.Contains(html[i:i+80], " open") {
		t.Error("Platform starts folded while it is all operational")
	}
	if n := strings.Count(html, "<i class="); n != 3*90 {
		t.Errorf("bars: %d", n)
	}
	if strings.Contains(html, "style=\"") {
		t.Error("no style attributes: the CSP allows only the hashed blocks")
	}
	sum := sha256.Sum256([]byte(pageCSS))
	if !strings.Contains(r.CSP, base64.StdEncoding.EncodeToString(sum[:])) || !strings.Contains(html, "<style>"+pageCSS+"</style>") {
		t.Error("the stylesheet's hash is in the CSP and the block is verbatim")
	}
	jsum := sha256.Sum256([]byte(pageJS))
	if !strings.Contains(r.CSP, base64.StdEncoding.EncodeToString(jsum[:])) || !strings.Contains(html, "<script>"+pageJS+"</script>") {
		t.Error("the script's hash is in the CSP and the block is verbatim")
	}

	// The ETag ignores the "checked" time only.
	p.UpdatedAt = now.Add(time.Minute)
	r2, _ := Render(p, Options{Path: "/status", Theme: "auto", Motion: "full", Uptime: "bars_percent", CollapseGroups: "platform", MaxWidth: 720,
		Refresh: 60, HistoryDays: 14, UptimeDays: 90, PoweredBy: true, Weight: 0.3, Now: now, Accent: "#123456"})
	if r2.ETag != r.ETag {
		t.Error("a new check with nothing changed keeps the ETag")
	}
	p.Items[0].Health = MajorOutage
	r3, _ := Render(p, Options{Path: "/status", Uptime: "off", Now: now})
	if r3.ETag == r.ETag || strings.Contains(string(r3.HTML), `class="strip"`) {
		t.Error("uptime off: no bars; a change changes the ETag")
	}

	empty, _ := Render(&Page{Title: "S", Overall: Operational, UpdatedAt: now}, Options{Now: now})
	if !strings.Contains(string(empty.HTML), "No services listed yet") {
		t.Error("an empty page says so")
	}
	if safeColor(`red;}</style>`) != "#2f6fd6" || safePath(`/s"x).woff2`) != "/sx.woff2" {
		t.Error("settings cannot break out of the style block")
	}
}

func TestSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{30 * time.Second: "1 min", 0: "under a minute", 72 * time.Minute: "1 h 12 min", 2 * time.Hour: "2 h", 50 * time.Hour: "2 d 2 h"} {
		if got := span(d); got != want {
			t.Errorf("span(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderMaintenance(t *testing.T) {
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	at := func(m int) *time.Time { v := now.Add(time.Duration(m) * time.Minute); return &v }
	p := samplePage(now)
	p.Incidents[0].Affected, p.Incidents[0].NextUpdateAt = []string{"k1"}, at(30)
	p.Incidents = append(p.Incidents,
		Incident{ID: "m_now", Kind: KindMaintenance, Title: "Disk swap", Status: InProgress, StartsAt: at(-10), EndsAt: at(50), CreatedAt: now.Add(-time.Hour),
			Affected: []string{"k3"}, Updates: []Update{{At: now.Add(-time.Hour), Status: Scheduled}}},
		Incident{ID: "m_later", Kind: KindMaintenance, Title: "Upgrade", Status: Scheduled, StartsAt: at(24 * 60), EndsAt: at(25 * 60), CreatedAt: now,
			Updates: []Update{{At: now, Status: Scheduled, Body: "Short."}}})
	p.Raise()
	p.Finish()
	r, err := Render(p, Options{Path: "/status", Now: now, HistoryDays: 14})
	if err != nil {
		t.Fatal(err)
	}
	html := string(r.HTML)
	for _, want := range []string{
		`<a class="chip" href="#i-k1">api</a>`,   // affected services link their rows
		`data-until="2026-12-20T14:30:00Z"`,      // the promised next update
		`class="inc imp-maint"`, ">Maintenance<", // the window under way is a card
		`class="row s-maintenance"`,         // and shows its component as maintenance
		`<section id="upcoming"`, "Upgrade", // the later one is listed as upcoming
		`type="application/atom+xml"`, `popovertarget="sub"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, `<section id="upcoming" aria-labelledby="h-up" data-rev="`) && strings.Contains(html[strings.Index(html, `<section id="upcoming"`):strings.Index(html, `<section id="upcoming"`)+160], " hidden>") {
		t.Error("upcoming is shown when there is one")
	}
}
