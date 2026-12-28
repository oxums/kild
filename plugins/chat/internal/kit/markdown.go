package kit

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Format is how a platform writes what Markdown can say.
type Format struct {
	// Escape makes text plain; EscapeCode does it inside a code span, a code
	// block and an address, nil when nothing needs it there.
	Escape, EscapeCode   func(string) string
	Bold, Italic, Strike string // the mark on both sides
	Bullet               string
}

// Markdown writes s, an answer of the assistant, in the platform's own
// formatting and in at most n characters. The answer can quote what strangers
// wrote (a log line, a commit message), so whatever is not one of the few
// forms below is escaped, and a link shows the address it opens instead of
// hiding it behind a label (OWASP LLM Prompt Injection Prevention). Chat
// platforms draw no tables: a row becomes a list entry.
func Markdown(s string, n int, f Format) string {
	if f.EscapeCode == nil {
		f.EscapeCode = func(s string) string { return s }
	}
	for keep := utf8.RuneCountInString(s); keep > 0; {
		out := f.blocks(Clip(s, keep)) // the source is cut, so no mark stays open
		over := utf8.RuneCountInString(out) - n
		if over <= 0 {
			return out
		}
		keep -= (over + 4) / 5 // one character escapes to five at most ("&amp;")
	}
	return ""
}

var (
	mdHeading = regexp.MustCompile(`^ {0,3}#{1,6}\s+(.*?)\s*#*\s*$`)
	mdBullet  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	mdNumber  = regexp.MustCompile(`^(\s*\d{1,9}[.)]\s+)(.*)$`)
	mdQuote   = regexp.MustCompile(`^ {0,3}>\s?(.*)$`)
	mdRule    = regexp.MustCompile(`^ {0,3}([-*_])(\s*([-*_])){2,}\s*$`)
	mdDivider = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$`)
	mdURL     = regexp.MustCompile("^(https?://|mailto:)[^\\s<>\\[\\]`|\\\\*\"]+")
)

func (f Format) blocks(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"):
			var code []string
			for i++; i < len(lines) && strings.TrimSpace(lines[i]) != t[:3]; i++ {
				code = append(code, lines[i])
			}
			if len(code) > 0 {
				out = append(out, "```\n"+f.EscapeCode(strings.ReplaceAll(strings.Join(code, "\n"), "```", "``\u200b`"))+"\n```")
			}
		case strings.Contains(line, "|") && i+1 < len(lines) && strings.Contains(lines[i+1], "|") && mdDivider.MatchString(lines[i+1]):
			head := cells(line)
			for i++; i+1 < len(lines) && strings.Contains(lines[i+1], "|"); i++ {
				if r := f.row(head, cells(lines[i+1])); r != "" {
					out = append(out, r)
				}
			}
		case mdRule.MatchString(line):
		default:
			out = append(out, f.line(line))
		}
	}
	return strings.Join(out, "\n")
}

func (f Format) line(line string) string {
	if m := mdQuote.FindStringSubmatch(line); m != nil {
		return "> " + f.line(strings.TrimLeft(m[1], "> "))
	}
	if m := mdHeading.FindStringSubmatch(line); m != nil {
		return f.bold(m[1])
	}
	if m := mdBullet.FindStringSubmatch(line); m != nil {
		return m[1] + f.Bullet + f.inline(m[2], marks{})
	}
	if m := mdNumber.FindStringSubmatch(line); m != nil {
		return m[1] + f.inline(m[2], marks{})
	}
	return f.inline(line, marks{})
}

func (f Format) bold(s string) string {
	if s = strings.TrimSpace(f.inline(s, marks{bold: true})); s == "" {
		return ""
	}
	return f.Bold + s + f.Bold
}

// cells splits a table's line; \| is a bar inside a cell.
func cells(line string) []string {
	line = strings.TrimSpace(strings.ReplaceAll(line, `\|`, "\x00"))
	out := strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|"), "|")
	for i := range out {
		out[i] = strings.TrimSpace(strings.ReplaceAll(out[i], "\x00", "|"))
	}
	return out
}

