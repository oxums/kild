// Package analytics is router analytics (P3b, D202, D38): per web service,
// from the access lines the routers already log, with no script in the page.
// Requests, estimated visitors, top paths, referrers, countries, status
// codes, user agents and latency percentiles, with known bots kept out by
// counting filters (an exclude list, an always-count list and presets).
//
// The path of a request:
//
//	router access line → core/telemetry Pipeline.Log → Engine.Offer
//	(a bounded channel that drops the oldest, so analytics never slows the
//	router or logging) → one goroutine: filters, visitor hash, the hour's
//	aggregate in memory → every analytics.flush.interval the hours that
//	changed are written whole to the project's analytics.db (core/projdb).
//
// A visitor is HMAC-SHA256(daily salt, service, address, user agent) fed to
// a HyperLogLog sketch per service and hour. The salt is random per project
// and UTC day and deleted once the day is over (analytics.salt.grace for
// late lines), so nothing links two days and no address is stored; ranges
// over several days add daily estimates, as Plausible does.
//
// Sources: Plausible's data policy (daily salt, hash of salt, site, address
// and user agent); Flajolet, Fusy, Gandouet and Meunier, "HyperLogLog" (2007)
// and Heule, Nunkesser and Hall, "HyperLogLog in Practice" (2013: sparse
// representation, linear counting for small sets); Aho and Corasick (1975)
// with Arcjet's note on early exit for attacker-controlled user agents.
package analytics

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/telemetry"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var inst = config.In(config.ScopeInstance)

