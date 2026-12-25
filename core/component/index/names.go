package index

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Names that are easy to confuse. Two names with the same fold cannot be told
// apart at a glance and are refused by the index's check; one letter of
// difference only warns there. That split is what the study of typosquats in
// six registries advises (arXiv 2502.20528): distance alone is mostly false alarms.
//
// Names for people (a component's, a publisher's) may hold any letter, so they
// are compared by what they look like, as Unicode's report on confusable names
// does with its skeletons (UTS #39): accents go, letters of other alphabets
// that look Latin become Latin.

var (
	letters = strings.NewReplacer("0", "o", "1", "l", "i", "l", "5", "s", "3", "e", "4", "a", "7", "t", "8", "b", "6", "g", "9", "g", "2", "z")
	pairs   = strings.NewReplacer("rn", "m", "vv", "w", "cl", "d")
	// homoglyphs are the letters outside Latin that look like Latin ones in most fonts, small ones only.
	// shortcut: the everyday ones of Cyrillic, Greek and Latin's own look-alikes, not all of UTS #39; take its table when more turn up.
	homoglyphs = strings.NewReplacer(
		"а", "a", "в", "b", "с", "c", "ԁ", "d", "е", "e", "һ", "h", "н", "h", "і", "i", "ӏ", "i", "ј", "j", "к", "k", "м", "m", "о", "o", "р", "p", "ԛ", "q", "г", "r", "ѕ", "s", "т", "t", "ѵ", "v", "ԝ", "w", "х", "x", "у", "y",
		"α", "a", "β", "b", "ε", "e", "η", "n", "ι", "i", "κ", "k", "ν", "v", "ο", "o", "ρ", "p", "τ", "t", "υ", "u", "χ", "x", "ω", "w",
		"ı", "i", "ɩ", "i", "ł", "l", "ƚ", "l", "ḷ", "l", "đ", "d", "ɗ", "d", "ø", "o", "ɡ", "g", "ĸ", "k", "ƙ", "k", "|", "i", "!", "i", "$", "s", "@", "a")
)

// shape is what a name looks like at a glance, in two spellings: names that share
// either are alike. (Joining alone would tell "officlal", whose cl reads d, from "official".)
type shape struct{ single, joined string }

func skeleton(s string) shape {
	s = strings.ToLower(norm.NFKD.String(s))
	s = homoglyphs.Replace(s)
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) && !blank(r) || unicode.IsNumber(r) {
			return r
		}
		return -1 // accents, spaces, dashes
	}, s)
	return shape{letters.Replace(s), letters.Replace(pairs.Replace(s))}
}

func (a shape) like(b shape) bool {
	return a.single != "" && (a.single == b.single || a.joined == b.joined)
}

// alike reports whether two names read the same at a glance.
func alike(a, b string) bool { return skeleton(a).like(skeleton(b)) }

// blank reports letters and signs that show nothing: a name of them would be
// an empty line on a card (the Hangul filler, Braille's empty cell).
func blank(r rune) bool {
	return r == '\u2800' || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
}

// readable reports whether s has a letter or a digit to call it by.
func readable(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return !blank(r) && (unicode.IsLetter(r) || unicode.IsNumber(r)) })
}

// extras are words that make a name sound official without telling who it is.
var extras = []string{"official", "components", "component", "company", "project", "verified", "index", "store", "team", "corp", "inc", "app", "dev", "hq", "the", "by"}

// PassesForKild reports whether people could take the name for Kild itself:
// "Kild", "K1LD", "Kild Team", "official-kild", "Official". Not "Kild fans of Oslo".
func PassesForKild(name string) bool {
	s := skeleton(name).single
	if s == "" {
		return false
	}
	bare := s
	for _, x := range extras {
		bare = strings.ReplaceAll(bare, skeleton(x).single, "")
	}
	return bare == skeleton("kild").single || bare == "" && strings.Contains(s, skeleton("official").single)
}

// split is an id's kind and name. The kind stays apart: s/minio and b/minio are two things.
func split(id string) (kind, name string) {
	kind, name, _ = strings.Cut(strings.ToLower(id), "/")
	return kind, name
}

// Lookalike finds the id among others that id could be taken for; exact says it is the very same to the eye.
func Lookalike(id string, others []string) (other string, exact bool) {
	kind, name := split(id)
	mine := skeleton(name)
	for _, o := range others {
		if k, n := split(o); o != id && k == kind && mine.like(skeleton(n)) {
			return o, true
		}
	}
	for _, o := range others {
		k, n := split(o)
		theirs := skeleton(n).joined
		if o != id && k == kind && len(mine.joined) >= 5 && len(theirs) >= 5 && oneApart(mine.joined, theirs) {
			return o, false
		}
	}
	return "", false
}

// Named is a component people know: its id and the name on its card.
type Named struct{ ID, Name string }

// lookalikeName finds the component of the same kind whose name reads the same
// as name, by the name on its card or the one in its id. "Caddy" on
// n/webfront is taken for n/caddy, whatever the id says.
func lookalikeName(id, name string, others []Named) string {
	kind, _ := split(id)
	mine := skeleton(name)
	for _, o := range others {
		k, n := split(o.ID)
		if o.ID != id && k == kind && (mine.like(skeleton(o.Name)) || mine.like(skeleton(n))) {
			return o.ID
		}
	}
	return ""
}

func ids(known []Named) []string {
	out := make([]string, len(known))
	for i, k := range known {
		out[i] = k.ID
	}
	return out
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
