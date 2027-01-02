package hostmem

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var sizeRe = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d*)?|\.\d+)\s*(?:([kmgtp])i?)?b?\s*$`)

// ParseSize reads a size that somebody wrote: "1.5GiB", "512 MB", "2g" or a
// number of bytes. Every unit counts in steps of 1024, with and without the i,
// as in the dashboard and in Docker: a limit of 2gb is the 2 GiB that a machine
// is sold with. All of Kild reads sizes with this, so one text means one thing.
func ParseSize(s string) (uint64, bool) {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if m[2] != "" {
		n *= math.Pow(1024, float64(1+strings.Index("kmgtp", strings.ToLower(m[2]))))
	}
	if err != nil || n >= math.MaxInt64 {
		return 0, false
	}
	return uint64(n), true
}
