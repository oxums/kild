package analytics

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Totals are a period's figures.
type Totals struct {
	Requests   int64   `json:"requests"`
	Visitors   int64   `json:"visitors" doc:"Estimated: the sum of daily distinct visitors (a visitor on two days counts twice)."`
	Filtered   int64   `json:"filtered" doc:"Requests the counting filters kept out."`
	P50Ms      float64 `json:"p50Ms"`
	P95Ms      float64 `json:"p95Ms"`
	ErrorShare float64 `json:"errorShare" doc:"Share of counted requests answered 5xx, 0 to 1."`
	Status4xx  int64   `json:"status4xx"`
	Status5xx  int64   `json:"status5xx"`
	BytesOut   int64   `json:"bytesOut"`
}

// Point is one step of the chart.
type Point struct {
	T        time.Time `json:"t"`
	Requests int64     `json:"requests"`
	Visitors int64     `json:"visitors"`
	Filtered int64     `json:"filtered"`
}

// Count is one row of a breakdown.
type Count struct {
	Key  string `json:"key"`
	N    int64  `json:"n"`
	Name string `json:"name,omitempty" doc:"Filtered breakdown: what the key is, in words."`
}

// Page is every panel of the Analytics tab.
type Page struct {
	From       time.Time     `json:"from"`
	To         time.Time     `json:"to"`
	Step       string        `json:"step" enum:"hour,day"`
	Totals     Totals        `json:"totals"`
	Previous   Totals        `json:"previous" doc:"The same length of time just before, for the tiles' changes."`
	Series     []Point       `json:"series"`
	Paths      []Count       `json:"paths"`
	Referrers  []Count       `json:"referrers"`
	Countries  []Count       `json:"countries"`
	Statuses   []Count       `json:"statuses"`
	UserAgents []Count       `json:"userAgents"`
	Filtered   []Count       `json:"filtered" doc:"Kept-out requests by preset or rule."`
	Since      time.Time     `json:"since,omitzero" doc:"The oldest hour stored for this service."`
	Recount    *RecountState `json:"recount,omitempty"`
}

// PageQuery picks the period.
type PageQuery struct {
	From, To time.Time // hour-aligned; To exclusive
	Step     string    // hour or day
	TZOffset int       // minutes east of UTC: day steps start at local midnight
	Top      int       // rows per breakdown
}

// FilterName says what a filter label is.
func FilterName(label string) string {
	switch {
	case label == "not-allowlisted":
		return "Not on the always-count list"
	case strings.HasPrefix(label, "rule:"):
		kind, v, _ := strings.Cut(strings.TrimPrefix(label, "rule:"), ":")
		return map[string]string{KindUA: "User agent contains ", KindUAExact: "User agent is ", KindUARegex: "User agent matches ",
			KindIP: "Address ", KindCIDR: "Range ", KindASN: "Network AS"}[kind] + v
	case label == Other:
		return "Other rules"
	}
	if p, ok := presetAt(label, ""); ok {
		return p.Name
	}
	return label
}

// memHours are the in-memory hours of a service in [from, to) (copies).
func (e *Engine) memHours(project, service string, from, to int64) map[int64]*agg {
	out := map[int64]*agg{}
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, a := range e.aggs {
		if k.project == project && k.service == service && k.hour >= from && k.hour < to {
			out[k.hour] = a.clone()
		}
	}
	return out
}

