package layers

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Rule says how long layers are kept. The first rule that fits a layer counts.
type Rule struct {
	ID string `json:"id"`
	// Never: the layers it fits are never deleted. With a step it is a pin:
	// only the newest layer of that step, so that a pin outlives a rebuild and
	// does not keep every older version.
	Never bool `json:"never,omitempty"`

	Kind     Kind   `json:"kind,omitempty" enum:"base,system,deps,folder,app,source,own"` // what it fits; empty: any
	Project  string `json:"project,omitempty"`                                            // by id
	Service  string `json:"service,omitempty"`                                            // by id
	Step     string `json:"step,omitempty"`                                               // as Layer.Step gives it
	Previews bool   `json:"previews,omitempty"`
	Machine  string `json:"machine,omitempty"`

	Hours      int64 `json:"hours,omitempty"`      // keep for this long after the last use; 0: no matter how long
	MaxBytes   int64 `json:"maxBytes,omitempty"`   // and together up to this; 0: no limit
	PerProject bool  `json:"perProject,omitempty"` // maxBytes is for each project

	// Rest: not somebody's rule but a project's age for everything no rule fits.
	Rest bool `json:"-"`
}

// Limit is how much one kind of layer may take, on each machine, whatever the
// rules say. Project "" is all projects together.
type Limit struct {
	Project string
	Kind    Kind
	Bytes   int64
}

// Policy is everything that decides about one server's layers.
type Policy struct {
	Rules    []Rule // projects' first, then the server's
	Limits   []Limit
	MaxAge   time.Duration // layers no rule fits; 0: no matter how long
	MaxBytes int64         // each machine; 0: no limit; -1: the builder's own, for each cache (Set.Limit)
	MinFree  int64         // free disk space BuildKit keeps by itself, even against the rules
}

// maxRules keeps a sweep fast and the page readable.
const maxRules = 200

// CheckRules validates the setting cache.rules.
func CheckRules(s string) error {
	var rs []Rule
	if s == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(s), &rs); err != nil {
		return fmt.Errorf(`want a list of rules such as [{"id": "deps", "kind": "deps", "hours": 1440}]: %w`, err)
	}
	return ValidRules(rs)
}

// ValidRules says what is wrong with rules.
func ValidRules(rs []Rule) error {
	if len(rs) > maxRules {
		return fmt.Errorf("%d rules are more than the %d Kild takes. Put several into one", len(rs), maxRules)
	}
	ids := map[string]bool{}
	for i, r := range rs {
		n := i + 1
		switch {
		case r.ID == "":
			return fmt.Errorf("rule %d has no id. Give each rule a short name of its own", n)
		case ids[r.ID]:
			return fmt.Errorf("two rules have the id %q. Give each its own", r.ID)
		case r.Kind != "" && !r.Kind.Valid():
			return fmt.Errorf("rule %d: %q is not a kind of layer. Use one of %v", n, r.Kind, Kinds)
		case r.Hours < 0 || r.MaxBytes < 0:
			return fmt.Errorf("rule %d: a time or a size cannot be negative", n)
		case r.Hours > int64(100*365*24):
			return fmt.Errorf("rule %d: %d hours are more than 100 years. Use a rule that never deletes", n, r.Hours)
		case r.Never && (r.Hours > 0 || r.MaxBytes > 0):
			return fmt.Errorf("rule %d never deletes and has a limit too. Take one of them out", n)
		case !r.Never && r.Hours == 0 && r.MaxBytes == 0:
			return fmt.Errorf("rule %d says neither how long nor how much. Set hours, maxBytes or never", n)
		case r.Step != "" && r.Service == "":
			return fmt.Errorf("rule %d is for a step and does not say of which service. Set service", n)
		}
		ids[r.ID] = true
	}
	return nil
}

// ParseLimits reads the setting cache.limits: {"deps": 21474836480}.
func ParseLimits(s string) (map[Kind]int64, error) {
	m := map[Kind]int64{}
	if s == "" {
		return m, nil
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf(`want bytes by kind, such as {"deps": 21474836480}: %w`, err)
	}
	for k, v := range m {
		if !k.Valid() {
			return nil, fmt.Errorf("%q is not a kind of layer. Use one of %v", k, Kinds)
		}
		if v < 0 {
			return nil, errors.New("a limit cannot be negative")
		}
	}
	return m, nil
}

