package nodematch

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/gpu"
)

// server is the server's own machine among the nodes (core/nodes.ServerID).
const server = "server"

// State is whether a machine, or any of them, does.
type State string

// States. None that fits now and none that ever will are different things: only for the first is there something to wait for.
const (
	Fits  State = "fits"
	Later State = "later"
	Never State = "never"
)

// Measurements are the words of Prefers, of which more is better.
var Measurements = []string{"ramFree", "swapFree", "cpuFree", "diskFree", "diskIOFree", "networkFree", "gpuFree", "gpuMemoryFree", "fewestSteps", "fastest"}

// What a hold is on, as in Hold.Parts. A volume is "volume:<id>".
const (
	onRAM    = "ram"
	onCPU    = "cpu"
	onDisk   = "disk"
	onVolume = "volume:"
)

// Measure is an amount and how much of it is free, averaged by the caller. The zero value is unknown.
type Measure struct {
	Free, Total float64
	Known       bool
	Why         string // why it is not known, a sentence without its full stop
	Stays       bool   // Why does not end by itself
}

// Card is a GPU of a machine.
type Card struct {
	gpu.Device
	// Yours: what asks may have it. For a service, one that nobody has; for a step, one of its replica.
	Yours      bool
	MemoryFree Measure
}

// Machine is a node as a decision sees it.
type Machine struct {
	ID, Name, Region, Arch string
	Labels                 []string
	Out                    string // why it takes nothing now; "": it does. Also the caller's reasons, such as no replica of the service
	OutStays               bool   // Out does not end by itself, so there is no sense in waiting for it
	// There: what asks is on it already, so what it takes itself is no reason
	// against the machine. Only what the machine is counts then, not what is free.
	There bool

	RAM, Swap, CPU, Disk, DiskIO, Network Measure // bytes, bytes, cores, bytes, percent, bytes per second

	DiskKind string             // ssd, hdd; "": unknown
	Volumes  map[string]Measure // by id, of those that are there
	Cards    []Card
	NoGPU    string        // why nobody gets one there, a sentence without its full stop
	GPUless  bool          // NoGPU does not end by itself
	Held     []Hold        // what running work asked for
	Since    time.Time     // when the oldest report began that the measurements are made of
	ended    []Hold        // what ended after that, so some of what it used may still be missing in them
	Took     time.Duration // how long this step took here before; 0: never
	Turn     uint64        // when it was last chosen; 0: never
}

func (m *Machine) label() string { return cmp.Or(m.Name, m.ID) }

// Part is what a hold has of one thing.
type Part struct {
	Asked  float64 `json:"asked"`
	Before float64 `json:"before"` // what would be free if this hold and those it met there used nothing
}

// Hold is what something that runs asked for, until it ends.
type Hold struct {
	Owner Owner           `json:"owner"`
	Node  string          `json:"node"`
	Parts map[string]Part `json:"parts,omitempty"`
	Cards []string        `json:"cards,omitempty"` // by uuid
	At    time.Time       `json:"at"`

	old bool // of an earlier start of Kild
}

// Owner is who holds: one try of a step, one run.
type Owner struct {
	Kind string `json:"kind"` // in words, such as step
	ID   string `json:"id"`
}

// Question is what has to be decided.
type Question struct {
	Needs
	Near map[string][]string // service or volume, as Needs names it: the nodes it is on now
	Done map[string][]string // step: the nodes that did it
	Seed uint64              // for the default random
}

// Place is one machine in an answer.
type Place struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  State  `json:"state" enum:"fits,later,never" doc:"later: it does not do now, and that may change by itself."`
	Reason string `json:"reason" doc:"Why it is first or behind, or why it does not do."`
}

// Answer says which machine is the best.
type Answer struct {
	State  State   `json:"state" enum:"fits,later,never" doc:"later: none does now, so waiting makes sense. never: what these machines are would have to change."`
	Reason string  `json:"reason" doc:"One sentence."`
	Order  []Place `json:"order" nullable:"false" doc:"Every machine: those that do, the best first, then the others."`
}

