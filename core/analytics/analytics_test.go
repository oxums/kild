package analytics

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/router/bots"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// ---- harness ----

const (
	proj = "prj_test"
	env  = "env_test"
	svc  = "svc_web"
)

var t0 = time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

// fakeLogs is an in-memory log store for Recount and Preview.
type fakeLogs struct {
	mu      sync.Mutex
	recs    []*telemetryv1.LogRecord
	onQuery func(r *telemetryv1.SearchLogsRequest) error
}

func (f *fakeLogs) SearchLogs(_ context.Context, r *telemetryv1.SearchLogsRequest) (*telemetryv1.SearchLogsResponse, error) {
	if f.onQuery != nil {
		if err := f.onQuery(r); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	svcID := regexp.MustCompile(`service=(\S+)`).FindStringSubmatch(r.Query)[1]
	var m []*telemetryv1.LogRecord
	for _, x := range f.recs {
		if x.Labels["service"] == svcID && x.TimeMs >= r.StartMs && (r.EndMs == 0 || x.TimeMs < r.EndMs) {
			m = append(m, x)
		}
	}
	sort.SliceStable(m, func(i, j int) bool {
		if r.Ascending {
			return m[i].TimeMs < m[j].TimeMs
		}
		return m[i].TimeMs > m[j].TimeMs
	})
	off, _ := strconv.Atoi(r.Cursor)
	lim := int(r.Limit)
	if lim == 0 {
		lim = 100
	}
	if off > len(m) {
		off = len(m)
	}
	end := min(len(m), off+lim)
	res := &telemetryv1.SearchLogsResponse{Records: m[off:end]}
	if end < len(m) {
		res.NextCursor = strconv.Itoa(end)
	}
	return res, nil
}

type harness struct {
	t      *testing.T
	cfg    *config.Resolver
	db     *projdb.Manager
	dir    string
	clk    *clock
	confs  map[string]Config
	logs   *fakeLogs
	alerts []string
	geo    func() (*geoip.DB, *geoip.DB)
	mu     sync.Mutex
}

func newHarness(t *testing.T, set map[string]any) *harness {
	t.Helper()
	h := &harness{t: t, dir: t.TempDir(), clk: &clock{t: t0.Add(30 * time.Minute)}, confs: map[string]Config{}, logs: &fakeLogs{}}
	h.cfg = config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	h.db = projdb.New(projdb.Options{Dir: h.dir, Config: h.cfg})
	t.Cleanup(func() { _ = h.db.Close() })
	return h
}

func (h *harness) engine() *Engine {
	e := New(Options{DB: h.db, Config: h.cfg,
		Lookup: func(_ context.Context, _, _, service string) (Config, []string, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.confs[service], ParsePresets(SetDefaultPresets.Get(h.cfg, config.Instance)), true
		},
		Geo:  func() (*geoip.DB, *geoip.DB) { return h.geoDBs() },
		Logs: func() (Logs, bool) { return h.logs, true },
		Alert: func(_ context.Context, _, title, _ string) {
			h.mu.Lock()
			h.alerts = append(h.alerts, title)
			h.mu.Unlock()
		},
		now: h.clk.now})
	return e
}

func (h *harness) geoDBs() (*geoip.DB, *geoip.DB) {
	if h.geo == nil {
		return nil, nil
	}
	return h.geo()
}

func rec(t time.Time, path, ua, addr string, status int) *telemetryv1.LogRecord {
	return &telemetryv1.LogRecord{TimeMs: t.UnixMilli(), Labels: map[string]string{"stream": "http", "project": proj, "environment": env, "service": svc},
		Attributes: map[string]string{"method": "GET", "host": "web.example.com", "path": path, "status": strconv.Itoa(status), "duration_ms": "12",
			"bytes_out": "100", "user_agent": ua, "remote_addr": addr}}
}

const browser = "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 Safari/605.1.15"

// feed counts records synchronously (what Run does for each queued line).
func feed(e *Engine, rs ...*telemetryv1.LogRecord) {
	for _, r := range rs {
		if l, ok := LineFromRecord(r); ok {
			e.add(context.Background(), l)
		}
	}
}

func page(t *testing.T, e *Engine, from, to time.Time) *Page {
	t.Helper()
	pg, err := e.Page(context.Background(), proj, svc, PageQuery{From: from, To: to, Step: "hour", Top: 50})
	if err != nil {
		t.Fatal(err)
	}
	return pg
}

func storedHour(t *testing.T, db *projdb.Manager, hour time.Time) *agg {
	t.Helper()
	var a *agg
	err := db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
		var err error
		a, err = readAgg(context.Background(), q, aggKey{proj, svc, hour.Unix()})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func keyOf(cs []Count, k string) int64 {
	for _, c := range cs {
		if c.Key == k {
			return c.N
		}
	}
	return 0
}

// ---- edge cases (docs/30-p3b-build.md, analytics) ----

// 1. A restart in the middle of an hour: counts continue from the stored hour, nothing is counted twice.
func TestRestartMidHour(t *testing.T) {
	h := newHarness(t, nil)
	e1 := h.engine()
	for i := range 3 {
		feed(e1, rec(t0.Add(time.Duration(i)*time.Minute), "/", browser, "203.0.113."+strconv.Itoa(i+1), 200))
	}
	e1.Flush(context.Background())
	e1.Flush(context.Background()) // a second flush of the same hour writes it whole again: still 3
	// The process restarts: a new engine, the same file.
	e2 := h.engine()
	feed(e2, rec(t0.Add(20*time.Minute), "/a", browser, "203.0.113.9", 200), rec(t0.Add(21*time.Minute), "/a", browser, "203.0.113.1", 200))
	e2.Flush(context.Background())
	a := storedHour(t, h.db, t0)
	if a.requests != 5 {
		t.Fatalf("requests %d, want 5", a.requests)
	}
	// The salt is random, so about once in 700 runs two of the four share a register and count as one.
	if got := math.Round(a.vis.estimate()); got != 4 && got != 3 {
		t.Fatalf("visitors %v, want 4 (203.0.113.1 came back after the restart, same salt)", got)
	}
}

// 2. Midnight with requests in flight: each is hashed with the salt of its own day; yesterday's goes after the grace.
func TestSaltRotation(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	mid := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	h.clk.set(mid.Add(2 * time.Second))
	feed(e, rec(mid.Add(-time.Second), "/", browser, "203.0.113.7", 200), rec(mid.Add(time.Second), "/", browser, "203.0.113.7", 200))
	e.Flush(context.Background())
	salts := func() map[int64][]byte {
		out := map[int64][]byte{}
		_ = h.db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
			rows, err := q.QueryContext(context.Background(), `SELECT day, salt FROM salts`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var d int64
				var s []byte
				_ = rows.Scan(&d, &s)
				out[d] = s
			}
			return rows.Err()
		})
		return out
	}
	s := salts()
	d0, d1 := mid.Add(-24*time.Hour).Unix(), mid.Unix()
	if len(s) != 2 || s[d0] == nil || s[d1] == nil || string(s[d0]) == string(s[d1]) {
		t.Fatalf("want two different salts for the two days, got %d", len(s))
	}
	pg := page(t, e, mid.Add(-time.Hour), mid.Add(time.Hour))
	if pg.Totals.Visitors != 2 {
		t.Fatalf("visitors %d, want 2: one per day, nothing links the days", pg.Totals.Visitors)
	}
	// Past the grace, yesterday's salt is deleted; a line from yesterday still counts, without a visitor.
	h.clk.set(mid.Add(11 * time.Minute)) // the default grace is 10 minutes
	e.Flush(context.Background())
	if s := salts(); len(s) != 1 || s[d1] == nil {
		t.Fatalf("salts after grace: %d", len(s))
	}
	feed(e, rec(mid.Add(-2*time.Second), "/", browser, "203.0.113.8", 200))
	e.Flush(context.Background())
	if a := storedHour(t, h.db, mid.Add(-time.Hour)); a.requests != 2 || a.unhashed != 1 {
		t.Fatalf("late line: requests %d unhashed %d", a.requests, a.unhashed)
	}
}

