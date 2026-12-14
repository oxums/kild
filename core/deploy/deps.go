package deploy

import (
	"sort"

	"github.com/lu2000luk/kild/core/domain"
)

// StartOrder groups ids into waves by dependsOn (Kahn's algorithm, as
// Compose orders depends_on): every resource comes after what it depends
// on; resources in one wave may start together. Dependencies outside ids
// are ignored; a cycle (rejected when staged) puts the rest in one last wave.
func StartOrder(doc *domain.Document, ids []string) [][]string {
	in := map[string]bool{}
	for _, id := range ids {
		in[id] = true
	}
	need := map[string]int{}
	users := map[string][]string{}
	for _, id := range ids {
		need[id] = 0
		if r := doc.Resources[id]; r != nil {
			for _, dep := range r.DependsOn {
				if in[dep.Service] && dep.Service != id {
					need[id]++
					users[dep.Service] = append(users[dep.Service], id)
				}
			}
		}
	}
	var waves [][]string
	for len(need) > 0 {
		var wave []string
		for id, n := range need {
			if n == 0 {
				wave = append(wave, id)
			}
		}
		if len(wave) == 0 { // a cycle: start the rest together rather than never
			for id := range need {
				wave = append(wave, id)
			}
		}
		sort.Strings(wave)
		for _, id := range wave {
			delete(need, id)
			for _, u := range users[id] {
				if _, ok := need[u]; ok {
					need[u]--
				}
			}
		}
		waves = append(waves, wave)
	}
	return waves
}

// StopOrder is StartOrder reversed: dependents stop before what they use.
func StopOrder(doc *domain.Document, ids []string) [][]string {
	w := StartOrder(doc, ids)
	for i, j := 0, len(w)-1; i < j; i, j = i+1, j-1 {
		w[i], w[j] = w[j], w[i]
	}
	return w
}
