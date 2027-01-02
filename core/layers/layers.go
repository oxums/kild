package layers

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Record is one entry of BuildKit's cache, as `buildctl du` reports it, with
// the services whose builds used it.
type Record struct {
	ID          string    `json:"id"`
	Parents     []string  `json:"parents,omitempty"`
	Size        int64     `json:"size"`
	Created     time.Time `json:"createdAt"`
	LastUsed    time.Time `json:"lastUsedAt"` // zero: never since it was made
	Uses        int       `json:"usageCount,omitempty"`
	InUse       bool      `json:"inUse,omitempty"`
	Type        string    `json:"recordType"`
	Description string    `json:"description,omitempty"`
	Owners      []Use     `json:"owners,omitempty"`
	// Mixed: somebody else may have used it too, and nothing says so for sure:
	// builds of several services ran at that time, or one took over what stands on
	// it. It stays so for good.
	Mixed bool `json:"mixed,omitempty"`
}

// Use is a service that used a record, and its last build that did.
type Use struct {
	Owner Owner     `json:"owner"`
	Build string    `json:"build"`
	At    time.Time `json:"at"`
	Key   string    `json:"key,omitempty"`  // the key of its own that the build had (D481)
	Open  bool      `json:"open,omitempty"` // Build.Open
}

// OnlyOf reports whether nobody but the owners that are says may have used the
// record: what somebody used without being known for it is never theirs alone.
func (r *Record) OnlyOf(is func(Owner) bool) bool {
	if r.Mixed || len(r.Owners) == 0 || slices.ContainsFunc(r.Owners, func(u Use) bool { return !is(u.Owner) }) {
		return false
	}
	return !slices.ContainsFunc([]time.Time{r.LastUsed, r.Created}, func(t time.Time) bool {
		return !slices.ContainsFunc(r.Owners, func(u Use) bool { return !t.After(u.At) })
	})
}

// IsRun: a command made it, or it is a folder one mounts. A key of its own
// changes only these: what COPY and FROM make is found by its content.
func (r *Record) IsRun() bool { return fromExec.MatchString(r.Description) }

// Stale are the layers that b and the builds after it have no use for, in
// BuildKit's order: only its service used them, before b began, and last with
// another key, which is not greater than before. So a build that began with an
// older key, or before the cache was shared again, leaves those of a newer one.
func (s *Set) Stale(b *Build, before string) []*Layer {
	if b.Owner == "" || before == "" {
		return nil
	}
	return s.Plan(&Policy{}, false, func(l *Layer) bool {
		return l.Kind != Own && !l.Busy && l.OnlyOf(func(o Owner) bool { return o == b.Owner }) &&
			l.Owners[0].Key != b.Key && l.Owners[0].Key <= before && l.Owners[0].At.Before(b.Start)
	}).Go
}

// Alone are the layers that only the service of b used, in BuildKit's order.
func (s *Set) Alone(b *Build) []*Layer {
	if b.Owner == "" {
		return nil
	}
	return s.Plan(&Policy{}, false, func(l *Layer) bool {
		return l.Kind != Own && !l.Busy && l.OnlyOf(func(o Owner) bool { return o == b.Owner })
	}).Go
}

// Owner is what a build was for: "project/environment/service", with "/p" for a preview.
type Owner string

// NewOwner names one.
func NewOwner(project, environment, service string, preview bool) Owner {
	o := project + "/" + environment + "/" + service
	if preview {
		o += "/p"
	}
	return Owner(o)
}

func (o Owner) part(i int) string {
	if p := strings.Split(string(o), "/"); i < len(p) {
		return p[i]
	}
	return ""
}

func (o Owner) Project() string     { return o.part(0) }
func (o Owner) Environment() string { return o.part(1) }
func (o Owner) Service() string     { return o.part(2) }
func (o Owner) Preview() bool       { return o.part(3) == "p" }

// Layer is a record with what follows from the others.
type Layer struct {
	Record
	Kind    Kind
	Command string
	// Used is the last use of it or of anything on top of it. A fully reused
	// build touches only its last layer, and all of them are needed.
	Used time.Time
	Busy bool // a build uses it, or something on top of it, right now

	below, above []int
	depth        int
}

// Set is the content of one cache.
type Set struct {
	Machine string
	Limit   int64 // what its builder lets it take, 0: not known
	Locked  bool  // nothing of it can be deleted now; it still counts for limits
	Layers  []*Layer
	byID    map[string]int
	order   []int // the longest unused first, and what stands on a layer before the layer
}

// NewSet joins records to each other. now stands in for a time that is missing.
func NewSet(machine string, records []Record, kinds Table, now time.Time) *Set {
	s := &Set{Machine: machine, Layers: make([]*Layer, len(records)), byID: make(map[string]int, len(records))}
	for i, r := range records {
		used := r.LastUsed
		if used.IsZero() {
			used = r.Created
		}
		if used.IsZero() {
			used = now
		}
		s.Layers[i] = &Layer{Record: r, Kind: kinds.Of(r.Type, r.Description), Command: Parse(r.Description).Command, Used: used, Busy: r.InUse}
		s.byID[r.ID] = i
	}
	for i, l := range s.Layers {
		for _, p := range l.Parents {
			if j, ok := s.byID[p]; ok && j != i {
				l.below = append(l.below, j)
				s.Layers[j].above = append(s.Layers[j].above, i)
			}
		}
	}
	// From the top down, each layer after all that stand on it.
	open := make([]int, len(s.Layers))
	var queue []int
	for i, l := range s.Layers {
		if open[i] = len(l.above); open[i] == 0 {
			queue = append(queue, i)
		}
	}
	for n := 0; n < len(queue); n++ {
		l := s.Layers[queue[n]]
		for _, j := range l.below {
			b := s.Layers[j]
			if l.Used.After(b.Used) {
				b.Used = l.Used
			}
			b.Busy = b.Busy || l.Busy
			b.depth = max(b.depth, l.depth+1)
			if open[j]--; open[j] == 0 {
				queue = append(queue, j)
			}
		}
	}
	s.order = queue // a record in a circle, which BuildKit cannot make, is left out and never deleted
	slices.SortStableFunc(s.order, func(a, b int) int {
		x, y := s.Layers[a], s.Layers[b]
		return cmp.Or(x.Used.Compare(y.Used), cmp.Compare(x.depth, y.depth))
	})
	return s
}

// Get finds a layer.
func (s *Set) Get(id string) *Layer {
	if i, ok := s.byID[id]; ok {
		return s.Layers[i]
	}
	return nil
}

// Below is what l stands on, the nearest first.
func (s *Set) Below(l *Layer) []*Layer { return s.walk(l, func(l *Layer) []int { return l.below }) }

// Above is what stands on l.
func (s *Set) Above(l *Layer) []*Layer { return s.walk(l, func(l *Layer) []int { return l.above }) }

func (s *Set) walk(l *Layer, next func(*Layer) []int) []*Layer {
	var out []*Layer
	seen := map[*Layer]bool{l: true}
	for queue := []*Layer{l}; len(queue) > 0; queue = queue[1:] {
		for _, i := range next(queue[0]) {
			if n := s.Layers[i]; !seen[n] {
				seen[n] = true
				out, queue = append(out, n), append(queue, n)
			}
		}
	}
	return out
}

// Bytes is the size of the whole cache, every record once.
func (s *Set) Bytes() (n int64) {
	for _, l := range s.Layers {
		n += l.Size
	}
	return n
}
