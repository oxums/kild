// Package sourcemap finds the original place of a position in a built
// JavaScript file (ECMA-426, the source map format).
//
// A map comes out of somebody's build, or is uploaded, so it is data from
// outside: it is never unfolded in memory. One pass over the mappings looks for
// the positions asked for and keeps nothing else, so a map with millions of
// segments costs a moment of one processor and no memory. File names in it are
// only ever shown, never opened, and an address in it is never fetched.
package sourcemap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// ErrBroken: this is no source map that Kild can read.
var ErrBroken = errors.New("the source map cannot be read")

// Position is a place in the built file, from 1 as in a stack trace.
type Position struct{ Line, Column int }

// Place is where it came from.
type Place struct {
	File    string
	Line    int
	Column  int
	Name    string // what stood there before the build renamed it
	Library bool   // the map says that it is not the app's own code
	First   int    // the line number of Code[0]
	Code    []string
	defined map[string]bool
}

// Defines reports whether the original file seems to have a function of that name, one of those Look was asked
// about: the build did not rename it.
func (p Place) Defines(name string) bool { return p.defined[strings.TrimPrefix(name, "#")] }

// Limits bound the work on one map.
type Limits struct {
	Segments int // read before giving up
	Context  int // lines of code before and after
}

const (
	maxSections = 10_000
	maxLineLen  = 300
	maxName     = 200
)

type file struct {
	Version        json.RawMessage `json:"version"`
	SourceRoot     json.RawMessage `json:"sourceRoot"`
	Sources        json.RawMessage `json:"sources"`
	SourcesContent json.RawMessage `json:"sourcesContent"`
	Names          json.RawMessage `json:"names"`
	Mappings       string          `json:"mappings"`
	Ignore         json.RawMessage `json:"ignoreList"`
	XIgnore        json.RawMessage `json:"x_google_ignoreList"`
	Sections       json.RawMessage `json:"sections"`
}

// hit is the segment that covers a position, counted from 0.
type hit struct{ src, line, col, name int }

// Look finds positions of one built file. What is not in the map is left out. names are functions to look for in the
// original files, for Place.Defines. Each file is read once for the lines and once for the names, however many are asked.
func Look(b []byte, at []Position, lim Limits, names ...string) (map[Position]Place, error) {
	b = bytes.TrimPrefix(b, []byte(")]}'")) // some servers put this before JSON
	r := &reader{lim: lim, left: lim.Segments, names: map[string]bool{}}
	for _, n := range names {
		if n = strings.TrimPrefix(n, "#"); n != "" {
			r.names[n] = true
		}
	}
	return r.look(b, at, true)
}

// reader is what one Look needs everywhere.
type reader struct {
	lim   Limits
	left  int // segments
	names map[string]bool
}

// Check reads a whole map and says what is wrong with it.
func Check(b []byte, segments int) error {
	_, err := Look(b, []Position{{Line: 1 << 30, Column: 1}}, Limits{Segments: segments})
	return err
}

