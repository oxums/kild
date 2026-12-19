// Package docs searches and serves the documentation site's pages (site.Docs)
// for the assistant, MCP clients and apps: an in-memory BM25 index over each
// page's title, headings and body, built once on first use.
package docs

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// ErrNotFound is returned by Page for a path that is no page.
var ErrNotFound = errors.New("no such docs page")

// ErrPastEnd is returned by Page for an offset past the page's last line.
var ErrPastEnd = errors.New("offset is past the end of the page")

// Hit is one search result.
type Hit struct {
	Path    string  // e.g. guides/github-app.mdx
	Title   string  // from the frontmatter
	Section string  // the heading the snippet is under; empty before the first heading
	Snippet string  // the best-matching line, cut around the first match
	Score   float64 // BM25, higher is better
}

// PageText is a page, or a window of its lines.
type PageText struct {
	Path, Title, Description string
	Text                     string // cleaned markdown
	TotalLines               int
	NextOffset               int // the offset that reads on; 0 when Text reaches the end
}

type page struct {
	path, slug, title, desc string
	lines                   []string
	section                 []string // heading each line is under
	tf                      map[string]float64
	length                  float64
}

// Index searches one docs tree. The zero value is not usable: call New.
type Index struct {
	fsys   fs.FS
	once   sync.Once
	err    error
	pages  []*page
	bySlug map[string]*page
	df     map[string]int
	avgLen float64
}

// New indexes the .md and .mdx files of fsys on first use.
func New(fsys fs.FS) *Index { return &Index{fsys: fsys} }

// Field weights: a term in the title counts as much as several in the body.
const (
	titleWeight   = 4
	headingWeight = 2
	k1, b         = 1.2, 0.75
	snippetRunes  = 240
)

func (ix *Index) load() error {
	ix.once.Do(func() {
		ix.bySlug, ix.df = map[string]*page{}, map[string]int{}
		ix.err = fs.WalkDir(ix.fsys, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !isPage(p) {
				return err
			}
			raw, err := fs.ReadFile(ix.fsys, p)
			if err != nil {
				return err
			}
			pg := parse(p, string(raw))
			ix.pages = append(ix.pages, pg)
			ix.bySlug[pg.slug] = pg
			return nil
		})
		var total float64
		for _, pg := range ix.pages {
			total += pg.length
			for t := range pg.tf {
				ix.df[t]++
			}
		}
		if len(ix.pages) > 0 {
			ix.avgLen = total / float64(len(ix.pages))
		}
	})
	return ix.err
}

// Len is the number of pages.
func (ix *Index) Len() (int, error) {
	err := ix.load()
	return len(ix.pages), err
}

// Search returns up to limit pages best matching q, best first.
func (ix *Index) Search(q string, limit int) ([]Hit, error) {
	if err := ix.load(); err != nil {
		return nil, err
	}
	terms := unique(tokens(q))
	n := float64(len(ix.pages))
	type scored struct {
		pg    *page
		score float64
	}
	var res []scored
	for _, pg := range ix.pages {
		var s float64
		for _, t := range terms {
			tf := pg.tf[t]
			if tf == 0 {
				continue
			}
			df := float64(ix.df[t])
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			s += idf * tf * (k1 + 1) / (tf + k1*(1-b+b*pg.length/ix.avgLen))
		}
		if s > 0 {
			res = append(res, scored{pg, s})
		}
	}
	sort.SliceStable(res, func(i, j int) bool { return res[i].score > res[j].score })
	if limit > 0 && len(res) > limit {
		res = res[:limit]
	}
	hits := make([]Hit, len(res))
	for i, r := range res {
		section, snip := snippet(r.pg, terms)
		hits[i] = Hit{Path: r.pg.path, Title: r.pg.title, Section: section, Snippet: snip, Score: math.Round(r.score*1000) / 1000}
	}
	return hits, nil
}