// Page reads a period in four queries: the hours (this period and the one
// before), the top keys of every breakdown, the oldest hour and the last
// recount. Hours still in memory replace their stored copies.
func (e *Engine) Page(ctx context.Context, project, service string, pq PageQuery) (*Page, error) {
	from, to := pq.From.Unix(), pq.To.Unix()
	prev := from - (to - from)
	top := max(1, pq.Top)
	mem := e.memHours(project, service, prev, to)
	hours := map[int64]*agg{}
	dimTotals := map[string]map[string]int64{}
	pg := &Page{From: pq.From.UTC(), To: pq.To.UTC(), Step: pq.Step}
	if e.o.DB != nil && e.o.DB.Exists(project, File) {
		err := e.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
			rows, err := q.QueryContext(ctx, `SELECT hour, requests, filtered, s2, s3, s4, s5, bytes_out, unhashed, lat, vis FROM hours WHERE service = ? AND hour >= ? AND hour < ?`, service, prev, to)
			if err != nil {
				return err
			}
			for rows.Next() {
				a := newAgg("")
				var h int64
				var lat, vis []byte
				if err := rows.Scan(&h, &a.requests, &a.filtered, &a.s2, &a.s3, &a.s4, &a.s5, &a.bytesOut, &a.unhashed, &lat, &vis); err != nil {
					_ = rows.Close()
					return err
				}
				if a.lat, err = decodeHist(lat); err == nil {
					a.vis, err = decodeSketch(vis)
				}
				if err != nil {
					_ = rows.Close()
					return err
				}
				hours[h] = a
			}
			if err := rows.Err(); err != nil {
				return err
			}
			_ = rows.Close()
			// Hours in memory are left out here and added from memory below.
			skip := make([]int64, 0, len(mem))
			for h := range mem {
				skip = append(skip, h)
			}
			args := append([]any{service, from, to}, int64Args(skip)...)
			not := ""
			if len(skip) > 0 {
				not = " AND hour NOT IN (" + placeholders(len(skip)) + ")"
			}
			args = append(args, top*2)
			rows, err = q.QueryContext(ctx, `SELECT dim, key, t FROM (
				SELECT dim, key, SUM(n) AS t, ROW_NUMBER() OVER (PARTITION BY dim ORDER BY SUM(n) DESC, key) AS rn
				FROM dims WHERE service = ? AND hour >= ? AND hour < ?`+not+` GROUP BY dim, key) WHERE rn <= ?`, args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }() // read errors surface through rows.Err
			for rows.Next() {
				var d, k string
				var n int64
				if err := rows.Scan(&d, &k, &n); err != nil {
					return err
				}
				if dimTotals[d] == nil {
					dimTotals[d] = map[string]int64{}
				}
				dimTotals[d][k] += n
			}
			if err := rows.Err(); err != nil {
				return err
			}
			var since *int64
			if err := q.QueryRowContext(ctx, `SELECT MIN(hour) FROM hours WHERE service = ?`, service).Scan(&since); err != nil {
				return err
			}
			if since != nil {
				pg.Since = time.Unix(*since, 0).UTC()
			}
			pg.Recount, err = recountState(ctx, q, service)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	for h, a := range mem {
		hours[h] = a
		if h < from {
			continue
		}
		for d, m := range a.dims {
			if dimTotals[d] == nil {
				dimTotals[d] = map[string]int64{}
			}
			for k, n := range m {
				dimTotals[d][k] += n
			}
		}
	}
	if pg.Since.IsZero() || len(mem) > 0 {
		for h := range mem {
			if t := time.Unix(h, 0).UTC(); pg.Since.IsZero() || t.Before(pg.Since) {
				pg.Since = t
			}
		}
	}
	pg.Totals = totals(hours, from, to)
	pg.Previous = totals(hours, prev, from)
	pg.Series = series(hours, from, to, pq.Step, pq.TZOffset)
	topOf := func(d string) []Count {
		m := dimTotals[d]
		out := make([]Count, 0, len(m))
		for k, n := range m {
			out = append(out, Count{Key: k, N: n})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].N > out[j].N || out[i].N == out[j].N && out[i].Key < out[j].Key })
		if len(out) > top {
			out = out[:top]
		}
		return out
	}
	pg.Paths, pg.Referrers, pg.Countries, pg.Statuses, pg.UserAgents = topOf(DimPath), topOf(DimReferrer), topOf(DimCountry), topOf(DimStatus), topOf(DimUA)
	pg.Filtered = topOf(DimFiltered)
	for i := range pg.Filtered {
		pg.Filtered[i].Name = FilterName(pg.Filtered[i].Key)
	}
	return pg, nil
}

// totals sums the hours in [from, to). Visitors add up daily estimates.
func totals(hours map[int64]*agg, from, to int64) Totals {
	var t Totals
	var lat hist
	days := map[int64]*sketch{}
	for h, a := range hours {
		if h < from || h >= to {
			continue
		}
		t.Requests += a.requests
		t.Filtered += a.filtered
		t.Status4xx += a.s4
		t.Status5xx += a.s5
		t.BytesOut += a.bytesOut
		lat.merge(a.lat)
		d := dayOf(time.Unix(h, 0))
		if days[d] == nil {
			days[d] = new(sketch)
		}
		days[d].merge(a.vis)
	}
	var v float64
	for _, s := range days {
		v += s.estimate()
	}
	t.Visitors = int64(math.Round(v))
	if lat != nil {
		t.P50Ms, t.P95Ms = round1(lat.quantile(0.5)), round1(lat.quantile(0.95))
	}
	if t.Requests > 0 {
		t.ErrorShare = float64(t.Status5xx) / float64(t.Requests)
	}
	return t
}

