// Package placement decides which machine each replica runs on and which one
// may write a volume, and what to do when a machine is gone (docs/33 "every
// replica has a node", D356).
//
// Three parts, from pure to stateful:
//
//   - Decide picks machines from numbers it is given. It is the only code in
//     Kild that does. No clock, no I/O.
//   - Replace says which replicas of lost machines start elsewhere now.
//   - Book keeps the two tables (placements, volume_leases) in memory and
//     changes them by compare-and-swap, so asking "where is this" costs no query.
//
// With one machine nothing here has any rows and nothing asks it anything.
package placement

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/gpu"
)

// Server is the server's own machine among the nodes (core/nodes.ServerID).
const Server = "server"

// Strategies.
const (
	Spread = "spread" // copies of one service on different machines first
	Pack   = "pack"   // fill one machine before using the next
)

// Node is a machine as a decision sees it.
type Node struct {
	ID, Name, Region, Arch string
	Labels                 []string
	// Out is why it takes nothing new: unreachable, cordoned, not ready. "": it does.
	Out        string
	Gone       bool // Out because nobody can reach it
	OnlyBuilds bool // no service will ever go there (D413)
	// Lacks is why it cannot run this service in particular: no such backend,
	// no way to it for the router, an egress path it does not have. "": it can.
	Lacks string
	// Unfit is why it does not have what the service requires (config.placement.required). "": it does.
	Unfit     string
	NeverFits bool // and waiting does not change that
	// MemoryFree is what is available now, less what was promised to replicas
	// that did not start yet. Negative: unknown.
	MemoryFree  int64
	MemoryTotal int64
	// Growth is what those replicas may grow to beyond their promise. It keeps
	// others away only while another machine has more room.
	Growth   int64
	DiskFree uint64   // 0: unknown
	Image    bool     // it has the image already
	Emulates []string // processors whose programs it runs too, slowly (D391)
	Replicas int      // of this service, that this decision is not about
	GPUs     []Card   // only filled in for a service that wants one (gpu.go)
	NoGPU    string   // why its container backend gives none
}

func (n *Node) label() string { return cmp.Or(n.Name, n.ID) }

// room is what stays free if everything that just started grows to its limit; negative: unknown.
func (n *Node) room() int64 {
	if n.MemoryFree < 0 {
		return n.MemoryFree
	}
	return max(0, n.MemoryFree-n.Growth)
}

// Request is what has to be placed.
type Request struct {
	Want     []Want         // the replicas and where each belongs. Empty: Replicas or Regions say it
	Replicas int            // this many on any machine, numbered from 0; ignored with Regions
	Regions  map[string]int // region → this many there, numbered through, regions by name
	Anywhere bool           // regions count for nothing: there is one machine
	Nodes    []string       // only these, by id or name; empty: all
	Strategy string         // Spread or Pack; "": Spread
	Arch     string         // GOARCH; "": any
	Emulate  bool           // where no machine runs that architecture, the server's own gets it all the same: its backend says what is missing
	Memory   int64          // what each replica is promised (its reservation): a machine without it is left out
	Wants    int64          // what each may use (its limit): machines without it are picked last
	Reserve  int64          // left free on every machine
	Locality float64        // what having the image is worth, against 1 for a full machine
	// Pin is the machine a volume is on. Nothing else can run the service, so
	// neither room nor a cordon is a reason against it: it is there already.
	Pin, PinWhy string
	Kept        map[int]string // replicas that have a machine and keep it, whatever happened to it since
	Only        []int          // place just these replicas; nil: all
	GPU         gpu.Request    // what each replica needs for itself alone (gpu.go)
	Yield       Whose          // whose cards count as free too
	// There are machines that run the version this one replaces. For a replica
	// that belongs to one of them, as with Pin, neither room nor a cordon is a reason against it.
	There map[string]bool
}

// Want is one replica to place. Place is as in Spec.Replicas: one that names a
// machine gets that one or none, and Nodes and Strategy count for nothing.
type Want struct {
	Replica int
	Place   string
}

// Look is one machine in the answer to "why here?".
type Look struct {
	Node   string `json:"node"`
	Name   string `json:"name"`
	Region string `json:"region,omitempty"`
	OK     bool   `json:"ok" doc:"It could have run it."`
	Reason string `json:"reason" doc:"Why it was picked, or was not."`
}

// Why explains one placement.
type Why struct {
	Reason string `json:"reason" doc:"One sentence."`
	Looked []Look `json:"looked" nullable:"false" doc:"Every machine that was looked at."`
}

// Choice is where one replica goes. Node is "" when no machine can take it: Why says what stands in the way.
type Choice struct {
	Replica      int
	Node, Region string
	Why          Why
	GPU          gpu.Request // what to ask that machine for: the cards this counted on, by their model
	Never        bool        // it belongs to a machine that is not one for it: waiting does not help
	Place        string      // as it was wanted
	State        string      // what the caller makes of it. "": placed, or waiting without a machine
}