func (r *reader) look(b []byte, at []Position, outer bool) (map[Position]Place, error) {
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%w: it is not JSON of the expected form", ErrBroken)
	}
	if len(f.Sections) > 0 && f.Sections[0] == '[' {
		if !outer {
			return nil, fmt.Errorf("%w: it has sections inside of sections", ErrBroken)
		}
		return r.sections(f.Sections, at)
	}
	at = slices.Clone(at)
	slices.SortFunc(at, func(a, b Position) int {
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return a.Column - b.Column
	})
	at = slices.Compact(at)
	if f.Mappings == "" && len(f.Sources) == 0 {
		return nil, fmt.Errorf("%w: it has neither mappings nor sources", ErrBroken)
	}
	hits, err := scan(f.Mappings, at, &r.left)
	if err != nil {
		return nil, err
	}
	srcs, names := map[int]string{}, map[int]string{}
	for _, h := range hits {
		srcs[h.src] = ""
		if h.name >= 0 {
			names[h.name] = ""
		}
	}
	code := map[int]string{}
	for i := range srcs {
		code[i] = ""
	}
	if err := errors.Join(pick(f.Sources, srcs), pick(f.Names, names), pick(f.SourcesContent, code)); err != nil {
		return nil, err
	}
	var root string
	_ = json.Unmarshal(f.SourceRoot, &root) // none, or no text: ""
	lib := ignored(f.Ignore, srcs)
	for i := range ignored(f.XIgnore, srcs) {
		lib[i] = true
	}
	lines := map[int][]int{} // that are needed, by source
	for _, h := range hits {
		lines[h.src] = append(lines[h.src], h.line)
	}
	starts, defined := map[int]map[int]int{}, map[int]map[string]bool{}
	for i, c := range code {
		if c != "" {
			starts[i], defined[i] = startsOf(c, lines[i], r.lim.Context), definedIn(c, r.names)
		}
	}
	out := make(map[Position]Place, len(hits))
	for p, h := range hits {
		if srcs[h.src] == "" {
			continue
		}
		pl := Place{File: Clean(root, srcs[h.src]), Line: h.line + 1, Column: h.col + 1, Library: lib[h.src]}
		if n := names[h.name]; len(n) <= maxName {
			pl.Name = n
		}
		if c := code[h.src]; c != "" {
			pl.First, pl.Code = around(c, starts[h.src], h.line, r.lim.Context)
			pl.defined = defined[h.src]
		}
		out[p] = pl
	}
	return out, nil
}

// sections reads a map made of maps, as Turbopack writes them.
func (r *reader) sections(raw json.RawMessage, at []Position) (map[Position]Place, error) {
	type section struct {
		Offset struct{ Line, Column int }
		Map    json.RawMessage
	}
	var list []section
	d := json.NewDecoder(bytes.NewReader(raw))
	_, _ = d.Token() // the [ that was seen
	for d.More() {
		var s section
		if err := d.Decode(&s); err != nil || len(list) == maxSections || s.Offset.Line < 0 || s.Offset.Column < 0 {
			return nil, fmt.Errorf("%w: its sections are broken or more than %d", ErrBroken, maxSections)
		}
		list = append(list, s)
	}
	by := map[int][]Position{}
	for _, p := range at {
		in := -1
		for i, s := range list {
			if s.Offset.Line < p.Line-1 || s.Offset.Line == p.Line-1 && s.Offset.Column <= p.Column-1 {
				in = i
			}
		}
		if in >= 0 && len(list[in].Map) > 0 { // one with an address instead of a map is left out
			by[in] = append(by[in], p)
		}
	}
	out := map[Position]Place{}
	for i, ps := range by {
		o := list[i].Offset
		inner := func(p Position) Position {
			if p.Line-1 == o.Line {
				p.Column -= o.Column
			}
			p.Line -= o.Line
			return p
		}
		ask := make([]Position, len(ps))
		for k, p := range ps {
			ask[k] = inner(p)
		}
		found, err := r.look(list[i].Map, ask, false)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if pl, ok := found[inner(p)]; ok {
				out[p] = pl
			}
		}
	}
	return out, nil
}

var digits = func() (d [256]int8) {
	for i := range d {
		d[i] = -1
	}
	for i, c := range []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/") {
		d[c] = int8(i) //nolint:gosec // below 64
	}
	return d
}()

