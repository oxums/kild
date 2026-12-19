package query

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Histogram buckets as VictoriaMetrics and VictoriaLogs' histogram() lay them
// out (docs.victoriametrics.com/victorialogs/logsql/#histogram-stats):
// 18 buckets per power of ten, named "<lower>...<upper>" (vmrange).
const BucketsPerDecade = 18

// VMRange is the bucket of v, as a vmrange name.
func VMRange(v float64) string {
	if v <= 0 || math.IsNaN(v) {
		return "0...1.000e-09"
	}
	i := math.Floor(math.Log10(v) * BucketsPerDecade)
	lo, hi := math.Pow(10, i/BucketsPerDecade), math.Pow(10, (i+1)/BucketsPerDecade)
	if v < lo { // float error at an edge
		i--
		lo, hi = math.Pow(10, i/BucketsPerDecade), lo
	}
	return fmt.Sprintf("%.3e...%.3e", lo, hi)
}

// ParseVMRange reads a vmrange name back into its bounds.
func ParseVMRange(s string) (lo, hi float64, ok bool) {
	a, b, found := strings.Cut(s, "...")
	if !found {
		return 0, 0, false
	}
	lo, err1 := strconv.ParseFloat(a, 64)
	hi, err2 := strconv.ParseFloat(b, 64)
	return lo, hi, err1 == nil && err2 == nil && hi >= lo
}