// Verdict is what the policy says about one layer.
type Verdict struct {
	Never   bool
	Pinned  bool      // by a rule for its own step
	Rule    int       // index into Policy.Rules, -1: none fits
	Expires time.Time // by its own rule; zero: age does not delete it
	// Goes is when its age really deletes it, given what it stands on and what
	// stands on it (see schedule). Zero: never.
	Goes    time.Time
	project string // for a limit per project
}

// Judge finds the rule of every layer of s, by its index. A layer that several
// services use stays as long as the one that wants it longest says.
func (p *Policy) Judge(s *Set) []Verdict {
	pinned := map[string]int{} // rule and step → the newest layer
	for i, l := range s.Layers {
		for ri := range p.Rules {
			r := &p.Rules[ri]
			if !r.Never || r.Step == "" || !r.fits(s, l) {
				continue
			}
			// The one in use, which is not the newest made after a change was taken back.
			if j, ok := pinned[r.ID]; !ok || cmp.Or(l.Used.Compare(s.Layers[j].Used), l.Created.Compare(s.Layers[j].Created)) > 0 {
				pinned[r.ID] = i
			}
		}
	}
	out := make([]Verdict, len(s.Layers))
	for i, l := range s.Layers {
		owners := l.Owners
		if len(owners) == 0 {
			owners = []Use{{}}
		}
		for n, u := range owners {
			v := p.judge(s, l, i, u.Owner, pinned)
			if n == 0 || v.longer(out[i]) {
				out[i] = v
			}
		}
	}
	p.schedule(s, out)
	return out
}

