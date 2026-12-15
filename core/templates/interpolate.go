package templates

import (
	"fmt"
	"strings"
)

// Interpolate expands Compose variables in s (https://docs.docker.com/reference/compose-file/interpolation/):
// $VAR, ${VAR}, ${VAR:-default}, ${VAR-default}, ${VAR:?error}, ${VAR?error},
// ${VAR:+alt}, ${VAR+alt}, and $$ for a literal $. Defaults may nest (${A:-${B}}).
// Kild adds a conditional, ${COND ? a : b} (cond.go), e.g. ${EULA ? TRUE : FALSE}.
// Kild references ${{ … }} are left exactly as written: they are resolved at
// deploy time, not at import time.
func Interpolate(s string, lookup func(string) (string, bool)) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c != '$' || i+1 >= len(s) {
			b.WriteByte(c)
			i++
			continue
		}
		switch n := s[i+1]; {
		case n == '$':
			b.WriteByte('$')
			i += 2
		case n == '{' && i+2 < len(s) && s[i+2] == '{': // ${{ … }}: a Kild reference, kept; ${VAR} inside it expands
			end := strings.Index(s[i+3:], "}}")
			if end < 0 {
				b.WriteString(s[i:])
				return b.String(), nil
			}
			inner, err := Interpolate(s[i+3:i+3+end], lookup)
			if err != nil {
				return "", err
			}
			b.WriteString("${{" + inner + "}}")
			i += 3 + end + 2
		case n == '{':
			end := closing(s, i+2)
			if end < 0 {
				return "", fmt.Errorf("unclosed ${ in %q: close it with } or write $$ for a literal $", s)
			}
			v, err := expand(s[i+2:end], lookup)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			i = end + 1
		case isNameStart(n):
			j := i + 1
			for j < len(s) && isNameChar(s[j]) {
				j++
			}
			v, _ := lookup(s[i+1 : j])
			b.WriteString(v)
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), nil
}

// closing finds the } that closes a ${ opened before from, skipping nested ${…}.
func closing(s string, from int) int {
	depth := 0
	for i := from; i < len(s); i++ {
		switch {
		case s[i] == '$' && i+1 < len(s) && s[i+1] == '{':
			depth++
			i++
		case s[i] == '}':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

func expand(expr string, lookup func(string) (string, bool)) (string, error) {
	if isTernary(expr) { // Kild's ${COND ? a : b} (cond.go)
		return ternary(expr, lookup)
	}
	j := 0
	for j < len(expr) && isNameChar(expr[j]) {
		j++
	}
	name, rest := expr[:j], expr[j:]
	if name == "" || !isNameStart(name[0]) {
		return "", fmt.Errorf("${%s}: a variable name starts with a letter or _", expr)
	}
	val, set := lookup(name)
	if rest == "" {
		return val, nil
	}
	op, arg := rest[:1], rest[1:]
	colon := false
	if op == ":" && len(rest) > 1 {
		colon, op, arg = true, rest[1:2], rest[2:]
	}
	present := set && (!colon || val != "") // ":" also treats an empty value as unset
	switch op {
	case "-":
		if present {
			return val, nil
		}
		return Interpolate(arg, lookup)
	case "+":
		if present {
			return Interpolate(arg, lookup)
		}
		return "", nil
	case "?":
		if present {
			return val, nil
		}
		msg, _ := Interpolate(arg, lookup)
		if msg == "" {
			msg = "is required"
		}
		return "", fmt.Errorf("%s %s: give it a value", name, msg)
	}
	return "", fmt.Errorf("${%s}: unknown modifier %q; use :-, -, :?, ?, :+ or +", expr, rest)
}

func isNameStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isNameChar(c byte) bool  { return isNameStart(c) || c >= '0' && c <= '9' }
