package imports

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ImportReport is what an import could not do, for the text file the user works through later.
type ImportReport struct {
	From    string     `json:"from" enum:"railway,heroku,caprover,spin"`
	Project string     `json:"project,omitempty" maxLength:"500" doc:"The project's name on the other platform."`
	Failed  []Unmapped `json:"failed" required:"false" nullable:"false" maxItems:"10000" doc:"What was not carried over. The part of item before the first \": \" is the service or resource it belongs to."`
	Notes   []string   `json:"notes" required:"false" nullable:"false" maxItems:"10000" doc:"What was imported and needs a look."`
	LeftOut []string   `json:"leftOut" required:"false" nullable:"false" maxItems:"10000" doc:"What the user chose not to import."`
}

var platforms = map[string]string{"railway": "Railway", "heroku": "Heroku", "caprover": "CapRover", "spin": "Spin"}

const reportWidth = 78

// Text is the report as a plain text to-do list, and the file name for it.
func (r ImportReport) Text(day time.Time) (name, text string) {
	date := day.Format(time.DateOnly)
	name = "kild-import-" + slug(r.From)
	if p := slug(r.Project); p != "" {
		name += "-" + strings.TrimRight(p[:min(len(p), 60)], "-")
	}
	name += "-" + date + ".txt"

	var b strings.Builder
	line := func(s string) { b.WriteString(s + "\n") }
	heading := func(s, rule string) { line(""); line(s); line(strings.Repeat(rule, utf8.RuneCountInString(s))) }
	line("Kild import: what is left to do")
	line("")
	line("Platform:      " + firstOf(platforms[r.From], plain(r.From)))
	if p := plain(r.Project); p != "" {
		wrap(&b, "Project:       ", p)
	}
	line("Date:          " + date)
	line(fmt.Sprintf("Not imported:  %d", len(r.Failed)))
	line(fmt.Sprintf("To check:      %d", len(r.Notes)))
	line(fmt.Sprintf("Left out:      %d", len(r.LeftOut)))
	line("")
	wrap(&b, "", "Put an x between the brackets when a line is done. Values of variables are not in this file.")

	heading("NOT IMPORTED: DO THESE BY HAND", "=")
	if len(r.Failed) == 0 {
		line("")
		line("Nothing: everything was carried over.")
	}
	const general = "The project as a whole"
	groups, of := []string{}, map[string][]Unmapped{}
	for _, u := range r.Failed {
		group, item, ok := strings.Cut(plain(u.Item), ": ")
		if !ok {
			group, item = general, group
		}
		if of[group] == nil {
			groups = append(groups, group)
		}
		of[group] = append(of[group], Unmapped{item, plain(u.Why)})
	}
	n := 0
	for _, g := range groups {
		heading(g, "-")
		for _, u := range of[g] {
			n++
			line("")
			head := fmt.Sprintf("%3d. [ ] ", n)
			pad := strings.Repeat(" ", len(head))
			wrap(&b, head, u.Item)
			why, fix, _ := strings.Cut(u.Why, "Fix: ")
			if why = strings.TrimSpace(why); why != "" {
				wrap(&b, pad+"Why:     ", why)
			}
			if fix != "" {
				wrap(&b, pad+"By hand: ", fix)
			}
		}
	}
	for _, part := range []struct {
		title string
		lines []string
	}{{"IMPORTED, BUT CHECK THESE", r.Notes}, {"LEFT OUT BY YOU", r.LeftOut}} {
		if len(part.lines) == 0 {
			continue
		}
		heading(part.title, "=")
		line("")
		for _, s := range part.lines {
			wrap(&b, "[ ] ", plain(s))
		}
	}
	return name, b.String()
}

// Commands and addresses of the other platform can carry a secret in line: KEY=value, ?token=value,
// user:password@host, --token value, Authorization: Bearer value.
var (
	inlineValue = regexp.MustCompile("(^|[\\s\"'`;&|(?])([A-Za-z_][\\w.-]*)=(\"[^\"]*\"|'[^']*'|[^\\s&`\"']+)")
	inlineFlag  = regexp.MustCompile("(?i)((?:^|\\s)--?[\\w-]*(?:token|secret|passw|api-?key|credential)[\\w-]*\\s+|authorization:\\s*[a-z]+\\s+)(\"[^\"]*\"|'[^']*'|[^\\s&`\"']+)")
	inlineLogin = regexp.MustCompile(`://[^/\s@]+@`)
)

// plain is s on one line, without control characters and values.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.In(r, unicode.Cc, unicode.Cf) || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
	s = inlineLogin.ReplaceAllString(s, "://...@")
	s = inlineFlag.ReplaceAllString(s, "$1...")
	return strings.Join(strings.Fields(inlineValue.ReplaceAllString(s, "$1$2=...")), " ")
}

// wrap writes s after head, its further lines under its first. A word longer than a line stays whole, so that it can be copied.
func wrap(b *strings.Builder, head, s string) {
	pad := strings.Repeat(" ", utf8.RuneCountInString(head))
	b.WriteString(head)
	col := len(pad)
	for i, w := range strings.Fields(s) {
		n := utf8.RuneCountInString(w)
		switch {
		case i == 0:
		case col+1+n > reportWidth:
			b.WriteString("\n" + pad)
			col = len(pad)
		default:
			b.WriteByte(' ')
			col++
		}
		b.WriteString(w)
		col += n
	}
	b.WriteByte('\n')
}