// Decide gives every replica a machine. The same input gives the same answer:
// ties go to the server, then to the machine that joined first.
func Decide(req Request, nodes []Node) []Choice {
	nodes = slices.Clone(nodes)
	slices.SortFunc(nodes, func(a, b Node) int {
		return cmp.Or(btoi(b.ID == Server)-btoi(a.ID == Server), cmp.Compare(a.ID, b.ID))
	})
	req.Emulate = req.Emulate && !slices.ContainsFunc(nodes, func(n Node) bool { return req.runs(&n) })
	byID := map[string]*Node{}
	for i := range nodes {
		byID[nodes[i].ID] = &nodes[i]
	}
	wants := req.list()
	for _, w := range wants {
		if n := byID[req.Kept[w.Replica]]; n != nil {
			n.Replicas++
		}
	}
	var out []Choice
	for _, w := range wants {
		i := w.Replica
		if req.Only != nil && !slices.Contains(req.Only, i) {
			continue
		}
		if id := req.Kept[i]; id != "" {
			c := Choice{Replica: i, Place: w.Place, Node: id, Region: RegionOf(w.Place), Why: Why{Reason: "It runs there already.", Looked: []Look{}}}
			if n := byID[id]; n != nil {
				c.Region = n.Region
			}
			out = append(out, c)
			continue
		}
		c := req.one(w, nodes)
		if n := byID[c.Node]; n != nil {
			n.Replicas++
			if n.MemoryFree >= 0 {
				n.MemoryFree = max(0, n.MemoryFree-req.Memory)
				n.Growth += max(0, req.Wants-req.Memory)
			}
			c.GPU = req.take(n)
			n.Image = true // the next one finds it there
			c.Region = n.Region
		}
		out = append(out, c)
	}
	return out
}

// list is what to place. Those that belong to a machine come first: the others keep away from them.
func (r *Request) list() (out []Want) {
	switch {
	case len(r.Want) > 0:
		out = slices.Clone(r.Want)
		slices.SortStableFunc(out, func(a, b Want) int { return btoi(HomeOf(a.Place) == "") - btoi(HomeOf(b.Place) == "") })
	case len(r.Regions) > 0:
		for i, s := range (Places{Regions: r.Regions}).Seats() {
			out = append(out, Want{i, s.Place})
		}
	default:
		for i := range max(0, r.Replicas) {
			out = append(out, Want{i, AnyNode})
		}
	}
	return out
}

func (r *Request) one(w Want, nodes []Node) Choice {
	region, home := RegionOf(w.Place), HomeOf(w.Place)
	if r.Anywhere {
		region = ""
	}
	c := Choice{Replica: w.Replica, Place: w.Place, Why: Why{Looked: []Look{}}}
	var fits []*Node
	for j := range nodes {
		n := &nodes[j]
		if home != "" && n.ID != home {
			continue
		}
		why := r.against(n, region, home != "")
		c.Why.Looked = append(c.Why.Looked, Look{Node: n.ID, Name: n.label(), Region: n.Region, OK: why == "", Reason: why})
		if why == "" {
			fits = append(fits, n)
		}
		c.Never = home != "" && why != "" && (n.NeverFits || n.Out == "" && (!r.runs(n) || n.Lacks != "" || r.GPU.Count > 0 && !r.owns(n)))
	}
	if home != "" {
		switch at := c.Why.Looked; {
		case len(at) == 0:
			c.Why.Reason = "The node it belongs to is not part of this Kild any more."
		case len(fits) == 0:
			c.Why.Reason = at[0].Name + ": " + at[0].Reason + "."
		default:
			c.Node, at[0].Reason, c.Why.Reason = fits[0].ID, "Picked", "It belongs on "+at[0].Name+"."
		}
		return c
	}
	if len(fits) == 0 {
		c.Why.Reason = r.nowhere(region, c.Why.Looked) + r.apart(nodes)
		return c
	}
	inRegion := map[string]int{}
	for j := range nodes {
		inRegion[nodes[j].Region] += nodes[j].Replicas
	}
	best := slices.MinFunc(fits, func(a, b *Node) int { return r.compare(a, b, inRegion) })
	c.Node = best.ID
	for j := range c.Why.Looked {
		l := &c.Why.Looked[j]
		switch {
		case l.Node == best.ID:
			l.Reason = "Picked"
			c.Why.Reason = r.because(best, len(fits), region)
		case l.OK:
			for _, n := range fits {
				if n.ID == l.Node {
					l.Reason = r.lost(n, best, inRegion)
				}
			}
		}
	}
	return c
}

