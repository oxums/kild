package ql

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

func (c *compiler) staged(s *Staged) (cnode, error) {
	takeBy(s)
	x, err := c.node(s.X)
	if err != nil {
		return nil, err
	}
	n := &stagedNode{x: x}
	t := x.typ()
	for _, st := range s.Stages {
		n.types = append(n.types, t)
		t, err = c.stageType(t, st)
		if err != nil {
			return nil, err
		}
	}
	n.stages, n.t = s.Stages, t
	return n, nil
}

func names(fs []FieldRef) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.String())
	}
	return out
}

// stageType is the type after a stage, or why the stage does not fit.
func (c *compiler) stageType(t typ, st *Stage) (typ, error) {
	bad := func(code, fix, format string, a ...any) (typ, error) {
		return typ{}, errf(code, st.Pos, st.End, fix, format, a...)
	}
	if st.OverAt > 0 {
		return typ{}, &Error{Diags: []Diagnostic{diag("E_WINDOW_ON_STAGE", st.OverAt, st.End, "over belongs to the rollup, before the first |", "Move it onto the rollup: rollup count over 5min | rate.")}}
	}
	if t.kind == KindRows || t.kind == "traces" || t.kind == "spans" {
		d := diag("E_STAGE_TYPE", st.Pos, st.End, "stages work on series, and this query lists rows", "Roll the rows up first: rollup count.")
		d.Fixes = []Fix{{"Count them", replace(c.q, st.Pos-1, st.Pos-1, " rollup count ")}}
		return typ{}, &Error{Diags: []Diagnostic{d}}
	}
	if t.kind == "number" && st.Name != "arith" && st.Name != "to" {
		return bad("E_STAGE_TYPE", "Use the number directly.", "%s does not apply to a plain number", st.Name)
	}
	// regrouping must use labels the input still has
	if t.known {
		have := map[string]bool{}
		for _, l := range t.labels {
			have[l] = true
		}
		for _, f := range append(append([]FieldRef{}, st.By...), st.Without...) {
			if !have[f.String()] && st.Name != "quantile" {
				return typ{}, errf("E_REGROUP_NOT_SUBSET", f.Pos, f.End, "Add it to the rollup's by: rollup … by "+strings.Join(append(append([]string{}, t.labels...), f.String()), ", ")+".",
					"the series no longer carry %s (they have: %s)", f, orNoneList(t.labels))
			}
		}
	}
	keep := func(k string, u Unit) typ {
		out := typ{kind: k, unit: u, labels: t.labels, known: t.known, extracted: t.extracted}
		switch {
		case len(st.By) > 0:
			out.labels, out.known = names(st.By), true
		case len(st.Without) > 0 && t.known:
			drop := map[string]bool{}
			for _, f := range st.Without {
				drop[f.String()] = true
			}
			out.labels = nil
			for _, l := range t.labels {
				if !drop[l] {
					out.labels = append(out.labels, l)
				}
			}
		case len(st.Without) > 0:
		default:
			out.labels, out.known = []string{}, true
		}
		return out
	}
	switch st.Name {
	case "sum", "avg", "min", "max":
		if t.kind == KindHistogram {
			out := keep(KindGauge, t.unit)
			if len(st.By) == 0 && len(st.Without) == 0 {
				out.labels, out.known = t.labels, t.known // extraction per histogram keeps labels
			}
			if st.Name == "sum" {
				out.kind = KindCounter
			}
			out.extracted = st.Name != "sum"
			return out, nil
		}
		if st.Name == "sum" && t.kind == KindGauge {
			fix := "Use avg, min or max."
			if t.extracted {
				fix = "Merge histograms before extracting: | merge | p95."
			}
			return bad("E_SUM_OF_GAUGE", fix, "sum of a gauge adds values that are not amounts")
		}
		if t.extracted && st.Name == "avg" {
			c.warn(diag("W_AGGREGATE_OF_EXTRACTION", st.Pos, st.End, "averaging extracted values (percentiles, means) is not the value of the whole", "Merge the histograms first: | merge | p95."))
		}
		k := t.kind
		if st.Name != "sum" {
			k = KindGauge
		}
		out := keep(k, t.unit)
		out.extracted = t.extracted
		return out, nil
	case "merge":
		if t.kind != KindHistogram {
			return bad("E_MERGE_ON_SCALAR", "Use sum, avg, min or max to combine numbers.", "merge combines histograms, and these are numbers")
		}
		return keep(KindHistogram, t.unit), nil
	case "quantile":
		if len(st.By) > 0 {
			d := diag("E_EXTRACT_GROUPED", st.GroupedAt, st.End, "a percentile is read from each histogram; grouping comes first", "Merge first: | merge by "+strings.Join(names(st.By), ", ")+" | p…")
			pct := st.Q * 100
			pName := "p" + strconv.FormatFloat(pct, 'f', -1, 64)
			if pct != 50 && pct != 75 && pct != 90 && pct != 95 && pct != 99 {
				pName = "quantile(" + strconv.FormatFloat(st.Q, 'f', -1, 64) + ")"
			}
			d.Fixes = []Fix{{"Merge, then extract", replace(c.q, st.Pos, st.End, "merge by "+strings.Join(names(st.By), ", ")+" | "+pName)}}
			return typ{}, &Error{Diags: []Diagnostic{d}}
		}
		if t.kind != KindHistogram {
			return bad("E_STAGE_TYPE", "Roll up a histogram first: rollup histogram(total_duration) | p95.", "percentiles are read from a histogram, and this is a %s", kindName(t.kind))
		}
		out := typ{kind: KindGauge, unit: t.unit, labels: t.labels, known: t.known, extracted: true}
		return out, nil
	case "count":
		if t.kind != KindHistogram {
			return bad("E_STAGE_TYPE", "Use count_series to count series, or rollup count to count events.", "count reads a histogram's events; this is a %s", kindName(t.kind))
		}
		return typ{kind: KindCounter, unit: countUnit("events"), labels: t.labels, known: t.known}, nil
	case "count_series":
		return keep(KindGauge, countUnit("series")), nil
	case "rate":
		if t.kind != KindCounter {
			if strings.HasSuffix(t.unit.String(), "/s") {
				c.warn(diag("W_ALREADY_RATE", st.Pos, st.End, "this is already per second, so rate changes nothing", "Drop | rate."))
				return t, nil
			}
			return bad("E_RATE_ON_NON_COUNTER", "rate counts: rollup count | rate.", "rate needs a counter, and this is a %s", kindName(t.kind))
		}
		per := float64(1)
		perName := "s"
		if st.PerMs > 0 {
			per, perName = float64(st.PerMs)/1000, st.PerName
		}
		out := t
		out.kind, out.unit = KindUpDown, rateUnit(t.unit, per, perName)
		return out, nil
	case "cumsum":
		if t.kind != KindCounter {
			return bad("E_CUMSUM_ON_NON_COUNTER", "Use it after rollup count or sum.", "cumsum needs a counter, and this is a %s", kindName(t.kind))
		}
		out := t
		out.kind = KindUpDown
		return out, nil
	case "to":
		to, _ := lookupUnit(st.Unit)
		from := t.unit
		if from.Dim == "count" && to.Dim == "ratio" || from.Dim != to.Dim && (from.Dim != "" || to.Dim != "ratio") {
			return bad("E_UNIT_NOT_CONVERTIBLE", "Convert within one kind: ms to s, B to GiB, a ratio to %.", "%s cannot be converted to %s", orNone(from.String()), st.Unit)
		}
		out := t
		to.Per, to.PerN = from.Per, from.PerN
		out.unit = to
		return out, nil
	case "arith":
		if t.kind == KindHistogram {
			return bad("E_HIST_IN_ARITH", "Extract a number first: | p95 | * 2.", "arithmetic does not apply to a histogram")
		}
		if (st.Op == '/' || st.Op == '*') && t.unit.Dim == "bytes" && (st.N == 1024 || st.N == 1000 || st.N == 1<<20 || st.N == 1e6) {
			c.warn(diag("W_UNIT_ARITHMETIC", st.Pos, st.End, "this divides the number but the series stays in "+t.unit.Name, "Convert instead: | to KiB."))
		}
		if st.NUnit != "" && (st.Op == '+' || st.Op == '-') {
			u, _ := lookupUnit(st.NUnit)
			if !sameDim(u, Unit{Dim: t.unit.Dim, Per: t.unit.Per}) && t.unit.Dim != "" {
				return bad("E_UNIT_MISMATCH", "Add a value of the same kind.", "%s cannot be added to %s", st.NUnit, orNone(t.unit.String()))
			}
		}
		return t, nil
	case "top", "bottom", "fill":
		return t, nil
	}
	return bad("E_SYNTAX", "", "unknown stage %s", st.Name)
}

