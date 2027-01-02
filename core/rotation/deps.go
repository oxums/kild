package rotation

import (
	"maps"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// SharedOwner is the owner of a shared variable (vars.SharedOwner).
const SharedOwner = vars.SharedOwner

// graph is the variable reference graph of a document, both ways. Nodes
// are "<resource id>/<KEY>" and "shared/<KEY>" as core/vars names them.
type graph struct {
	fwd, rev map[string][]string
}

func newGraph(doc *domain.Document) graph {
	g := graph{fwd: map[string][]string{}, rev: map[string][]string{}}
	add := func(from, to string) {
		g.fwd[from] = append(g.fwd[from], to)
		g.rev[to] = append(g.rev[to], from)
	}
	v := vars.NewResolver(doc)
	for _, id := range slices.Sorted(maps.Keys(doc.Resources)) {
		v.Edges(id, add)
	}
	for _, k := range slices.Sorted(maps.Keys(doc.SharedVariables)) {
		if sv := doc.SharedVariables[k]; !vars.IsSealed(sv) {
			for _, ref := range vars.Parse(sv.Value) {
				if to, _ := v.Resolve("", ref); to != "" {
					add(SharedOwner+"/"+k, to)
				}
			}
		}
	}
	return g
}

func walk(adj map[string][]string, start []string) map[string]bool {
	seen := map[string]bool{}
	queue := slices.Clone(start)
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		queue = append(queue, adj[n]...)
	}
	return seen
}

func ownerOf(node string) string { o, _, _ := strings.Cut(node, "/"); return o }

// nodesOf are the graph nodes whose value ends up in resource id's
// environment: its own variables and exports, and the shared ones it attaches.
func nodesOf(doc *domain.Document, id string) []string {
	r := doc.Resources[id]
	if r == nil {
		return nil
	}
	var out []string
	for k := range r.Variables {
		out = append(out, id+"/"+k)
	}
	for k := range vars.Exports(r) {
		out = append(out, id+"/"+k)
	}
	for _, k := range r.SharedVariables {
		out = append(out, SharedOwner+"/"+k)
	}
	return out
}

// Dependents are the resources whose environment holds the variable owner/name
// (owner: a resource id or "shared"), directly or through any chain of
// references, in a stable order. The owner itself is one of them. Files count
// when doc has them (deploy.WithFiles).
func Dependents(doc *domain.Document, owner, name string) []string {
	return holders(doc, newGraph(doc), owner, []string{owner + "/" + name})
}

// Users are the other resources that hold a value of resource id, found as
// Dependents does; with keys only those values count.
func Users(doc *domain.Document, id string, keys ...string) []string {
	g := newGraph(doc)
	var start []string
	for n := range g.rev {
		if o, k, _ := strings.Cut(n, "/"); o == id && (len(keys) == 0 || slices.Contains(keys, k)) {
			start = append(start, n)
		}
	}
	return slices.DeleteFunc(holders(doc, g, id, start), func(s string) bool { return s == id })
}

// holders are owner and the resources whose environment holds one of the nodes
// start, directly or through any chain of references, in a stable order.
func holders(doc *domain.Document, g graph, owner string, start []string) []string {
	hit := walk(g.rev, start)
	var out []string
	for _, id := range slices.Sorted(maps.Keys(doc.Resources)) {
		if id == owner {
			out = append(out, id)
			continue
		}
		for _, n := range nodesOf(doc, id) {
			if hit[n] {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// Waves orders ids for redeploying: everything a resource depends on, by
// dependsOn or by any reference chain into another of ids, comes in an
// earlier wave (deploy.StartOrder, the deploy engine's own order).
func Waves(doc *domain.Document, ids []string) [][]string {
	g := newGraph(doc)
	in := map[string]bool{}
	for _, id := range ids {
		in[id] = true
	}
	aug := &domain.Document{Resources: map[string]*domain.Resource{}}
	for _, id := range ids {
		r := doc.Resources[id]
		if r == nil {
			continue
		}
		rc := *r
		rc.DependsOn = slices.Clone(r.DependsOn)
		reach := walk(g.fwd, nodesOf(doc, id))
		var deps []string
		for n := range reach {
			if o := ownerOf(n); o != id && in[o] && !slices.Contains(deps, o) {
				deps = append(deps, o)
			}
		}
		slices.Sort(deps)
		for _, o := range deps {
			rc.DependsOn = append(rc.DependsOn, domain.Dependency{Service: o})
		}
		aug.Resources[id] = &rc
	}
	return deploy.StartOrder(aug, ids)
}