// against is why a machine cannot take a replica, "" when it can. belongs: the replica belongs to it.
func (r *Request) against(n *Node, region string, belongs bool) string {
	if r.Pin != "" {
		if n.ID != r.Pin {
			return cmp.Or(r.PinWhy, "Its volume is on another machine")
		}
		if n.Gone {
			return n.Out
		}
		return cmp.Or(n.Lacks, n.Unfit, r.short(n))
	}
	there := belongs && r.There[n.ID]
	switch {
	case n.NeverFits: // says more than that it is away just now
		return n.Unfit
	case n.Out != "" && (n.Gone || !there):
		return n.Out
	case !belongs && len(r.Nodes) > 0 && !slices.Contains(r.Nodes, n.ID) && !slices.Contains(r.Nodes, n.Name):
		return "The service is limited to " + strings.Join(r.Nodes, ", ")
	case region != "" && n.Region != region && n.Region == "":
		return "It has no region, and this replica belongs in " + region
	case region != "" && n.Region != region:
		return fmt.Sprintf("It is in %s, and this replica belongs in %s", n.Region, region)
	case !r.runs(n) && (!r.Emulate || n.ID != Server):
		return fmt.Sprintf("No %s image: the service is built for %s", n.Arch, r.Arch)
	case n.Lacks != "":
		return n.Lacks
	case n.Unfit != "":
		return n.Unfit
	case r.short(n) != "":
		return r.short(n)
	case n.MemoryFree >= 0 && n.MemoryFree < r.Memory+r.Reserve && !there:
		return fmt.Sprintf("Not enough memory: %s free, and it needs %s", size(n.MemoryFree), r.need())
	}
	return ""
}

func (r *Request) need() string {
	if r.Memory == 0 {
		return size(r.Reserve) + " left for the machine itself (placement.reserve_memory)"
	}
	return fmt.Sprintf("%s and %s left for the machine itself", size(r.Memory), size(r.Reserve))
}

// compare orders machines that can take a replica, the better one first.
func (r *Request) compare(a, b *Node, inRegion map[string]int) int {
	roomy := func(n *Node) bool { return n.MemoryFree < 0 || n.room() >= r.Wants+r.Reserve }
	apart := 0
	if r.Strategy != Pack {
		apart = cmp.Or(cmp.Compare(a.Replicas, b.Replicas), cmp.Compare(inRegion[a.Region], inRegion[b.Region]))
	}
	return cmp.Or(
		btoi(r.native(b))-btoi(r.native(a)), // emulated programs are several times slower
		btoi(roomy(b))-btoi(roomy(a)),       // room for what it may grow to
		apart,
		cmp.Compare(r.score(b), r.score(a)),
	)
}

func (r *Request) native(n *Node) bool { return r.Arch == "" || n.Arch == "" || n.Arch == r.Arch }

// runs reports whether programs of that architecture run there, emulated ones too.
func (r *Request) runs(n *Node) bool { return r.native(n) || slices.Contains(n.Emulates, r.Arch) }

// score is how full a machine is, 0 to 1, and a little for having the image.
func (r *Request) score(n *Node) float64 {
	s := 0.0
	if n.MemoryTotal > 0 && n.MemoryFree >= 0 {
		s = 1 - float64(n.room())/float64(n.MemoryTotal)
	}
	if n.Image {
		s += r.Locality
	}
	return s
}

func (r *Request) because(n *Node, of int, region string) string {
	where := ""
	if region != "" {
		where = " in " + region
	}
	switch {
	case r.Pin != "":
		return "Its volume is on " + n.label() + ", and only one machine may write a volume."
	case of == 1:
		return n.label() + " is the only machine" + where + " that can run it."
	case r.Strategy == Pack:
		return "The fullest machine" + where + " that still has room (placement.strategy is pack)."
	case n.Replicas > 0:
		return "Every machine" + where + " that can run it has a replica already; this one has the fewest."
	}
	return "No other replica of the service is on it."
}

// lost is why a machine that could have run it was not the one.
func (r *Request) lost(n, best *Node, inRegion map[string]int) string {
	switch {
	case r.native(best) && !r.native(n):
		return "It would run emulated there, several times slower"
	case n.MemoryFree >= 0 && n.room() < r.Wants+r.Reserve && (best.MemoryFree < 0 || best.room() >= r.Wants+r.Reserve):
		return fmt.Sprintf("%s free, less than the %s it may use", size(n.room()), size(r.Wants))
	case r.Strategy != Pack && n.Replicas > best.Replicas:
		return fmt.Sprintf("Has %d of its replicas already", n.Replicas)
	case r.Strategy != Pack && inRegion[n.Region] > inRegion[best.Region]:
		return "More of its replicas are in " + cmp.Or(n.Region, "that region") + " already"
	case r.score(n) < r.score(best):
		return "Emptier: free machines are kept for work that needs the room"
	}
	return "As good; the older machine is taken"
}

// nowhere says why a replica has no machine, naming every reason once.
func (r *Request) nowhere(region string, looked []Look) string {
	where := ""
	if region != "" {
		where = " in " + region
	}
	var parts []string
	for _, l := range looked {
		if l.Reason != "" {
			parts = append(parts, l.Name+": "+lowerFirst(l.Reason))
		}
	}
	text := "No machine" + where + " can run it now, so it waits and starts by itself once one can."
	if len(parts) > 0 {
		text += " " + strings.Join(parts, "; ") + "."
	}
	return text
}

func size(b int64) string { return humanize.IBytes(uint64(max(0, b))) }

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func lowerFirst(s string) string {
	if len(s) > 1 && s[1] >= 'A' && s[1] <= 'Z' {
		return s // an abbreviation
	}
	return strings.ToLower(s[:min(1, len(s))]) + s[min(1, len(s)):]
}