var (
	SetEnabled = config.NewBool("analytics.enabled", true,
		config.Desc("Router analytics", "Count every web service's requests into hourly analytics: visitors, pages, referrers, countries, status codes and latency, with no script in the page. Off: nothing is counted and the Analytics tab says so; stored rollups stay."),
		config.In(config.ScopeInstance, config.ScopeProject), config.GroupOf("Analytics"))
	Flag = flags.Adopt(SetEnabled, flags.Beta)

	SetRetention = config.NewDuration("analytics.retention", 396*24*time.Hour,
		config.Desc("Analytics retention", "How long hourly analytics are kept (13 months by default), apart from how long raw HTTP logs are kept."),
		config.UnitOf("ms"), config.Range(86_400_000, 10*366*86_400_000), inst, config.GroupOf("Analytics"))
	SetFlushInterval = config.NewDuration("analytics.flush.interval", time.Minute,
		config.Desc("Analytics flush interval", "How often the hours that changed are written to each project's analytics file. A crash loses at most this much counting."),
		config.UnitOf("ms"), config.Range(1_000, 3_600_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetFlushMaxFailures = config.NewInt("analytics.flush.max_failures", 60,
		config.Desc("Analytics write attempts", "Flushes in a row an hour may fail to be written (a full disk, a full file) before it is dropped from memory with an alert. The hour in progress is never dropped."),
		config.Range(1, 100_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetIngestBuffer = config.NewInt("analytics.ingest.buffer", 10_000,
		config.Desc("Analytics buffer", "Access lines waiting to be counted. Past this the oldest are dropped and counted (the Analytics tab shows how many), so analytics never slows the router."),
		config.Range(100, 10_000_000), inst, config.IsAdvanced(), config.NeedsRestart(), config.GroupOf("Analytics"))
	SetMaxKeys = config.NewInt("analytics.rollup.max_keys", 500,
		config.Desc("Keys per breakdown and hour", "Most paths, referrers, countries, status codes or user agents kept per service and hour; the rest count under (other), so a flood of random paths cannot grow the file."),
		config.Range(10, 100_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetMaxRules = config.NewInt("analytics.filters.max_rules", 200,
		config.Desc("Counting rules per service", "Most exclude and always-count rules one service may have. Use presets, ranges or one regular expression for many entries."),
		config.Range(1, 100_000), config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Analytics"))
	SetMaxRuleBytes = config.NewInt("analytics.filters.max_rule_bytes", 512,
		config.Desc("Counting rule length", "Longest value one counting rule may have."),
		config.UnitOf("bytes"), config.Range(16, 65_536), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetDefaultPresets = config.NewString("analytics.filters.default_presets", strings.Join(defaultPresets, ", "),
		config.Desc("Default counting presets", "Presets a service without its own counting filters excludes, comma-separated: search-engines, ai-crawlers, social, seo-tools, uptime, kild, libraries, headless, feeds, scanners, private."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Analytics"))
	SetStripQuery = config.NewBool("analytics.path.strip_query", true,
		config.Desc("Paths without query strings", "Count /search?q=a and /search?q=b as one path. Off: the query is kept (with credential values redacted), which grows the path list."),
		config.In(config.ScopeInstance, config.ScopeProject), config.GroupOf("Analytics"))
	SetReferrerFull = config.NewBool("analytics.referrer.full", false,
		config.Desc("Full referrer URLs", "Keep the whole referring URL (with its path) instead of only its site."),
		config.In(config.ScopeInstance, config.ScopeProject), config.GroupOf("Analytics"))
	SetFieldMax = config.NewInt("analytics.field.max_bytes", 256,
		config.Desc("Stored value length", "Paths, referrers and user agents are cut to this many bytes before they are counted."),
		config.UnitOf("bytes"), config.Range(32, 4096), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetMatchMax = config.NewInt("analytics.match.max_bytes", 2048,
		config.Desc("User agent bytes matched", "How much of a user agent the counting filters read; a longer one is cut first, so a huge header costs no more than this."),
		config.UnitOf("bytes"), config.Range(64, 65_536), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetSaltGrace = config.NewDuration("analytics.salt.grace", 10*time.Minute,
		config.Desc("Visitor salt grace", "How long after UTC midnight yesterday's visitor salt is kept for late lines before it is deleted. Lines later than this still count, without a visitor."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetPruneEvery = config.NewDuration("analytics.prune.interval", time.Hour,
		config.Desc("Analytics prune interval", "How often hours older than analytics.retention are deleted."),
		config.UnitOf("ms"), config.Range(60_000, 7*86_400_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetPruneBatch = config.NewInt("analytics.prune.batch", 1000,
		config.Desc("Analytics prune batch", "Rows deleted per write when pruning, so pruning never holds a file's writer for long."),
		config.Range(10, 1_000_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
)

// Line is the part of an access line analytics reads.
type Line struct {
	Time                         time.Time
	Project, Env, Service        string
	Method, Host, Path, Referrer string
	UserAgent, Addr, Country     string
	Status                       int
	DurationMs                   float64
	BytesOut                     int64
}

// LineFromRecord reads an http-stream log record (false for any other, and
// for a request to a deployment preview: analytics are the site's real
// visitors, D310).
func LineFromRecord(r *telemetryv1.LogRecord) (Line, bool) {
	if r == nil || r.Labels["stream"] != "http" || r.Labels["service"] == "" || r.Labels["project"] == "" || r.Attributes["preview"] == "true" ||
		telemetry.IsConnection(r) { // a connection, not a visit (D325)
		return Line{}, false
	}
	a := r.Attributes
	st, _ := strconv.Atoi(a["status"])
	d, _ := strconv.ParseFloat(a["duration_ms"], 64)
	b, _ := strconv.ParseInt(a["bytes_out"], 10, 64)
	p := a["path"]
	if q := a["query"]; q != "" {
		p += "?" + q
	}
	return Line{Time: time.UnixMilli(r.TimeMs).UTC(), Project: r.Labels["project"], Env: r.Labels["environment"], Service: r.Labels["service"],
		Method: a["method"], Host: a["host"], Path: p, Referrer: a["referer"], UserAgent: a["user_agent"], Addr: a["remote_addr"], Country: a["country"],
		Status: st, DurationMs: d, BytesOut: b}, true
}

// Logs reads stored access lines (the telemetry store), for Recount and Preview.
type Logs interface {
	SearchLogs(ctx context.Context, r *telemetryv1.SearchLogsRequest) (*telemetryv1.SearchLogsResponse, error)
}

// Options wire an Engine.
type Options struct {
	DB     *projdb.Manager
	Config *config.Resolver
	Log    *slog.Logger
	// Lookup is a service's applied config.analytics and its project's
	// default presets; ok false: the service is unknown (its lines are skipped).
	Lookup func(ctx context.Context, project, env, service string) (c Config, defaults []string, ok bool)
	// Geo is the country and ASN databases (nil when not set up).
	Geo func() (country, asn *geoip.DB)
	// Logs is where Recount and Preview read raw lines; nil: they say there is no log store.
	Logs func() (Logs, bool)
	// Alert tells people something went wrong (dropped hours, a quarantined file).
	Alert func(ctx context.Context, project, title, body string)
	// Flushed is told which services' hours were written (the page refreshes). It must not block.
	Flushed func(project, env, service string)
	now     func() time.Time
}

// Engine counts. Safe for concurrent use.
type Engine struct {
	o     Options
	in    chan Line
	drops atomic.Uint64
	seen  atomic.Uint64

	mu       sync.Mutex
	aggs     map[aggKey]*agg
	version  map[aggKey]uint64 // bumped on every change, so a flush knows what it wrote
	matchers map[string]*cachedMatcher
	salts    map[string]map[int64][]byte // project → UTC day start → salt
	recounts map[string]context.CancelFunc

	recounted Recounted
	runCtx    context.Context // Run's, for recounts started by the API
	wg        sync.WaitGroup  // running recounts

	flushMu   sync.Mutex // one flush at a time, in order
	lastPrune time.Time
	alerted   map[string]time.Time
}

// cachedMatcher is a service's filters and the settings its lines need,
// resolved once per flush interval (no config lookup per request).
type cachedMatcher struct {
	m   *Matcher
	ok  bool // the service is known and counting is on
	cfg Config

	strip, full              bool
	maxKeys, field, matchMax int
}

// New makes an Engine; call Run to start counting.
func New(o Options) *Engine {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.now == nil {
		o.now = time.Now
	}
	return &Engine{o: o, in: make(chan Line, SetIngestBuffer.Get(o.Config, config.Instance)), aggs: map[aggKey]*agg{}, version: map[aggKey]uint64{},
		matchers: map[string]*cachedMatcher{}, salts: map[string]map[int64][]byte{}, recounts: map[string]context.CancelFunc{}, alerted: map[string]time.Time{}}
}

// Offer queues a log record; it never blocks. Past the buffer the oldest
// queued line is dropped and counted.
func (e *Engine) Offer(r *telemetryv1.LogRecord) {
	l, ok := LineFromRecord(r)
	if !ok {
		return
	}
	e.seen.Add(1)
	select {
	case e.in <- l:
		return
	default:
	}
	select {
	case <-e.in:
		e.drops.Add(1)
	default:
	}
	select {
	case e.in <- l:
	default:
		e.drops.Add(1)
	}
}

// Stats are counters since start.
type Stats struct {
	Seen    uint64 `json:"seen" doc:"Access lines offered since the server started."`
	Dropped uint64 `json:"dropped" doc:"Lines dropped because the buffer (analytics.ingest.buffer) was full: not counted."`
	Queued  int    `json:"queued"`
}

func (e *Engine) Stats() Stats {
	return Stats{Seen: e.seen.Load(), Dropped: e.drops.Load(), Queued: len(e.in)}
}

// Run counts until ctx ends, then flushes once more.
func (e *Engine) Run(ctx context.Context) {
	e.mu.Lock()
	e.runCtx = ctx
	e.mu.Unlock()
	e.resumeRecounts(ctx)
	every := SetFlushInterval.Get(e.o.Config, config.Instance)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			e.drain()
			fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			e.Flush(fctx)
			cancel()
			e.wg.Wait()
			return
		case l := <-e.in:
			e.add(ctx, l)
		case <-t.C:
			e.Flush(ctx)
			if d := SetFlushInterval.Get(e.o.Config, config.Instance); d != every {
				every = d
				t.Reset(d)
			}
		}
	}
}

// drain counts what is queued now.
func (e *Engine) drain() {
	for {
		select {
		case l := <-e.in:
			e.add(context.Background(), l)
		default:
			return
		}
	}
}

func hourOf(t time.Time) int64 { return t.UTC().Truncate(time.Hour).Unix() }
func dayOf(t time.Time) int64  { return t.UTC().Truncate(24 * time.Hour).Unix() }

// matcher is a service's compiled filters, resolved once per flush interval.
func (e *Engine) matcher(ctx context.Context, project, env, service string) *cachedMatcher {
	e.mu.Lock()
	cm := e.matchers[service]
	e.mu.Unlock()
	if cm != nil {
		return cm
	}
	cfg, chain := e.o.Config, flags.Chain(project)
	cm = &cachedMatcher{strip: SetStripQuery.Get(cfg, chain), full: SetReferrerFull.Get(cfg, chain),
		maxKeys: SetMaxKeys.Get(cfg, config.Instance), field: SetFieldMax.Get(cfg, config.Instance), matchMax: SetMatchMax.Get(cfg, config.Instance)}
	if e.o.Lookup != nil && SetEnabled.Get(cfg, chain) {
		var defs []string
		cm.cfg, defs, cm.ok = e.o.Lookup(ctx, project, env, service)
		if cm.ok {
			cm.m = Compile(cm.cfg, defs)
			cm.ok = !cm.m.Off
		}
	}
	e.mu.Lock()
	e.matchers[service] = cm
	e.mu.Unlock()
	return cm
}

// ParsePresets reads analytics.filters.default_presets.
func ParsePresets(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseAddr reads a remote address ("ip" or "ip:port"). hashable is false
// for a zoned address (fe80::1%eth0), which still matches ranges.
func parseAddr(s string) (a netip.Addr, hashable bool) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		a = ap.Addr()
	} else if a, err = netip.ParseAddr(s); err != nil {
		return netip.Addr{}, false
	}
	hashable = a.Zone() == ""
	return a.WithZone("").Unmap(), hashable
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && s[len(s)-1]&0xC0 == 0x80 { // don't cut a UTF-8 character in half
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] >= 0xC0 {
		s = s[:len(s)-1]
	}
	return s
}

// referrerKey is "(direct)", "(internal)" for links within the service's own
// host, the referring site, or with analytics.referrer.full its whole URL.
func referrerKey(ref, host string, full bool) string {
	if ref == "" {
		return "(direct)"
	}
	u, err := url.Parse(ref)
	if err != nil || u.Host == "" {
		return "(unknown)"
	}
	h := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	if host != "" {
		hh, _, _ := strings.Cut(strings.ToLower(host), ":")
		if strings.TrimPrefix(hh, "www.") == h {
			return "(internal)"
		}
	}
	if full {
		u.RawQuery, u.Fragment, u.User = "", "", nil
		return strings.TrimSuffix(h+u.EscapedPath(), "/")
	}
	return h
}

// add counts one line live.
func (e *Engine) add(ctx context.Context, l Line) {
	cm := e.matcher(ctx, l.Project, l.Env, l.Service)
	if !cm.ok {
		return
	}
	k := aggKey{l.Project, l.Service, hourOf(l.Time)}
	st := e.salt(ctx, l.Project, l.Time) // before e.mu: it may write the day's salt
	salt := func() []byte { return st }
	geo := e.geo()
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.aggLocked(ctx, k, l.Env)
	e.version[k]++
	a.dirty = true
	count(a, l, cm, geo, salt)
}

type geoDBs struct{ country, asn *geoip.DB }

func (e *Engine) geo() geoDBs {
	if e.o.Geo == nil {
		return geoDBs{}
	}
	c, a := e.o.Geo()
	return geoDBs{c, a}
}

// count adds one line to an hour. salt is asked only for a request that
// counts and has an address to hash (it may write the day's salt once).
func count(a *agg, l Line, cm *cachedMatcher, geo geoDBs, salt func() []byte) {
	addr, hashable := parseAddr(l.Addr)
	var asn uint32
	if cm.m.NeedsASN && addr.IsValid() {
		n, _ := geo.asn.ASN(addr)
		asn = uint32(n)
	}
	ua := truncate(l.UserAgent, cm.matchMax)
	v := cm.m.Match(ua, addr, asn)
	maxKeys, field := cm.maxKeys, cm.field
	if !v.Count {
		a.filtered++
		a.bump(DimFiltered, truncate(v.By, field), 1, maxKeys)
		return
	}
	a.requests++
	switch {
	case l.Status >= 500:
		a.s5++
	case l.Status >= 400:
		a.s4++
	case l.Status >= 300:
		a.s3++
	default:
		a.s2++
	}
	a.bytesOut += l.BytesOut
	a.lat.add(l.DurationMs)
	var s []byte
	if hashable && addr.IsValid() {
		s = salt()
	}
	if s != nil {
		a.vis.add(visitorHash(s, l.Service, addr, l.UserAgent))
	} else {
		a.unhashed++
	}
	p := l.Path
	if cm.strip {
		p, _, _ = strings.Cut(p, "?")
	}
	if p == "" {
		p = "/"
	}
	a.bump(DimPath, truncate(p, field), 1, maxKeys)
	a.bump(DimReferrer, truncate(referrerKey(l.Referrer, l.Host, cm.full), field), 1, maxKeys)
	country := l.Country
	if country == "" && addr.IsValid() {
		country = geo.country.Country(addr)
	}
	if country == "" {
		country = "(unknown)"
	}
	a.bump(DimCountry, country, 1, maxKeys)
	a.bump(DimStatus, strconv.Itoa(l.Status), 1, maxKeys)
	if ua == "" {
		ua = "(none)"
	}
	a.bump(DimUA, truncate(ua, field), 1, maxKeys)
}

// aggLocked is the hour's aggregate, loaded from the file the first time it
// is touched (a restart mid-hour, or a late line for an hour already written),
// so writing it whole never loses what was stored. Holds e.mu.
func (e *Engine) aggLocked(ctx context.Context, k aggKey, env string) *agg {
	if a := e.aggs[k]; a != nil {
		return a
	}
	a := newAgg(env)
	if e.o.DB != nil && e.o.DB.Exists(k.project, File) {
		var stored *agg
		err := e.o.DB.Read(ctx, k.project, File, func(q projdb.Querier) error {
			var err error
			stored, err = readAgg(ctx, q, k)
			return err
		})
		switch {
		case err != nil:
			e.o.Log.Warn("analytics: reading a stored hour failed; counting it from zero, which overwrites it at the next flush", "project", k.project, "service", k.service, "hour", time.Unix(k.hour, 0).UTC(), "err", err)
		case stored != nil:
			stored.env = env
			a = stored
		}
	}
	e.aggs[k] = a
	return a
}

func visitorHash(salt []byte, service string, addr netip.Addr, ua string) uint64 {
	m := hmac.New(sha256.New, salt)
	m.Write([]byte(service))
	m.Write([]byte{0})
	b := addr.As16()
	m.Write(b[:])
	m.Write([]byte{0})
	m.Write([]byte(ua))
	return binary.BigEndian.Uint64(m.Sum(nil))
}

// salt is the project's salt for t's UTC day, made when first needed. Only
// today's, and yesterday's within analytics.salt.grace, exist: a line from
// any other day gets nil (it counts, with no visitor).
func (e *Engine) salt(ctx context.Context, project string, t time.Time) []byte {
	now := e.o.now()
	grace := SetSaltGrace.Get(e.o.Config, config.Instance)
	day := dayOf(t)
	if day != dayOf(now) && day != dayOf(now.Add(-grace)) && day != dayOf(now.Add(grace)) {
		return nil
	}
	e.mu.Lock()
	s := e.salts[project][day]
	e.mu.Unlock()
	if s != nil {
		return s
	}
	if e.o.DB == nil {
		return nil
	}
	// The stored one, so a restart keeps the day's visitors one set; else a new one.
	err := e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT salt FROM salts WHERE day = ?`, day).Scan(&s); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		s = make([]byte, 32)
		if _, err := rand.Read(s); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO salts (day, salt) VALUES (?, ?)`, day, s)
		return err
	})
	if err != nil {
		e.o.Log.Warn("analytics: visitor salt unavailable; requests count without visitors", "project", project, "err", err)
		return nil
	}
	e.mu.Lock()
	if e.salts[project] == nil {
		e.salts[project] = map[int64][]byte{}
	}
	e.salts[project][day] = s
	e.mu.Unlock()
	return s
}

// Flush writes every hour that changed, one transaction per project file,
// then prunes and forgets what is no longer needed. One flush at a time.
func (e *Engine) Flush(ctx context.Context) {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()
	now := e.o.now()
	cur := hourOf(now)
	type pending struct {
		k   aggKey
		a   *agg // a copy taken under the lock
		ver uint64
	}
	byProject := map[string][]pending{}
	e.mu.Lock()
	clear(e.matchers) // config changes apply within one interval
	for k, a := range e.aggs {
		if a.dirty {
			byProject[k.project] = append(byProject[k.project], pending{k, a.clone(), e.version[k]})
		}
	}
	e.mu.Unlock()
	for project, ps := range byProject {
		sort.Slice(ps, func(i, j int) bool { return ps[i].k.hour < ps[j].k.hour })
		err := e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
			for _, p := range ps {
				if err := writeAgg(ctx, tx, p.k, p.a); err != nil {
					return err
				}
			}
			return nil
		})
		e.mu.Lock()
		var dropped []int64
		for _, p := range ps {
			a := e.aggs[p.k]
			if a == nil {
				continue // deleted meanwhile
			}
			if err == nil {
				a.fails = 0
				if e.version[p.k] == p.ver {
					a.dirty = false
				}
				continue
			}
			a.fails++
			if p.k.hour < cur && a.fails >= SetFlushMaxFailures.Get(e.o.Config, config.Instance) {
				delete(e.aggs, p.k)
				delete(e.version, p.k)
				dropped = append(dropped, p.k.hour)
			}
		}
		e.mu.Unlock()
		if err != nil {
			e.o.Log.Warn("analytics: writing hours failed; they stay in memory and are retried", "project", project, "err", err)
			if len(dropped) > 0 {
				e.alert(ctx, project, "Analytics hours were lost",
					fmt.Sprintf("Kild could not write %d hour(s) of analytics (the oldest from %s UTC) after %d tries and dropped them from memory: %v. Fix the cause (free disk space, raise projdb.file.max_bytes, or shorten analytics.retention); counting goes on.",
						len(dropped), time.Unix(dropped[0], 0).UTC().Format("2006-01-02 15:04"), SetFlushMaxFailures.Get(e.o.Config, config.Instance), err))
			}
			continue
		}
		if e.o.Flushed != nil {
			seen := map[string]bool{}
			for _, p := range ps {
				if !seen[p.k.service] {
					seen[p.k.service] = true
					e.o.Flushed(project, p.a.env, p.k.service)
				}
			}
		}
	}
	e.mu.Lock()
	for k, a := range e.aggs { // past hours written: they live in the file now
		if !a.dirty && k.hour < cur {
			delete(e.aggs, k)
			delete(e.version, k)
		}
	}
	e.mu.Unlock()
	e.forgetSalts(ctx, now)
	if now.Sub(e.lastPrune) >= SetPruneEvery.Get(e.o.Config, config.Instance) {
		e.lastPrune = now
		e.Prune(ctx)
	}
}

func (a *agg) clone() *agg {
	c := *a
	c.lat = append(hist(nil), a.lat...)
	c.vis = append(sketch(nil), a.vis...)
	if a.lat == nil {
		c.lat = nil
	}
	if a.vis == nil {
		c.vis = nil
	}
	c.dims = make(map[string]map[string]int64, len(a.dims))
	for d, m := range a.dims {
		cm := make(map[string]int64, len(m))
		for k, n := range m {
			cm[k] = n
		}
		c.dims[d] = cm
	}
	return &c
}

// alert sends at most one alert per project and title per hour.
func (e *Engine) alert(ctx context.Context, project, title, body string) {
	e.mu.Lock()
	k := project + "\x00" + title
	if t, ok := e.alerted[k]; ok && e.o.now().Sub(t) < time.Hour {
		e.mu.Unlock()
		return
	}
	e.alerted[k] = e.o.now()
	e.mu.Unlock()
	e.o.Log.Error("analytics: "+title, "project", project, "detail", body)
	if e.o.Alert != nil {
		e.o.Alert(ctx, project, title, body)
	}
}

// forgetSalts deletes salts of days that are over (past the grace), in
// memory and in the files of the projects that used them (Prune also deletes
// any left in a file, so a failed delete here is retried within the hour).
func (e *Engine) forgetSalts(ctx context.Context, now time.Time) {
	keep := dayOf(now.Add(-SetSaltGrace.Get(e.o.Config, config.Instance)))
	e.mu.Lock()
	var projects []string
	for p, days := range e.salts {
		old := false
		for d := range days {
			if d < keep {
				delete(days, d)
				old = true
			}
		}
		if old {
			projects = append(projects, p)
		}
	}
	e.mu.Unlock()
	for _, p := range projects {
		if err := deleteSalts(ctx, e.o.DB, p, keep); err != nil {
			e.o.Log.Warn("analytics: deleting an old visitor salt failed; retried at the next prune", "project", p, "err", err)
		}
	}
}

func deleteSalts(ctx context.Context, db *projdb.Manager, project string, before int64) error {
	return db.Write(ctx, project, File, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM salts WHERE day < ?`, before)
		return err
	})
}

// Prune deletes hours older than analytics.retention from every project's
// file, a batch per write so live flushes are never held up long.
func (e *Engine) Prune(ctx context.Context) {
	if e.o.DB == nil {
		return
	}
	cutoff := hourOf(e.o.now().Add(-SetRetention.Get(e.o.Config, config.Instance)))
	batch := SetPruneBatch.Get(e.o.Config, config.Instance)
	keep := dayOf(e.o.now().Add(-SetSaltGrace.Get(e.o.Config, config.Instance)))
	for _, p := range e.o.DB.Projects(File) {
		if err := deleteSalts(ctx, e.o.DB, p, keep); err != nil {
			e.o.Log.Warn("analytics: deleting old visitor salts failed; retried later", "project", p, "err", err)
		}
		for _, table := range []string{"dims", "hours"} {
			for ctx.Err() == nil {
				var n int64
				err := e.o.DB.Write(ctx, p, File, func(tx *sql.Tx) error {
					var q string
					if table == "dims" {
						q = `DELETE FROM dims WHERE (service, hour, dim, key) IN (SELECT service, hour, dim, key FROM dims WHERE hour < ? LIMIT ?)`
					} else {
						q = `DELETE FROM hours WHERE (service, hour) IN (SELECT service, hour FROM hours WHERE hour < ? LIMIT ?)`
					}
					res, err := tx.ExecContext(ctx, q, cutoff, batch)
					if err == nil {
						n, err = res.RowsAffected()
					}
					return err
				})
				if err != nil {
					e.o.Log.Warn("analytics: pruning old hours failed; retried later", "project", p, "err", err)
					break
				}
				if n < int64(batch) {
					break
				}
			}
		}
	}
}

// DeleteService removes a deleted service's rows and anything in memory.
func (e *Engine) DeleteService(ctx context.Context, project, service string) error {
	e.forget(func(k aggKey) bool { return k.project == project && k.service == service })
	e.cancelRecount(service)
	if e.o.DB == nil || !e.o.DB.Exists(project, File) {
		return nil
	}
	return e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		for _, q := range []string{`DELETE FROM dims WHERE service = ?`, `DELETE FROM hours WHERE service = ?`, `DELETE FROM recounts WHERE service = ?`} {
			if _, err := tx.ExecContext(ctx, q, service); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteEnvironment removes the rows of every service a deleted environment had.
func (e *Engine) DeleteEnvironment(ctx context.Context, project, env string) error {
	e.forget(func(k aggKey) bool { a := e.aggs[k]; return k.project == project && a != nil && a.env == env })
	if e.o.DB == nil || !e.o.DB.Exists(project, File) {
		return nil
	}
	return e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		for _, q := range []string{`DELETE FROM dims WHERE service IN (SELECT DISTINCT service FROM hours WHERE env = ?)`,
			`DELETE FROM recounts WHERE env = ?`, `DELETE FROM hours WHERE env = ?`} {
			if _, err := tx.ExecContext(ctx, q, env); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteProject removes a deleted project's file.
func (e *Engine) DeleteProject(ctx context.Context, project string) error {
	e.forget(func(k aggKey) bool { return k.project == project })
	e.mu.Lock()
	delete(e.salts, project)
	e.mu.Unlock()
	if e.o.DB == nil {
		return nil
	}
	return e.o.DB.Delete(ctx, project, File)
}

func (e *Engine) forget(match func(aggKey) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range e.aggs {
		if match(k) {
			delete(e.aggs, k)
			delete(e.version, k)
		}
	}
}
