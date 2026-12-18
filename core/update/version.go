package update

import (
	"strconv"
	"strings"
)

// Version is a parsed semantic version (semver.org 2.0): 1.2.3-beta.1+abc.
type Version struct {
	Major, Minor, Patch int
	Pre                 []string // dot-separated prerelease identifiers; empty for a release
	Raw                 string   // as given, without a leading v or build metadata
}

// ParseVersion reads "v1.2.3", "1.2.3-rc.1" or "1.2.3+commit". ok is false for
// anything else, including the "dev" of a local build.
func ParseVersion(s string) (Version, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	s, _, _ = strings.Cut(s, "+")
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 || hasPre && pre == "" {
		return Version{}, false
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || p != strconv.Itoa(v) {
			return Version{}, false
		}
		n[i] = v
	}
	v := Version{Major: n[0], Minor: n[1], Patch: n[2], Raw: s}
	if hasPre {
		v.Pre = strings.Split(pre, ".")
	}
	return v, true
}

func (v Version) String() string { return v.Raw }

// Prerelease reports whether v carries a prerelease tag (beta, rc, nightly).
func (v Version) Prerelease() bool { return len(v.Pre) > 0 }

// Channel is the release channel a version belongs to: nightly, beta or stable.
func (v Version) Channel() string {
	if !v.Prerelease() {
		return "stable"
	}
	if v.Pre[0] == "nightly" || strings.HasPrefix(v.Pre[0], "nightly") {
		return "nightly"
	}
	return "beta"
}

// Compare returns -1, 0 or 1 by semver precedence (build metadata ignored).
func (v Version) Compare(o Version) int {
	for _, d := range [3]int{v.Major - o.Major, v.Minor - o.Minor, v.Patch - o.Patch} {
		if d != 0 {
			return sign(d)
		}
	}
	switch {
	case len(v.Pre) == 0 && len(o.Pre) == 0:
		return 0
	case len(v.Pre) == 0:
		return 1 // a release outranks its prereleases
	case len(o.Pre) == 0:
		return -1
	}
	for i := 0; i < len(v.Pre) && i < len(o.Pre); i++ {
		a, b := v.Pre[i], o.Pre[i]
		an, aerr := strconv.Atoi(a)
		bn, berr := strconv.Atoi(b)
		switch {
		case aerr == nil && berr == nil:
			if an != bn {
				return sign(an - bn)
			}
		case aerr == nil:
			return -1 // numeric identifiers sort before alphanumeric ones
		case berr == nil:
			return 1
		default:
			if c := strings.Compare(a, b); c != 0 {
				return c
			}
		}
	}
	return sign(len(v.Pre) - len(o.Pre))
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// channelAllows reports whether a release of channel rel may be offered to a
// host following channel want. Like Chrome's channels, a less stable channel
// also gets the more stable releases when they are newer: beta sees stable,
// nightly sees everything.
// AutoAllows says whether update.auto mode lets the background check install
// next over cur by itself.
func AutoAllows(mode, cur, next string) bool {
	c, cok := ParseVersion(cur)
	n, nok := ParseVersion(next)
	if !cok || !nok || n.Compare(c) <= 0 {
		return false
	}
	switch mode {
	case "all":
		return true
	case "minor":
		return n.Major == c.Major
	case "patch":
		return n.Major == c.Major && n.Minor == c.Minor
	}
	return false
}

func channelAllows(want, rel string) bool {
	rank := map[string]int{"stable": 0, "beta": 1, "nightly": 2}
	return rank[rel] <= rank[want]
}
