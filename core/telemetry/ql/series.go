package ql

import (
	"math"
	"sort"
	"strings"
)

// grid is the time axis of a result: n points from start, step apart. A point
// at t covers [t, t+step).
type grid struct {
	start, step int64
	n           int
}

func (g grid) t(i int) int64 { return g.start + int64(i)*g.step }

// index is the point of a timestamp, or -1.
func (g grid) index(t int64) int {
	if t < g.start || g.step <= 0 {
		return -1
	}
	i := int((t - g.start) / g.step)
	if i >= g.n {
		return -1
	}
	return i
}

type series struct {
	labels map[string]string
	v      []float64 // NaN: no data
}

type bucket struct{ lo, hi float64 }

type hseries struct {
	labels map[string]string
	c      [][]float64 // [point][bucket]
}

// value is what an expression evaluates to.
type value struct {
	kind      string
	unit      Unit
	labels    []string // known label names; nil: not known
	s         []*series
	h         []*hseries
	bounds    []bucket
	rows      *Rows
	scalar    *float64
	extracted bool
	windowMs  int64  // the rollup window, for rate
	consumed  bool   // the leaf already applied the stage after it
	stats     *Stats // exact summary of a histogram, when the store gave one
}

// plain is a number without a unit.
func (v *value) plain() bool { return v.scalar != nil && v.unit.Name == "" }

func nan() float64 { return math.NaN() }

func newSeries(labels map[string]string, n int) *series {
	v := make([]float64, n)
	for i := range v {
		v[i] = nan()
	}
	return &series{labels: labels, v: v}
}

func labelKey(l map[string]string, keys []string) string {
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(l[k])
		b.WriteByte(0)
	}
	return b.String()
}

func sortedKeys(l map[string]string) []string {
	ks := make([]string, 0, len(l))
	for k := range l {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// groupKeys are the labels a by/without stage keeps for one series.
func groupKeys(l map[string]string, by, without []FieldRef) []string {
	if len(by) > 0 {
		out := make([]string, 0, len(by))
		for _, f := range by {
			out = append(out, f.String())
		}
		return out
	}
	drop := map[string]bool{}
	for _, f := range without {
		drop[f.String()] = true
	}
	if len(without) == 0 {
		return nil
	}
	var out []string
	for _, k := range sortedKeys(l) {
		if !drop[k] {
			out = append(out, k)
		}
	}
	return out
}

func sub(l map[string]string, keys []string) map[string]string {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := l[k]; ok {
			out[k] = v
		}
	}
	return out
}

// aggregate combines series per point by fn (sum avg min max count), grouped.
func aggregate(ss []*series, n int, fn string, by, without []FieldRef) []*series {
	type acc struct {
		s     *series
		count []float64
	}
	groups := map[string]*acc{}
	var order []string
	for _, s := range ss {
		keys := groupKeys(s.labels, by, without)
		lb := sub(s.labels, keys)
		k := labelKey(lb, sortedKeys(lb))
		a := groups[k]
		if a == nil {
			a = &acc{s: newSeries(lb, n), count: make([]float64, n)}
			groups[k] = a
			order = append(order, k)
		}
		for i, v := range s.v {
			if math.IsNaN(v) {
				continue
			}
			cur := a.s.v[i]
			switch {
			case fn == "count":
				if math.IsNaN(cur) {
					cur = 0
				}
				a.s.v[i] = cur + 1
				continue
			case math.IsNaN(cur):
				a.s.v[i] = v
			case fn == "min":
				a.s.v[i] = min(cur, v)
			case fn == "max":
				a.s.v[i] = max(cur, v)
			default: // sum, avg
				a.s.v[i] = cur + v
			}
			a.count[i]++
		}
	}
	out := make([]*series, 0, len(order))
	for _, k := range order {
		a := groups[k]
		if fn == "avg" {
			for i := range a.s.v {
				if a.count[i] > 0 {
					a.s.v[i] /= a.count[i]
				}
			}
		}
		out = append(out, a.s)
	}
	sortSeries(out)
	return out
}

func sortSeries(ss []*series) {
	sort.SliceStable(ss, func(i, j int) bool {
		return labelKey(ss[i].labels, sortedKeys(ss[i].labels)) < labelKey(ss[j].labels, sortedKeys(ss[j].labels))
	})
}

// mergeHist sums histograms per point, grouped.
func mergeHist(hs []*hseries, n, nb int, by, without []FieldRef) []*hseries {
	groups := map[string]*hseries{}
	var order []string
	for _, h := range hs {
		keys := groupKeys(h.labels, by, without)
		lb := sub(h.labels, keys)
		k := labelKey(lb, sortedKeys(lb))
		g := groups[k]
		if g == nil {
			g = &hseries{labels: lb, c: zeros(n, nb)}
			groups[k] = g
			order = append(order, k)
		}
		for i := range h.c {
			for b, c := range h.c[i] {
				g.c[i][b] += c
			}
		}
	}
	out := make([]*hseries, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k])
	}
	return out
}

func zeros(n, nb int) [][]float64 {
	c := make([][]float64, n)
	for i := range c {
		c[i] = make([]float64, nb)
	}
	return c
}

// quantileOf reads a quantile from bucket counts, interpolating inside the
// bucket on a log scale (buckets grow geometrically), linearly from 0.
func quantileOf(c []float64, bounds []bucket, q float64) float64 {
	total := 0.0
	for _, x := range c {
		total += x
	}
	if total == 0 {
		return nan()
	}
	rank := q * total
	seen := 0.0
	for b, x := range c {
		if x == 0 {
			continue
		}
		if seen+x >= rank {
			f := (rank - seen) / x
			lo, hi := bounds[b].lo, bounds[b].hi
			if math.IsInf(hi, 1) {
				return lo
			}
			if lo > 0 {
				return lo * math.Pow(hi/lo, f)
			}
			return lo + (hi-lo)*f
		}
		seen += x
	}
	return bounds[len(bounds)-1].lo
}

// histStat extracts count, sum (by bucket midpoints), avg, min or max.
func histStat(c []float64, bounds []bucket, fn string) float64 {
	total, sum := 0.0, 0.0
	lo, hi := -1, -1
	for b, x := range c {
		if x == 0 {
			continue
		}
		if lo < 0 {
			lo = b
		}
		hi = b
		total += x
		sum += x * mid(bounds[b])
	}
	if total == 0 {
		if fn == "count" || fn == "sum" {
			return 0
		}
		return nan()
	}
	switch fn {
	case "count":
		return total
	case "sum":
		return sum
	case "min":
		return bounds[lo].lo
	case "max":
		if math.IsInf(bounds[hi].hi, 1) {
			return bounds[hi].lo
		}
		return bounds[hi].hi
	}
	return sum / total
}

func mid(b bucket) float64 {
	switch {
	case math.IsInf(b.hi, 1):
		return b.lo
	case b.lo > 0:
		return math.Sqrt(b.lo * b.hi)
	}
	return b.hi / 2
}

// slide combines k consecutive step values into a trailing window (k = window / step).
func slide(v []float64, k int, fn string) []float64 {
	if k <= 1 {
		return v
	}
	out := make([]float64, len(v)-(k-1))
	for i := range out {
		acc := nan()
		for _, x := range v[i : i+k] {
			if math.IsNaN(x) {
				continue
			}
			switch {
			case math.IsNaN(acc):
				acc = x
			case fn == "min":
				acc = min(acc, x)
			case fn == "max":
				acc = max(acc, x)
			case fn == "first":
			case fn == "last":
				acc = x
			default:
				acc += x
			}
		}
		out[i] = acc
	}
	return out
}