// Best is the first machine, "" when none fits.
func (a *Answer) Best() string {
	if a.State != Fits {
		return ""
	}
	return a.Order[0].ID
}

// Match sorts the machines. The same input gives the same answer.
//
// For a place, each entry of Prefers keeps the machines that are as good as the best
// that is left, give or take the significant difference, and the next entry decides
// among those. Two machines are never compared alone: with a threshold, A can be
// better than B, B than C and C than A. The next place is decided as if the one
// before it was not there, so the order is also the one to fall back in.
func Match(q Question, machines []Machine) Answer {
	all := make([]*Machine, len(machines))
	for i := range machines {
		all[i] = &machines[i]
	}
	slices.SortFunc(all, func(a, b *Machine) int {
		if (a.ID == server) != (b.ID == server) {
			return map[bool]int{true: -1, false: 1}[a.ID == server]
		}
		return cmp.Compare(a.ID, b.ID)
	})
	out := Answer{State: Never, Order: []Place{}}
	var fit []*candidate
	var later, never []Place
	for _, m := range all {
		state, why := q.against(m)
		p := Place{ID: m.ID, Name: m.label(), State: state, Reason: why}
		switch state {
		case Fits:
			fit = append(fit, q.candidate(m))
		case Later:
			later = append(later, p)
		default:
			never = append(never, p)
		}
	}
	if of := len(fit); of > 0 {
		out.State = Fits
		best, lost, by := q.best(fit)
		out.Reason = best.label() + " " + by + "."
		if of == 1 {
			out.Reason, by = best.label()+" is the only machine that fits.", "is the only one that fits"
		}
		out.Order = append(out.Order, Place{ID: best.ID, Name: best.label(), State: Fits, Reason: "It " + by})
		for len(fit) > 1 {
			fit = slices.DeleteFunc(fit, func(c *candidate) bool { return c == best })
			best, _, _ = q.best(fit)
			out.Order = append(out.Order, Place{ID: best.ID, Name: best.label(), State: Fits, Reason: lost[best]})
		}
	}
	rest := append(later, never...)
	switch {
	case out.State == Fits:
	case len(rest) == 0:
		out.Reason = "There is no machine to choose from."
	case len(later) > 0:
		out.State, out.Reason = Later, "No machine fits now. "+reasons(rest)
	default:
		out.Reason = "No machine can ever fit as they are. " + reasons(rest) + " Change what is required, or add a machine that has it."
	}
	out.Order = append(out.Order, rest...)
	return out
}

func reasons(places []Place) string {
	parts := make([]string, len(places))
	for i, p := range places {
		parts[i] = p.Name + ": " + lowerFirst(strings.TrimRight(p.Reason, ". "))
	}
	return strings.Join(parts, ". ") + "."
}

// ---- what is required ----

func (q *Question) against(m *Machine) (State, string) {
	state, why := Fits, ""
	if m.Out != "" {
		if m.OutStays {
			return Never, m.Out
		}
		state, why = Later, m.Out
	}
	for i := range q.Required {
		// Something it can never have says more than something it has not now.
		if s, w := q.meets(&q.Required[i], m, m.There); s == Never {
			return s, w
		} else if s == Later && state == Fits {
			state, why = s, w
		}
	}
	return state, why
}

// sold is how much less a machine or a card says than it was sold with: the kernel,
// or error correction, keeps some. So 16gb of all memory is met by a machine of 16 GB.
const sold = 0.08