// row is one table row as a list entry: the first cell, then each other one with its column's name.
func (f Format) row(head, row []string) string {
	var parts []string
	for i, c := range row {
		switch {
		case c == "":
		case i == 0:
			parts = append(parts, f.bold(c))
		case i < len(head) && head[i] != "" && len(head) > 2:
			parts = append(parts, f.inline(head[i], marks{})+": "+f.inline(c, marks{}))
		default:
			parts = append(parts, f.inline(c, marks{}))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return f.Bullet + strings.Join(parts, " · ")
}

// marks are the styles already on around a text: one is never opened twice.
type marks struct{ bold, italic, strike bool }

func (f Format) inline(s string, on marks) string {
	var out strings.Builder
	plain := 0 // where the text not written yet begins
	flush := func(to int) {
		if to > plain {
			out.WriteString(f.Escape(s[plain:to]))
		}
	}
	for i := 0; i < len(s); {
		text, n := f.span(s, i, on)
		if n == 0 {
			i++
			continue
		}
		flush(i)
		out.WriteString(text)
		i += n
		plain = i
	}
	flush(len(s))
	return out.String()
}

// span is what begins at s[i], formatted, and its length in s; 0 when it is only text.
func (f Format) span(s string, i int, on marks) (string, int) {
	rest := s[i:]
	switch rest[0] {
	case '\\':
		if len(rest) > 1 && rest[1] < utf8.RuneSelf && (unicode.IsPunct(rune(rest[1])) || unicode.IsSymbol(rune(rest[1]))) {
			return f.Escape(rest[1:2]), 2
		}
	case '`':
		if code, n := codeSpan(rest); n > 0 {
			return "`" + f.EscapeCode(strings.ReplaceAll(code, "`", "'")) + "`", n
		}
		return f.Escape(rest[:run(rest)]), run(rest)
	case '!', '[':
		at := 0
		if rest[0] == '!' {
			at = 1
		}
		if label, to, n := link(rest[at:]); n > 0 {
			u, isURL := address(to)
			switch label = strings.TrimSpace(label); {
			case !isURL:
				return f.inline(label, on), at + n
			case label == "" || label == u || label == strings.TrimSuffix(strings.TrimPrefix(u, "https://"), "/"):
				return f.EscapeCode(u), at + n
			}
			return f.inline(label, on) + " (" + f.EscapeCode(u) + ")", at + n
		}
	case '<':
		if u := mdURL.FindString(rest[1:]); u != "" && strings.HasPrefix(rest[1+len(u):], ">") {
			return f.EscapeCode(u), len(u) + 2
		}
	case 'h':
		if u := mdURL.FindString(rest); u != "" {
			u = strings.TrimRight(u, ".,:;!?'")
			for strings.HasSuffix(u, ")") && strings.Count(u, ")") > strings.Count(u, "(") {
				u = strings.TrimRight(u[:len(u)-1], ".,:;!?'")
			}
			return f.EscapeCode(u), len(u)
		}
	case '*', '_', '~':
		n := run(rest)
		inner := closed(s, i, n)
		if inner == "" {
			return f.Escape(rest[:n]), n // the whole run, so its rest does not open something else
		}
		open := ""
		if rest[0] == '~' {
			if !on.strike {
				open, on.strike = f.Strike, true
			}
			return open + f.inline(inner, on) + open, len(inner) + 2*n
		}
		shut := ""
		if n >= 2 && !on.bold {
			open, shut, on.bold = f.Bold, f.Bold, true
		}
		if n != 2 && !on.italic {
			open, shut, on.italic = open+f.Italic, f.Italic+shut, true
		}
		return open + f.inline(inner, on) + shut, len(inner) + 2*n
	}
	return "", 0
}

// run is how often the first character of s repeats.
func run(s string) int { return len(s) - len(strings.TrimLeft(s, s[:1])) }

func codeSpan(s string) (string, int) {
	n := run(s)
	for j := n; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		k := run(s[j:])
		if k == n {
			code := s[n:j]
			if t := strings.TrimSpace(code); t != "" {
				code = t
			}
			return code, j + n
		}
		j += k
	}
	return "", 0
}

// closed is the text between the n marks at s[i] and the marks that close
// them, "" when nothing does. Marks beside a space do not count, and an
// underscore inside a word is part of its name.
func closed(s string, i, n int) string {
	c, from := s[i], i+n
	if n > 3 || (c == '~' && n != 2) || from >= len(s) || s[from] == ' ' || (c == '_' && word(s[:i], true)) {
		return ""
	}
	for j := from; j < len(s); {
		switch s[j] {
		case '\\':
			j += 2
		case '`':
			if _, k := codeSpan(s[j:]); k > 0 {
				j += k
			} else {
				j += run(s[j:])
			}
		case c:
			k := run(s[j:])
			if (k == n || k == 3) && j > from && s[j-1] != ' ' && (c != '_' || !word(s[j+k:], false)) {
				return s[from : j+k-n]
			}
			j += k
		default:
			j++
		}
	}
	return ""
}

// word: s ends (or begins) with a letter or a digit.
func word(s string, end bool) bool {
	r, _ := utf8.DecodeRuneInString(s)
	if end {
		r, _ = utf8.DecodeLastRuneInString(s)
	}
	return s != "" && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

// link reads [label](target) at the start of s.
func link(s string) (label, to string, n int) {
	if s == "" || s[0] != '[' {
		return "", "", 0
	}
	end := strings.Index(s, "](")
	if end < 0 {
		return "", "", 0
	}
	depth := 1
	for j := end + 2; j < len(s); j++ {
		switch s[j] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return s[1:end], s[end+2 : j], j + 1
			}
		}
	}
	return "", "", 0
}

// address is a link's target without its title, and whether a chat can open it (a path inside Kild it cannot).
func address(to string) (string, bool) {
	to, _, _ = strings.Cut(strings.TrimSpace(to), " ")
	to = strings.Trim(to, "<>")
	return to, to != "" && mdURL.FindString(to) == to
}
