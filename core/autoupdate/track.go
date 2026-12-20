package autoupdate

// Picking the next version from a registry's tag list.
//
// Tag tracks follow Renovate's Docker versioning
// (https://docs.renovatebot.com/modules/versioning/docker/, https://docs.renovatebot.com/docker/):
//   - A tag is a dotted number with an optional compatibility suffix: 17, 17.2, 1.27.3-alpine, v2.1.
//     Text after the first hyphen is not a pre-release but a variant: 1.2.0-alpine only moves to
//     1.2.1-alpine, never to 1.2.1 or 1.2.1-bookworm.
//   - Precision is kept: a 17.2 tag moves to 17.3, never to 17.3.1 (the image author publishes
//     each precision as its own moving tag).
//   - patch / minor / major mirror Dependabot's update-types (version-update:semver-patch …,
//     https://docs.github.com/en/code-security/reference/supply-chain-security/dependabot-options-reference):
//     how far a version may move.
//
// The pattern track is Flux's ImagePolicy (https://fluxcd.io/docs/components/image/imagepolicies/):
// filterTags.pattern selects tags, a named group "version" plays extract: $version, and the
// extracted values are ordered numerically when they are numbers, else alphabetically.
//
// The skip list takes exact versions or globs (2.*, *-rc*), like Renovate's ignoreVersions
// and Dependabot's ignore.versions.

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Tracks: how far an update may move.
const (
	TrackDigest  = "digest"  // the same tag, a new digest behind it (Watchtower, Diun)
	TrackPatch   = "patch"   // 1.2.3 → 1.2.9
	TrackMinor   = "minor"   // 1.2.3 → 1.9.0
	TrackMajor   = "major"   // 1.2.3 → 4.0.0
	TrackPattern = "pattern" // the newest tag matching a regular expression
)

// Sources: where a new version comes from.
const (
	SourceImage    = "image"    // the image's registry
	SourceTemplate = "template" // the version Kild's template catalog recommends now
	SourceBase     = "base"     // the base images a built service started FROM (base.go, D204)
)

// version is a parsed tag: numeric parts and a compatibility suffix.
type version struct {
	parts  []int
	suffix string
}

var versionRe = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)(-.+)?$`)

func parseVersion(tag string) (version, bool) {
	m := versionRe.FindStringSubmatch(tag)
	if m == nil {
		return version{}, false
	}
	var v version
	for p := range strings.SplitSeq(m[1], ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return version{}, false
		}
		v.parts = append(v.parts, n)
	}
	v.suffix = m[2]
	return v, true
}

func (v version) compare(o version) int {
	for i := range min(len(v.parts), len(o.parts)) {
		if v.parts[i] != o.parts[i] {
			if v.parts[i] < o.parts[i] {
				return -1
			}
			return 1
		}
	}
	return len(v.parts) - len(o.parts)
}

// keep is how many leading parts a track holds fixed.
func keep(track string) int {
	switch track {
	case TrackPatch:
		return 2
	case TrackMinor:
		return 1
	}
	return 0
}

// Skipped reports whether ver is on the skip list (exact, or a glob).
func Skipped(ver string, skip []string) bool {
	for _, s := range skip {
		if s == ver {
			return true
		}
		if ok, _ := path.Match(s, ver); ok {
			return true
		}
	}
	return false
}

// PickTag returns the newest tag the track allows over current, or "" when
// there is none. pattern is used by TrackPattern only.
func PickTag(track, pattern, current string, tags, skip []string) (string, error) {
	if track == TrackPattern {
		return pickPattern(pattern, current, tags, skip)
	}
	cur, ok := parseVersion(current)
	if !ok {
		return "", fmt.Errorf("the tag %q is not a version number (like 17, 1.27 or 1.27.3-alpine), so the %s track can't compare it: deploy a versioned tag, or use the digest or pattern track", current, track)
	}
	k := min(keep(track), len(cur.parts))
	best, bestTag := cur, ""
	for _, t := range tags {
		v, ok := parseVersion(t)
		if !ok || v.suffix != cur.suffix || len(v.parts) != len(cur.parts) || Skipped(t, skip) {
			continue
		}
		same := true
		for i := range k {
			same = same && v.parts[i] == cur.parts[i]
		}
		if same && v.compare(best) > 0 {
			best, bestTag = v, t
		}
	}
	return bestTag, nil
}

func pickPattern(pattern, current string, tags, skip []string) (string, error) {
	if pattern == "" {
		return "", fmt.Errorf("the pattern track needs a pattern: set the service's imageUpdatePattern, for example ^main-(?P<version>\\d+)$")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("the tag pattern %q is not a valid regular expression (%v): fix imageUpdatePattern", pattern, err)
	}
	gi := re.SubexpIndex("version")
	extract := func(t string) (string, bool) {
		m := re.FindStringSubmatch(t)
		if m == nil {
			return "", false
		}
		if gi >= 0 {
			return m[gi], true
		}
		return t, true
	}
	cv, hasCur := extract(current)
	best, bestTag := cv, ""
	for _, t := range tags {
		v, ok := extract(t)
		if !ok || t == current || Skipped(t, skip) {
			continue
		}
		if (!hasCur && bestTag == "") || less(best, v) {
			best, bestTag = v, t
		}
	}
	return bestTag, nil
}

// less orders extracted values: numerically when both are numbers or
// versions, else alphabetically (Flux's numerical and alphabetical policies).
func less(a, b string) bool {
	va, oka := parseVersion(a)
	vb, okb := parseVersion(b)
	if oka && okb {
		return va.compare(vb) < 0
	}
	return a < b
}

// Newer reports whether tag b is a newer version than a under Renovate's
// rules (same suffix; any precision). The template source uses it.
func Newer(a, b string) bool {
	va, oka := parseVersion(a)
	vb, okb := parseVersion(b)
	return oka && okb && va.suffix == vb.suffix && va.compare(vb) < 0
}

// MajorChange reports whether moving from a to b changes the first number.
func MajorChange(a, b string) bool {
	va, oka := parseVersion(a)
	vb, okb := parseVersion(b)
	return oka && okb && va.parts[0] != vb.parts[0]
}

// splitTag splits an image reference into its repository and tag
// (nginx:1.27 → nginx, 1.27; a registry port is not a tag).
func splitTag(ref string) (repo, tag string) {
	ref = followed(ref)
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}