// schedule works out Goes. BuildKit cannot delete a layer while another stands
// on it, so the two go together: a layer waits for what stands on it when that
// has a rule of its own, and what only the rest's age is for goes with the layer
// it stands on. Otherwise "dependencies for 14 days" would delete nothing, as
// there is always a step on top of them.
func (p *Policy) schedule(s *Set, vs []Verdict) {
	forever := time.Unix(1<<40, 0)
	own := func(i int) time.Time {
		if vs[i].Never || vs[i].Expires.IsZero() {
			return forever
		}
		return vs[i].Expires
	}
	rest := func(i int) bool { return vs[i].Rule < 0 || p.Rules[vs[i].Rule].Rest }
	wait := make([]time.Time, len(s.Layers)) // what stands on it wants it until then
	for _, i := range s.order {
		w := wait[i]
		if !rest(i) {
			w = later(w, own(i))
		}
		for _, j := range s.Layers[i].below {
			wait[j] = later(wait[j], w)
		}
	}
	for _, i := range slices.Backward(s.order) {
		t := own(i)
		if rest(i) {
			for _, j := range s.Layers[i].below {
				if g := cmp.Or(vs[j].Goes, forever); g.Before(t) {
					t = g
				}
			}
		}
		if t = later(t, wait[i]); t.Before(forever) {
			vs[i].Goes = t
		}
	}
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (v Verdict) longer(o Verdict) bool {
	if v.Never != o.Never {
		return v.Never
	}
	if v.Expires.IsZero() != o.Expires.IsZero() {
		return v.Expires.IsZero()
	}
	return v.Expires.After(o.Expires)
}

func (p *Policy) judge(s *Set, l *Layer, i int, o Owner, pinned map[string]int) Verdict {
	for ri := range p.Rules {
		r := &p.Rules[ri]
		if !r.fit(s, l, o) {
			continue
		}
		if r.Never && r.Step != "" && pinned[r.ID] != i {
			continue
		}
		v := Verdict{Never: r.Never, Pinned: r.Never && r.Step != "", Rule: ri, project: o.Project()}
		if r.Hours > 0 {
			v.Expires = l.Used.Add(time.Duration(r.Hours) * time.Hour)
		}
		return v
	}
	v := Verdict{Rule: -1}
	if p.MaxAge > 0 {
		v.Expires = l.Used.Add(p.MaxAge)
	}
	return v
}

func (r *Rule) fits(s *Set, l *Layer) bool {
	return slices.ContainsFunc(l.Owners, func(u Use) bool { return r.fit(s, l, u.Owner) })
}

func (r *Rule) fit(s *Set, l *Layer, o Owner) bool {
	return (r.Kind == "" || r.Kind == l.Kind) &&
		(r.Machine == "" || r.Machine == s.Machine) &&
		(r.Project == "" || r.Project == o.Project()) &&
		(r.Service == "" || r.Service == o.Service()) &&
		(!r.Previews || o.Preview()) &&
		(r.Step == "" || r.Step == l.Step())
}

// Step is what rules call the layer: its command, or the folder it is.
func (l *Layer) Step() string { return cmp.Or(Parse(l.Description).Folder, l.Command) }

// Why a layer stays.
const (
	StayBusy  = "busy"  // a build uses it
	StayRule  = "rule"  // a rule or a pin says never
	StayBelow = "below" // a layer that stays stands on it
)

// Plan is what a clean-up would do.
type Plan struct {
	Go   []*Layer // in the order BuildKit has to delete them
	Stay []Stay
}

// Stay is a layer that was asked for and stays.
type Stay struct {
	Layer *Layer
	Why   string
	Rule  int // for StayRule
}

// Bytes is what the plan frees.
func (p *Plan) Bytes() (n int64) {
	for _, l := range p.Go {
		n += l.Size
	}
	return n
}

// Plan works out what deleting the layers want picks would take. above also
// takes all that stands on them, which cannot stay without them.
func (s *Set) Plan(p *Policy, above bool, want func(*Layer) bool) Plan {
	var out Plan
	asked, gone := make([]bool, len(s.Layers)), make([]bool, len(s.Layers))
	verdicts := p.Judge(s)
	for _, i := range s.order {
		asked[i] = want(s.Layers[i])
	}
	if above {
		for i, l := range s.Layers {
			if asked[i] {
				for _, a := range s.Above(l) {
					asked[s.byID[a.ID]] = true
				}
			}
		}
	}
	// What stands on a layer comes before the layer, also when the times are the same.
	for _, i := range s.order {
		l := s.Layers[i]
		if !asked[i] {
			continue
		}
		switch {
		case l.InUse:
			out.Stay = append(out.Stay, Stay{Layer: l, Why: StayBusy, Rule: -1})
		case verdicts[i].Never:
			out.Stay = append(out.Stay, Stay{Layer: l, Why: StayRule, Rule: verdicts[i].Rule})
		case s.carries(l, gone):
			why := StayBelow
			if l.Busy {
				why = StayBusy
			}
			out.Stay = append(out.Stay, Stay{Layer: l, Why: why, Rule: -1})
		default:
			gone[i] = true
			out.Go = append(out.Go, l)
		}
	}
	return out
}

// carries: something that is not gone stands on l.
func (s *Set) carries(l *Layer, gone []bool) bool {
	return slices.ContainsFunc(l.above, func(i int) bool { return !gone[i] })
}

// Held marks the layers no policy may delete now: a build uses them, a rule
// says never, or such a layer stands on them.
func (s *Set) Held(verdicts []Verdict) []bool {
	out := make([]bool, len(s.Layers))
	for _, i := range s.order { // what stands on a layer comes before the layer
		out[i] = out[i] || s.Layers[i].InUse || verdicts[i].Never
		for _, j := range s.Layers[i].below {
			out[j] = out[j] || out[i]
		}
	}
	return out
}

// Sweep is what the policy deletes now, in BuildKit's order, for each of sets.
// Limits are for a machine, so the caches of one count together.
func Sweep(p *Policy, sets []*Set, now time.Time) [][]*Layer {
	type layer struct {
		*Layer
		Verdict
		set        int
		held, gone bool
	}
	out := make([][]*Layer, len(sets))
	var all []*layer
	at := make([]int, len(sets)) // where a set's layers begin in all
	machines := map[string][]*layer{}
	for n, s := range sets {
		at[n] = len(all)
		verdicts := p.Judge(s)
		held := s.Held(verdicts)
		for i, l := range s.Layers {
			all = append(all, &layer{Layer: l, Verdict: verdicts[i], set: n, held: held[i] || s.Locked})
		}
		for _, i := range s.order {
			machines[s.Machine] = append(machines[s.Machine], all[at[n]+i])
		}
	}
	// drop takes a layer with all that stands on it, which cannot stay without it.
	var drop func(l *layer, took func(*layer))
	drop = func(l *layer, took func(*layer)) {
		if l.gone || l.held {
			return
		}
		for _, i := range l.above {
			drop(all[at[l.set]+i], took)
		}
		l.gone = true
		out[l.set] = append(out[l.set], l.Layer)
		took(l)
	}
	for machine, order := range machines {
		slices.SortStableFunc(order, func(a, b *layer) int { return cmp.Or(a.Used.Compare(b.Used), cmp.Compare(a.depth, b.depth)) })
		for _, l := range order {
			if !l.Goes.IsZero() && !l.Goes.After(now) {
				drop(l, func(*layer) {})
			}
		}
		// A group that takes more than it may loses what was unused longest.
		shrink := func(limit int64, in func(*layer) bool) {
			var sum int64
			for _, l := range order {
				if !l.gone && in(l) {
					sum += l.Size
				}
			}
			for _, l := range order {
				if sum <= limit {
					return
				}
				if in(l) {
					drop(l, func(l *layer) {
						if in(l) {
							sum -= l.Size
						}
					})
				}
			}
		}
		for ri, r := range p.Rules {
			if r.MaxBytes == 0 {
				continue
			}
			// What a project's rule may keep does not count what others use too.
			in := func(l *layer) bool { return l.Rule == ri && (r.Project == "" || l.onlyOf(r.Project)) }
			if !r.PerProject {
				shrink(r.MaxBytes, in)
				continue
			}
			groups := map[string]bool{}
			for _, l := range order {
				if in(l) {
					groups[l.project] = true
				}
			}
			for pr := range groups {
				shrink(r.MaxBytes, func(l *layer) bool { return in(l) && l.project == pr })
			}
		}
		for _, lim := range p.Limits {
			if lim.Bytes > 0 {
				shrink(lim.Bytes, func(l *layer) bool { return l.Kind == lim.Kind && (lim.Project == "" || l.onlyOf(lim.Project)) })
			}
		}
		if p.MaxBytes > 0 {
			shrink(p.MaxBytes, func(*layer) bool { return true })
		}
		for n, s := range sets {
			if p.MaxBytes < 0 && s.Limit > 0 && s.Machine == machine {
				shrink(s.Limit, func(l *layer) bool { return l.set == n })
			}
		}
	}
	return out
}

// onlyOf: a project's own limit must not take what another project uses too.
func (l *Layer) onlyOf(project string) bool {
	return len(l.Owners) > 0 && !slices.ContainsFunc(l.Owners, func(u Use) bool { return u.Owner.Project() != project })
}

// GC is one entry of BuildKit's gcpolicy.
type GC struct {
	Filters []string
	KeepFor time.Duration
	All     bool
	MaxUsed int64
	MinFree int64
}

// BuildKit's types by the kinds that can have them.
var byType = []struct {
	types []string
	kinds []Kind
}{
	{[]string{typeFolder}, []Kind{Folder}},
	{[]string{typeLocal, typeGit}, []Kind{Source}},
	{[]string{typeRegular}, []Kind{Base, System, Deps, App, Source}},
}

const noLimit = 1 << 60

// GC is the part of the policy BuildKit can do by itself, so that it holds
// while Kild does not run. BuildKit knows types and ages and not kinds,
// projects or services, and its size limits are always for the whole cache. So
// it only gets what is true for every layer of a type, and Sweep does the rest.
// It is never empty: without a policy of ours BuildKit has its own, which
// deletes build folders after 48 hours.
func (p *Policy) GC() []GC {
	var out []GC
	for _, t := range byType {
		if keep := p.longest(t.kinds); keep > 0 {
			var f []string
			for _, n := range t.types {
				f = append(f, "type=="+n)
			}
			out = append(out, GC{Filters: f, KeepFor: keep})
		}
	}
	if p.MaxBytes != 0 && !slices.ContainsFunc(p.Rules, func(r Rule) bool { return r.Never }) {
		out = append(out, GC{All: true, MaxUsed: p.MaxBytes})
	}
	// With a free-space limit alone BuildKit takes the size of the cache itself as
	// the most it may have, and each run deletes one layer, pins too
	// (calculateKeepBytes in cache/manager.go). A limit nothing reaches prevents it.
	return append(out, GC{All: true, MaxUsed: noLimit, MinFree: max(1, p.MinFree)})
}

// longest is the time after which every layer of these kinds is gone, 0 when
// one may stay for good.
func (p *Policy) longest(kinds []Kind) time.Duration {
	if p.MaxAge == 0 {
		return 0
	}
	most := p.MaxAge
	for _, r := range p.Rules {
		if r.Kind != "" && !slices.Contains(kinds, r.Kind) {
			continue
		}
		if r.Never || r.Hours == 0 {
			return 0
		}
		most = max(most, time.Duration(r.Hours)*time.Hour)
	}
	return most
}
