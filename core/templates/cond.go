package templates

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Conditions (docs/templates.md "Conditions"): the `when` of an input, a
// service or a domain, and the test of ${COND ? a : b}. A small expression
// language in the spirit of GitHub Actions' `if:` and Helm's `if`, kept
// inside a YAML string so the file stays a valid Compose file:
//
//	${EXPOSE}                         truthy: anything but "", false, 0, no, off
//	${SERVER_TYPE} != VANILLA         == != (numbers compare as numbers)
//	${MC_VERSION} >= 1.20             < <= > >= (numbers, else versions)
//	!${A} && (${B} || ${C} == "x y")  ! && || ( ); quote values with spaces
//	SERVER_TYPE == PAPER              a bare name left of a comparison (or alone) is that input
//
// Operands are interpolated one by one, so a value holding an operator or a
// space never changes the expression's shape.

// CheckCondition says why expr can't be parsed ("" is always true).
func CheckCondition(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	_, err := evalCondition(expr, func(string) (string, bool) { return "", true })
	return err
}

// Holds evaluates expr with lookup; "" holds, and so does an expression that
// can't be parsed (Load refuses those, so a loaded template has none).
func Holds(expr string, lookup func(string) (string, bool)) bool {
	if strings.TrimSpace(expr) == "" {
		return true
	}
	ok, err := evalCondition(expr, lookup)
	return err != nil || ok
}

func evalCondition(expr string, lookup func(string) (string, bool)) (bool, error) {
	toks, err := lexCondition(expr)
	if err != nil {
		return false, err
	}
	p := &condParser{toks: toks, lookup: lookup}
	v, err := p.or()
	if err != nil {
		return false, err
	}
	if p.i < len(p.toks) {
		return false, fmt.Errorf("unexpected %q in %q", p.toks[p.i].text, expr)
	}
	return truthy(v), nil
}

// truthy is how a value reads as a condition.
func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no", "off", "null":
		return false
	}
	return true
}

type condTok struct {
	op   string // an operator, or "" for an operand
	text string
	lit  bool // single-quoted: taken literally, not interpolated
}

var condOps = []string{"&&", "||", "==", "!=", "<=", ">=", "<", ">", "!", "(", ")"}

