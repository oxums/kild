package issues

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// IssueFrame is one line of a call stack.
type IssueFrame struct {
	Function string `json:"function,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	App      bool   `json:"app" doc:"The app's own code. false: a library or the runtime."`
	Text     string `json:"text" doc:"As it was printed."`

	// Only of an error that an SDK sent.
	Column   int      `json:"column,omitempty"`
	Library  bool     `json:"library,omitempty" doc:"The SDK or the source map says that it is not the app's own code."`
	CodeLine int      `json:"codeLine,omitempty" doc:"The number of the first line of code."`
	Code     []string `json:"code,omitempty" doc:"The lines of code around it."`
	Built    string   `json:"built,omitempty" doc:"Where it is in the built file that ran, when file and line are the original ones: /assets/index-a1b2.js:1:1048."`
	NoMap    string   `json:"noMap,omitempty" enum:"none,missing,off,elsewhere,large,broken,busy,outside" doc:"Why a built file's original place is not known. none: the deployment has no source maps at all. missing: it has none for this file. off: issues.sourcemaps is off. elsewhere: the file is from another server. large, broken, busy: over a limit, unreadable, or issues.sourcemaps.reads was reached. outside: the map does not cover this place."`
}

// IssueException is one error of a trace, with its frames from the newest call to the oldest.
type IssueException struct {
	Type    string       `json:"type,omitempty"`
	Message string       `json:"message,omitempty"`
	Frames  []IssueFrame `json:"frames" nullable:"false"`
}

// IssueTrace is an error as it was read out of its text.
type IssueTrace struct {
	Language   string           `json:"language,omitempty" doc:"java, javascript, dotnet, python, go, ruby, php, rust, elixir or dart. Empty: a message without a trace."`
	Exceptions []IssueException `json:"exceptions" nullable:"false" doc:"In the order they were printed. A chained error has several."`
	Cause      int              `json:"cause" doc:"Which of them is the innermost error: it names the issue."`
}

func (t *IssueTrace) cause() *IssueException {
	if t.Cause < len(t.Exceptions) {
		return &t.Exceptions[t.Cause]
	}
	return &IssueException{}
}

// ---- reading ----

// Parse reads the text of an error: a trace, or a message.
func Parse(text string) *IssueTrace {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		switch {
		case strings.HasSuffix(l, "Traceback (most recent call last):"), i == 0 && rePySyntax.MatchString(l):
			return parsePython(lines[i:])
		case i > 0 && strings.HasPrefix(l, "\t") && reGoFile.MatchString(l): // zap prints the frames only
			return parseGo(lines)
		case strings.HasPrefix(l, "goroutine ") && reGoroutine.MatchString(l):
			return parseGo(lines)
		case strings.Contains(l, "panicked at ") && reRustHead.MatchString(l):
			return parseRust(lines[i:])
		}
	}
	if _, st, ok := header(lines[0]); ok && st == inGoPanic {
		return parseGo(lines)
	}
	if tr := parseHeaded(lines); tr != nil {
		return tr
	}
	typ, msg := readMessage(cut(text, headMax))
	return &IssueTrace{Exceptions: []IssueException{{Type: typ, Message: msg, Frames: []IssueFrame{}}}}
}

func parsePython(lines []string) *IssueTrace {
	tr := &IssueTrace{Language: "python"}
	cur := IssueException{Frames: []IssueFrame{}}
	ended := false
	group := strings.HasSuffix(lines[0], groupHead)
	push := func() {
		if cur.Type != "" || len(cur.Frames) > 0 {
			reverse(cur.Frames) // the newest call first, as in every other language
			tr.Exceptions = append(tr.Exceptions, cur)
		}
		cur, ended = IssueException{Frames: []IssueFrame{}}, false
	}
	for _, l := range lines {
		if group { // drawn as a tree
			if reGroupLine.MatchString(l) {
				continue
			}
			l = reGroupBar.ReplaceAllString(l, "")
		}
		switch {
		case strings.HasSuffix(l, "Traceback (most recent call last):"):
			push()
		case ended && pyChained(l):
		case ended && l == "":
		case ended && len(cur.Message) > headMax:
		case ended:
			cur.Message += "\n" + l
		default:
			if m := rePyFrame.FindStringSubmatch(l); m != nil {
				n, _ := strconv.Atoi(m[2])
				cur.Frames = append(cur.Frames, IssueFrame{Function: m[3], File: m[1], Line: n, Text: l})
			} else if l != "" && l[0] != ' ' && l[0] != '\t' && rePyType.MatchString(l) {
				cur.Type, cur.Message, _ = strings.Cut(l, ":")
				cur.Message, ended = strings.TrimSpace(cur.Message), true
			} else if len(cur.Frames) > 0 && l != "" && len(cur.Frames[len(cur.Frames)-1].Text) < headMax {
				cur.Frames[len(cur.Frames)-1].Text += "\n" + l
			}
		}
	}
	push()
	if group {
		return tr.done(1) // the first of those the group is made of
	}
	return tr.done(0) // the first one printed is the one the others came from
}

func parseGo(lines []string) *IssueTrace {
	e := IssueException{Frames: []IssueFrame{}} // a stack a logger took is no panic
	i, seen := 0, false
	for ; i < len(lines); i++ {
		l := lines[i]
		if reGoroutine.MatchString(l) {
			i++
			break
		}
		if i+1 < len(lines) && strings.HasPrefix(lines[i+1], "\t") && reGoFile.MatchString(lines[i+1]) {
			break
		}
		if seen {
			if len(e.Message) < headMax && l != "" && l[0] != '[' && l[0] != '\t' && !strings.HasPrefix(l, "runtime") {
				e.Message += "\n" + l
			}
			continue
		}
		msg := ""
		if _, m, ok := strings.Cut(l, "http: panic serving "); ok {
			_, msg, _ = strings.Cut(m, ": ")
		} else if _, m, ok := strings.Cut(l, "fatal error: "); ok {
			e.Type, msg = "fatal error", m
		} else if _, m, ok := strings.Cut(l, "panic: "); ok {
			msg = m
		} else {
			if len(e.Message) < headMax {
				e.Message = strings.TrimSpace(e.Message + "\n" + l)
			}
			continue
		}
		if e.Type == "" {
			e.Type = "panic"
		}
		if m, ok := strings.CutPrefix(msg, "runtime error: "); ok {
			e.Type, msg = "runtime error", m
		}
		e.Message, seen = strings.TrimSuffix(msg, " [recovered]"), true
	}
	for ; i < len(lines); i++ {
		l := lines[i]
		if reGoroutine.MatchString(l) {
			break
		}
		if l == "" || l[0] == '\t' {
			continue
		}
		f := IssueFrame{Text: l, Function: goFunc(l)}
		if i+1 < len(lines) {
			if m := reGoFile.FindStringSubmatch(lines[i+1]); m != nil {
				f.File, f.Text = m[1], l+"\n"+lines[i+1]
				f.Line, _ = strconv.Atoi(m[2])
				i++
			}
		}
		if f.Function == "panic" { // what is above it is the runtime reporting it
			e.Frames = e.Frames[:0]
		}
		e.Frames = append(e.Frames, f)
	}
	return (&IssueTrace{Language: "go", Exceptions: []IssueException{e}}).done(0)
}

// goFunc is a call without its arguments: they are addresses.
func goFunc(l string) string {
	l = strings.TrimPrefix(l, "created by ")
	if i := strings.Index(l, " in goroutine "); i > 0 {
		l = l[:i]
	}
	if strings.HasSuffix(l, ")") {
		if i := strings.LastIndexByte(l, '('); i > 0 {
			l = l[:i]
		}
	}
	return l
}

func parseRust(lines []string) *IssueTrace {
	m := reRustHead.FindStringSubmatch(lines[0])
	n, _ := strconv.Atoi(m[4])
	at := IssueFrame{File: m[3], Line: n, Text: "at " + m[3] + ":" + m[4]}
	e := IssueException{Type: "panic", Message: m[2], Frames: []IssueFrame{}}
	i := 1
	for ; i < len(lines) && lines[i] != "stack backtrace:"; i++ {
		if strings.HasPrefix(lines[i], "note: ") || lines[i] == "" || len(e.Message) > headMax {
			continue
		}
		e.Message = strings.TrimSpace(e.Message + "\n" + lines[i])
	}
	for ; i < len(lines); i++ {
		l := lines[i]
		if f := reRustFn.FindStringSubmatch(l); f != nil {
			e.Frames = append(e.Frames, IssueFrame{Function: f[1], Text: l})
		} else if f := reRustAt.FindStringSubmatch(l); f != nil && len(e.Frames) > 0 {
			last := &e.Frames[len(e.Frames)-1]
			last.File, last.Text = strings.TrimPrefix(f[1], "./"), last.Text+"\n"+l
			last.Line, _ = strconv.Atoi(f[2])
		}
	}
	if len(e.Frames) == 0 {
		e.Frames = []IssueFrame{at}
	}
	return (&IssueTrace{Language: "rust", Exceptions: []IssueException{e}}).done(0)
}

// parseHeaded reads the languages that print the type and the message, then the frames.
func parseHeaded(lines []string) *IssueTrace {
	tr := &IssueTrace{}
	var open []int // .NET: errors whose inner one is being read
	cause, suppressed := 0, false
	said := "" // the newest error's message without its last line
	chain := false
	closed := false // Rails closes a message with "):"; what follows are causes and source code
	last := func() *IssueException {
		if len(tr.Exceptions) == 0 {
			return nil
		}
		if n := len(open); n > 0 {
			return &tr.Exceptions[open[n-1]]
		}
		return &tr.Exceptions[len(tr.Exceptions)-1]
	}
	begin := func(typ, msg string) {
		said = msg
		if e := last(); e != nil && len(e.Frames) == 0 && len(open) == 0 { // a logger's line before the error itself
			*e = IssueException{Type: typ, Message: msg, Frames: []IssueFrame{}}
			return
		}
		tr.Exceptions = append(tr.Exceptions, IssueException{Type: typ, Message: msg, Frames: []IssueFrame{}})
	}
	inner := func(typ, msg string) {
		tr.Exceptions = append(tr.Exceptions, IssueException{Type: typ, Message: msg, Frames: []IssueFrame{}})
		if !suppressed {
			cause = len(tr.Exceptions) - 1
		}
	}
	for i, l := range lines {
		s := strings.TrimSpace(l)
		e := last()
		if e != nil {
			if f, lang, ok := frame(l, s); ok {
				e.Frames = append(e.Frames, f)
				tr.Language = orStr(tr.Language, lang)
				continue
			}
		}
		switch {
		case strings.HasPrefix(s, "Caused by:"), strings.HasPrefix(s, "[cause]: "), strings.HasPrefix(s, "Suppressed: "), strings.HasPrefix(s, "---> "):
			if strings.HasPrefix(s, "Suppressed: ") {
				suppressed = true
			} else if l[0] != ' ' && l[0] != '\t' {
				suppressed = false
			}
			_, rest, _ := strings.Cut(s, " ")
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "by:"))
			if rest == "" && s == "Caused by:" && e != nil && len(e.Frames) == 0 { // Rust's anyhow: the causes are lines of their own
				chain, tr.Language = true, "rust"
				continue
			}
			if h := firstJavaHead(rest); h != nil {
				inner(h[1], h[2])
			} else if rest != "" {
				inner("", rest)
			}
			if strings.HasPrefix(s, "---> ") && len(tr.Exceptions) > 1 {
				if len(open) == 0 {
					open = append(open, len(tr.Exceptions)-2)
				}
				open = append(open, len(tr.Exceptions)-1)
				tr.Language = "dotnet"
			}
			continue
		case strings.HasPrefix(s, "--- End of inner exception") && len(open) > 0:
			open = open[:len(open)-1]
			continue
		case strings.HasPrefix(s, "--- End of "), s == "Stack trace:", s == "[stacktrace]", strings.HasPrefix(s, "thrown in "), strings.HasPrefix(s, "… "):
			continue
		}
		if m := rePHPThrown.FindStringSubmatch(l); m != nil && (rePHPHead.MatchString(l) || strings.HasPrefix(l, "Next ") || strings.Contains(l, "exception ")) {
			n, _ := strconv.Atoi(m[4])
			begin(m[1], m[2])
			tr.Language = "php"
			last().Frames = append(last().Frames, IssueFrame{File: m[3], Line: n, Text: "in " + m[3] + ":" + m[4]})
			continue
		}
		if m := rePHPFatal.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[4])
			begin(m[1], m[2])
			tr.Language = "php"
			last().Frames = append(last().Frames, IssueFrame{File: m[3], Line: n, Text: "in " + m[3] + ":" + m[4]})
			continue
		}
		if m := reMonolog.FindStringSubmatch(l); m != nil && e == nil {
			n, _ := strconv.Atoi(m[4])
			begin(strings.ReplaceAll(m[1], `\\`, `\`), m[2])
			tr.Language = "php"
			last().Frames = append(last().Frames, IssueFrame{File: m[3], Line: n, Text: "in " + m[3] + ":" + m[4]})
			continue
		}
		if e == nil && i+1 < len(lines) && bareFrames(l, lines[i+1]) == "ruby" {
			m := reRubyLog.FindStringSubmatch(l)
			begin(m[2], m[1])
			tr.Language = "ruby"
			continue
		}
		if m := reRubyHead.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[2])
			if e == nil || len(e.Frames) == 0 {
				begin(m[5], m[4])
			} else {
				inner(m[5], m[4])
			}
			tr.Language = "ruby"
			tr.Exceptions[len(tr.Exceptions)-1].Frames = []IssueFrame{{Function: m[3], File: m[1], Line: n, Text: m[1] + ":" + m[2] + ":in '" + m[3] + "'"}}
			continue
		}
		if m := reRailsHead.FindStringSubmatch(l); m != nil || (e == nil || strings.Contains(l, "Information for")) && railsOpen(l) {
			closed = m != nil
			if !closed {
				m = reRailsOpen.FindStringSubmatch(l)
			}
			if e == nil || len(e.Frames) == 0 {
				begin(m[1], m[2])
			} else {
				inner(m[1], m[2])
			}
			tr.Language = "ruby"
			continue
		}
		if e == nil || len(e.Frames) == 0 {
			if m := reElixirHead.FindStringSubmatch(l); m != nil {
				begin(m[1], m[2])
				tr.Language = "elixir"
				continue
			}
			if s == "Unhandled exception:" {
				tr.Language = "dart"
				continue
			}
			if tr.Language == "dart" && e == nil {
				typ, msg, _ := strings.Cut(s, ": ")
				begin(typ, msg)
				continue
			}
			if h := firstJavaHead(l); h != nil && (e == nil || i < 3 && l[0] != ' ') {
				if h[1] == "error" {
					h[1] = "Error"
				}
				begin(h[1], h[2])
				continue
			}
			switch {
			case e == nil || s == "" || closed || tr.Language == "ruby" && reTag.MatchString(s):
			case chain && s == "Stack backtrace:":
				closed = true
			case chain: // as anyhow writes them in one line
				if len(e.Message) < headMax {
					e.Message += ": " + reChain.ReplaceAllString(s, "")
				}
			case tr.Language == "ruby" && strings.HasSuffix(s, "):"):
				closed, e.Message = true, strings.TrimSpace(cut(e.Message+"\n"+strings.TrimSuffix(s, "):"), headMax))
			case strings.Trim(s, "^~") == "": // Deno: the line above it is source code
				e.Message = said
			case len(e.Message) < headMax && !reCodeLine.MatchString(l): // the message goes on
				said, e.Message = e.Message, strings.TrimSpace(e.Message+"\n"+s)
			}
		}
	}
	if len(tr.Exceptions) == 0 {
		return nil
	}
	if tr.Language == "" && len(tr.Exceptions) == 1 && len(tr.Exceptions[0].Frames) == 0 {
		return nil // a message
	}
	return tr.done(cause)
}

func (t *IssueTrace) done(cause int) *IssueTrace {
	t.Cause = min(cause, max(len(t.Exceptions)-1, 0))
	if t.Exceptions == nil {
		t.Exceptions = []IssueException{}
	}
	return t
}

var (
	reChain     = regexp.MustCompile(`^\d+: `)
	reTag       = regexp.MustCompile(`^\[[^\]\s]*\]$`) // Rails starts each line with the id of the request
	reGroupBar  = regexp.MustCompile(`^\s*(?:\| ?)+`)
	reGroupLine = regexp.MustCompile(`^[\s|]*\+[-+]`)
	rePyFrame   = regexp.MustCompile(`^[\s|>]*File "(.+)", line (\d+)(?:, in (.+))?$`)
	reGoFile    = regexp.MustCompile(`^\t(.+\.(?:go|s|c|cgo1\.go)):(\d+)(?: \+0x[0-9a-f]+)?`)
	reRustFn    = regexp.MustCompile(`^\s+\d+:\s+(?:0x[0-9a-f]+ - )?(.+)$`)
	reRustAt    = regexp.MustCompile(`^\s+at (.+?):(\d+)(?::\d+)?$`)
	reJSParen   = regexp.MustCompile(`^at (?:async )?(?:new )?(.+?) \((.*?)(?::(\d+))?(?::\d+)?\)(?: \{)?$`)
	reJSBare    = regexp.MustCompile(`^at (?:async )?(.+?):(\d+)(?::\d+)?(?: \{)?$`)
	reJavaFrame = regexp.MustCompile(`^at (?:[\w.\-@$]*/+)*([\w.$<>\-]+)\(([^()]*?)(?::(\d+))?\)(?: ~?\[.*\])?$`)
	reNetFrame  = regexp.MustCompile(`^at (.+?\(.*?\))(?: in (.+?):line (\d+))?$`)
	reRubyAt    = regexp.MustCompile("^(?:\\[[^\\]]*\\] )*(?:from |\\d+: from )?(\\S.*?):(\\d+):in [`'](.+)'$")
	rePHPAt     = regexp.MustCompile(`^#\d+ (?:(.+?)\((\d+)\)|(\[internal function\])): (.+)$`)
	reDartAt    = regexp.MustCompile(`^#\d+\s+(.+) \((.+?)(?::(\d+))?(?::\d+)?\)$`)
	reElixirAt  = regexp.MustCompile(`^(?:\(([\w]+) [^)]+\) )?(?:([^\s:]+\.(?:exs?|erl|eex|heex|leex)):(\d+): )?(\(?:?[\w.:"@]+.*|anonymous fn.*)$`)
	rePHPThrown = regexp.MustCompile(`(?:Uncaught |Next |[Ee]xception ')([A-Za-z_\\][\w\\]*)'?(?:: | with message ')?(.*?)'? in (\S+?):(\d+)$`)
	rePHPFatal  = regexp.MustCompile(`(?:PHP )?((?:Fatal|Parse|Recoverable fatal) error):\s+(.*?) in (\S+?) on line (\d+)$`)
	reCodeLine  = regexp.MustCompile(`^\s*(?:\d+ \|.*|\^+|[~^]+)\s*$`)
)

// frame reads one line of a call stack.
func frame(l, s string) (IssueFrame, string, bool) {
	f := IssueFrame{Text: strings.TrimSuffix(l, " {")}
	switch {
	case strings.HasPrefix(s, "at ") && isFrame(s):
		if len(l) == len(s) { // a sentence, not a frame
			return f, "", false
		}
		if m := reNetFrame.FindStringSubmatch(s); m != nil && (m[2] != "" || reNetArgs.MatchString(m[1])) {
			f.Function, f.File = m[1], m[2]
			if i := strings.IndexByte(f.Function, '('); i > 0 {
				f.Function = f.Function[:i]
			}
			f.Line, _ = strconv.Atoi(m[3])
			return f, "dotnet", true
		}
		if m := reJavaFrame.FindStringSubmatch(s); m != nil && !strings.Contains(m[2], "/") && strings.Contains(m[1], ".") {
			f.Function, f.File = m[1], m[2]
			f.Line, _ = strconv.Atoi(m[3])
			return f, "java", true
		}
		if m := reJSParen.FindStringSubmatch(s); m != nil {
			f.Function, f.File = m[1], m[2]
			f.Line, _ = strconv.Atoi(m[3])
			return f, "javascript", true
		}
		if m := reJSBare.FindStringSubmatch(s); m != nil {
			f.File = m[1]
			f.Line, _ = strconv.Atoi(m[2])
			return f, "javascript", true
		}
		f.Function = strings.TrimPrefix(s, "at ")
		return f, "", true
	case s != "" && s[0] == '#':
		if m := rePHPAt.FindStringSubmatch(s); m != nil {
			f.Function, f.File = m[4], m[1]
			if i := strings.IndexByte(f.Function, '('); i > 0 {
				f.Function = f.Function[:i]
			}
			f.Line, _ = strconv.Atoi(m[2])
			return f, "php", true
		}
		if m := reDartAt.FindStringSubmatch(s); m != nil {
			f.Function, f.File = m[1], m[2]
			f.Line, _ = strconv.Atoi(m[3])
			return f, "dart", true
		}
		return f, "", strings.HasSuffix(s, " {main}")
	case strings.Contains(s, ":in "):
		if m := reRubyAt.FindStringSubmatch(s); m != nil {
			f.File, f.Function = m[1], m[3]
			f.Line, _ = strconv.Atoi(m[2])
			return f, "ruby", true
		}
	case strings.HasPrefix(l, "    ") && reElixirFrame.MatchString(l) && !strings.HasPrefix(s, "{"):
		if m := reElixirAt.FindStringSubmatch(s); m != nil {
			f.File, f.Function = m[2], strings.TrimSuffix(m[4], ")")
			if i := strings.IndexByte(f.Function, '('); i > 0 {
				f.Function = f.Function[:i]
			}
			if m[1] != "" {
				f.File = m[1] + "/" + f.File
			}
			f.Line, _ = strconv.Atoi(m[3])
			return f, "elixir", true
		}
	}
	return f, "", false
}

// reNetArgs: .NET writes a method's parameters with their types, Java a file.
var reNetArgs = regexp.MustCompile(`\((?:|[\w.\[\]<>&?,+` + "`" + `]+ [\w@]+(?:, .+)?)\)$`)

// ---- one line of JSON ----

// structured reads a line that is a JSON object: a whole error in one line when
// it carries a stack, else a message with the level the line states.
func (j *joiner) structured(l Line) {
	has := func(s string) bool { return strings.Contains(l.Text, s) }
	stack := has("tack") || has("exc_info") || has(`"exception`) || has(`"Exception"`) || has(`"@x"`) // the last two: .NET, Serilog
	if !stack && !has(`"LogLevel":"Error"`) && !has(`"@l":"Error"`) && l.Level != "error" && (l.Level != "warn" || !j.lim.levels["warn"]) {
		return
	}
	var m map[string]any
	if json.Unmarshal([]byte(l.Text), &m) != nil {
		if j.stated(l) {
			j.message(l)
		}
		return
	}
	str := func(o map[string]any, keys ...string) string {
		for _, k := range keys {
			if s, ok := o[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	var inner map[string]any
	for _, k := range []string{"err", "error", "exception", "exc", "e"} {
		if o, ok := m[k].(map[string]any); ok {
			inner = o
			break
		}
	}
	typ := orStr(str(inner, "type", "name", "class", "exception_class", "kind"), str(m, "exception.type", "error.type", "exception_class", "error_type"))
	msg := orStr(str(inner, "message", "msg"), str(m, "exception.message", "error.message"))
	text := orStr(str(inner, "stack", "stack_trace", "stacktrace", "traceback"),
		str(m, "stack", "error.stack", "err.stack", "exception.stacktrace", "error.stack_trace", "exc_info", "stack_trace", "stacktrace", "traceback", "Exception", "@x"))
	if text == "" {
		if s := str(m, "exception", "error", "err"); strings.Contains(s, "\n") {
			text = s
		}
	}
	said := str(m, "msg", "message", "event", "Message", "@m", "@mt")
	for _, k := range []string{"fields", "record"} {
		if o, ok := m[k].(map[string]any); ok && said == "" {
			said, msg = str(o, "message", "msg"), orStr(msg, str(o, "error", "err"))
		}
	}
	if s := str(m, "text"); text == "" && strings.Contains(s, "\nTraceback (most recent call last):") {
		text = s
	}
	if e := orStr(msg, str(m, "error", "err")); e != "" && e != said && !strings.Contains(e, "\n") {
		if said != "" {
			said += ": "
		}
		said += e
	}
	if j.red != nil {
		typ, msg, text, said = j.red(l.Resource, typ), j.red(l.Resource, msg), j.red(l.Resource, text), j.red(l.Resource, said)
	}
	if text != "" && strings.Contains(text, "\n") {
		j.emit(j.fromStack(l, typ, orStr(msg, said), text))
		return
	}
	if !j.stated(l) {
		return
	}
	if said == "" {
		j.message(l)
		return
	}
	typ, said = cut(typ, headMax), cutMiddle(said, j.lim.bytes)
	j.emit(found{Line: l, text: prefixed(typ) + said, tr: &IssueTrace{Exceptions: []IssueException{{Type: typ, Message: said, Frames: []IssueFrame{}}}}})
}

func prefixed(typ string) string {
	if typ == "" {
		return ""
	}
	return typ + ": "
}

// fromStack is an error whose type, message and stack came apart, redacted. A stack
// usually starts with both; a Go logger's does not. It may be no larger than
// one that came line by line: one goroutine reads for every project.
func (j *joiner) fromStack(l Line, typ, msg, stack string) found {
	typ, msg = cut(typ, headMax), cutMiddle(msg, j.lim.bytes)
	stack = cutMiddle(strings.TrimRight(strings.ReplaceAll(stack, "\r\n", "\n"), "\n"), j.lim.bytes)
	if stack == "" {
		return found{Line: l, text: prefixed(typ) + msg, tr: &IssueTrace{Exceptions: []IssueException{{Type: typ, Message: msg, Frames: []IssueFrame{}}}}}
	}
	tr := Parse(stack)
	if e := tr.cause(); len(e.Frames) == 0 { // frames without a first line
		if h := parseHeaded(append([]string{"Error: "}, strings.Split(stack, "\n")...)); h != nil && len(h.cause().Frames) > 0 {
			tr = h
			tr.cause().Type, tr.cause().Message = typ, msg
		}
		if first := strings.TrimSpace(prefixed(typ) + msg); first != "" && !strings.HasPrefix(stack, first) {
			stack = first + "\n" + stack
		}
	}
	if e := tr.cause(); e.Type == "" && len(tr.Exceptions) == 1 {
		e.Type, e.Message = typ, orStr(e.Message, msg)
		if first := strings.TrimSpace(prefixed(typ) + msg); first != "" && tr.Language == "go" && !strings.Contains(stack, first) {
			stack = first + "\n" + stack // it is read again from what is kept
		}
	}
	return found{Line: l, text: stack, tr: tr}
}

// ---- text of strangers ----

// clean makes text safe to keep and show: valid UTF-8 without control
// characters, colours or marks that turn the reading direction around.
func clean(s string) string {
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = reANSI.ReplaceAllString(s, "")
	}
	ok := true
	for _, r := range s {
		if bad(r) {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if bad(r) {
			return -1
		}
		return r
	}, s)
}

func bad(r rune) bool {
	switch {
	case r == '\n', r == '\t':
		return false
	case r < 0x20, r >= 0x7f && r < 0xa0, r == utf8.RuneError, r >= 0x202a && r <= 0x202e, r >= 0x2060 && r <= 0x2069, r >= 0x200b && r <= 0x200f, r == 0x061c, r == 0xfeff, r >= 0xe0000 && r <= 0xe0fff: // the invisible ones too: an assistant reads them
		return true
	}
	return unicode.Is(unicode.Co, r)
}

// cut shortens s to n bytes at a character, and says so.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// cutMiddle keeps the first three quarters and the last one. The smaller of the two settings is the one that cut.
func cutMiddle(s string, n int) string {
	if len(s) <= n {
		return s
	}
	h, t := s[:n*3/4], s[len(s)-n/4:]
	if i := strings.LastIndexByte(h, '\n'); i > 0 {
		h = h[:i]
	}
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[i+1:]
	}
	return strings.ToValidUTF8(h, "") + "\n… cut here (issues.events.max_bytes, issues.join.max_bytes) …\n" + strings.ToValidUTF8(t, "")
}

func reverse(f []IssueFrame) {
	for i, k := 0, len(f)-1; i < k; i, k = i+1, k-1 {
		f[i], f[k] = f[k], f[i]
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