func round1(x float64) float64 { return math.Round(x*10) / 10 }

// series is one point per step in [from, to), zero-filled. A day step
// starts at local midnight (tz minutes east); its visitors add the daily
// estimates of the UTC days it touches.
func series(hours map[int64]*agg, from, to int64, step string, tz int) []Point {
	off := int64(tz) * 60
	bucket := func(h int64) int64 {
		if step == "day" {
			return (h+off)/86400*86400 - off
		}
		return h
	}
	size := int64(3600)
	if step == "day" {
		size = 86400
	}
	type key struct{ b, day int64 }
	sk := map[key]*sketch{}
	pts := map[int64]*Point{}
	for h, a := range hours {
		if h < from || h >= to {
			continue
		}
		b := bucket(h)
		p := pts[b]
		if p == nil {
			p = &Point{T: time.Unix(b, 0).UTC()}
			pts[b] = p
		}
		p.Requests += a.requests
		p.Filtered += a.filtered
		k := key{b, dayOf(time.Unix(h, 0))}
		if sk[k] == nil {
			sk[k] = new(sketch)
		}
		sk[k].merge(a.vis)
	}
	vis := map[int64]float64{}
	for k, s := range sk {
		vis[k.b] += s.estimate()
	}
	var out []Point
	for b := bucket(from); b < to; b += size {
		p := Point{T: time.Unix(b, 0).UTC()}
		if x := pts[b]; x != nil {
			p = *x
		}
		p.Visitors = int64(math.Round(vis[b]))
		out = append(out, p)
	}
	return out
}

// TestResult is what the filters say about one user agent and address.
type TestResult struct {
	Counted bool   `json:"counted"`
	By      string `json:"by,omitempty" doc:"The preset id or rule that decided; empty: nothing matched, so it counts."`
	ByName  string `json:"byName,omitempty"`
	List    string `json:"list,omitempty" enum:"exclude,alwaysCount,mode," doc:"Where the deciding entry is."`
	Why     string `json:"why"`
	Address string `json:"address,omitempty" doc:"The address as read; empty when none or unreadable."`
	ASN     uint32 `json:"asn,omitempty"`
	Country string `json:"country,omitempty"`
}

// Test runs a config's filters on one request, the way ingest would.
func (e *Engine) Test(c Config, defaults []string, ua, address string) TestResult {
	m := Compile(c, defaults)
	addr, _ := parseAddr(strings.TrimSpace(address))
	var r TestResult
	geo := e.geo()
	if addr.IsValid() {
		r.Address = addr.String()
		n, _ := geo.asn.ASN(addr)
		r.ASN = uint32(n)
		r.Country = geo.country.Country(addr)
	}
	ua = truncate(ua, SetMatchMax.Get(e.o.Config, config.Instance))
	v := m.Match(ua, addr, r.ASN)
	r.Counted, r.By = v.Count, v.By
	if v.By != "" {
		r.ByName = FilterName(v.By)
	}
	switch {
	case m.Off:
		r.Counted, r.Why = false, "Counting is off for this service."
	case v.By == "not-allowlisted":
		r.List, r.Why = "mode", "The service counts only what the always-count list matches, and nothing on it matches."
	case v.Count && v.By != "":
		r.List, r.Why = "alwaysCount", r.ByName+" is on the always-count list, which beats every exclude rule and preset."
	case !v.Count:
		r.List, r.Why = "exclude", r.ByName+" keeps it out."
	default:
		r.Why = "Nothing matches, so it counts."
	}
	return r
}

// Share is how much of the preview window a config keeps out.
type Share struct {
	Filtered int64   `json:"filtered"`
	Share    float64 `json:"share" doc:"0 to 1."`
	By       []Count `json:"by"`
}

// Preview is "would have filtered 12% of the last 7 days".
type Preview struct {
	Lines    int64     `json:"lines" doc:"Access lines read."`
	Complete bool      `json:"complete" doc:"Every line of the window was read (else analytics.preview.max_lines stopped it, newest first)."`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Current  Share     `json:"current" doc:"What the applied filters keep out."`
	Proposed Share     `json:"proposed" doc:"What the given filters would keep out."`
}