// meets says whether a machine has what n asks for. there: only what the machine is counts, not what is free.
func (q *Question) meets(n *Need, m *Machine, there bool) (State, string) {
	no := func(format string, a ...any) (State, string) { return Never, fmt.Sprintf(format, a...) }
	switch n.Type {
	case TypeRAM:
		x, what := m.RAM, "memory"
		left, held := m.left(onRAM, x)
		if n.IncludeSwap {
			what = "memory and swap"
			x.Free, x.Total, left = x.Free+m.Swap.Free, x.Total+m.Swap.Total, left+m.Swap.Free
		}
		return enough(n.Amount, bytesOf, size, x, left, held, n.Of == "total", there, what)
	case TypeCPU:
		if n.Arch != "" && processor(n.Arch) != m.Arch {
			return no("Its processor is %s, and it needs %s", cmp.Or(m.Arch, "not known"), processor(n.Arch))
		}
		if n.Cores == "" {
			return Fits, ""
		}
		left, held := m.left(onCPU, m.CPU)
		return enough(n.Cores, count, cores, m.CPU, left, held, n.Of == "total", there, "processor")
	case TypeDisk:
		if n.Kind != "" && m.DiskKind != n.Kind {
			if m.DiskKind == "" && !m.Disk.Known {
				return Later, unknown(m.Disk, "what kind of disk it has")
			} else if m.DiskKind == "" {
				return no("It does not say whether its disk is an SSD. Give it a label, and ask for that")
			}
			return no("Its disk is an %s, and it needs an %s", strings.ToUpper(m.DiskKind), strings.ToUpper(n.Kind))
		}
		if n.Free == "" {
			return Fits, ""
		}
		x, on, what := m.Disk, onDisk, "disk space"
		if n.Volume != "" {
			var ok bool
			if x, ok = m.Volumes[n.Volume]; !ok {
				return no("The volume %s is not there", n.Volume)
			}
			on, what = onVolume+n.Volume, "space in the volume "+n.Volume
		}
		left, held := m.left(on, x)
		return enough(n.Free, bytesOf, size, x, left, held, false, there, what)
	case TypeLoad:
		most, _ := percent(n.Below)
		switch {
		case there:
		case !m.CPU.Known || m.CPU.Total <= 0:
			return Later, unknown(m.CPU, "how busy its processor is")
		case busy(m.CPU) >= most:
			return Later, fmt.Sprintf("Its processor is %.0f%% busy, and it has to be below %s", busy(m.CPU), n.Below)
		}
	case TypeNode:
		if len(n.Is) > 0 && !slices.Contains(n.Is, m.ID) && !slices.Contains(n.Is, m.Name) {
			return no("Only %s may be used", strings.Join(n.Is, " or "))
		}
		if slices.Contains(n.Not, m.ID) || slices.Contains(n.Not, m.Name) {
			return no("It is left out")
		}
	case TypeRegion:
		if len(n.Is) > 0 && !slices.Contains(n.Is, m.Region) {
			return no("It is in %s, not in %s", cmp.Or(m.Region, "no region"), strings.Join(n.Is, " or "))
		}
		if slices.Contains(n.Not, m.Region) {
			return no("It is in %s, which is left out", m.Region)
		}
	case TypeLabel:
		if len(n.Is) > 0 && !slices.ContainsFunc(n.Is, m.labelled) {
			return no("It does not have the label %s", strings.Join(n.Is, " or "))
		}
		if i := slices.IndexFunc(n.Not, m.labelled); i >= 0 {
			return no("It has the label %s", n.Not[i])
		}
	case TypeNear:
		switch at := q.Near[n.Service]; {
		case len(at) == 0:
			return Later, n.Service + " runs nowhere now"
		case !slices.Contains(at, m.ID):
			return no("%s is on another machine", n.Service)
		}
	case TypeStep:
		if n.Same != "" && !slices.Contains(q.Done[n.Same], m.ID) {
			if len(q.Done[n.Same]) == 0 {
				return no("No machine did the step %s yet", n.Same)
			}
			return no("The step %s ran on another machine", n.Same)
		}
		for _, s := range n.Not {
			if slices.Contains(q.Done[s], m.ID) {
				return no("The step %s ran on it", s)
			}
		}
	case TypeGPU:
		_, state, why := m.choose(n, there)
		return state, why
	default:
		return no("This version of Kild does not know the need %q", n.Type)
	}
	return Fits, ""
}

