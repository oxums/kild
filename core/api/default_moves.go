package api

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// movesNext says, once the default container backend or volume driver has
// changed at ref, which running services are with another one than their next
// deployment gives them. "" when none is, and for the other kinds: what they
// did for a deployment is over, so nothing is left behind.
//
// shortcut: one query for each environment, only when such a default is saved; add a batch query if that takes seconds.
func (s *Server) movesNext(ctx context.Context, kind string, ref config.Ref) string {
	if kind != deploy.KindContainer && kind != deploy.KindVolume || s.deploy == nil {
		return ""
	}
	fail := func(err error) string {
		s.log.Warn("which services the new default moves is not known", "kind", kind, "err", err)
		return ""
	}
	envs, heads, err := s.everyHead(ctx, ref)
	if err != nil {
		return fail(err)
	}
	var names, from, to []string
	volumes := false
	add := func(l []string, v string) []string {
		if slices.Contains(l, v) {
			return l
		}
		return append(l, v)
	}
	for _, e := range envs {
		if heads[e.ID] == nil || heads[e.ID].Document == nil {
			continue
		}
		doc := heads[e.ID].Document
		serving, err := s.st.ServingDeployments(ctx, e.ID)
		if err != nil {
			return fail(err)
		}
		usual, asked := "", false // what a resource that names none gets, asked once
		for id, d := range serving {
			r := doc.Resources[id]
			if r == nil || !runsOnBackend(r.Kind) && r.Kind != domain.KindFunction || kind == deploy.KindVolume && len(r.Volumes) == 0 {
				continue
			}
			snap := deploy.ReadSnapshot(d)
			if deploy.Isolate(&snap) { // runs in its runner, in no container
				continue
			}
			was := deploy.Anywhere(snap.Bindings[kind])
			next := r.Bindings[componentAspect[kind]]
			if next == "" {
				if !asked {
					usual, _, _ = s.deploy.Binding(ctx, e, doc, nil, kind) // one that cannot be resolved is said by the deployment
					asked = true
				}
				next = usual
			}
			if was == "" || next == "" || was == next {
				continue
			}
			names, from, to = append(names, r.Name), add(from, was), add(to, next)
			volumes = volumes || len(r.Volumes) > 0
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	const named = 5
	list := strings.Join(names, ", ")
	if n := len(names) - named; n > 0 {
		list = fmt.Sprintf("%s and %d more", strings.Join(names[:named], ", "), n)
	}
	what, under := "container backend", "Container backend"
	if kind == deploy.KindVolume {
		what, under = "volume driver", "Volume driver"
	}
	out := fmt.Sprintf("Services that use another %s now: %s. They stay on %s, and go to %s with their next deployment.", what, list, strings.Join(from, ", "), strings.Join(to, ", "))
	if volumes {
		out += " The data of volumes does not go along: where one would start empty, that deployment is refused and says how to go on."
	}
	return out + fmt.Sprintf(" To leave a service where it is, choose it by name under %s in its Settings, Deploy.", under)
}