func orNoneList(l []string) string {
	if len(l) == 0 {
		return "none"
	}
	return strings.Join(l, ", ")
}

func (c *compiler) binary(b *Binary) (cnode, error) {
	l, err := c.node(b.L)
	if err != nil {
		return nil, err
	}
	r, err := c.node(b.R)
	if err != nil {
		return nil, err
	}
	lt, rt := l.typ(), r.typ()
	for i, t := range []typ{lt, rt} {
		side := b.L
		if i == 1 {
			side = b.R
		}
		s, e := side.span()
		switch t.kind {
		case KindRows, "traces", "spans":
			return nil, errf("E_ROWS_IN_ARITH", s, e, "Roll the rows up first: (http{…} rollup count).", "rows cannot take part in arithmetic")
		case KindHistogram:
			return nil, errf("E_HIST_IN_ARITH", s, e, "Extract a number first: (… | p95).", "a histogram cannot take part in arithmetic")
		}
	}
	if lt.known && rt.known && !subset(lt.labels, rt.labels) && !subset(rt.labels, lt.labels) {
		return nil, errf("E_LABELS_INCOMPATIBLE", b.Pos, b.End, "Group both sides by the same labels.", "the sides cannot be paired: one has %s, the other %s", orNoneList(lt.labels), orNoneList(rt.labels))
	}
	out := typ{kind: KindGauge, known: lt.known && rt.known}
	if out.known {
		out.labels = lt.labels
		if len(rt.labels) > len(lt.labels) {
			out.labels = rt.labels
		}
	}
	switch {
	case lt.kind == "number" && rt.kind == "number":
		out.kind = "number"
	case rt.kind == "number" && (b.Op == '*' || b.Op == '/'):
		out.kind = lt.kind
	case lt.kind == "number" && b.Op == '*':
		out.kind = rt.kind
	}
	switch b.Op {
	case '+', '-':
		if lt.unit.Dim != "" && rt.unit.Dim != "" && !sameDim(lt.unit, rt.unit) && !isConstant(l) && !isConstant(r) {
			return nil, errf("E_UNIT_MISMATCH", b.Pos, b.End, "Add values of the same kind.", "%s and %s cannot be added", orNone(lt.unit.String()), orNone(rt.unit.String()))
		}
		out.unit = lt.unit
		if isConstant(l) {
			out.unit = rt.unit
		}
		if lt.kind != "number" && rt.kind != "number" {
			out.kind = lt.kind
		}
	case '/':
		switch {
		case lt.unit.Dim != "" && lt.unit.Dim == rt.unit.Dim && lt.unit.Per == rt.unit.Per:
			out.unit = Unit{Dim: "ratio", F: 1, Name: "1"}
		case rt.unit.Dim == "" || rt.unit.Dim == "ratio" && rt.kind == "number":
			out.unit = lt.unit
		}
	case '*':
		if rt.unit.Dim == "" || rt.kind == "number" && rt.unit.Dim == "ratio" {
			out.unit = lt.unit
		} else if lt.unit.Dim == "" {
			out.unit = rt.unit
		}
	case '%':
		out.unit = lt.unit
	}
	return &binNode{t: out, op: b.Op, l: l, r: r, pos: b.Pos, end: b.End}, nil
}

