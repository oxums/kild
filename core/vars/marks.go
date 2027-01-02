package vars

import (
	"regexp"
	"strings"
)

// A value that is not the same in every replica of a service is stored with a mark
// in its place, also inside other values and files. Whoever starts a replica fills
// it in; everybody else reads what it is for all of them.

// Kinds of marks.
const (
	MarkNode   = "node"   // the name of the node a replica runs on
	MarkDomain = "domain" // the name of the replica itself on the private network
)

// Not a character anybody can write into a variable, and one that Postgres takes in JSON (it refuses \x00).
var markRE = regexp.MustCompile("\x01([a-z]+):([^\x01]*)\x01")

// Mark is a place for a value of each replica. generic is what it is for all of them, "" for nothing.
func Mark(kind, generic string) string { return "\x01" + kind + ":" + generic + "\x01" }

// Fill puts the values of one replica in. of returns "" for a kind it has no value for: then the generic one stays.
func Fill(s string, of func(kind string) string) string {
	if !strings.Contains(s, "\x01") {
		return s
	}
	return markRE.ReplaceAllStringFunc(s, func(m string) string {
		p := markRE.FindStringSubmatch(m)
		if v := of(p[1]); v != "" {
			return v
		}
		return p[2]
	})
}

// Generic is a value as it is for all replicas.
func Generic(s string) string { return Fill(s, func(string) string { return "" }) }