// 3. A million distinct paths: the dimension is capped, the rest is (other), memory is bounded.
func TestCardinalityCap(t *testing.T) {
	h := newHarness(t, map[string]any{"analytics.rollup.max_keys": 10})
	e := h.engine()
	for i := range 5000 {
		feed(e, rec(t0.Add(time.Second), "/p/"+strconv.Itoa(i), browser, "203.0.113.1", 200))
	}
	e.mu.Lock()
	a := e.aggs[aggKey{proj, svc, t0.Unix()}]
	n, other := len(a.dims[DimPath]), a.dims[DimPath][Other]
	e.mu.Unlock()
	if n != 11 || other != 4990 {
		t.Fatalf("path keys %d, (other) %d", n, other)
	}
	e.Flush(context.Background())
	pg := page(t, e, t0, t0.Add(time.Hour))
	if keyOf(pg.Paths, Other) != 4990 {
		t.Fatalf("page (other) %d", keyOf(pg.Paths, Other))
	}
}

// 4. A user agent or referrer of 10 KiB: cut to analytics.field.max_bytes (256).
func TestFieldTruncation(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	long := strings.Repeat("é", 5<<10) // 10 KiB, two bytes a character
	r := rec(t0, "/"+strings.Repeat("a", 10<<10), "Mozilla/5.0 "+long, "203.0.113.1", 200)
	r.Attributes["referer"] = "https://" + strings.Repeat("b", 300) + ".example/" + long
	feed(e, r)
	e.Flush(context.Background())
	a := storedHour(t, h.db, t0)
	for _, d := range []string{DimUA, DimPath, DimReferrer} {
		for k := range a.dims[d] {
			if len(k) > 256 {
				t.Fatalf("%s key of %d bytes", d, len(k))
			}
			if !strings.HasPrefix(k, "(") && !utf8Valid(k) {
				t.Fatalf("%s key cut inside a character", d)
			}
		}
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\uFFFD") == s }

// 5. The disk is full at a flush: kept in memory for a bounded number of intervals, then the oldest is dropped with an alert.
func TestFlushDiskFull(t *testing.T) {
	h := newHarness(t, map[string]any{"projdb.file.max_bytes": 1 << 20, "analytics.flush.max_failures": 2, "analytics.prune.interval": "168h"})
	e := h.engine()
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200))
	e.Flush(context.Background()) // creates the file
	// Fill the file to its limit: big rows first, then smaller ones into what is left.
	day := 0
	for _, size := range []int{60 << 10, 4 << 10, 256, 8} {
		blob := make([]byte, size)
		for {
			day--
			err := h.db.Write(context.Background(), proj, File, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO salts (day, salt) VALUES (?, ?)`, day, blob)
				return err
			})
			if err != nil {
				if !projdb.IsFull(err) {
					t.Fatal(err)
				}
				break
			}
		}
	}
	h.clk.set(t0.Add(90 * time.Minute)) // the next hour: t0 is past now
	feed(e, rec(t0.Add(10*time.Minute), "/x", browser, "203.0.113.2", 200))
	for i := range 400 { // the new hour needs far more room than the pages the rewrite frees
		feed(e, rec(t0.Add(70*time.Minute), fmt.Sprintf("/y/%03d/%s", i, strings.Repeat("p", 200)), browser, "203.0.113.3", 200))
	}
	e.Flush(context.Background())
	e.mu.Lock()
	kept := len(e.aggs)
	e.mu.Unlock()
	if kept != 2 || len(h.alerts) != 0 {
		t.Fatalf("after one failed flush: %d hours kept, %d alerts", kept, len(h.alerts))
	}
	e.Flush(context.Background())
	e.mu.Lock()
	_, old := e.aggs[aggKey{proj, svc, t0.Unix()}]
	_, cur := e.aggs[aggKey{proj, svc, t0.Add(time.Hour).Unix()}]
	e.mu.Unlock()
	if old || !cur {
		t.Fatalf("after max failures: old hour kept %v, current kept %v", old, cur)
	}
	if len(h.alerts) != 1 {
		t.Fatalf("alerts %v", h.alerts)
	}
}

// 6. The file is corrupt: quarantined, the pipeline carries on.
func TestCorruptFileQuarantined(t *testing.T) {
	h := newHarness(t, nil)
	var moved []string
	h.db = projdb.New(projdb.Options{Dir: h.dir, Config: h.cfg, OnQuarantine: func(_, _, to string, _ error) { moved = append(moved, to) }})
	t.Cleanup(func() { _ = h.db.Close() })
	p := filepath.Join(h.dir, proj, File+".db")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Repeat("garbage!", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	e := h.engine()
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200))
	e.Flush(context.Background())
	if len(moved) != 1 {
		t.Fatalf("quarantined %d", len(moved))
	}
	if a := storedHour(t, h.db, t0); a == nil || a.requests != 1 {
		t.Fatal("counting did not carry on in a fresh file")
	}
}

func waitRecount(t *testing.T, e *Engine) {
	t.Helper()
	e.wg.Wait()
}

// 7. Recount while live traffic arrives: only past hours are rewritten.
func TestRecountLeavesCurrentHour(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	h.clk.set(t0.Add(2*time.Hour + 30*time.Minute)) // current hour t0+2h
	for i := range 3 {
		h.logs.recs = append(h.logs.recs, rec(t0.Add(time.Duration(i)*time.Hour), "/", browser, "203.0.113.1", 200))
	}
	h.logs.recs = append(h.logs.recs, rec(t0.Add(time.Hour+time.Minute), "/", "GPTBot/1.0", "203.0.113.2", 200))
	// Live: the current hour has 5 counted requests (the store has only one of them yet).
	for range 5 {
		feed(e, rec(t0.Add(2*time.Hour+time.Minute), "/live", browser, "203.0.113.3", 200))
	}
	// An old rollup of t0+1h with other filters counted the bot.
	feed(e, rec(t0.Add(time.Hour), "/", "GPTBot/1.0", "203.0.113.2", 200))
	h.mu.Lock()
	h.confs[svc] = Config{Presets: []PresetRef{}}
	h.mu.Unlock()
	e.Flush(context.Background())
	h.mu.Lock()
	h.confs[svc] = Config{} // defaults: AI crawlers excluded
	h.mu.Unlock()
	e.Flush(context.Background()) // drops the cached matchers
	st, err := e.Recount(context.Background(), proj, env, svc, "usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 2 {
		t.Fatalf("recount covers %d hours, want 2", st.Total)
	}
	waitRecount(t, e)
	if a := storedHour(t, h.db, t0.Add(time.Hour)); a.requests != 1 || a.filtered != 1 {
		t.Fatalf("t0+1h: requests %d filtered %d", a.requests, a.filtered)
	}
	if a := storedHour(t, h.db, t0.Add(2*time.Hour)); a.requests != 5 {
		t.Fatalf("current hour rewritten: requests %d", a.requests)
	}
}

// 8. A recount is interrupted: it resumes at its cursor.
func TestRecountResumes(t *testing.T) {
	h := newHarness(t, nil)
	h.clk.set(t0.Add(3*time.Hour + time.Minute))
	for i := range 3 {
		h.logs.recs = append(h.logs.recs, rec(t0.Add(time.Duration(i)*time.Hour+time.Minute), "/", browser, "203.0.113.1", 200))
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := h.engine()
	e.runCtx = ctx
	h.logs.onQuery = func(r *telemetryv1.SearchLogsRequest) error {
		if r.StartMs == t0.Add(time.Hour).UnixMilli() && r.EndMs != 0 {
			cancel() // the server stops while the first whole hour is read
			return context.Canceled
		}
		return nil
	}
	if _, err := e.Recount(context.Background(), proj, env, svc, ""); err != nil {
		t.Fatal(err)
	}
	waitRecount(t, e)
	var st *RecountState
	_ = h.db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
		var err error
		st, err = recountState(context.Background(), q, svc)
		return err
	})
	if st.State != RecountRunning || !st.Cursor.Equal(t0.Add(time.Hour)) {
		t.Fatalf("after interruption: %s at %s", st.State, st.Cursor)
	}
	h.logs.onQuery = nil
	e2 := h.engine()
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e2.Run(ctx2); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_ = h.db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
			var err error
			st, err = recountState(context.Background(), q, svc)
			return err
		})
		if st.State == RecountDone || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel2()
	<-done
	if st.State != RecountDone {
		t.Fatalf("not resumed: %s", st.State)
	}
	// The oldest line is at t0+1m: the logs may have started inside that hour, so a recount
	// starts at the first whole hour and leaves hour 0 as it was (here: never stored).
	if a := storedHour(t, h.db, t0); a != nil {
		t.Fatalf("hour 0 (partial in the logs) was rewritten: %d requests", a.requests)
	}
	for i := 1; i < 3; i++ {
		if a := storedHour(t, h.db, t0.Add(time.Duration(i)*time.Hour)); a == nil || a.requests != 1 {
			t.Fatalf("hour %d not recounted", i)
		}
	}
}

// 9. A late line for an hour already flushed: merged into that hour.
func TestLateLine(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200), rec(t0, "/", browser, "203.0.113.2", 200))
	h.clk.set(t0.Add(3 * time.Hour))
	e.Flush(context.Background()) // written and forgotten: a past hour
	e.mu.Lock()
	n := len(e.aggs)
	e.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d hours still in memory", n)
	}
	feed(e, rec(t0.Add(59*time.Minute), "/late", browser, "203.0.113.3", 500))
	e.Flush(context.Background())
	a := storedHour(t, h.db, t0)
	if a.requests != 3 || a.s5 != 1 || a.dims[DimPath]["/"] != 2 || a.dims[DimPath]["/late"] != 1 {
		t.Fatalf("late line not merged: %+v", a.dims[DimPath])
	}
}

// 10. A regular expression with nested repetition: RE2 keeps it linear; rules over the cap are refused.
func TestFilterLimits(t *testing.T) {
	c := Config{Exclude: []Rule{{Kind: KindUARegex, Value: "(a+)+$"}}}
	if errs := c.Validate(Limits{MaxRules: 5, MaxRuleBytes: 64}); len(errs) != 0 {
		t.Fatal(errs)
	}
	m := Compile(c, nil)
	evil := strings.Repeat("a", 50_000) + "!"
	start := time.Now()
	if v := m.Match(evil, netip.Addr{}, 0); !v.Count {
		t.Fatal("matched")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("nested repetition took %v", d)
	}
	many := Config{}
	for i := range 6 {
		many.Exclude = append(many.Exclude, Rule{Kind: KindUA, Value: "x" + strconv.Itoa(i)})
	}
	if errs := many.Validate(Limits{MaxRules: 5}); len(errs) != 1 || !strings.Contains(errs[0], "analytics.filters.max_rules") {
		t.Fatalf("errs %v", errs)
	}
	bad := Config{Exclude: []Rule{{Kind: KindUARegex, Value: "(?<x"}, {Kind: KindCIDR, Value: "300.1.1.0/24"}, {Kind: KindUA, Value: strings.Repeat("z", 100)}, {Kind: "nope", Value: "x"}},
		Presets: []PresetRef{{ID: "nope"}}, Count: "some"}
	if errs := bad.Validate(Limits{MaxRules: 50, MaxRuleBytes: 64}); len(errs) != 6 {
		t.Fatalf("want 6 errors, got %d: %v", len(errs), errs)
	}
}

// 11. A preset changes with a release: the service keeps its version and shows "preset updated" with a diff.
func TestPresetVersion(t *testing.T) {
	cur, _ := bots.Get("ai-crawlers")
	old := cur
	old.Version = "2026-06"
	old.UserAgents = []string{"GPTBot", "OldBot"}
	bots.History = []bots.List{old}
	t.Cleanup(func() { bots.History = nil })
	m := Compile(Config{Presets: []PresetRef{{ID: "ai-crawlers", Version: "2026-06"}}}, nil)
	if v := m.Match("ClaudeBot/1.0", netip.Addr{}, 0); !v.Count {
		t.Fatal("the old version must not match what only the new one has")
	}
	if v := m.Match("OldBot/2", netip.Addr{}, 0); v.Count || v.By != "ai-crawlers" {
		t.Fatalf("old entry: %+v", v)
	}
	if len(m.Updates) != 1 || m.Updates[0].From != "2026-06" || m.Updates[0].To != bots.Version ||
		!contains(m.Updates[0].Added, "ClaudeBot") || !contains(m.Updates[0].Removed, "OldBot") {
		t.Fatalf("updates %+v", m.Updates)
	}
	if m := Compile(Config{Presets: []PresetRef{{ID: "ai-crawlers", Version: bots.Version}}}, nil); len(m.Updates) != 0 {
		t.Fatal("current version reported as updated")
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// 12. A malformed or zoned address: the request counts, the visitor hash is skipped.
func TestBadAddress(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	feed(e, rec(t0, "/", browser, "not-an-address", 200), rec(t0, "/", browser, "fe80::1%eth0", 200), rec(t0, "/", browser, "", 200), rec(t0, "/", browser, "203.0.113.5:4433", 200))
	e.Flush(context.Background())
	a := storedHour(t, h.db, t0)
	if a.requests != 4 || a.unhashed != 3 || math.Round(a.vis.estimate()) != 1 {
		t.Fatalf("requests %d unhashed %d visitors %v", a.requests, a.unhashed, a.vis.estimate())
	}
}

// 13. only-allowlisted with an empty list: nothing counts, and the page says why.
func TestEmptyAllowlist(t *testing.T) {
	h := newHarness(t, nil)
	h.confs[svc] = Config{Count: CountOnlyAllowlisted}
	e := h.engine()
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200))
	e.Flush(context.Background())
	if a := storedHour(t, h.db, t0); a.requests != 0 || a.filtered != 1 || a.dims[DimFiltered]["not-allowlisted"] != 1 {
		t.Fatalf("%+v", a)
	}
	if st := e.StatusOf(h.confs[svc], nil); !st.EmptyAllow {
		t.Fatal("status does not say why")
	}
	if r := e.Test(h.confs[svc], nil, browser, ""); r.Counted || r.List != "mode" || r.Why == "" {
		t.Fatalf("%+v", r)
	}
}

// 14. Always count beats exclude.
func TestAllowBeatsExclude(t *testing.T) {
	c := Config{Exclude: []Rule{{Kind: KindCIDR, Value: "203.0.113.0/24"}}, AlwaysCount: []Rule{{Kind: KindUA, Value: "MyMonitor"}}}
	m := Compile(c, []string{"uptime"})
	in := netip.MustParseAddr("203.0.113.9")
	if v := m.Match("MyMonitor/1 UptimeRobot", in, 0); !v.Count || v.By != "rule:ua:MyMonitor" {
		t.Fatalf("%+v", v)
	}
	if v := m.Match(browser, in, 0); v.Count || v.By != "rule:cidr:203.0.113.0/24" {
		t.Fatalf("%+v", v)
	}
	if v := m.Match("UptimeRobot/2.0", netip.MustParseAddr("198.51.100.1"), 0); v.Count || v.By != "uptime" {
		t.Fatalf("%+v", v)
	}
}

// 15. A service is deleted: its rows go; a project is deleted: its file goes.
func TestDeleteRemovesRows(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200))
	other := rec(t0, "/", browser, "203.0.113.1", 200)
	other.Labels["service"] = "svc_other"
	feed(e, other)
	e.Flush(context.Background())
	if err := e.DeleteService(context.Background(), proj, svc); err != nil {
		t.Fatal(err)
	}
	if a := storedHour(t, h.db, t0); a != nil {
		t.Fatal("deleted service's hour still stored")
	}
	var n int
	_ = h.db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM hours WHERE service = 'svc_other'`).Scan(&n)
	})
	if n != 1 {
		t.Fatal("another service's rows went too")
	}
	if err := e.DeleteEnvironment(context.Background(), proj, env); err != nil {
		t.Fatal(err)
	}
	_ = h.db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
		return q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM hours`).Scan(&n)
	})
	if n != 0 {
		t.Fatal("deleted environment's rows stayed")
	}
	if err := e.DeleteProject(context.Background(), proj); err != nil {
		t.Fatal(err)
	}
	if h.db.Exists(proj, File) {
		t.Fatal("project file still there")
	}
}

// 16. No GeoIP file: countries are (unknown) and the status says there is no database; with one, codes.
func TestNoGeoIP(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200))
	if st := e.StatusOf(Config{}, nil); st.CountryDB {
		t.Fatal("country database reported without one")
	}
	p := filepath.Join(h.dir, "c.mmdb")
	if err := geoip.WriteTestDB(p, "DBIP-Country-Lite", map[netip.Prefix]string{netip.MustParsePrefix("198.51.100.0/24"): "NL"}, 0, t0); err != nil {
		t.Fatal(err)
	}
	db, err := geoip.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	h.geo = func() (*geoip.DB, *geoip.DB) { return db, nil }
	feed(e, rec(t0, "/", browser, "198.51.100.4", 200))
	r := rec(t0, "/", browser, "192.0.2.1", 200)
	r.Attributes["country"] = "DE" // the gate's own lookup wins
	feed(e, r)
	e.Flush(context.Background())
	a := storedHour(t, h.db, t0)
	if a.dims[DimCountry]["(unknown)"] != 1 || a.dims[DimCountry]["NL"] != 1 || a.dims[DimCountry]["DE"] != 1 {
		t.Fatalf("%v", a.dims[DimCountry])
	}
	if st := e.StatusOf(Config{}, nil); !st.CountryDB {
		t.Fatal("country database not reported")
	}
}

// 17. Retention: hours older than the setting are pruned in batches.
func TestRetentionPrune(t *testing.T) {
	h := newHarness(t, map[string]any{"analytics.retention": "48h", "analytics.prune.batch": 10})
	e := h.engine()
	h.clk.set(t0.Add(-100 * time.Hour))
	for i := range 30 { // 30 old hours, a few dims each
		feed(e, rec(t0.Add(-time.Duration(80+i)*time.Hour), "/"+strconv.Itoa(i), browser, "203.0.113.1", 200))
	}
	feed(e, rec(t0, "/keep", browser, "203.0.113.1", 200))
	e.Flush(context.Background())
	h.clk.set(t0.Add(time.Minute))
	e.Prune(context.Background())
	var hours, dimsN int
	_ = h.db.Read(context.Background(), proj, File, func(q projdb.Querier) error {
		if err := q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM hours`).Scan(&hours); err != nil {
			return err
		}
		return q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM dims WHERE hour < ?`, t0.Unix()).Scan(&dimsN)
	})
	if hours != 1 || dimsN != 0 {
		t.Fatalf("hours %d, old dims %d", hours, dimsN)
	}
}

// 18. The ingest buffer overflows under a burst: drops are counted and shown, the caller never blocks.
func TestIngestDrops(t *testing.T) {
	h := newHarness(t, map[string]any{"analytics.ingest.buffer": 100})
	e := h.engine()
	done := make(chan struct{})
	go func() {
		for i := range 250 {
			e.Offer(rec(t0.Add(time.Duration(i)*time.Millisecond), "/", browser, "203.0.113.1", 200))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Offer blocked")
	}
	st := e.Stats()
	if st.Dropped != 150 || st.Queued != 100 || st.Seen != 250 {
		t.Fatalf("%+v", st)
	}
	// The oldest went: the newest line is still queued.
	var last Line
	for range 100 {
		last = <-e.in
	}
	if last.Time != t0.Add(249*time.Millisecond) {
		t.Fatalf("newest line lost: %v", last.Time)
	}
}

// 19. Two flushes at once: one writer, in order, nothing lost or doubled.
func TestSingleWriter(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				feed(e, rec(t0.Add(time.Duration(i)*time.Second), "/", browser, "203.0.113."+strconv.Itoa(g+1), 200))
				if i%10 == 0 {
					e.Flush(context.Background())
				}
			}
		}()
	}
	wg.Wait()
	var fw sync.WaitGroup
	for range 3 {
		fw.Add(1)
		go func() { defer fw.Done(); e.Flush(context.Background()) }()
	}
	fw.Wait()
	if a := storedHour(t, h.db, t0); a.requests != 200 {
		t.Fatalf("requests %d, want 200", a.requests)
	}
}

// 20. An upgrade with no analytics config: the default presets apply.
func TestDefaultPresets(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	feed(e, rec(t0, "/", "Mozilla/5.0 (compatible; GPTBot/1.2; +https://openai.com/gptbot)", "203.0.113.1", 200),
		rec(t0, "/", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", "66.249.66.1", 200),
		rec(t0, "/", "kild-uptime", "10.0.0.2", 200),
		rec(t0, "/", "curl/8.5.0", "203.0.113.2", 200),
		rec(t0, "/", browser, "203.0.113.3", 200))
	e.Flush(context.Background())
	a := storedHour(t, h.db, t0)
	if a.requests != 2 || a.filtered != 3 || a.dims[DimFiltered]["ai-crawlers"] != 1 || a.dims[DimFiltered]["search-engines"] != 1 || a.dims[DimFiltered]["kild"] != 1 {
		t.Fatalf("requests %d filtered %d %v", a.requests, a.filtered, a.dims[DimFiltered])
	}
	st := e.StatusOf(Config{}, ParsePresets(SetDefaultPresets.Get(h.cfg, config.Instance)))
	if !st.Defaulted || len(st.Presets) != len(defaultPresets) {
		t.Fatalf("%+v", st)
	}
}

// ---- the parts ----

func TestAhoCorasick(t *testing.T) {
	b := &acBuilder{}
	for _, p := range []string{"he", "she", "hers", "his", "bot"} {
		b.add(p, p)
	}
	a := b.build()
	for in, want := range map[string]string{"ushers": "she", "this": "his", "robot!": "bot", "xyz": "", "": "", "h": "", "ahishers": "his"} {
		if got := a.first(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// Every preset entry matches itself inside a longer user agent, whatever the case.
	m := Compile(Config{}, presetOrder)
	for _, p := range Presets() {
		for _, ua := range p.UserAgents {
			if v := m.Match("Mozilla/5.0 ("+strings.ToUpper(ua)+")", netip.Addr{}, 0); v.Count {
				t.Errorf("%s: %q not matched", p.ID, ua)
			}
		}
	}
}

func TestRanges(t *testing.T) {
	m := Compile(Config{Exclude: []Rule{{Kind: KindIP, Value: "2001:db8::1"}, {Kind: KindCIDR, Value: "198.51.100.0/24"}}}, []string{"private"})
	for addr, want := range map[string]string{"10.1.2.3": "private", "::ffff:192.168.1.1": "private", "fd00::5": "private", "198.51.100.200": "rule:cidr:198.51.100.0/24",
		"2001:db8::1": "rule:ip:2001:db8::1", "2001:db8::2": "", "8.8.8.8": "", "100.100.1.1": "private"} {
		a, _ := parseAddr(addr)
		if got := m.Match(browser, a, 0).By; got != want {
			t.Errorf("%s: %q, want %q", addr, got, want)
		}
	}
	for _, p := range presetOrder {
		if pr, ok := presetAt(p, ""); !ok || len(prefixes(pr.Ranges)) != len(pr.Ranges) {
			t.Errorf("preset %s: bad ranges", p)
		}
	}
}

func TestGuess(t *testing.T) {
	for in, want := range map[string]Rule{"203.0.113.7": {Kind: KindIP, Value: "203.0.113.7"}, "203.0.113.0/24": {Kind: KindCIDR, Value: "203.0.113.0/24"},
		"AS13335": {Kind: KindASN, Value: "13335"}, "/bot\\d+/": {Kind: KindUARegex, Value: "bot\\d+"}, "Googlebot": {Kind: KindUA, Value: "Googlebot"}, "curl/8": {Kind: KindUA, Value: "curl/8"}} {
		if got := Guess(in); got != want {
			t.Errorf("%q: %+v", in, got)
		}
	}
}

func TestSketchAccuracy(t *testing.T) {
	for _, n := range []int{1, 10, 1000, 50_000} {
		var s sketch
		for i := range n {
			s.add(visitorHash([]byte("salt"), svc, netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), "ua"))
		}
		got := s.estimate()
		if math.Abs(got-float64(n)) > math.Max(1, 0.05*float64(n)) {
			t.Errorf("n=%d: estimate %v", n, got)
		}
		d, err := decodeSketch(s.encode())
		if err != nil || d.estimate() != got {
			t.Errorf("n=%d: round trip %v %v", n, err, d.estimate())
		}
		if n < 100 && len(s.encode()) > 1+3*n {
			t.Errorf("n=%d: not sparse (%d bytes)", n, len(s.encode()))
		}
	}
	if _, err := decodeSketch([]byte{9, 1}); err == nil {
		t.Error("garbage decoded")
	}
}

func TestHistQuantile(t *testing.T) {
	var h hist
	for i := 1; i <= 1000; i++ {
		h.add(float64(i))
	}
	if p50 := h.quantile(0.5); p50 < 440 || p50 > 560 {
		t.Errorf("p50 %v", p50)
	}
	if p95 := h.quantile(0.95); p95 < 850 || p95 > 1050 {
		t.Errorf("p95 %v", p95)
	}
	d, err := decodeHist(h.encode())
	if err != nil || d.quantile(0.5) != h.quantile(0.5) {
		t.Errorf("round trip: %v", err)
	}
}

func TestReferrerKey(t *testing.T) {
	for _, c := range []struct {
		ref, host string
		full      bool
		want      string
	}{
		{"", "a.com", false, "(direct)"}, {"https://www.google.com/search?q=x", "a.com", false, "google.com"},
		{"https://a.com/page", "a.com:443", false, "(internal)"}, {"https://news.ycombinator.com/item?id=1", "a.com", true, "news.ycombinator.com/item"},
		{"::not a url", "a.com", false, "(unknown)"},
	} {
		if got := referrerKey(c.ref, c.host, c.full); got != c.want {
			t.Errorf("%q: %q, want %q", c.ref, got, c.want)
		}
	}
}

func TestPageSeriesAndPrevious(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	h.clk.set(t0.Add(5 * time.Hour))
	feed(e, rec(t0.Add(-2*time.Hour), "/", browser, "203.0.113.1", 200)) // the period before
	feed(e, rec(t0, "/", browser, "203.0.113.1", 200), rec(t0.Add(time.Hour), "/", browser, "203.0.113.2", 503), rec(t0.Add(time.Hour), "/", "GPTBot", "203.0.113.2", 200))
	e.Flush(context.Background())
	feed(e, rec(t0.Add(4*time.Hour), "/now", browser, "203.0.113.3", 200)) // in memory only? flushed hour still current
	pg := page(t, e, t0, t0.Add(5*time.Hour))
	if len(pg.Series) != 5 || pg.Series[1].Requests != 1 || pg.Series[1].Filtered != 1 || pg.Series[4].Requests != 1 {
		t.Fatalf("series %+v", pg.Series)
	}
	if pg.Totals.Requests != 3 || pg.Previous.Requests != 1 || pg.Totals.Status5xx != 1 || math.Abs(pg.Totals.ErrorShare-1.0/3) > 1e-9 {
		t.Fatalf("totals %+v prev %+v", pg.Totals, pg.Previous)
	}
	if keyOf(pg.Paths, "/now") != 1 || keyOf(pg.Filtered, "ai-crawlers") != 1 || pg.Filtered[0].Name != "AI crawlers" {
		t.Fatalf("paths %v filtered %v", pg.Paths, pg.Filtered)
	}
	if !pg.Since.Equal(t0.Add(-2 * time.Hour)) {
		t.Fatalf("since %v", pg.Since)
	}
}

func TestPreview(t *testing.T) {
	h := newHarness(t, nil)
	e := h.engine()
	h.clk.set(t0)
	for i := range 10 {
		ua := browser
		if i < 3 {
			ua = "curl/8"
		}
		h.logs.recs = append(h.logs.recs, rec(t0.Add(-time.Duration(i+1)*time.Hour), "/", ua, "203.0.113.1", 200))
	}
	pv, err := e.Preview(context.Background(), svc, Config{}, Config{Presets: []PresetRef{{ID: "libraries"}}}, defaultPresets)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Lines != 10 || !pv.Complete || pv.Current.Filtered != 0 || pv.Proposed.Filtered != 3 || math.Abs(pv.Proposed.Share-0.3) > 1e-9 || pv.Proposed.By[0].Key != "libraries" {
		t.Fatalf("%+v", pv)
	}
	h2 := newHarness(t, map[string]any{"analytics.preview.max_lines": 1000})
	h2.clk.set(t0)
	for i := range 1500 {
		h2.logs.recs = append(h2.logs.recs, rec(t0.Add(-time.Duration(i+1)*time.Second), "/", browser, "203.0.113.1", 200))
	}
	pv, _ = h2.engine().Preview(context.Background(), svc, Config{}, Config{}, nil)
	if pv.Lines != 1000 || pv.Complete {
		t.Fatalf("capped preview: %d lines, complete %v", pv.Lines, pv.Complete)
	}
}

// BenchmarkMatch is a request through every preset and a few rules (the
// brief's bound: under 5 µs).
func BenchmarkMatch(b *testing.B) {
	c := Config{Exclude: []Rule{{Kind: KindCIDR, Value: "203.0.113.0/24"}, {Kind: KindUA, Value: "MyCrawler"}, {Kind: KindUARegex, Value: `bot\d+`}},
		AlwaysCount: []Rule{{Kind: KindUA, Value: "Partner"}}}
	m := Compile(c, presetOrder)
	a := netip.MustParseAddr("198.51.100.7")
	b.ReportAllocs()
	for b.Loop() {
		m.Match(browser, a, 0)
	}
}

// Requests to a deployment preview are not the site's visitors (D310).
func TestPreviewRequestsSkipped(t *testing.T) {
	r := rec(time.Unix(600, 0), "/", browser, "203.0.113.9", 200)
	if _, ok := LineFromRecord(r); !ok {
		t.Fatal("a live request was skipped")
	}
	r.Attributes["preview"] = "true"
	if _, ok := LineFromRecord(r); ok {
		t.Fatal("a preview request was counted")
	}
}