func subset(a, b []string) bool {
	have := map[string]bool{}
	for _, x := range b {
		have[x] = true
	}
	for _, x := range a {
		if !have[x] {
			return false
		}
	}
	return true
}

// ---- running stages ----

// applyStage runs one stage on a value of the given (checked) type.
func applyStage(v *value, st *Stage, out typ, g grid) {
	switch st.Name {
	case "sum", "avg", "min", "max":
		if v.kind == KindHistogram {
			hs := v.h
			if len(st.By) > 0 || len(st.Without) > 0 {
				hs = mergeHist(hs, g.n, len(v.bounds), st.By, st.Without)
			}
			v.s = nil
			for _, h := range hs {
				s := newSeries(h.labels, g.n)
				for i := range h.c {
					x := histStat(h.c[i], v.bounds, st.Name)
					if st.Name == "sum" || st.Name == "count" {
						if x == 0 {
							x = nan()
						}
					}
					s.v[i] = x
				}
				v.s = append(v.s, s)
			}
			v.h, v.bounds = nil, nil
			break
		}
		v.s = aggregate(v.s, g.n, st.Name, st.By, st.Without)
	case "merge":
		v.h = mergeHist(v.h, g.n, len(v.bounds), st.By, st.Without)
	case "quantile", "count":
		v.s = nil
		for _, h := range v.h {
			s := newSeries(h.labels, g.n)
			for i := range h.c {
				if st.Name == "count" {
					if x := histStat(h.c[i], v.bounds, "count"); x > 0 {
						s.v[i] = x
					}
					continue
				}
				s.v[i] = quantileOf(h.c[i], v.bounds, st.Q)
			}
			v.s = append(v.s, s)
		}
		v.h, v.bounds = nil, nil
	case "count_series":
		var ones []*series
		for _, s := range v.s {
			o := newSeries(s.labels, g.n)
			for i, x := range s.v {
				if !math.IsNaN(x) {
					o.v[i] = 1
				}
			}
			ones = append(ones, o)
		}
		v.s = aggregate(ones, g.n, "sum", st.By, st.Without)
		if len(v.s) == 0 {
			z := newSeries(map[string]string{}, g.n)
			for i := range z.v {
				z.v[i] = 0
			}
			v.s = []*series{z}
		}
	case "rate":
		if out.kind == v.kind && out.unit == v.unit { // already a rate (W_ALREADY_RATE)
			break
		}
		w := v.windowMs
		if w <= 0 {
			w = g.step
		}
		per := 1.0
		if st.PerMs > 0 {
			per = float64(st.PerMs) / 1000
		}
		f := per / (float64(w) / 1000)
		for _, s := range v.s {
			for i := range s.v {
				s.v[i] *= f
			}
		}
	case "cumsum":
		for _, s := range v.s {
			t := 0.0
			for i, x := range s.v {
				if !math.IsNaN(x) {
					t += x
				}
				s.v[i] = t
			}
		}
	case "to":
		to, _ := lookupUnit(st.Unit)
		from := v.unit
		if from.Dim == "" {
			from = Unit{Dim: "ratio", F: 1}
		}
		for _, s := range v.s {
			for i := range s.v {
				s.v[i] = convert(s.v[i], from, to)
			}
		}
		for i := range v.bounds {
			v.bounds[i].lo = convert(v.bounds[i].lo, from, to)
			v.bounds[i].hi = convert(v.bounds[i].hi, from, to)
		}
		if v.scalar != nil {
			x := convert(*v.scalar, from, to)
			v.scalar = &x
		}
	case "arith":
		n := st.N
		if st.NUnit != "" && (st.Op == '+' || st.Op == '-') && v.unit.Dim != "" {
			u, _ := lookupUnit(st.NUnit)
			n = convert(n, u, v.unit)
		}
		for _, s := range v.s {
			for i := range s.v {
				s.v[i] = arith(st.Op, s.v[i], n)
			}
		}
		if v.scalar != nil {
			x := arith(st.Op, *v.scalar, n)
			v.scalar = &x
		}
	case "top", "bottom":
		k := int(st.N)
		score := map[*series]float64{}
		for _, s := range v.s {
			t, n := 0.0, 0.0
			for _, x := range s.v {
				if !math.IsNaN(x) {
					t, n = t+x, n+1
				}
			}
			score[s] = t / max(n, 1)
		}
		sort.SliceStable(v.s, func(i, j int) bool {
			if st.Name == "top" {
				return score[v.s[i]] > score[v.s[j]]
			}
			return score[v.s[i]] < score[v.s[j]]
		})
		if len(v.s) > k {
			v.s = v.s[:k]
		}
	case "fill":
		for _, s := range v.s {
			for i, x := range s.v {
				if math.IsNaN(x) {
					s.v[i] = st.N
				}
			}
		}
	}
	v.kind, v.unit, v.labels, v.extracted = out.kind, out.unit, out.labels, out.extracted
	if !out.known {
		v.labels = nil
	}
}

func arith(op byte, a, b float64) float64 {
	switch op {
	case '+':
		return a + b
	case '-':
		return a - b
	case '*':
		return a * b
	case '/':
		if b == 0 {
			return nan()
		}
		return a / b
	case '%':
		if b == 0 {
			return nan()
		}
		return math.Mod(a, b)
	}
	return nan()
}
