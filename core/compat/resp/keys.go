package resp

import (
	"strings"
	"unicode/utf8"
)

// Redis keys are any bytes; a store's keys are UTF-8 (D314), so that the
// dashboard, the data API and JSON can carry them. A byte that is not part of
// valid UTF-8 is stored as a code point of its own: 0x80 to 0xFF become
// U+10FF80 to U+10FFFF, the last private-use code points, which no text uses.
// A key that really holds one of those is stored byte by byte, so the mapping
// is exact both ways. Keys that are text (nearly all) are stored as they are.

const escBase = 0x10FF00 // + the byte

func escaped(r rune) bool { return r >= escBase+0x80 && r <= escBase+0xFF }

// storeKey is a Redis key as the store keeps it.
func storeKey(b []byte) string {
	if utf8.Valid(b) && !strings.Contains(string(b), "\xf4\x8f\xbe") && !strings.Contains(string(b), "\xf4\x8f\xbf") {
		return string(b)
	}
	var out strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n <= 1 || escaped(r) {
			for _, c := range b[:n] {
				out.WriteRune(escBase + rune(c))
			}
		} else {
			out.Write(b[:n])
		}
		b = b[n:]
	}
	return out.String()
}

// redisKey is a stored key as Redis clients wrote it.
func redisKey(s string) []byte {
	if !strings.Contains(s, "\xf4\x8f") {
		return []byte(s)
	}
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if escaped(r) {
			out = append(out, byte(r-escBase))
		} else {
			out = utf8.AppendRune(out, r)
		}
	}
	return out
}

// listPrefix is the literal start of a glob pattern as a store prefix: keys
// that match the pattern all start with it. The end of a character is cut
// off, since how it is stored depends on the bytes after it.
func listPrefix(pattern []byte) string {
	var lit []byte
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if c == '*' || c == '?' || c == '[' {
			break
		}
		if c == '\\' && i+1 < len(pattern) {
			i++
			c = pattern[i]
		}
		lit = append(lit, c)
	}
	for i := 1; i <= utf8.UTFMax-1 && i <= len(lit); i++ {
		if c := lit[len(lit)-i]; utf8.RuneStart(c) {
			if c >= utf8.RuneSelf && !utf8.FullRune(lit[len(lit)-i:]) {
				lit = lit[:len(lit)-i]
			}
			break
		}
	}
	return storeKey(lit)
}

// globMatch is Redis's stringmatchlen: * ? [a-z] [^a] and \ to escape, over
// bytes. It goes back only to the last *, so no pattern takes exponential time.
func globMatch(p, s []byte) bool {
	pi, si, star, mark := 0, 0, -1, 0
	for si < len(s) {
		if pi < len(p) && p[pi] == '*' {
			star, mark = pi, si
			pi++
			continue
		}
		if n, ok := globOne(p[pi:], s[si]); ok {
			pi += n
			si++
			continue
		}
		if star < 0 {
			return false
		}
		mark++
		pi, si = star+1, mark
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// globOne matches one byte with the pattern's next element, n bytes long.
func globOne(p []byte, c byte) (n int, ok bool) {
	if len(p) == 0 {
		return 0, false
	}
	switch p[0] {
	case '?':
		return 1, true
	case '\\':
		if len(p) > 1 {
			return 2, p[1] == c
		}
		return 1, c == '\\'
	case '[':
		i, not, hit := 1, false, false
		if i < len(p) && p[i] == '^' {
			not = true
			i++
		}
		for i < len(p) && p[i] != ']' {
			switch {
			case p[i] == '\\' && i+1 < len(p):
				hit = hit || p[i+1] == c
				i += 2
			case i+2 < len(p) && p[i+1] == '-':
				lo, hi := min(p[i], p[i+2]), max(p[i], p[i+2])
				hit = hit || lo <= c && c <= hi
				i += 3
			default:
				hit = hit || p[i] == c
				i++
			}
		}
		return min(i+1, len(p)), hit != not
	}
	return 1, p[0] == c
}