// Page reads a page by path (guides/github-app.mdx, guides/github-app or
// /guides/github-app/). offset skips that many lines; limit (0: all) and
// maxBytes (0: no cap) bound the window, and a cut window ends with a note
// that says how to read on.
func (ix *Index) Page(p string, offset, limit, maxBytes int) (*PageText, error) {
	if err := ix.load(); err != nil {
		return nil, err
	}
	pg := ix.bySlug[slugOf(strings.TrimSpace(p))]
	if pg == nil {
		return nil, ErrNotFound
	}
	out := &PageText{Path: pg.path, Title: pg.title, Description: pg.desc, TotalLines: len(pg.lines)}
	if offset < 0 {
		offset = 0
	}
	if offset > 0 && offset >= len(pg.lines) {
		return nil, fmt.Errorf("%w: offset %d, the page has %d lines", ErrPastEnd, offset, len(pg.lines))
	}
	end := len(pg.lines)
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	var sb strings.Builder
	i := offset
	for ; i < end; i++ {
		if maxBytes > 0 && i > offset && sb.Len()+len(pg.lines[i])+1 > maxBytes {
			break
		}
		sb.WriteString(pg.lines[i])
		sb.WriteByte('\n')
	}
	if i < len(pg.lines) {
		out.NextOffset = i
		fmt.Fprintf(&sb, "\n[Lines %d to %d of %d. Read on with get-docs-page path=%s offset=%d.]\n", offset+1, i, len(pg.lines), pg.path, i)
	}
	out.Text = sb.String()
	return out, nil
}

