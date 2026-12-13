package backup

import (
	"slices"
	"strconv"
	"time"
)

// Retention is a restic-style forget policy (restic.readthedocs.io, "Removing
// snapshots according to a policy"; borg prune's keep-* rules are the same):
// keep the KeepLast newest backups, plus for each of the last Hourly hours,
// Daily days, Weekly ISO weeks and Monthly months that have backups the newest
// one of that period. The rules are a union: a backup kept by any rule stays.
// All zero keeps everything (restic refuses an empty policy; Kild keeps).
type Retention struct {
	KeepLast int `json:"keepLast" minimum:"0" maximum:"10000" doc:"Always keep this many newest backups."`
	Hourly   int `json:"hourly" minimum:"0" maximum:"10000" doc:"Newest backup of each of the last N hours that have one."`
	Daily    int `json:"daily" minimum:"0" maximum:"10000"`
	Weekly   int `json:"weekly" minimum:"0" maximum:"10000" doc:"ISO weeks (Monday to Sunday)."`
	Monthly  int `json:"monthly" minimum:"0" maximum:"10000"`
}

// Empty reports a policy that keeps everything.
func (r Retention) Empty() bool { return r == Retention{} }

// Tiers kept by retention, as shown on a backup.
const (
	TierLast    = "last"
	TierHourly  = "hourly"
	TierDaily   = "daily"
	TierWeekly  = "weekly"
	TierMonthly = "monthly"
)

// RetentionItem is one successful backup of a resource on one destination.
type RetentionItem struct {
	ID        string
	Time      time.Time
	Protected bool // pinned, or used by an unfinished restore: never removed
}

// ApplyRetention decides which items to keep. tiers maps each kept id to the
// rules that keep it (empty for items kept only because they are protected or
// the policy is empty); remove lists the rest, newest first. Periods are
// computed in loc (the policy's timezone).
func ApplyRetention(p Retention, items []RetentionItem, loc *time.Location) (tiers map[string][]string, remove []string) {
	if loc == nil {
		loc = time.UTC
	}
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b RetentionItem) int { return b.Time.Compare(a.Time) })
	tiers = map[string][]string{}
	if p.Empty() {
		for _, it := range sorted {
			tiers[it.ID] = nil
		}
		return tiers, nil
	}
	for i, it := range sorted {
		if i < p.KeepLast {
			tiers[it.ID] = append(tiers[it.ID], TierLast)
		}
	}
	bucket := func(tier string, n int, key func(time.Time) string) {
		if n <= 0 {
			return
		}
		seen := map[string]bool{}
		for _, it := range sorted {
			k := key(it.Time.In(loc))
			if seen[k] {
				continue
			}
			if len(seen) == n {
				return
			}
			seen[k] = true
			tiers[it.ID] = append(tiers[it.ID], tier)
		}
	}
	bucket(TierHourly, p.Hourly, func(t time.Time) string { return t.Format("2006-01-02T15") })
	bucket(TierDaily, p.Daily, func(t time.Time) string { return t.Format("2006-01-02") })
	bucket(TierWeekly, p.Weekly, func(t time.Time) string {
		y, w := t.ISOWeek()
		return strconv.Itoa(y) + "W" + strconv.Itoa(w)
	})
	bucket(TierMonthly, p.Monthly, func(t time.Time) string { return t.Format("2006-01") })
	for _, it := range sorted {
		if _, ok := tiers[it.ID]; ok {
			continue
		}
		if it.Protected {
			tiers[it.ID] = nil
			continue
		}
		remove = append(remove, it.ID)
	}
	return tiers, remove
}
