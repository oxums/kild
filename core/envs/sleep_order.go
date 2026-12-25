package envs

import (
	"encoding/json"
	"sort"

	"github.com/lu2000luk/kild/core/domain"
)

// StartOrder lists the resources of doc that run (not volumes or buckets, and
// not virtual machines, which only a person stops)
// dependencies first: by service dependencies (Resource.DependsOn), and
// databases before anything at the same level, since apps need them up.
// Waking goes in this order, sleeping in reverse: databases stop last and
// start first (docs/17 "Sleep schedules"). Cycles are broken by name.
func StartOrder(doc *domain.Document) []string {
	level := map[string]int{}
	var depth func(id string, seen map[string]bool) int
	depth = func(id string, seen map[string]bool) int {
		if l, ok := level[id]; ok {
			return l
		}
		r := doc.Resources[id]
		if r == nil || seen[id] {
			return 0
		}
		seen[id] = true
		l := 1 // databases are level 0, other things at least 1
		if r.Kind == domain.KindDatabase {
			l = 0
		}
		for _, d := range r.DependsOn {
			l = max(l, depth(d.Service, seen)+1)
		}
		delete(seen, id)
		level[id] = l
		return l
	}
	var ids []string
	for id, r := range doc.Resources {
		if r.Kind == domain.KindVolume || r.Kind == domain.KindBucket || r.Kind == domain.KindQueue || r.Kind == domain.KindKV || r.Kind == domain.KindVM {
			continue
		}
		depth(id, map[string]bool{})
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := ids[i], ids[j]
		if level[a] != level[b] {
			return level[a] < level[b]
		}
		return doc.Resources[a].Name < doc.Resources[b].Name
	})
	return ids
}

// HasCron reports whether a resource runs only on a cron schedule (nothing to put to sleep).
func HasCron(r *domain.Resource) bool {
	if r.Kind == domain.KindCron {
		return true
	}
	var s struct {
		Config struct {
			CronSchedule string `json:"cronSchedule"`
		} `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &s) // a malformed spec reads as no schedule, as in core/deploy
	return s.Config.CronSchedule != ""
}
