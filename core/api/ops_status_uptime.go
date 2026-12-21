package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/statuspage"
	"github.com/lu2000luk/kild/core/store"
)

// Uptime history of the public status page (D188). The server samples the
// page it already builds every statuspage.history.sample_interval and adds
// the time since the last sample to today's bucket of each item's state.
// A gap over two intervals (the server was stopped or stalled) adds nothing:
// the server cannot see itself being down, so it never claims it was up.
// Buckets are written every flush interval, at midnight and on shutdown, as
// one status.day record per day and process; readers merge them, so servers
// sharing a database never overwrite each other. Reading history is one
// paged query at start; past days then stay in memory.

var (
	setStatusZone = config.NewString("statuspage.page.timezone", "UTC", config.GroupOf("statuspage.page"),
		config.CheckedBy(func(v string) error {
			if _, err := time.LoadLocation(v); err != nil {
				return fmt.Errorf("%q is not a time zone Kild knows: use an IANA name such as UTC, Europe/Rome or America/New_York", v)
			}
			return nil
		}),
		config.Desc("Time zone", "Where a day starts for the uptime bars, and the times shown to visitors without JavaScript (others see their own zone). An IANA name such as UTC or Europe/Rome."))
	setStatusUptime = config.NewEnum("statuspage.page.uptime", "bars_percent", []string{"bars_percent", "bars", "off"}, config.GroupOf("statuspage.page"),
		config.Desc("Uptime", "What each row shows: day bars and the uptime percent, bars only, or neither (the status word only)."))
	setStatusUptimeDays = config.NewInt("statuspage.page.uptime_days", 90, config.UnitOf("days"), config.Range(7, 90), config.GroupOf("statuspage.page"),
		config.Desc("Uptime days", "Days of bars per row. Narrow screens show the last 60 or 30. Over 90 a bar gets too thin to point at."))
	setStatusSample = config.NewDuration("statuspage.history.sample_interval", time.Minute, config.UnitOf("ms"), config.Range(15_000, 600_000), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Uptime sample interval", "How often the server records each item's state. Shorter catches briefer blips; a gap over two intervals counts as no data."))
	setStatusFlush = config.NewDuration("statuspage.history.flush_interval", 5*time.Minute, config.UnitOf("ms"), config.Range(60_000, 3_600_000), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Uptime write interval", "How often the counts are saved. A crash loses at most this much, shown as no data."))
	setStatusRetention = config.NewInt("statuspage.history.retention_days", 400, config.UnitOf("days"), config.Range(30, 3650), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Uptime history kept", "Day records older than this are deleted once a day."))
	setStatusWeight = config.NewFloat("statuspage.uptime.partial_weight", 0.3, config.Range(0, 1), config.StepOf(0.05), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Partial outage weight", "How much a minute of partial outage counts as downtime. 0.3 is Atlassian Statuspage's rule, 1 is incident.io's."))
	setStatusPartialMin = config.NewInt("statuspage.uptime.partial_minutes", 20, config.UnitOf("min"), config.Range(1, 1440), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Orange day", "Weighted minutes of downtime that colour a day orange."))
	setStatusMajorMin = config.NewInt("statuspage.uptime.major_minutes", 60, config.UnitOf("min"), config.Range(1, 1440), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Red day", "Weighted minutes of downtime that colour a day red."))
	setStatusNoise = config.NewInt("statuspage.uptime.noise_seconds", 120, config.UnitOf("s"), config.Range(0, 3600), config.IsAdvanced(), config.GroupOf("statuspage.page"),
		config.Desc("Ignore blips under", "Disruption shorter than this leaves the day green, so one sample caught mid-deploy does not stain it."))
)

type uptimeState struct {
	mu      sync.Mutex
	proc    string // this process's suffix in day record ids
	zone    string // the zone the buckets below were cut in
	loaded  bool
	today   string                                  // the date being counted
	counts  map[string]statuspage.Counts            // today's counts, continued from the merged record
	past    map[string]map[string]statuspage.Counts // date: merged counts, immutable
	last    time.Time                               // the previous sample
	dirty   bool
	pruneAt string // the date retention last ran
}

func (s *Server) statusZone() *time.Location {
	loc, err := time.LoadLocation(setStatusZone.Get(s.cfg, config.Instance))
	if err != nil {
		return time.UTC
	}
	return loc
}

func (s *Server) statusThresholds() statuspage.Thresholds {
	return statuspage.Thresholds{Weight: setStatusWeight.Get(s.cfg, config.Instance), PartialMin: setStatusPartialMin.Get(s.cfg, config.Instance),
		MajorMin: setStatusMajorMin.Get(s.cfg, config.Instance), NoiseSec: setStatusNoise.Get(s.cfg, config.Instance)}
}

// startStatusPage runs the uptime recorder while the page is on.
func (s *Server) startStatusPage(ctx context.Context) {
	s.startStatusExtras(ctx)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if setStatusEnabled.Get(s.cfg, config.Instance) {
			if err := s.loadUptime(ctx); err != nil { // bars show history before the first sample
				s.log.Warn("status page: reading uptime history (retried at the next sample)", "err", err)
			}
		}
		var flushed time.Time
		for {
			select {
			case <-ctx.Done():
				fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := s.flushUptime(fctx); err != nil {
					s.log.Warn("status page: saving uptime on shutdown", "err", err)
				}
				cancel()
				return
			case <-time.After(setStatusSample.Get(s.cfg, config.Instance)):
			}
			if !setStatusEnabled.Get(s.cfg, config.Instance) {
				s.statusCache().up.mu.Lock()
				s.statusCache().up.last = time.Time{} // off is not observed time
				s.statusCache().up.mu.Unlock()
				continue
			}
			if err := s.sampleStatus(ctx); err != nil {
				s.log.Warn("status page: uptime sample", "err", err)
				continue
			}
			if time.Since(flushed) >= setStatusFlush.Get(s.cfg, config.Instance) {
				if err := s.flushUptime(ctx); err != nil {
					s.log.Warn("status page: saving uptime (retried next interval)", "err", err)
				} else {
					flushed = time.Now()
				}
			}
		}
	}()
}

// sampleStatus rebuilds the page (and the public cache) and counts the time since the last sample.
func (s *Server) sampleStatus(ctx context.Context) error {
	if err := s.loadUptime(ctx); err != nil {
		return err
	}
	p, err := s.buildStatusPage(ctx)
	if err != nil {
		return err
	}
	c := s.statusCache()
	c.mu.Lock()
	c.page, c.at = p, time.Now()
	c.mu.Unlock()

	now := time.Now()
	date := now.In(s.statusZone()).Format(time.DateOnly)
	old, rolled, proc := c.up.count(p.Items, now, date, 2*setStatusSample.Get(s.cfg, config.Instance))
	if old != nil { // yesterday's last counts, before they are only in memory
		if err := s.putDay(ctx, proc, old); err != nil {
			return err
		}
	}
	if rolled {
		return s.pruneUptime(ctx, date)
	}
	return nil
}

// count adds the time since the last sample to each item's state in today's
// bucket (nothing after a gap over maxGap) and rolls over at midnight; old is
// the finished day to save.
func (u *uptimeState) count(items []statuspage.Item, now time.Time, date string, maxGap time.Duration) (old *statuspage.DayDoc, rolled bool, proc string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if date != u.today {
		rolled = true
		if u.dirty {
			old = &statuspage.DayDoc{Date: u.today, TZ: u.zone, Items: u.counts}
		}
		if u.today != "" {
			if u.past == nil {
				u.past = map[string]map[string]statuspage.Counts{}
			}
			u.past[u.today] = u.counts
		}
		u.today, u.counts, u.dirty = date, map[string]statuspage.Counts{}, false
	}
	if gap := now.Sub(u.last); !u.last.IsZero() && gap > 0 && gap <= maxGap {
		sec := int64(gap.Round(time.Second) / time.Second)
		for _, it := range items {
			cnt := u.counts[it.Key]
			cnt[statuspage.Index(it.Health)] += sec
			u.counts[it.Key] = cnt
		}
		u.dirty = true
	}
	u.last = now
	return old, rolled, u.proc
}

// loadUptime reads the window's day records once (again when the zone changes).
func (s *Server) loadUptime(ctx context.Context) error {
	u := &s.statusCache().up
	zone := s.statusZone().String()
	u.mu.Lock()
	ok := u.loaded && u.zone == zone
	u.mu.Unlock()
	if ok {
		return nil
	}
	today := time.Now().In(s.statusZone())
	from := today.AddDate(0, 0, -90).Format(time.DateOnly) // the widest window
	byDate := map[string][]map[string]statuspage.Counts{}
	page := store.Page{Limit: 500}
	for done := false; !done; {
		list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: statuspage.DayKind, Newest: true}, page)
		if err != nil {
			return fmt.Errorf("reading uptime history: %w", err)
		}
		for _, r := range list.Items {
			date, _, _ := strings.Cut(r.ID, ".")
			if date < from {
				done = true
				break
			}
			var d statuspage.DayDoc
			if json.Unmarshal(r.Data, &d) == nil {
				byDate[date] = append(byDate[date], d.Items)
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	past := map[string]map[string]statuspage.Counts{}
	for date, docs := range byDate {
		past[date] = statuspage.Merge(docs...)
	}
	date := today.Format(time.DateOnly)
	counts := past[date]
	delete(past, date)
	if counts == nil {
		counts = map[string]statuspage.Counts{}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.proc == "" {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		u.proc = hex.EncodeToString(b)
	}
	u.zone, u.loaded, u.past, u.today, u.counts, u.dirty, u.last = zone, true, past, date, counts, false, time.Time{}
	return nil
}

func (s *Server) flushUptime(ctx context.Context) error {
	u := &s.statusCache().up
	u.mu.Lock()
	if !u.dirty {
		u.mu.Unlock()
		return nil
	}
	doc := &statuspage.DayDoc{Date: u.today, TZ: u.zone, Items: make(map[string]statuspage.Counts, len(u.counts))}
	for k, v := range u.counts {
		doc.Items[k] = v
	}
	proc := u.proc
	u.dirty = false
	u.mu.Unlock()
	if err := s.putDay(ctx, proc, doc); err != nil {
		u.mu.Lock()
		u.dirty = true
		u.mu.Unlock()
		return err
	}
	return nil
}

func (s *Server) putDay(ctx context.Context, proc string, d *statuspage.DayDoc) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.st.PutRecord(ctx, &store.Record{Kind: statuspage.DayKind, ID: d.Date + "." + proc, Scope: "instance", Data: data})
}

// pruneUptime deletes day records past statuspage.history.retention_days, once a day.
func (s *Server) pruneUptime(ctx context.Context, date string) error {
	u := &s.statusCache().up
	u.mu.Lock()
	due := u.pruneAt != date
	u.pruneAt = date
	cutoff := time.Now().AddDate(0, 0, -setStatusRetention.Get(s.cfg, config.Instance))
	for d := range u.past {
		if d < time.Now().AddDate(0, 0, -91).Format(time.DateOnly) {
			delete(u.past, d) // outside every window
		}
	}
	u.mu.Unlock()
	if !due {
		return nil
	}
	_, err := s.st.PruneRecords(ctx, statuspage.DayKind, cutoff)
	return err
}

// attachUptime fills each item's uptime and bars from memory (no queries).
func (s *Server) attachUptime(p *statuspage.Page) {
	if setStatusUptime.Get(s.cfg, config.Instance) == "off" {
		return
	}
	days := setStatusUptimeDays.Get(s.cfg, config.Instance)
	t := s.statusThresholds()
	now := time.Now().In(s.statusZone())
	today := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location()) // noon: DST-safe day steps
	u := &s.statusCache().up
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := range p.Items {
		k := p.Items[i].Key
		byDate := make(map[string]statuspage.Counts, len(u.past)+1)
		for date, m := range u.past {
			if c, ok := m[k]; ok {
				byDate[date] = c
			}
		}
		if c, ok := u.counts[k]; ok && u.today != "" {
			byDate[u.today] = c
		}
		up, h := statuspage.Window(byDate, today, days, t)
		p.Items[i].Uptime, p.Items[i].History = &up, &h
	}
}