// labelled reports whether a machine has a label, however it is written.
func (m *Machine) labelled(l string) bool {
	return slices.Contains(m.Labels, strings.ToLower(strings.TrimSpace(l)))
}

// busy is how much of the processor is in use, in percent.
func busy(cpu Measure) float64 { return 100 - 100*min(1, max(0, cpu.Free/cpu.Total)) }

func unknown(x Measure, what string) string { return cmp.Or(x.Why, "It does not say "+what) }

// enough compares an amount with what is there. held is who has some of it, in words.
func enough(a Amount, read func(string) (float64, bool), say func(float64) string, x Measure, left float64, held string, total, there bool, what string) (State, string) {
	lo, hi, ok := a.bounds(read)
	switch {
	case !ok:
		return Never, fmt.Sprintf("%q is no amount", string(a))
	case there && !total:
		return Fits, ""
	case !x.Known && x.Stays:
		return Never, unknown(x, "how much "+what+" it has")
	case !x.Known && x.Total <= 0: // the size outlives a report that is too old
		return Later, unknown(x, "how much "+what+" it has")
	case lo > x.Total && (!total || lo > x.Total*(1+sold)):
		return Never, fmt.Sprintf("Too little %s: it has %s in all, and %s is needed", what, say(x.Total), say(lo))
	case total && hi < x.Total:
		return Never, fmt.Sprintf("Too much %s: it has %s, and at most %s is wanted", what, say(x.Total), say(hi))
	case total:
		return Fits, ""
	case !x.Known:
		return Later, unknown(x, "how much "+what+" is free")
	case max(0, left) < lo:
		if held != "" {
			held = ", with " + held
		}
		return Later, fmt.Sprintf("Not enough %s: %s free%s, and %s is needed", what, say(max(0, left)), held, say(lo))
	case left > hi:
		return Later, fmt.Sprintf("More %s is free than wanted: %s, and at most %s may be", what, say(left), say(hi))
	}
	return Fits, ""
}

// left is what is free of x for somebody who asks now, and who holds some of it. It can be
// below zero. What a step takes is missing from the measurement as well, and must not count
// twice: so it is what is measured now, or what would be free if they used nothing, without what
// they asked for, whichever is less. The newest hold knows that best: an older one may be from a
// time when other things had less.
func (m *Machine) left(on string, x Measure) (float64, string) {
	asked, before, kinds, n := 0.0, x.Free, "", 0
	var newest time.Time
	for _, h := range m.Held {
		p, ok := h.Parts[on]
		if !ok || p.Asked == 0 {
			continue
		}
		asked += p.Asked
		if n == 0 || h.At.After(newest) {
			newest, before = h.At, max(x.Free, p.Before)
		}
		if n++; n == 1 {
			kinds = h.Owner.Kind
		} else if kinds != h.Owner.Kind {
			kinds = "run"
		}
	}
	if n == 0 {
		return x.Free, ""
	}
	if n > 1 {
		kinds += "s"
	}
	say := size
	if on == onCPU {
		say = cores
	}
	return min(x.Free, before-asked), fmt.Sprintf("%s held by %d %s", say(asked), n, kinds)
}

// holds reports whether something that runs asked for this card.
func (m *Machine) holds(c *Card) bool {
	return slices.ContainsFunc(m.Held, func(h Hold) bool { return slices.Contains(h.Cards, c.UUID) })
}

