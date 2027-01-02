package placement

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/oxums/kild/core/gpu"
)

// GPUs in a decision (D381). A card goes to one service, so what counts is not
// how busy a card is but whose it is. The backend of the machine chooses the
// card itself when the container starts; here only is whether there is one.

// Whose a card is, as seen by the service that is placed.
type Whose int

const (
	Nobodys     Whose = iota
	Anothers          // also: promised to one that starts
	ThisOnes          // the deployment's that is placed
	TheReplaced       // an older deployment's of the same service, which stops for it
)

// Card is a GPU of a machine.
type Card struct {
	gpu.Device
	Whose Whose
	By    string // who has it, for the person who reads why; "": not for them
}

// Choose picks the cards for r. Those of yield and above count as free; Nobodys: only free ones do.
func Choose(cards []Card, r gpu.Request, yield Whose) ([]gpu.Device, error) {
	held := map[string]bool{}
	for _, c := range cards {
		held[c.UUID] = c.Whose != Nobodys && (yield == Nobodys || c.Whose < yield)
	}
	return gpu.Choose(devicesOf(cards), held, r)
}

// Mark gives the cards to somebody.
func Mark(cards []Card, got []gpu.Device, w Whose, by string) {
	for i := range cards {
		if slices.ContainsFunc(got, func(d gpu.Device) bool { return d.UUID == cards[i].UUID }) {
			cards[i].Whose, cards[i].By = w, by
		}
	}
}

// short is why a machine cannot give a replica its GPUs, "" when it can or none is asked for.
func (r *Request) short(n *Node) string {
	switch {
	case r.GPU.Count == 0:
		return ""
	case !r.native(n):
		return fmt.Sprintf("A GPU only works with programs for the machine's own processor (%s), and the service is built for %s", n.Arch, r.Arch)
	case n.NoGPU != "":
		return n.NoGPU
	}
	_, err := Choose(n.GPUs, r.GPU, r.Yield)
	var s *gpu.Short
	if !errors.As(err, &s) {
		return ""
	}
	var by []string
	unknown := false
	for _, c := range n.GPUs {
		switch {
		case c.Whose == Nobodys || !r.GPU.Fits(c.Device):
		case c.By == "":
			unknown = true
		case !slices.Contains(by, c.By):
			by = append(by, c.By)
		}
	}
	if unknown && len(by) > 0 {
		by = append(by, "others")
	}
	return s.Brief(strings.Join(by, ", "))
}

// owns reports whether a machine has such GPUs at all, whoever uses them now.
func (r *Request) owns(n *Node) bool {
	have := 0
	for _, c := range n.GPUs {
		have += btoi(r.GPU.Fits(c.Device))
	}
	return r.native(n) && n.NoGPU == "" && have >= r.GPU.Count
}

// take notes that the replica that was just placed on n has its cards, and is
// what to ask the machine for to get just those.
func (r *Request) take(n *Node) gpu.Request {
	got, err := Choose(n.GPUs, r.GPU, r.Yield)
	if err != nil || len(got) == 0 {
		return r.GPU
	}
	n.GPUs = slices.Clone(n.GPUs) // the caller's
	Mark(n.GPUs, got, Anothers, "its other replicas")
	return r.GPU.Exactly(got, devicesOf(n.GPUs))
}

func devicesOf(cards []Card) []gpu.Device {
	out := make([]gpu.Device, len(cards))
	for i, c := range cards {
		out[i] = c.Device
	}
	return out
}

// Exact is what to ask a machine with these cards for to get the free ones that r would get now.
func Exact(cards []Card, r gpu.Request) (gpu.Request, error) {
	got, err := Choose(cards, r, Nobodys)
	if err != nil {
		return r, err
	}
	return r.Exactly(got, devicesOf(cards)), nil
}

// apart says that a service's volume is on one machine and the card it could have on others.
func (r *Request) apart(nodes []Node) string {
	if r.Pin == "" || r.GPU.Count == 0 {
		return ""
	}
	at := ""
	var have []string
	for i := range nodes {
		n := &nodes[i]
		switch {
		case n.ID == r.Pin:
			if at = n.label(); r.short(n) == "" {
				return "" // that is not what is wrong
			}
		case n.Out == "" && n.Lacks == "" && r.short(n) == "":
			have = append(have, n.label())
		}
	}
	if at == "" || len(have) == 0 {
		return ""
	}
	return fmt.Sprintf(" Its volume is on %s, and a GPU for it is on %s. Move the volume there (its page, Move to another node, or: kild volumes move <volume> --to %s), or ask for a GPU that %s has.",
		at, strings.Join(have, " and "), have[0], at)
}
