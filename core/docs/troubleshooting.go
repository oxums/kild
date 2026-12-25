package docs

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
)

// Rows are the words a page's troubleshooting tables explain, each with its section.
type Rows []row

type row struct {
	re      *regexp.Regexp
	weight  int // the letters it names, so the most exact words win
	section string
}

var (
	reHeading = regexp.MustCompile(`^#{2,4} +(.+?)\s*$`)
	reBold    = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reNotSlug = regexp.MustCompile(`[^\p{L}\p{N}\-_ ]`)
)

// Troubleshooting reads the tables under a page's Troubleshooting heading: what
// stands in bold in a row's first cell is what a person sees, "…" is any text.
// So a new row is all it takes to link an error to its place. Rows of fewer
// than two words are left out: they would match by chance.
func Troubleshooting(fsys fs.FS, page string) Rows {
	raw, err := fs.ReadFile(fsys, page)
	if err != nil {
		return nil // the error stays without a link
	}
	var out Rows
	section, on := "", false
	for line := range strings.Lines(string(raw)) {
		if m := reHeading.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			section = anchor(m[1])
			on = section == "troubleshooting" || on && !strings.HasPrefix(line, "## ")
			continue
		}
		cells := strings.Split(line, "|")
		if !on || len(cells) < 3 {
			continue
		}
		for _, m := range reBold.FindAllStringSubmatch(cells[1], -1) {
			words := plainWords(m[1])
			if len(strings.Fields(words)) < 2 {
				continue
			}
			parts := strings.Split(words, "…")
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			out = append(out, row{regexp.MustCompile("(?is)" + strings.Join(parts, ".+?")), len(strings.ReplaceAll(words, "…", "")), section})
		}
	}
	return out
}

// In keeps the rows of these sections.
func (r Rows) In(sections ...string) Rows {
	return slices.DeleteFunc(slices.Clone(r), func(x row) bool { return !slices.Contains(sections, x.section) })
}

// Section is the anchor of the section that explains text, or empty.
func (r Rows) Section(text string) string {
	text = plainWords(text)
	best, section := 0, ""
	for _, x := range r {
		if x.weight > best && x.re.MatchString(text) {
			best, section = x.weight, x.section
		}
	}
	return section
}

// plainWords is text without code marks, its spaces single.
func plainWords(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "")), " ")
}

// anchor is a heading's id, as GitHub and the site make it (github-slugger).
func anchor(heading string) string {
	return strings.ReplaceAll(reNotSlug.ReplaceAllString(strings.ToLower(heading), ""), " ", "-")
}
