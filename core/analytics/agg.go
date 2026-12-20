package analytics

import (
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"sort"
)

// ---- HyperLogLog (Flajolet et al. 2007, with HLL++'s sparse form for small sets) ----

const (
	hllP = 12 // 4096 registers: about 1.6% standard error
	hllM = 1 << hllP
)

// sketch estimates distinct visitors. nil means empty.
type sketch []uint8 // hllM registers

func (s *sketch) add(h uint64) {
	if *s == nil {
		*s = make(sketch, hllM)
	}
	idx := h >> (64 - hllP)
	rank := uint8(bits.LeadingZeros64(h<<hllP|1<<(hllP-1)) + 1) // the guard bit caps the rank
	if rank > (*s)[idx] {
		(*s)[idx] = rank
	}
}

func (s *sketch) merge(o sketch) {
	if o == nil {
		return
	}
	if *s == nil {
		*s = make(sketch, hllM)
	}
	for i, r := range o {
		if r > (*s)[i] {
			(*s)[i] = r
		}
	}
}

// estimate is the HyperLogLog estimate, linear counting below 2.5m.
func (s sketch) estimate() float64 {
	if s == nil {
		return 0
	}
	sum, zeros := 0.0, 0
	for _, r := range s {
		sum += math.Ldexp(1, -int(r))
		if r == 0 {
			zeros++
		}
	}
	m := float64(hllM)
	e := 0.7213 / (1 + 1.079/m) * m * m / sum
	if e <= 2.5*m && zeros > 0 {
		return m * math.Log(m/float64(zeros))
	}
	return e
}

// encode is sparse (1, then index uint16 and rank per set register) when
// that is smaller, else dense (2, then the registers).
func (s sketch) encode() []byte {
	if s == nil {
		return nil
	}
	n := 0
	for _, r := range s {
		if r != 0 {
			n++
		}
	}
	if n*3 >= hllM {
		return append([]byte{2}, s...)
	}
	out := make([]byte, 1, 1+n*3)
	out[0] = 1
	for i, r := range s {
		if r != 0 {
			out = binary.BigEndian.AppendUint16(out, uint16(i))
			out = append(out, r)
		}
	}
	return out
}

var errBadBlob = errors.New("analytics: unreadable stored value")

func decodeSketch(b []byte) (sketch, error) {
	if len(b) == 0 {
		return nil, nil
	}
	s := make(sketch, hllM)
	switch b[0] {
	case 2:
		if len(b) != 1+hllM {
			return nil, errBadBlob
		}
		copy(s, b[1:])
	case 1:
		if (len(b)-1)%3 != 0 {
			return nil, errBadBlob
		}
		for i := 1; i < len(b); i += 3 {
			idx := binary.BigEndian.Uint16(b[i:])
			if int(idx) >= hllM {
				return nil, errBadBlob
			}
			s[idx] = b[i+2]
		}
	default:
		return nil, errBadBlob
	}
	return s, nil
}

// ---- latency histogram: bucket i holds durations up to 2^(i/4) ms ----

const histBuckets = 81 // up to 2^20 ms (about 17 minutes); the last holds the rest

func histIndex(ms float64) int {
	if ms <= 1 {
		return 0
	}
	i := int(math.Ceil(4 * math.Log2(ms)))
	return min(i, histBuckets-1)
}

func histUpper(i int) float64 { return math.Exp2(float64(i) / 4) }

type hist []uint64

func (h *hist) add(ms float64) {
	if *h == nil {
		*h = make(hist, histBuckets)
	}
	(*h)[histIndex(ms)]++
}

func (h *hist) merge(o hist) {
	if o == nil {
		return
	}
	if *h == nil {
		*h = make(hist, histBuckets)
	}
	for i, n := range o {
		(*h)[i] += n
	}
}

// quantile estimates q (0..1) by linear interpolation inside its bucket.
func (h hist) quantile(q float64) float64 {
	var total uint64
	for _, n := range h {
		total += n
	}
	if total == 0 {
		return 0
	}
	rank := q * float64(total)
	var seen float64
	for i, n := range h {
		if n == 0 {
			continue
		}
		if seen+float64(n) >= rank {
			lo := 0.0
			if i > 0 {
				lo = histUpper(i - 1)
			}
			return lo + (histUpper(i)-lo)*(rank-seen)/float64(n)
		}
		seen += float64(n)
	}
	return histUpper(len(h) - 1)
}

func (h hist) encode() []byte {
	var out []byte
	for i, n := range h {
		if n != 0 {
			out = binary.AppendUvarint(out, uint64(i))
			out = binary.AppendUvarint(out, n)
		}
	}
	return out
}

func decodeHist(b []byte) (hist, error) {
	if len(b) == 0 {
		return nil, nil
	}
	h := make(hist, histBuckets)
	for len(b) > 0 {
		i, n1 := binary.Uvarint(b)
		if n1 <= 0 || i >= histBuckets {
			return nil, errBadBlob
		}
		c, n2 := binary.Uvarint(b[n1:])
		if n2 <= 0 {
			return nil, errBadBlob
		}
		h[i] += c
		b = b[n1+n2:]
	}
	return h, nil
}

// ---- one service's hour ----

// Dimensions kept per hour, each capped at analytics.rollup.max_keys keys.
const (
	DimPath     = "path"
	DimReferrer = "referrer"
	DimCountry  = "country"
	DimStatus   = "status"
	DimUA       = "ua"
	DimFiltered = "filtered" // the preset or rule that kept a request out
)

var dims = []string{DimPath, DimReferrer, DimCountry, DimStatus, DimUA, DimFiltered}

// Other is the key past the cap.
const Other = "(other)"

// agg is one service's hour: what is written whole on every flush.
type agg struct {
	env        string
	requests   int64 // counted
	filtered   int64 // kept out by the filters
	s2, s3, s4 int64 // status classes of counted requests (5xx: s5)
	s5         int64
	bytesOut   int64
	unhashed   int64 // counted requests with no usable address: no visitor
	lat        hist
	vis        sketch
	dims       map[string]map[string]int64

	dirty bool // changed since the last good write
	fails int  // flushes that failed in a row
}

func newAgg(env string) *agg { return &agg{env: env, dims: map[string]map[string]int64{}} }

// bump adds n to a dimension key, past maxKeys new keys go to Other.
func (a *agg) bump(dim, key string, n int64, maxKeys int) {
	m := a.dims[dim]
	if m == nil {
		m = map[string]int64{}
		a.dims[dim] = m
	}
	if _, ok := m[key]; !ok && key != Other && len(m) >= maxKeys {
		key = Other
	}
	m[key] += n
}

func (a *agg) merge(o *agg, maxKeys int) {
	a.requests += o.requests
	a.filtered += o.filtered
	a.s2, a.s3, a.s4, a.s5 = a.s2+o.s2, a.s3+o.s3, a.s4+o.s4, a.s5+o.s5
	a.bytesOut += o.bytesOut
	a.unhashed += o.unhashed
	a.lat.merge(o.lat)
	a.vis.merge(o.vis)
	for d, m := range o.dims {
		// Largest keys first, so the cap keeps the ones that matter.
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return m[keys[i]] > m[keys[j]] || m[keys[i]] == m[keys[j]] && keys[i] < keys[j] })
		for _, k := range keys {
			a.bump(d, k, m[k], maxKeys)
		}
	}
}

func (a *agg) empty() bool { return a.requests == 0 && a.filtered == 0 }
