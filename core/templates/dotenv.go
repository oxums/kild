package templates

import (
	"fmt"
	"strings"
)

// EnvVar is one KEY=value line of a .env file.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ParseDotenv reads a .env file the way Compose does
// (https://docs.docker.com/compose/how-tos/environment-variables/variable-interpolation/#env-file-syntax):
// blank lines and # comments skipped, an optional `export ` prefix, unquoted
// values trimmed with ` #` starting a comment, single quotes literal, double
// quotes with \n \t \\ \" \$ escapes spanning lines, and ${VAR} interpolation
// against earlier lines (and lookup) in unquoted and double-quoted values.
// A later line wins over an earlier one with the same name; the result keeps
// first-seen order.
func ParseDotenv(src string, lookup func(string) (string, bool)) ([]EnvVar, error) {
	src = strings.TrimPrefix(strings.ReplaceAll(src, "\r\n", "\n"), "\uFEFF")
	var out []EnvVar
	index := map[string]int{}
	get := func(name string) (string, bool) {
		if i, ok := index[name]; ok {
			return out[i].Value, true
		}
		if lookup != nil {
			return lookup(name)
		}
		return "", false
	}
	lines := strings.Split(src, "\n")
	for n := 0; n < len(lines); n++ {
		line := strings.TrimSpace(lines[n])
		if line == "" || line[0] == '#' {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		name, raw, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !ok {
			if validName(name) { // a bare NAME: Compose takes it from the shell; there is none here
				continue
			}
			return nil, fmt.Errorf("line %d: %q is not NAME=value", n+1, line)
		}
		if !validName(name) {
			return nil, fmt.Errorf("line %d: %q is not a valid variable name (letters, digits and _, not starting with a digit)", n+1, name)
		}
		raw = strings.TrimLeft(raw, " \t")
		var val string
		switch {
		case strings.HasPrefix(raw, "'"):
			body, end := quoted(lines, n, raw[1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("line %d: the single quote after %s= is never closed", n+1, name)
			}
			val, n = body, end
		case strings.HasPrefix(raw, `"`):
			body, end := quoted(lines, n, raw[1:], '"')
			if end < 0 {
				return nil, fmt.Errorf("line %d: the double quote after %s= is never closed", n+1, name)
			}
			var err error
			if val, err = Interpolate(unescape(body), get); err != nil {
				return nil, fmt.Errorf("line %d: %w", n+1, err)
			}
			n = end
		default:
			if i := strings.Index(raw, " #"); i >= 0 {
				raw = raw[:i]
			}
			var err error
			if val, err = Interpolate(strings.TrimSpace(raw), get); err != nil {
				return nil, fmt.Errorf("line %d: %w", n+1, err)
			}
		}
		if i, seen := index[name]; seen {
			out[i].Value = val
		} else {
			index[name] = len(out)
			out = append(out, EnvVar{Name: name, Value: val})
		}
	}
	return out, nil
}

// quoted returns the text up to the closing quote q, which may be on a later
// line, and the line it closed on (-1: never closed). Backslash escapes the
// quote inside double quotes.
func quoted(lines []string, n int, rest string, q byte) (string, int) {
	var b strings.Builder
	for {
		for i := 0; i < len(rest); i++ {
			if q == '"' && rest[i] == '\\' && i+1 < len(rest) {
				b.WriteByte(rest[i])
				b.WriteByte(rest[i+1])
				i++
				continue
			}
			if rest[i] == q {
				return b.String(), n
			}
			b.WriteByte(rest[i])
		}
		n++
		if n >= len(lines) {
			return "", -1
		}
		b.WriteByte('\n')
		rest = lines[n]
	}
}

func unescape(s string) string {
	return strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\r`, "\r", `\"`, `"`, `\\`, `\`, `\$`, "$$").Replace(s)
}

func validName(s string) bool {
	if s == "" || !isNameStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isNameChar(s[i]) {
			return false
		}
	}
	return true
}
