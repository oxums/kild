package kit

import "slices"

// Scale is every effort level Kild knows, lowest first. Kild's common scale
// is low, medium, high, xhigh, max; providers add none and minimal.
var Scale = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// MapEffort turns a requested effort into one of native (lowest first): the
// same value when native has it, else the nearest on Scale (ties go up).
// An empty request stays empty; with no native levels it is passed as is.
func MapEffort(want string, native []string) string {
	if want == "" || len(native) == 0 || slices.Contains(native, want) {
		return want
	}
	w := slices.Index(Scale, want)
	if w < 0 {
		return want // a provider-specific value: let the provider judge it
	}
	best, bestD := "", len(Scale)+1
	for _, n := range native {
		i := slices.Index(Scale, n)
		if i < 0 {
			continue
		}
		d := i - w
		if d < 0 {
			d = -d*2 + 1 // prefer going up on a tie
		} else {
			d *= 2
		}
		if d < bestD {
			best, bestD = n, d
		}
	}
	if best == "" {
		return want
	}
	return best
}
