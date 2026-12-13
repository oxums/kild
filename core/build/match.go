// Package build is the core side of builds and sources (docs/07): deciding
// whether a push deploys (branch, auto-deploy, skip markers, watch paths),
// the wait-for-CI gate, turning source events into deployments through the
// deploy engine, the polling fallback, webhook intake, and the detected build
// plan the dashboard shows before the first build. Cloning, path matching
// and deploy triggering live here, in the core, so every source provider
// behaves the same.
package build

import (
	"path"
	"regexp"
	"strings"
)

// Patterns is a compiled list of gitignore-style patterns. Semantics follow
// https://git-scm.com/docs/gitignore ("PATTERN FORMAT"): blank lines and #
// comments are ignored; a leading ! negates; the last matching pattern wins;
// a trailing / matches directories only (here: anything under them); a
// leading or middle / anchors the pattern to the repository root, otherwise
// it matches at any depth; * and ? never cross /, ** does ("**/x", "x/**",
// "a/**/b"); [...] is a character class; \ escapes. A pattern matching a
// directory matches every file below it.
type Patterns struct{ rules []rule }

type rule struct {
	re     *regexp.Regexp
	negate bool
}

// Compile parses patterns; lines that cannot be parsed are ignored, as git does.
func Compile(lines []string) Patterns {
	var p Patterns
	for _, l := range lines {
		l = strings.TrimRight(l, " \t\r")
		if strings.HasSuffix(l, `\`) && strings.HasSuffix(strings.TrimRight(l, " "), `\ `) {
			l += " " // an escaped trailing space is kept
		}
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		neg := false
		if strings.HasPrefix(l, "!") {
			neg, l = true, l[1:]
		} else if strings.HasPrefix(l, `\!`) || strings.HasPrefix(l, `\#`) {
			l = l[1:]
		}
		dirOnly := strings.HasSuffix(l, "/")
		l = strings.TrimSuffix(l, "/")
		if l == "" {
			continue
		}
		anchored := strings.Contains(l, "/")
		l = strings.TrimPrefix(l, "/")
		expr := globToRegexp(l)
		if !anchored {
			expr = "(?:.*/)?" + expr
		}
		// The pattern names a path or a directory; files below a matched directory match too.
		suffix := "(?:/.*)?"
		if dirOnly {
			suffix = "/.*"
		}
		re, err := regexp.Compile("^" + expr + suffix + "$")
		if err != nil {
			continue
		}
		p.rules = append(p.rules, rule{re: re, negate: neg})
	}
	return p
}

// Empty reports a pattern list that matches nothing because it has no rules.
func (p Patterns) Empty() bool { return len(p.rules) == 0 }

// Match reports whether a repository-relative file path matches.
func (p Patterns) Match(file string) bool {
	file = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(file, `\`, "/")), "/")
	matched := false
	for _, r := range p.rules {
		if r.re.MatchString(file) {
			matched = !r.negate
		}
	}
	return matched
}

// Any reports whether any of files matches.
func (p Patterns) Any(files []string) bool {
	for _, f := range files {
		if p.Match(f) {
			return true
		}
	}
	return false
}

func globToRegexp(g string) string {
	var b strings.Builder
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch c {
		case '*':
			if i+1 < len(g) && g[i+1] == '*' {
				atStart := i == 0 || g[i-1] == '/'
				i++
				if atStart && i+1 < len(g) && g[i+1] == '/' { // "**/": zero or more directories
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
				continue
			}
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := strings.IndexByte(g[i+1:], ']')
			if j < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := g[i+1 : i+1+j]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += j + 1
		case '\\':
			if i+1 < len(g) {
				i++
				b.WriteString(regexp.QuoteMeta(string(g[i])))
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}
