package fixes

import "regexp"

// stale is what the log of a build says when something old in the build cache
// may be why it failed, and how to say that. What people often take for the cache
// and is not (a file that COPY does not find: "failed to compute cache key",
// a lock file that is not up to date) must not match.
var stale = []struct {
	re  *regexp.Regexp
	why string
}{
	{regexp.MustCompile(`(?i)\b404\s+Not Found \[IP|Unable to fetch some archives, maybe run apt-get update`), "apt looks for packages that are no longer there"},
	{regexp.MustCompile(`(?i)Hash Sum mismatch|\bEINTEGRITY\b|ERR_PNPM_TARBALL_INTEGRITY|integrity check(sum)? failed|THESE PACKAGES DO NOT MATCH THE HASHES|verifying \S+: checksum mismatch|checksum for \S.* changed between lock files`), "a package does not match its checksum"},
	{regexp.MustCompile(`(?i)found invalid metadata files for crate|(corrupt|unexpected end|ENOENT)[^\n]*node_modules/\.cache/`), "files of an earlier build are damaged"},
	{regexp.MustCompile(`(?i)(content digest|blob) sha256:[0-9a-f]+: not found|parent snapshot \S+ does not exist|missing descriptor handlers for lazy blobs`), "a part of the cache is missing"},
}

// StaleCache says why an old build cache may be what made a build fail with
// this line in its log, "" when it does not look like that.
func StaleCache(line string) string {
	for _, s := range stale {
		if s.re.MatchString(line) {
			return s.why
		}
	}
	return ""
}

// StaleNote is how a failed deployment says so. The catalog knows it again.
func StaleNote(why string) string { return ". An old build cache can cause this: " + why }
