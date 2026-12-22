package index

import "strings"

// Names that are easy to confuse. Two names with the same fold cannot be told
// apart at a glance and are refused by the index's check; one letter of
// difference only warns there. That split is what the study of typosquats in
// six registries advises (arXiv 2502.20528): distance alone is mostly false alarms.

var folds = strings.NewReplacer("-", "", "_", "", ".", "", "rn", "m", "vv", "w", "cl", "d",
	"0", "o", "1", "l", "i", "l", "5", "s", "3", "e", "4", "a", "7", "t", "8", "b", "6", "g", "9", "g", "2", "z")

// fold is what a name looks like at a glance. The kind stays: s/minio and b/minio are two things.
func fold(id string) string {
	kind, name, _ := strings.Cut(strings.ToLower(id), "/")
	return kind + "/" + folds.Replace(name)
}

// Lookalike finds the id among others that id could be taken for; exact says it is the very same to the eye.
func Lookalike(id string, others []string) (other string, exact bool) {
	f := fold(id)
	for _, o := range others {
		if o != id && fold(o) == f {
			return o, true
		}
	}
	kind, name, _ := strings.Cut(f, "/")
	for _, o := range others {
		k, n, _ := strings.Cut(fold(o), "/")
		if o != id && k == kind && len(name) >= 5 && len(n) >= 5 && oneApart(name, n) {
			return o, false
		}
	}
	return "", false
}

// oneApart: one letter added, removed, changed, or two neighbours swapped.
func oneApart(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	switch len(b) - len(a) {
	case 0:
		return i < len(a) && (a[i+1:] == b[i+1:] || i+1 < len(a) && a[i] == b[i+1] && a[i+1] == b[i] && a[i+2:] == b[i+2:])
	case 1:
		return a[i:] == b[i+1:]
	}
	return false
}
