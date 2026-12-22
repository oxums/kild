package placement

import (
	"cmp"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// Health is what is known about a machine that is not fine.
type Health struct {
	Name    string
	Gone    bool      // nobody can reach it
	Since   time.Time // when it was last heard of
	Removed bool      // it is no part of this Kild any more
}

// Policy is how lost replicas are replaced.
type Policy struct {
	After  time.Duration // how long a machine may be silent first: most of them restart or lose a cable for a minute
	AtOnce int           // started in one round, so one dead machine does not become a rush on the others
}

// Replace lists the replicas that need another machine now: those whose machine
// has been gone for long enough or was removed, and those that wait for one.
// Work with a volume is never among them (bound): what it wrote is on that
// machine, and starting without it would look like it works. next is when to
// look again, zero when nothing waits for time to pass.
func Replace(now time.Time, rows []store.Placement, health map[string]Health, bound func(store.Placement) bool, p Policy) (due []store.Placement, next time.Time) {
	for _, r := range rows {
		if r.Replica < 0 || bound(r) { // a cron run ends by itself, and its next one goes elsewhere
			continue
		}
		h := health[r.Node]
		switch {
		case r.Node == "", h.Removed:
		case !h.Gone:
			continue
		case now.Sub(h.Since) < p.After:
			if at := h.Since.Add(p.After); next.IsZero() || at.Before(next) {
				next = at
			}
			continue
		}
		due = append(due, r)
	}
	// Whole services first: the one with the fewest replicas left hurts the most.
	left := map[string]int{}
	for _, r := range rows {
		if h := health[r.Node]; r.Node != "" && !h.Gone && !h.Removed {
			left[r.DeploymentID]++
		}
	}
	slices.SortStableFunc(due, func(a, b store.Placement) int {
		return cmp.Or(cmp.Compare(left[a.DeploymentID], left[b.DeploymentID]), cmp.Compare(a.Workload, b.Workload))
	})
	if p.AtOnce > 0 && len(due) > p.AtOnce {
		due, next = due[:p.AtOnce], now
	}
	return due, next
}

// Evener reports whether replicas placed as in next are further apart than as in now.
func Evener(next, now map[string]int) bool {
	heaps := func(m map[string]int) (n int) {
		for _, k := range m {
			n += k * k
		}
		return n
	}
	return heaps(next) < heaps(now)
}