// scan goes over the mappings once. at is sorted; a position belongs to the last segment before it on its line.
func scan(m string, at []Position, left *int) (map[Position]hit, error) {
	hits := map[Position]hit{}
	bad := func(why string) (map[Position]hit, error) { return nil, fmt.Errorf("%w: %s", ErrBroken, why) }
	var col int
	var cur hit  // running totals: every number is the difference to the one before
	var last hit // of the newest segment on this line
	line, has := 1, false
	next := 0
	// before gives the positions on this line up to column c (from 0, not included) the newest segment.
	before := func(c int) {
		for next < len(at) && at[next].Line == line && at[next].Column-1 < c {
			if has && last.src >= 0 {
				hits[at[next]] = last
			}
			next++
		}
	}
	const end = 1 << 31
	for i := 0; next < len(at); {
		if i == len(m) {
			before(end)
			break
		}
		switch m[i] {
		case ';':
			before(end)
			line, col, has = line+1, 0, false
			for next < len(at) && at[next].Line < line {
				next++
			}
			i++
			continue
		case ',':
			i++
			continue
		}
		if *left--; *left < 0 {
			return bad("it has more segments than issues.sourcemaps.max_segments")
		}
		var v [5]int
		n := 0
		for i < len(m) && m[i] != ',' && m[i] != ';' {
			num, shift := 0, 0
			for {
				if i == len(m) {
					return bad("its mappings end in the middle")
				}
				d := int(digits[m[i]])
				if d < 0 || shift > 30 {
					return bad("its mappings are not valid")
				}
				i++
				num |= (d & 31) << shift
				shift += 5
				if d&32 == 0 {
					break
				}
			}
			if n == len(v) {
				return bad("its mappings are not valid")
			}
			if v[n] = num >> 1; num&1 == 1 {
				v[n] = -v[n]
			}
			n++
		}
		if n != 1 && n != 4 && n != 5 {
			return bad("its mappings are not valid")
		}
		col += v[0]
		before(col)
		has, last = true, hit{src: -1}
		if n >= 4 {
			cur.src, cur.line, cur.col = cur.src+v[1], cur.line+v[2], cur.col+v[3]
			last = hit{src: cur.src, line: cur.line, col: cur.col, name: -1}
			if n == 5 {
				cur.name += v[4]
				last.name = cur.name
			}
		}
		if col < 0 || col > end || cur.src < 0 || cur.src > end || cur.line < 0 || cur.line > end || cur.col < 0 || cur.col > end || cur.name < 0 || cur.name > end {
			return bad("its mappings point outside of it")
		}
	}
	return hits, nil
}

// pick reads some entries of a list of texts and steps over the others: unfolding a list of a million empty
// texts would take far more memory than the map itself. raw is valid JSON.
func pick(raw json.RawMessage, want map[int]string) error {
	if len(want) == 0 || len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	found := 0
	n := 0
	for i := 1; i < len(raw) && found < len(want); {
		switch raw[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case ',':
			i++
			n++
		case ']':
			return nil
		case 'n': // null: not known
			i += len("null")
		case '"':
			end := i + 1
			for raw[end] != '"' {
				if raw[end] == '\\' {
					end++
				}
				end++
			}
			if _, ok := want[n]; ok {
				var s string
				if err := json.Unmarshal(raw[i:end+1], &s); err != nil {
					return fmt.Errorf("%w: %v", ErrBroken, err)
				}
				want[n] = s
				found++
			}
			i = end + 1
		default:
			return fmt.Errorf("%w: a list of texts has something else in it", ErrBroken)
		}
	}
	return nil
}