// Link is the address of a page: base plus the file path when base is a
// source browser (it contains /blob/, as on GitHub), else base plus the
// page's slug and a slash, as a published Starlight site serves it. Empty
// when base is.
func Link(base, p string) string {
	if base == "" {
		return ""
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	if strings.Contains(base, "/blob/") {
		return base + p
	}
	if s := slugOf(p); s != "" {
		return base + s + "/"
	}
	return base
}

func isPage(p string) bool { return strings.HasSuffix(p, ".md") || strings.HasSuffix(p, ".mdx") }

// slugOf maps a path, slug or site address to the page's slug: no extension,
// no slashes around it, index pages to their folder, lower case.
func slugOf(p string) string {
	p = strings.ToLower(strings.Trim(p, "/"))
	p = strings.TrimSuffix(strings.TrimSuffix(p, ".mdx"), ".md")
	if p == "index" {
		return ""
	}
	return strings.TrimSuffix(p, "/index")
}

var (
	fenceRe   = regexp.MustCompile("^\\s*(```|~~~)")
	importRe  = regexp.MustCompile(`^import\s+(?:\{([^}]*)\}|(\w+))[^;]*from\s+['"]`)
	exportRe  = regexp.MustCompile(`^export\s`)
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*#*\s*$`)
	attrRe    = regexp.MustCompile(`(\w+)=(?:"([^"]*)"|'([^']*)')`)
	blanksRe  = regexp.MustCompile(`\n{3,}`)
)

// parse reads frontmatter and cleans MDX: import and export lines go, the
// tags of imported components go but their text stays (a LinkCard becomes a
// link, a TabItem or Aside label a bold line), code blocks stay as they are.
func parse(p, raw string) *page {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	pg := &page{path: p, slug: slugOf(p), tf: map[string]float64{}}
	body := raw
	if rest, ok := strings.CutPrefix(raw, "---\n"); ok {
		if fm, after, ok := strings.Cut(rest, "\n---\n"); ok {
			body = after
			for _, l := range strings.Split(fm, "\n") {
				k, v, _ := strings.Cut(l, ":")
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				switch k {
				case "title":
					pg.title = v
				case "description":
					pg.desc = v
				}
			}
		}
	}
	if pg.title == "" {
		pg.title = pg.slug
	}
	var tagRe *regexp.Regexp
	if strings.HasSuffix(p, ".mdx") {
		var names []string
		for _, l := range strings.Split(body, "\n") {
			if m := importRe.FindStringSubmatch(l); m != nil {
				for _, n := range strings.Split(m[1]+","+m[2], ",") {
					if n = strings.TrimSpace(n); n != "" {
						names = append(names, regexp.QuoteMeta(n))
					}
				}
			}
		}
		if len(names) > 0 {
			tagRe = regexp.MustCompile(`</?(?:` + strings.Join(names, "|") + `)\b[^>]*?/?>`)
		}
	}
	var out []string
	inCode, isMDX := false, strings.HasSuffix(p, ".mdx")
	for _, l := range strings.Split(body, "\n") {
		if fenceRe.MatchString(l) {
			inCode = !inCode
		} else if !inCode && isMDX {
			if importRe.MatchString(l) || exportRe.MatchString(l) {
				continue
			}
			if tagRe != nil {
				l = tagRe.ReplaceAllStringFunc(l, tagText)
				if strings.TrimSpace(l) == "" {
					l = ""
				}
			}
		}
		out = append(out, l)
	}
	text := strings.TrimSpace(blanksRe.ReplaceAllString(strings.Join(out, "\n"), "\n\n"))
	pg.lines = strings.Split(text, "\n")

	add := func(s string, w float64) {
		for _, t := range tokens(s) {
			pg.tf[t] += w
			pg.length += w
		}
	}
	add(pg.title, titleWeight)
	add(pg.desc, headingWeight)
	section := ""
	inCode = false
	pg.section = make([]string, len(pg.lines))
	for i, l := range pg.lines {
		if fenceRe.MatchString(l) {
			inCode = !inCode
		} else if m := headingRe.FindStringSubmatch(l); m != nil && !inCode {
			section = m[2]
			pg.section[i] = section
			add(section, headingWeight)
			continue
		}
		pg.section[i] = section
		add(l, 1)
	}
	return pg
}

// tagText is what a component tag leaves behind.
func tagText(tag string) string {
	if strings.HasPrefix(tag, "</") {
		return ""
	}
	a := map[string]string{}
	for _, m := range attrRe.FindAllStringSubmatch(tag, -1) {
		a[m[1]] = m[2] + m[3]
	}
	label := a["title"]
	if label == "" {
		label = a["label"]
	}
	switch {
	case a["href"] != "" && label != "":
		s := "[" + label + "](" + a["href"] + ")"
		if a["description"] != "" {
			s += ": " + a["description"]
		}
		return s
	case label != "":
		return "**" + label + "**"
	}
	return ""
}

// snippet is the line (outside headings) sharing the most query terms with
// the query, cut around its first match, and the heading it is under.
func snippet(pg *page, terms []string) (string, string) {
	want := map[string]bool{}
	for _, t := range terms {
		want[t] = true
	}
	best, bestN := -1, 0
	for i, l := range pg.lines {
		if strings.HasPrefix(l, "#") {
			continue
		}
		seen, n := map[string]bool{}, 0
		for _, t := range tokens(l) {
			if want[t] && !seen[t] {
				seen[t], n = true, n+1
			}
		}
		if n > bestN {
			best, bestN = i, n
		}
	}
	if best < 0 {
		return "", pg.desc
	}
	line := []rune(strings.TrimSpace(pg.lines[best]))
	if len(line) <= snippetRunes {
		return pg.section[best], string(line)
	}
	// Start a little before the first matching word.
	lower := strings.ToLower(string(line))
	at := len(line)
	for _, t := range terms {
		if i := strings.Index(lower, t); i >= 0 {
			at = min(at, len([]rune(lower[:i])))
		}
	}
	start := max(0, min(at-snippetRunes/4, len(line)-snippetRunes))
	s := string(line[start : start+snippetRunes])
	if start > 0 {
		s = "…" + s
	}
	if start+snippetRunes < len(line) {
		s += "…"
	}
	return pg.section[best], s
}

var stop = map[string]bool{"a": true, "an": true, "the": true, "and": true, "or": true, "of": true, "to": true, "in": true,
	"on": true, "for": true, "is": true, "are": true, "be": true, "with": true, "how": true, "what": true, "do": true,
	"does": true, "it": true, "this": true, "that": true, "by": true, "as": true, "at": true, "from": true, "can": true, "i": true}

// tokens lowercases s, splits it on anything but letters and digits, drops
// stopwords and one-letter words, and folds a plural s.
func tokens(s string) []string {
	f := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	out := f[:0]
	for _, t := range f {
		if len(t) < 2 || stop[t] {
			continue
		}
		if len(t) > 3 && strings.HasSuffix(t, "s") && !strings.HasSuffix(t, "ss") {
			t = t[:len(t)-1]
		}
		out = append(out, t)
	}
	return out
}

func unique(ts []string) []string {
	seen := map[string]bool{}
	out := ts[:0]
	for _, t := range ts {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}