// choose picks the cards for a need.
func (m *Machine) choose(n *Need, there bool) ([]string, State, string) {
	want, most, _ := n.Count.bounds(whole)
	want = max(1, want)
	lo, hi, _ := n.Memory.bounds(bytesOf)
	name := cmp.Or(n.Model, "GPU")
	if n.Memory != "" {
		name += " with " + string(n.Memory)
	}
	var got []string
	fit, used, broken := 0, 0, ""
	for i := range m.Cards {
		c := &m.Cards[i]
		if mem := float64(c.Memory); !c.Is(n.Model) || n.Memory != "" && (mem*(1+sold) < lo || mem > hi) {
			continue
		}
		fit++
		switch {
		case n.Status == "any" || there:
			got = append(got, c.UUID)
		case c.Reason != "":
			broken = c.Reason
		case !c.Yours || m.holds(c):
			used++
		default:
			got = append(got, c.UUID)
		}
	}
	switch {
	case m.NoGPU != "" && !there && m.GPUless:
		return nil, Never, m.NoGPU
	case m.NoGPU != "" && !there:
		return nil, Later, m.NoGPU
	case float64(len(got)) > most && !there:
		if n.Status == "any" {
			return nil, Never, fmt.Sprintf("It has %d × %s, and at most %g may be", len(got), name, most)
		}
		return nil, Later, fmt.Sprintf("More is free than wanted: %d × %s, and at most %g may be", len(got), name, most)
	case float64(len(got)) >= want:
		return got[:int(want)], Fits, ""
	case len(m.Cards) == 0:
		return nil, Never, "It has no GPU"
	case float64(fit) < want:
		return nil, Never, fmt.Sprintf("%g × %s is needed, and it has %d", want, name, fit)
	case broken != "" && float64(len(got)+used) < want:
		return nil, Later, "A GPU of it cannot be used: " + broken
	}
	return nil, Later, fmt.Sprintf("%d of %d × %s in use, and %g has to be free", used, fit, name, want)
}

// ask is what something that goes to m is going to hold there.
func (n *Needs) ask(m *Machine) (map[string]Part, []string) {
	parts := map[string]Part{}
	var cards []string
	add := func(on string, a Amount, read func(string) (float64, bool), x Measure) {
		lo, _, ok := a.bounds(read)
		if !ok || lo == 0 || lo <= parts[on].Asked {
			return
		}
		// At most what all of them asked for is missing from the measurement because of them.
		before, used := x.Free, 0.0
		for _, h := range slices.Concat(m.Held, m.ended) {
			before, used = max(before, h.Parts[on].Before), used+h.Parts[on].Asked
		}
		parts[on] = Part{Asked: lo, Before: min(before, x.Free+used)}
	}
	for i := range n.Required {
		x := &n.Required[i]
		switch {
		case x.Type == TypeRAM && x.Of != "total":
			add(onRAM, x.Amount, bytesOf, m.RAM)
		case x.Type == TypeCPU && x.Of != "total":
			add(onCPU, x.Cores, count, m.CPU)
		case x.Type == TypeDisk && x.Volume != "":
			add(onVolume+x.Volume, x.Free, bytesOf, m.Volumes[x.Volume])
		case x.Type == TypeDisk:
			add(onDisk, x.Free, bytesOf, m.Disk)
		case x.Type == TypeGPU && x.Status != "any":
			got, _, _ := m.choose(x, false)
			cards = append(cards, got...)
		}
	}
	return parts, cards
}

// ---- which is better ----

// candidate is a machine that fits, with what each entry of Prefers says about it.
type candidate struct {
	*Machine
	marks []mark
}

// mark is one machine under one entry. For a wish score is 0 or 1.
type mark struct {
	score float64
	known bool
	text  string // the value, or why a wish is not met
}

// kinds of measurements, which say what a significant difference is.
const (
	share    = iota // percent of the machine, or an amount
	sized           // the same, and the amount is in bytes
	counted         // whole things: one more is a difference
	relative        // compared with the best one
)