// Preview reads the newest raw lines of the window and runs both configs on them.
func (e *Engine) Preview(ctx context.Context, service string, current, proposed Config, defaults []string) (*Preview, error) {
	logs, ok := e.logs()
	if !ok {
		return nil, ErrNoLogs
	}
	now := e.o.now()
	from := now.Add(-SetPreviewWindow.Get(e.o.Config, config.Instance))
	maxLines := int64(SetPreviewMaxLines.Get(e.o.Config, config.Instance))
	page := uint32(SetRecountPage.Get(e.o.Config, config.Instance))
	mc, mp := Compile(current, defaults), Compile(proposed, defaults)
	matchMax := SetMatchMax.Get(e.o.Config, config.Instance)
	geo := e.geo()
	pv := &Preview{From: from.UTC(), To: now.UTC(), Complete: true}
	byC, byP := map[string]int64{}, map[string]int64{}
	cursor := ""
	for {
		res, err := logs.SearchLogs(ctx, &telemetryv1.SearchLogsRequest{Query: logQuery(service), StartMs: from.UnixMilli(), EndMs: now.UnixMilli(), Limit: page, Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("reading the HTTP logs failed: %w; check the telemetry store in Settings › Components", err)
		}
		for _, r := range res.Records {
			l, ok := LineFromRecord(r)
			if !ok {
				continue
			}
			if pv.Lines >= maxLines {
				pv.Complete = false
				break
			}
			pv.Lines++
			addr, _ := parseAddr(l.Addr)
			var asn uint32
			if (mc.NeedsASN || mp.NeedsASN) && addr.IsValid() {
				n, _ := geo.asn.ASN(addr)
				asn = uint32(n)
			}
			ua := truncate(l.UserAgent, matchMax)
			if v := mc.Match(ua, addr, asn); !v.Count {
				pv.Current.Filtered++
				byC[v.By]++
			}
			if v := mp.Match(ua, addr, asn); !v.Count {
				pv.Proposed.Filtered++
				byP[v.By]++
			}
		}
		if cursor = res.NextCursor; cursor == "" || !pv.Complete {
			break
		}
	}
	fill := func(s *Share, by map[string]int64) {
		if pv.Lines > 0 {
			s.Share = float64(s.Filtered) / float64(pv.Lines)
		}
		s.By = []Count{}
		for k, n := range by {
			s.By = append(s.By, Count{Key: k, N: n, Name: FilterName(k)})
		}
		sort.Slice(s.By, func(i, j int) bool {
			return s.By[i].N > s.By[j].N || s.By[i].N == s.By[j].N && s.By[i].Key < s.By[j].Key
		})
	}
	fill(&pv.Current, byC)
	fill(&pv.Proposed, byP)
	if current.Off {
		pv.Current = Share{By: []Count{}}
	}
	return pv, nil
}

// Status is what the page shows about the setup around the numbers.
type Status struct {
	Stats       Stats          `json:"stats"`
	CountryDB   bool           `json:"countryDb" doc:"A GeoIP country database is in use."`
	ASNDB       bool           `json:"asnDb" doc:"A GeoIP ASN database is in use (ASN rules match only then)."`
	Updates     []PresetUpdate `json:"presetUpdates" doc:"Presets this service holds at an older version: what moving to today's adds and removes."`
	EmptyAllow  bool           `json:"emptyAllowlist" doc:"count is only-allowlisted and always count is empty: nothing counts."`
	UnusedASN   bool           `json:"unusedAsnRules" doc:"ASN rules are set but no ASN database is: they match nothing."`
	Defaulted   bool           `json:"defaulted" doc:"The service has no presets of its own: analytics.filters.default_presets apply."`
	Presets     []PresetRef    `json:"presets" doc:"The presets in effect."`
	FlushEveryS int            `json:"flushEverySeconds"`
}

// StatusOf describes a config's setup.
func (e *Engine) StatusOf(c Config, defaults []string) Status {
	m := Compile(c, defaults)
	geo := e.geo()
	st := Status{Stats: e.Stats(), CountryDB: geo.country != nil, ASNDB: geo.asn != nil, Updates: m.Updates,
		EmptyAllow: c.Count == CountOnlyAllowlisted && len(c.AlwaysCount) == 0, UnusedASN: m.NeedsASN && geo.asn == nil,
		Defaulted: c.Presets == nil, FlushEveryS: int(SetFlushInterval.Get(e.o.Config, config.Instance).Seconds())}
	if st.Updates == nil {
		st.Updates = []PresetUpdate{}
	}
	st.Presets = c.Presets
	if c.Presets == nil {
		st.Presets = []PresetRef{}
		for _, id := range defaults {
			st.Presets = append(st.Presets, PresetRef{ID: id})
		}
	}
	return st
}
