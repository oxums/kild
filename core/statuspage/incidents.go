package statuspage

import "time"

// Effective is the status a maintenance window shows at now: a scheduled
// window is in progress from StartsAt and completed after EndsAt, so the
// page follows the schedule with no writes and no timer. A status the admin
// set by hand later (an update) wins, because it is newer than the schedule.
func (in Incident) Effective(now time.Time) string {
	if in.Kind != KindMaintenance || in.Status == Completed {
		return in.Status
	}
	if in.EndsAt != nil && !now.Before(*in.EndsAt) {
		return Completed
	}
	if in.Status == Scheduled && in.StartsAt != nil && !now.Before(*in.StartsAt) {
		return InProgress
	}
	return in.Status
}

// Raise applies open incidents to the items they list: an incident raises a
// listed item to its impact (minor degraded, major partial, critical major)
// when that is worse; an in-progress maintenance window shows its items as
// maintenance (a paused one stays paused). Call it after the items are built and before Finish.
func (p *Page) Raise() {
	byKey := map[string]int{}
	for i, it := range p.Items {
		byKey[it.Key] = i
	}
	for _, in := range p.Incidents {
		if in.Closed() {
			continue
		}
		for _, k := range in.Affected {
			i, ok := byKey[k]
			if !ok {
				continue
			}
			it := &p.Items[i]
			if in.Kind == KindMaintenance {
				if in.Status == InProgress && it.Health == Operational {
					it.Health = Maintenance
				}
				continue
			}
			if h := impactHealth[in.Impact]; rank[h] > rank[it.Health] {
				it.Health = h
			}
		}
	}
}