var measured = map[string]struct {
	kind int
	what string // "the most …"
}{
	"ramFree": {sized, "memory free"}, "swapFree": {sized, "swap free"}, "cpuFree": {share, "processor free"}, "diskFree": {sized, "disk space free"},
	"diskIOFree": {share, "time of the disk free"}, "networkFree": {share, "network free"}, "gpuFree": {counted, "GPUs free"}, "gpuMemoryFree": {sized, "GPU memory free"},
	"fewestSteps": {counted, "room: the fewest run there"}, "fastest": {relative, "speed: it took the least time there"},
}

func (q *Question) candidate(m *Machine) *candidate {
	c := &candidate{Machine: m}
	for _, w := range q.Prefers {
		if w.Need != nil {
			state, why := q.meets(w.Need, m, false)
			k := mark{known: true, text: why}
			if state == Fits {
				k.score = 1
			}
			c.marks = append(c.marks, k)
			continue
		}
		c.marks = append(c.marks, q.measure(w.Measure, m))
	}
	return c
}

func (q *Question) measure(name string, m *Machine) mark {
	var x Measure
	say := size
	switch name {
	case "ramFree":
		x = m.RAM
		x.Free, _ = m.left(onRAM, x)
	case "swapFree":
		x = m.Swap
	case "cpuFree":
		x, say = m.CPU, cores
		x.Free, _ = m.left(onCPU, x)
	case "diskFree":
		x = m.Disk
		x.Free, _ = m.left(onDisk, x)
	case "diskIOFree":
		x, say = m.DiskIO, func(f float64) string { return fmt.Sprintf("%.0f%%", f) }
	case "networkFree":
		x, say = m.Network, func(f float64) string { return size(f) + "/s" }
	case "gpuMemoryFree": // of the card with the most
		x = Measure{Known: true}
		for _, c := range m.Cards {
			if c.Yours && c.Reason == "" && !c.MemoryFree.Known {
				x = c.MemoryFree
				break
			} else if c.Yours && c.Reason == "" && c.MemoryFree.Free >= x.Free {
				x = c.MemoryFree
			}
		}
	case "gpuFree":
		n := 0
		for i := range m.Cards {
			if c := &m.Cards[i]; c.Yours && c.Reason == "" && m.NoGPU == "" && !m.holds(c) {
				n++
			}
		}
		return mark{score: float64(n), known: true, text: strconv.Itoa(n)}
	case "fewestSteps":
		return mark{score: -float64(len(m.Held)), known: true, text: strconv.Itoa(len(m.Held))}
	case "fastest":
		return mark{score: -m.Took.Seconds(), known: m.Took > 0, text: m.Took.Round(time.Millisecond).String()}
	}
	if !x.Known {
		return mark{text: unknown(x, "how much "+measured[name].what+" there is")}
	}
	x.Free = max(0, x.Free)
	k := mark{score: x.Free, known: true, text: say(x.Free)}
	if q.Options.ResourcesFreeType != "amount" {
		if k.score = 0; x.Total > 0 {
			k.score = 100 * x.Free / x.Total
		}
		k.text = fmt.Sprintf("%.0f%%", k.score)
	}
	return k
}

// tolerance is how far behind the best one counts as equal.
func (q *Question) tolerance(name string, best float64) float64 {
	kind := measured[name].kind
	pct, isPct := percent(cmp.Or(q.Options.Significant, "10%"))
	if !isPct {
		if n, ok := bytesOf(q.Options.Significant); ok && kind == sized {
			return n
		}
		pct = 10 // an amount of bytes says nothing about processors
	}
	switch {
	case kind == counted:
		return 0
	case kind != relative && q.Options.ResourcesFreeType != "amount":
		return pct
	}
	return math.Abs(best) * pct / 100
}