func lexCondition(s string) ([]condTok, error) {
	var out []condTok
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		matched := false
		for _, op := range condOps {
			if strings.HasPrefix(s[i:], op) {
				out = append(out, condTok{op: op, text: op})
				i += len(op)
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		if c == '"' || c == '\'' {
			end := strings.IndexByte(s[i+1:], c)
			if end < 0 {
				return nil, fmt.Errorf("unclosed %c in %q", c, s)
			}
			out = append(out, condTok{text: s[i+1 : i+1+end], lit: c == '\''})
			i += end + 2
			continue
		}
		j := i
		for j < len(s) {
			if s[j] == '$' && j+1 < len(s) && s[j+1] == '{' {
				end := closing(s, j+2)
				if end < 0 {
					return nil, fmt.Errorf("unclosed ${ in %q", s)
				}
				j = end + 1
				continue
			}
			if s[j] == ' ' || s[j] == '\t' || strings.ContainsRune("&|=!<>()", rune(s[j])) {
				break
			}
			j++
		}
		out = append(out, condTok{text: s[i:j]})
		i = j
	}
	if len(out) == 0 {
		return nil, errors.New("empty condition")
	}
	return out, nil
}

type condParser struct {
	toks   []condTok
	i      int
	lookup func(string) (string, bool)
}

func (p *condParser) peek(op string) bool {
	return p.i < len(p.toks) && p.toks[p.i].op == op
}

func boolStr(b bool) string { return strconv.FormatBool(b) }

func (p *condParser) or() (string, error) {
	l, err := p.and()
	for err == nil && p.peek("||") {
		p.i++
		var r string
		if r, err = p.and(); err == nil {
			l = boolStr(truthy(l) || truthy(r))
		}
	}
	return l, err
}

func (p *condParser) and() (string, error) {
	l, err := p.not()
	for err == nil && p.peek("&&") {
		p.i++
		var r string
		if r, err = p.not(); err == nil {
			l = boolStr(truthy(l) && truthy(r))
		}
	}
	return l, err
}

func (p *condParser) not() (string, error) {
	if p.peek("!") {
		p.i++
		v, err := p.not()
		return boolStr(!truthy(v)), err
	}
	return p.cmp()
}

func (p *condParser) cmp() (string, error) {
	l, err := p.primary(true)
	if err != nil || p.i >= len(p.toks) {
		return l, err
	}
	op := p.toks[p.i].op
	switch op {
	case "==", "!=", "<", "<=", ">", ">=":
	default:
		return l, nil
	}
	p.i++
	r, err := p.primary(false)
	if err != nil {
		return "", err
	}
	c := compareValues(l, r)
	switch op {
	case "==":
		return boolStr(c == 0), nil
	case "!=":
		return boolStr(c != 0), nil
	case "<":
		return boolStr(c < 0), nil
	case "<=":
		return boolStr(c <= 0), nil
	case ">":
		return boolStr(c > 0), nil
	}
	return boolStr(c >= 0), nil
}

// primary reads one operand. A bare name on the left of a comparison (or
// alone) is that variable when it is set, so ${TYPE == PAPER ? a : b} reads
// like the spec's example; anything else is literal text with ${…} expanded.
func (p *condParser) primary(varPos bool) (string, error) {
	if p.i >= len(p.toks) {
		return "", errors.New("the condition ends too early")
	}
	t := p.toks[p.i]
	p.i++
	switch t.op {
	case "(":
		v, err := p.or()
		if err != nil {
			return "", err
		}
		if !p.peek(")") {
			return "", errors.New("missing )")
		}
		p.i++
		return v, nil
	case "":
		if t.lit {
			return t.text, nil
		}
		if varPos && validName(t.text) {
			if v, ok := p.lookup(t.text); ok {
				return v, nil
			}
		}
		return Interpolate(t.text, p.lookup)
	}
	return "", fmt.Errorf("unexpected %q", t.text)
}

// compareValues orders two values: as numbers when both are, as booleans
// when both are, else as versions (1.9 < 1.20, 26.4-rc-1 < 26.4) — which
// also makes == plain string equality for anything else.
func compareValues(a, b string) int {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if x, err1 := strconv.ParseFloat(a, 64); err1 == nil {
		if y, err2 := strconv.ParseFloat(b, 64); err2 == nil {
			switch {
			case x < y:
				return -1
			case x > y:
				return 1
			}
			return 0
		}
	}
	if x, err1 := strconv.ParseBool(a); err1 == nil {
		if y, err2 := strconv.ParseBool(b); err2 == nil && x == y {
			return 0
		}
	}
	if a == b {
		return 0
	}
	if c := CompareVersions(a, b); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// CompareVersions orders version strings by their numeric and text runs:
// 1.9 < 1.20 < 1.20.1, and a pre-release sorts before its release
// (26.4-rc-1 < 26.4). Any string works; non-versions compare as text.
func CompareVersions(a, b string) int {
	ra, rb := versionRuns(a), versionRuns(b)
	for i := 0; i < len(ra) && i < len(rb); i++ {
		x, y := ra[i], rb[i]
		nx, ex := strconv.ParseUint(x, 10, 64)
		ny, ey := strconv.ParseUint(y, 10, 64)
		switch {
		case ex == nil && ey == nil:
			if nx != ny {
				if nx < ny {
					return -1
				}
				return 1
			}
		case ex == nil: // a number beats a pre-release tag at the same place
			return 1
		case ey == nil:
			return -1
		default:
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(ra) == len(rb):
		return 0
	case len(ra) > len(rb):
		if isPre(ra[len(rb)]) {
			return -1
		}
		return 1
	}
	if isPre(rb[len(ra)]) {
		return 1
	}
	return -1
}

// isPre: a run that starts a pre-release (rc, pre, beta, alpha, snapshot…), not a number.
func isPre(run string) bool {
	_, err := strconv.ParseUint(run, 10, 64)
	return err != nil
}

// versionRuns splits "1.21.4-rc-2" into 1 21 4 rc 2 (separators dropped; a leading v too).
func versionRuns(s string) []string {
	s = strings.TrimPrefix(strings.ToLower(s), "v")
	var out []string
	cur := ""
	digit := false
	flush := func() {
		if cur != "" {
			out = append(out, cur)
		}
		cur = ""
	}
	for _, c := range s {
		d := c >= '0' && c <= '9'
		switch {
		case c == '.' || c == '-' || c == '_' || c == '+' || c == ' ':
			flush()
			continue
		case cur != "" && d != digit:
			flush()
		}
		cur += string(c)
		digit = d
	}
	flush()
	return out
}

// isTernary reports whether a ${…} body is a conditional (${COND ? a : b})
// rather than Compose's ${NAME}, ${NAME:-x}, ${NAME?err}…: the name is
// followed by a space or an operator, or the body starts with ! ( or a quote.
func isTernary(expr string) bool {
	j := 0
	for j < len(expr) && isNameChar(expr[j]) {
		j++
	}
	if j == 0 {
		return expr != "" && strings.ContainsRune(`!("'`, rune(expr[0])) && strings.Contains(expr, "?")
	}
	rest := expr[j:]
	return rest != "" && strings.ContainsRune(" \t=!<>&|", rune(rest[0])) && strings.Contains(rest, "?")
}

// ternary expands ${COND ? a : b}: a when COND holds, else b ("" when
// there is no ": b"). Branches are interpolated and may be quoted.
func ternary(expr string, lookup func(string) (string, bool)) (string, error) {
	q := topLevel(expr, '?', 0)
	if q < 0 {
		return "", fmt.Errorf("${%s}: a conditional is ${COND ? then : else}", expr)
	}
	cond, rest := expr[:q], expr[q+1:]
	yes, no := rest, ""
	if c := topLevel(rest, ':', 0); c >= 0 {
		yes, no = rest[:c], rest[c+1:]
	}
	ok, err := evalCondition(cond, lookup)
	if err != nil {
		return "", fmt.Errorf("${%s}: %w", expr, err)
	}
	pick := no
	if ok {
		pick = yes
	}
	pick = strings.TrimSpace(pick)
	if len(pick) >= 2 && (pick[0] == '"' || pick[0] == '\'') && pick[len(pick)-1] == pick[0] {
		if pick[0] == '\'' {
			return pick[1 : len(pick)-1], nil
		}
		pick = pick[1 : len(pick)-1]
	}
	return Interpolate(pick, lookup)
}

// topLevel is the index of c in s outside quotes and ${…}, or -1.
func topLevel(s string, c byte, from int) int {
	var quote byte
	for i := from; i < len(s); i++ {
		switch {
		case quote != 0:
			if s[i] == quote {
				quote = 0
			}
		case s[i] == '"' || s[i] == '\'':
			quote = s[i]
		case s[i] == '$' && i+1 < len(s) && s[i+1] == '{':
			end := closing(s, i+2)
			if end < 0 {
				return -1
			}
			i = end
		case s[i] == c:
			return i
		}
	}
	return -1
}
