package placement

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/nodematch"
)

// Where a service's replicas run (docs/39, D511). config.replicas is how many
// there are in all, and config.placement says where. PlacesOf is the only code
// that reads the two: everybody else asks it, so nobody has to know how they
// were written before.

// AnyNode is the place of a replica that Kild picks a node for.
const AnyNode = "any"

// regionPrefix is how the place of a replica that stays in a region starts.
const regionPrefix = "region:"

// SetMax limits how many replicas one service may have, wherever they run.
var SetMax = config.NewInt("placement.replicas.max", 100, config.GroupOf("Placement"), config.Range(1, 10_000), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
	config.Desc("Replicas of one service", "How many replicas one service may have, on all nodes together. With one on each node, the nodes that joined first get one."))

// Spec is config.placement as it is saved.
type Spec struct {
	Replicas map[string]int `json:"replicas,omitempty"` // place → how many. Empty: config.replicas of them on any node
	Each     bool           `json:"each,omitempty"`     // one on each node instead, also on those that join later
	// Needed are the nodes whose replicas only run when they are needed, with the
	// rule for it (D519). They are kept ready and stopped; who starts them reads the rules.
	Needed   map[string]json.RawMessage `json:"needed,omitempty"`
	Nodes    []string                   `json:"nodes,omitempty"`    // those on any node and in a region only use these, by name or id
	Spread   string                     `json:"spread,omitempty"`   // Spread or Pack; empty: placement.strategy
	Required []nodematch.Need           `json:"required,omitempty"` // what a node needs to have, for replicas of every place (D514)
	Before   map[string]int             `json:"regions,omitempty"`  // region → how many, as it was written before Replicas
}

// Places is where a service's replicas run.
type Places struct {
	Any     int
	Regions map[string]int // region → replicas
	Nodes   map[string]int // node id → replicas: they belong there, and nowhere else
	Each    bool           // one on each node; the three above are empty then
	Among   []string       // Any and Regions only use these nodes, by id or name. Empty: all
	Spread  string         // Spread, Pack or "": placement.strategy
	Needed  map[string]json.RawMessage
	// Required is what a node needs to have, whatever the place. A node that can never have it gets none of Each.
	Required []nodematch.Need
}

// PlacesOf is where a resource's replicas run.
func PlacesOf(r *domain.Resource) Places {
	var s struct {
		Config struct {
			Replicas  float64 `json:"replicas"`
			Placement Spec    `json:"placement"`
		} `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // as everywhere: a malformed spec reads as defaults
	}
	return s.Config.Placement.Places(s.Config.Replicas)
}

// Places reads the setting. total is config.replicas, which only says something where no places are named.
func (s Spec) Places(total float64) Places {
	p := Places{Each: s.Each, Among: s.Nodes, Spread: s.Spread, Needed: s.Needed, Required: s.Required, Regions: map[string]int{}, Nodes: map[string]int{}}
	if s.Each {
		return p
	}
	for place, n := range s.Replicas {
		region, in := strings.CutPrefix(place, regionPrefix)
		switch {
		case n < 1:
		case place == AnyNode:
			p.Any = n
		case in:
			p.Regions[region] = n
		default:
			p.Nodes[place] = n
		}
	}
	if p.Total() == 0 {
		for region, n := range s.Before {
			if n > 0 {
				p.Regions[region] = n
			}
		}
	}
	if p.Total() == 0 {
		p.Any = max(1, int(total))
	}
	return p
}

// Total is how many replicas there are, 0 with Each: that depends on the nodes there are.
func (p Places) Total() int {
	n := p.Any
	for _, of := range []map[string]int{p.Regions, p.Nodes} {
		for _, k := range of {
			n += k
		}
	}
	return n
}

// Chosen reports whether some replica belongs to a node.
func (p Places) Chosen() bool { return p.Each || len(p.Nodes) > 0 }

// Free is how many replicas Kild picks a node for.
func (p Places) Free() int {
	n := p.Any
	for _, k := range p.Regions {
		n += k
	}
	return n
}

// Scale is p with total replicas: more or fewer on any node. ok: false when
// those that are named a place are more than that already, or there is one on each node.
func (p Places) Scale(total int) (_ Places, ok bool) {
	n := total - (p.Total() - p.Any)
	if p.Each || n < 0 || total < 1 {
		return p, false
	}
	p.Any = n
	return p, true
}

// Spec is p as it is saved. Places are only named when it is not just any node.
func (p Places) Spec() Spec {
	s := Spec{Each: p.Each, Needed: p.Needed, Required: p.Required, Nodes: p.Among, Spread: p.Spread}
	if p.Each || len(p.Regions)+len(p.Nodes) == 0 {
		return s
	}
	s.Replicas = map[string]int{}
	maps.Copy(s.Replicas, p.Nodes)
	for region, n := range p.Regions {
		s.Replicas[regionPrefix+region] = n
	}
	if p.Any > 0 {
		s.Replicas[AnyNode] = p.Any
	}
	return s
}

// NeedsCall reports whether the replicas of a place only run when they are needed (D519).
func (p Places) NeedsCall(place string) bool { _, ok := p.Needed[place]; return ok }

// Seat is one replica's place: the first, second... one there.
type Seat struct {
	Place string
	Slot  int
}

// Seats are the places of all replicas: any node, the regions by name, the
// server, the nodes as they joined. Empty with Each.
func (p Places) Seats() (out []Seat) {
	add := func(place string, n int) {
		for i := range n {
			out = append(out, Seat{place, i})
		}
	}
	add(AnyNode, p.Any)
	for _, region := range slices.Sorted(maps.Keys(p.Regions)) {
		add(regionPrefix+region, p.Regions[region])
	}
	for _, id := range slices.SortedFunc(maps.Keys(p.Nodes), ServerFirst) {
		add(id, p.Nodes[id])
	}
	return out
}

// ServerFirst orders machines: the server, then those that joined first.
func ServerFirst(a, b string) int {
	return cmp.Or(btoi(b == Server)-btoi(a == Server), cmp.Compare(a, b))
}

// HomeOf is the node a place is, "" for one that Kild picks a node for.
func HomeOf(place string) string {
	if place == AnyNode || strings.HasPrefix(place, regionPrefix) {
		return ""
	}
	return place
}

// RegionOf is the region a place is, "" for any other.
func RegionOf(place string) string {
	region, in := strings.CutPrefix(place, regionPrefix)
	if !in {
		return ""
	}
	return region
}