// ignored are those of srcs that the map lists as somebody else's code.
func ignored(raw json.RawMessage, srcs map[int]string) map[int]bool {
	out := map[int]bool{}
	if len(raw) == 0 || raw[0] != '[' {
		return out
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	_, _ = d.Token() // the [ that was seen
	for d.More() {
		var i int
		if d.Decode(&i) == nil {
			if _, ok := srcs[i]; ok {
				out[i] = true
			}
		}
	}
	return out
}

// startsOf finds where the first of the lines around each of lines starts, in one go over the file.
func startsOf(code string, lines []int, n int) map[int]int {
	lines = slices.Clone(lines)
	slices.Sort(lines)
	out := map[int]int{}
	at, line := 0, 0
	for _, want := range slices.Compact(lines) {
		for want = max(want-n, 0); line < want; line++ {
			k := strings.IndexByte(code[at:], '\n')
			if k < 0 {
				return out
			}
			at += k + 1
		}
		out[want] = at
	}
	return out
}

// around cuts the lines around one out of a file, counted from 0.
func around(code string, starts map[int]int, line, n int) (first int, out []string) {
	from := max(line-n, 0)
	at, ok := starts[from]
	if !ok {
		return 0, nil
	}
	code = code[at:]
	for i := from; i <= line+n; i++ {
		l, rest, more := strings.Cut(code, "\n")
		l = strings.TrimSuffix(l, "\r")
		if len(l) > maxLineLen {
			l = strings.ToValidUTF8(l[:maxLineLen], "") + "…"
		}
		out = append(out, l)
		if code = rest; !more {
			break
		}
	}
	if from+len(out) <= line {
		return 0, nil // the file is shorter than the map says
	}
	return from + 1, out
}

// definedIn finds which of names the code seems to define as functions, in one go over it: total(, total<T>(,
// total = (, total = async, total: function.
func definedIn(code string, names map[string]bool) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < len(code) && len(out) < len(names); {
		if !inName(code[i]) {
			i++
			continue
		}
		from := i
		for i < len(code) && inName(code[i]) {
			i++
		}
		if name := code[from:i]; names[name] && !out[name] && body(code[i:min(i+60, len(code))]) {
			out[name] = true
		}
	}
	return out
}

func inName(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// body reports whether s goes on like a function after its name.
func body(s string) bool {
	const space = " \t\r\n"
	s = strings.TrimLeft(s, space)
	if s == "" {
		return false
	}
	switch s[0] {
	case '(', '<':
		return true
	case '=', ':':
	default:
		return false
	}
	s = strings.TrimLeft(s[1:], space)
	if strings.HasPrefix(s, "(") {
		return true
	}
	for _, w := range []string{"async", "function"} {
		if rest, ok := strings.CutPrefix(s, w); ok && (rest == "" || !inName(rest[0])) {
			return true
		}
	}
	return false
}

var reScheme = regexp.MustCompile(`^[a-zA-Z][\w+.-]*:/{2,3}(?:\[project\]/)?|^\[project\]/`)

// Clean is a source's name as a path inside of the project: without a bundler's scheme (webpack://shop/./src/a.ts)
// and without ways out of the folder. It is for reading and grouping only.
func Clean(root, name string) string {
	s := strings.ReplaceAll(name, `\`, "/")
	if root != "" && !reScheme.MatchString(s) && !strings.HasPrefix(s, "/") {
		s = strings.TrimSuffix(root, "/") + "/" + s
	}
	if m := reScheme.FindString(s); m != "" {
		s = s[len(m):]
		if strings.HasPrefix(m, "webpack:") && !strings.HasPrefix(s, "./") && !strings.HasPrefix(s, "/") { // the package's name
			if _, rest, ok := strings.Cut(s, "/"); ok && (strings.HasPrefix(rest, "./") || strings.HasPrefix(rest, "../") || strings.HasPrefix(rest, "node_modules/")) {
				s = rest
			}
		}
	}
	s, _, _ = strings.Cut(s, "?") // webpack tells the parts of a file apart so
	s = strings.TrimPrefix(path.Clean("/"+s), "/")
	if s == "" {
		return "(unknown)"
	}
	return s
}

var reDebugID = regexp.MustCompile(`"debug_?[iI][dD]"\s*:\s*"([0-9a-fA-F]{8}-?(?:[0-9a-fA-F]{4}-?){3}[0-9a-fA-F]{12})"`)

// DebugID is the id that build tools of SDKs write into a map and its script, or "".
func DebugID(b []byte) string {
	if m := reDebugID.FindSubmatch(b); m != nil {
		return NormalID(string(m[1]))
	}
	return ""
}

// NormalID is a Debug ID in one form.
func NormalID(s string) string { return strings.ToLower(strings.ReplaceAll(s, "-", "")) }