// best is the first of c, why each other one is not, and what the first one is better at.
func (q *Question) best(c []*candidate) (*candidate, map[*candidate]string, string) {
	lost := map[*candidate]string{}
	by := ""
	for i, w := range q.Prefers {
		top := -1
		for j := range c {
			if c[j].marks[i].known && (top < 0 || c[j].marks[i].score > c[top].marks[i].score) {
				top = j
			}
		}
		if top < 0 {
			continue // nobody knows it, so it decides nothing
		}
		first := c[top]
		most := first.marks[i]
		least := most.score
		if w.Need == nil {
			least -= q.tolerance(w.Measure, most.score)
		}
		var in []*candidate
		for _, x := range c {
			k := x.marks[i]
			switch {
			case k.known && k.score >= least, !k.known && w.Measure == "fastest": // it has to be tried once to know
				in = append(in, x)
			case w.Need != nil:
				lost[x] = "Not as preferred: " + lowerFirst(firstOf(k.text, "it does not have it"))
			case !k.known:
				lost[x] = k.text
			default:
				lost[x] = fmt.Sprintf("Less %s: %s, and %s has %s", measured[w.Measure].what, k.text, first.label(), most.text)
				if measured[w.Measure].kind == relative {
					lost[x] = fmt.Sprintf("Slower: it took %s, and on %s %s", k.text, first.label(), most.text)
				} else if w.Measure == "fewestSteps" {
					lost[x] = fmt.Sprintf("%s run there, and on %s %s", k.text, first.label(), most.text)
				}
			}
		}
		if len(in) < len(c) {
			by = "has what is preferred: " + words(w)
			if w.Need == nil {
				by = "has the most " + measured[w.Measure].what
			}
		}
		c = in
	}
	if len(c) == 1 {
		return c[0], lost, by
	}
	win, why, behind := q.even(c)
	for _, x := range c {
		if x != win {
			lost[x] = behind
		}
	}
	return win, lost, why
}

// even picks from machines that are as good.
func (q *Question) even(c []*candidate) (win *candidate, why, behind string) {
	turn := func(a, b *candidate) int { return cmp.Compare(a.Turn, b.Turn) } // what is equal there stays in the order of Match
	switch q.Options.Default {
	case "random":
		dice := func(x *candidate) uint64 {
			h := fnv.New64a()
			_, _ = fmt.Fprintf(h, "%d/%s", q.Seed, x.ID)
			return h.Sum64()
		}
		return slices.MinFunc(c, func(a, b *candidate) int { return cmp.Compare(dice(a), dice(b)) }), "was drawn from those that are as good", "As good, and not drawn"
	case "fewestSteps":
		return slices.MinFunc(c, func(a, b *candidate) int { return cmp.Or(cmp.Compare(len(a.Held), len(b.Held)), turn(a, b)) }),
			"runs the fewest of those that are as good", "As good, and it runs as many or more"
	}
	return slices.MinFunc(c, turn), "has its turn: those that fit are as good", "As good, and its turn comes later"
}

// words is a wish in a few words.
func words(w Wish) string {
	n := w.Need
	if n == nil {
		return w.Measure
	}
	var parts []string
	for _, p := range []string{string(n.Amount), string(n.Cores), n.Arch, string(n.Count), n.Model, string(n.Memory), string(n.Free), n.Kind, n.Below, strings.Join(n.Is, " or "), n.Service, n.Same} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(n.Not) > 0 {
		parts = append(parts, "not "+strings.Join(n.Not, " or "))
	}
	return strings.TrimSpace(n.Type + " " + strings.Join(parts, " "))
}

func size(b float64) string { return humanize.IBytes(uint64(max(0, b))) }

func cores(n float64) string {
	s := strconv.FormatFloat(math.Round(n*10)/10, 'f', -1, 64)
	if s == "1" {
		return s + " core"
	}
	return s + " cores"
}

func lowerFirst(s string) string {
	if len(s) > 1 && s[1] >= 'A' && s[1] <= 'Z' {
		return s // an abbreviation
	}
	return strings.ToLower(s[:min(1, len(s))]) + s[min(1, len(s)):]
}
