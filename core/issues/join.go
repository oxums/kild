package issues

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// Line is one finished log line, after redaction. Its text is never changed.
type Line struct {
	Resource, Deployment, Replica, Stream string

	Text    string
	Level   string // error, warn, info or debug
	Stated  bool   // the source said the level; it was not guessed from the text or the stream
	TimeMs  int64
	Seq     uint64
	TraceID string
	SpanID  string

	// Since is set for the output of a replica that the deploy read in one go
	// before it deleted it: when the first of those lines was printed, in ms.
	// They are skipped when the log collector follows that replica too.
	Since int64

	exc *IssueException // an error that came whole (Service.Exception); Text is its stack
}

// found is one whole error, joined from its lines.
type found struct {
	Line             // of its first line
	text string      // every line, with what was left out marked
	tr   *IssueTrace // read already (a structured line); nil: parse text
	// mixed: the lines of two errors came one between the other, so its frames
	// are not one call stack and must not make a fingerprint.
	mixed bool
}

// limits are the issues.join.* settings.
type limits struct {
	wait     time.Duration
	lines    int
	bytes    int
	message  int             // lines a message may have before the first frame
	levels   map[string]bool // of messages without a trace
	open     int             // bytes all unfinished errors may hold together
	settleTo time.Time       // until then, the last line of a half trace may still come
}

// The lines of one trace come from one stream of one replica (edge case 1).
type joinKey struct{ resource, deployment, replica, stream string }

type state uint8

const (
	inHeader  state = iota // a first line; the next ones may belong to its message
	inSaid                 // an error message; a trace after it belongs to it
	inFrames               // Java, JavaScript, .NET, Ruby, PHP, Elixir, Dart
	inPython               // after "Traceback", before the line with the type
	inPyEnd                // after that line: a chained error may follow
	inGoPanic              // after "panic: ", before the first goroutine
	inGoFirst              // the goroutine that panicked
	inGoRest               // the others, which are not kept (edge case 4)
	inRust                 // after "panicked at"
	inOrphan               // frames without a beginning: the half after a restart (edge case 11)
	inPart                 // the first part of a line longer than a backend carries (edge case 9)
)

// join is one unfinished error.
type join struct {
	state      state
	lang       string
	first      Line
	head       []string // the first lines
	tail       []string // the newest ones once head is full: Python and "Caused by" say the most at the end
	left       int      // lines left out between the two
	hb, tb, mb int      // bytes of head, tail and maybe
	maybe      []Line   // lines after the header that belong to it only if a frame follows
	frames     int
	cause      bool // the newest line names a cause: its message may go on
	brace      bool // inside the { … } Node prints after a trace
	mixed      bool
	suspect    bool // two records of a logger came right after one another: two traces may follow at once
	python     bool // an orphan of a Python trace: a line with the type ends it
	said       string
	at         time.Time // the newest line
}

// splitAt is where container backends cut a line in two (256 KiB). Redaction
// may have made the first part shorter, so half of it is enough to look closer.
const splitAt = 128 << 10

// maxOpen bounds the unfinished errors: a container that prints as many
// streams of first lines as it can gets no more memory than this.
const maxOpen = 10_000

// joiner turns lines into errors. One goroutine uses it.
type joiner struct {
	lim     limits
	now     func() time.Time
	open    map[joinKey]*join
	bytes   int
	emit    func(found)
	emitted int
	red     func(service, text string) string
	// ended is the stream whose error ended with the line now read, for a
	// function's summary line, which repeats the error.
	ended joinKey
}

func newJoiner(now func() time.Time, emit func(found)) *joiner {
	j := &joiner{now: now, open: map[joinKey]*join{}}
	j.emit = func(f found) { j.emitted++; emit(f) }
	return j
}

// add reads the next line of its stream.
func (j *joiner) add(l Line) {
	if strings.IndexByte(l.Text, 0x1b) >= 0 { // colours
		l.Text = reANSI.ReplaceAllString(l.Text, "")
	}
	if len(j.open) == 0 {
		j.idle(joinKey{l.Resource, l.Deployment, l.Replica, l.Stream}, l)
		return
	}
	k := joinKey{l.Resource, l.Deployment, l.Replica, l.Stream}
	if o := j.open[k]; o != nil {
		j.feed(k, o, l)
		j.bound()
		return
	}
	j.idle(k, l)
}

// bound ends every unfinished error when all together hold too much.
func (j *joiner) bound() {
	if j.bytes > j.lim.open {
		for k, o := range j.open {
			j.finish(k, o)
		}
	}
}

// expire finishes what got no line for the wait.
func (j *joiner) expire() {
	now := j.now()
	for k, o := range j.open {
		if now.Sub(o.at) >= j.lim.wait {
			j.finish(k, o)
		}
	}
}

// idle looks at a line that continues nothing.
func (j *joiner) idle(k joinKey, l Line) {
	t := l.Text
	if t == "" {
		return
	}
	if c := t[0]; c == '{' || c == ' ' && strings.HasPrefix(strings.TrimLeft(t, " "), "{") {
		if len(t) >= splitAt && !json.Valid([]byte(t)) {
			j.start(k, l, inPart, "")
			return
		}
		j.structured(l)
		return
	}
	if m := invocation(t); m != nil {
		if m[1] != "" && j.ended != k && l.Level == "error" {
			l.Text = m[1]
			j.message(l)
		}
		return
	}
	if strings.HasPrefix(t, `  File "`) && rePySyntax.MatchString(t) { // a SyntaxError in the file that was started has no "Traceback"
		if o := j.start(k, l, inPython, "python"); o != nil {
			o.frames = 1
		}
		return
	}
	if orphan(t) { // before header: "Caused by: SomeError: x" is one too
		if o := j.start(k, l, inOrphan, ""); o != nil {
			o.python = rePyFile.MatchString(t)
		}
		return
	}
	if lang, st, ok := header(t); ok {
		j.start(k, l, st, lang)
		return
	}
	if l.Level != "error" && (l.Level != "warn" || !j.lim.levels["warn"]) {
		return
	}
	if j.stated(l) {
		j.start(k, l, inSaid, "")
	}
}

func (j *joiner) start(k joinKey, l Line, st state, lang string) *join {
	if len(j.open) >= maxOpen {
		return nil
	}
	if n := j.lim.bytes / 4; st != inPart && len(l.Text) > n {
		l.Text = strings.ToValidUTF8(l.Text[:n], "") + "…"
	}
	o := &join{state: st, lang: lang, first: l, at: j.now()}
	j.open[k] = o
	if st != inOrphan {
		j.keep(o, l.Text)
	}
	j.bound()
	return o
}

// keep adds a line to an error, within issues.join.max_lines and max_bytes: the
// first three quarters and the last one.
func (j *joiner) keep(o *join, t string) {
	if o.state == inPart {
		o.head, o.hb = append(o.head, t), o.hb+len(t)
		j.bytes += len(t)
		return
	}
	maxLines, maxBytes := j.lim.lines, j.lim.bytes
	if n := maxBytes / 4; len(t) > n {
		t = strings.ToValidUTF8(t[:n], "") + "…"
	}
	if len(o.tail) == 0 && o.left == 0 && len(o.head) < maxLines*3/4 && o.hb+len(t) <= maxBytes*3/4 || len(o.head) == 0 {
		o.head, o.hb = append(o.head, t), o.hb+len(t)
		j.bytes += len(t)
		return
	}
	o.tail, o.tb = append(o.tail, t), o.tb+len(t)
	j.bytes += len(t)
	for len(o.tail) > max(maxLines/4, 1) || o.tb > maxBytes/4 && len(o.tail) > 1 {
		o.tb -= len(o.tail[0])
		j.bytes -= len(o.tail[0])
		o.tail[0] = ""
		o.tail = o.tail[1:]
		o.left++
	}
}

// feed gives an unfinished error its next line.
func (j *joiner) feed(k joinKey, o *join, l Line) {
	t := l.Text
	was := o.at
	o.at = j.now()
	if m := invocation(t); m != nil && o.state != inPart {
		if o.state == inPython && rePyType.MatchString(m[1]) { // a function's output is cut: this line has the type (edge case 18)
			j.keep(o, m[1])
		}
		j.end(k, o, l)
		return
	}
	switch o.state {
	case inPart:
		text := o.head[0] + t
		j.drop(k, o)
		first := o.first
		if json.Valid([]byte(text)) {
			first.Text = text
			j.structured(first)
			return
		}
		if len(t) >= splitAt && len(text) < 4*splitAt { // a third part
			first.Text = text
			j.start(k, first, inPart, "")
		}
		return // what is no JSON even together is no line of its own either
	case inOrphan:
		if o.python && rePyType.MatchString(t) { // the line that says what the lost trace was
			j.drop(k, o)
			return
		}
		if _, _, ok := header(t); orphan(t) || !ok && (t == "" || t[0] == ' ' || t[0] == '\t' || reGoCall.MatchString(t) || pyChained(t)) {
			o.python = o.python || rePyFile.MatchString(t)
			return
		}
		j.drop(k, o)
		j.idle(k, l)
		return
	case inSaid:
		if _, _, ok := header(t); !ok && t != "" && (t[0] == ' ' || t[0] == '\t') && !orphan(t) {
			o.at = was
			return
		}
		if t == "" || strings.HasPrefix(t, "Server: ") || strings.HasPrefix(t, "Request: ") { // Spring Boot leaves a line empty before the trace, Phoenix names the request
			o.at = was
			return
		}
		if lang, st, ok := header(t); ok && !record(t) { // "ERROR could not load the order", then the trace: one error
			o.said, o.state, o.lang = o.first.Text, st, lang
			j.keep(o, t)
			return
		}
		// Loggers that write the error itself on their own line, and then only the frames.
		if lang := bareFrames(o.first.Text, t); lang != "" {
			o.state, o.lang = inFrames, lang
			o.count(lang == "ruby")
			j.keep(o, t)
			return
		}
		j.end(k, o, l)
		return
	}
	if st, ok := o.next(t); ok {
		for _, m := range o.maybe {
			j.keep(o, m.Text)
		}
		j.forget(o)
		o.state = st
		if st != inGoRest {
			j.keep(o, t)
		}
		return
	}
	lang, st, isHeader := header(t)
	if isHeader && o.state == inHeader && o.lang == "" && !record(t) && lowerError(t) && !lowerError(o.headerText()) {
		isHeader = false // "error: Environment variable not found" in the middle of Prisma's message
	}
	if isHeader && (o.state == inHeader || o.cause) && o.lang == "ruby" && railsOpen(t) {
		isHeader = false // Rails lists the causes below the message
	}
	n := j.lim.bytes / 4
	if o.waits() && !isHeader && len(o.maybe) < j.lim.message && (len(t) <= n || t[0] != '{') { // cut, JSON would say nothing
		if len(l.Text) > n {
			l.Text = strings.ToValidUTF8(l.Text[:n], "") + "…"
		}
		o.maybe = append(o.maybe, l)
		o.mb, j.bytes = o.mb+len(l.Text), j.bytes+len(l.Text)
		return
	}
	if isHeader {
		// A line with a time or a level of its own is a new record of the logger, never the rest of the last one.
		first, rec := o.headerText(), record(t)
		same := o.lang == lang && headline(t) == headline(first)
		if o.state == inHeader && !rec && t != first && (blank(o.maybe) || record(first) && !records(o.maybe)) {
			names := same || o.lang == lang && strings.Contains(first, headline(t))
			// A logger's line, then the error itself; or, in Elixir, the reason below what happened.
			if names || record(first) || strings.HasPrefix(t, "  ") && first[0] != ' ' {
				if !names {
					o.said = first
				}
				j.forget(o)
				o.state, o.lang = st, lang
				j.keep(o, t)
				return
			}
		}
		if !blank(o.maybe) { // one of them may be the logger's line of this error
			j.end(k, o, l)
			return
		}
		mixed := !rec && (o.state == inPython && !o.group() || !same && lang == o.lang && qualified(first) && (o.state == inHeader && len(o.maybe) == 0 && !record(first) || o.state == inFrames && o.frames < 2))
		suspect := rec && !same && lang == o.lang && o.state == inHeader && len(o.maybe) == 0
		o.mixed = o.mixed || mixed && o.state != inHeader
		j.forget(o)
		j.finish(k, o)
		if n := j.start(k, l, st, lang); n != nil {
			n.mixed, n.suspect = mixed, suspect
		}
		return
	}
	j.end(k, o, l)
}

// end finishes o and reads the lines that turned out not to be its own, with l.
func (j *joiner) end(k joinKey, o *join, l Line) {
	maybe, before := o.maybe, j.emitted
	o.maybe = nil
	j.finish(k, o)
	for _, m := range maybe {
		j.add(m)
	}
	if j.emitted > before {
		j.ended = k
	}
	j.add(l)
	j.ended = joinKey{}
}

// forget lets go of the lines that turned out to belong to the error, or to nothing.
func (j *joiner) forget(o *join) {
	j.bytes -= o.mb
	o.maybe, o.mb = nil, 0
}

func (j *joiner) drop(k joinKey, o *join) {
	j.bytes -= o.hb + o.tb + o.mb
	delete(j.open, k)
}

// finish ends an error: what it is goes to emit, if it is one.
func (j *joiner) finish(k joinKey, o *join) {
	maybe := o.maybe
	o.maybe = nil
	j.drop(k, o)
	defer func() {
		for _, m := range maybe {
			j.add(m)
		}
	}()
	switch o.state {
	case inOrphan, inPart:
		return
	case inSaid:
		j.message(o.first)
		return
	case inHeader:
		if (o.lang == "" || railsOpen(o.headerText())) && o.frames == 0 { // no trace came
			l := o.first
			if o.said == "" && (j.stated(l) || namedHeader(l.Text) && l.Level == "error" && !j.now().Before(j.lim.settleTo)) {
				j.message(l)
			} else if o.said != "" && j.stated(l) {
				l.Text = o.said + ": " + strings.TrimSpace(o.headerText())
				j.message(l)
			} else if t := strings.TrimSpace(o.headerText()); o.said != "" && namedHeader(t) && l.Level == "error" {
				l.Text = t
				j.message(l)
			}
			return
		}
	case inPython: // cut before the type
		if o.frames == 0 || o.mixed {
			return
		}
	case inGoPanic: // no goroutine came: the word may be from a sentence
		if t := o.first.Text; o.said == "" && !strings.HasPrefix(t, "panic: ") && !strings.HasPrefix(t, "fatal error: ") && !j.stated(o.first) {
			return
		}
	}
	lines := o.head
	if o.left > 0 {
		lines = append(lines, leftOut(o.left))
	}
	lines = append(lines, o.tail...)
	if o.suspect && !o.mixed && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "at ") { // two threads end in the same outermost call, so it is there twice
		n, last := 0, lines[len(lines)-1]
		for _, l := range lines {
			if l == last {
				n++
			}
		}
		o.mixed = n > 1
	}
	j.emit(found{Line: o.first, text: strings.Join(lines, "\n"), mixed: o.mixed})
}

// message emits an error message without a trace.
func (j *joiner) message(l Line) {
	typ, msg := readMessage(cut(l.Text, headMax))
	if msg == "" && typ == "" {
		return
	}
	j.emit(found{Line: l, text: cutMiddle(l.Text, j.lim.bytes), tr: &IssueTrace{Exceptions: []IssueException{{Type: typ, Message: msg}}}})
}

func (o *join) headerText() string {
	if o.said != "" && len(o.head) > 1 {
		return o.head[1]
	}
	return o.head[0]
}

// waits: the next lines may still be the message.
func (o *join) waits() bool {
	return o.state == inHeader || o.cause || o.state == inPyEnd || o.state == inGoPanic || o.state == inRust && o.frames == 0
}

// next is the table of rules: may t follow in this state, and what comes then.
// The languages are those of Google's exception detector (fluent-plugin-
// detect-exceptions), with Bun, Deno, Rust and Elixir added.
func (o *join) next(t string) (state, bool) {
	trimmed := strings.TrimLeft(t, " \t")
	indented := len(trimmed) < len(t)
	switch o.state {
	case inHeader, inFrames:
		switch {
		case o.brace:
			if strings.HasPrefix(trimmed, "}") {
				o.brace = indented
				return inFrames, true
			}
			if indented {
				o.count(isFrame(trimmed))
				return inFrames, true
			}
			return 0, false
		case o.frames > 0 && trimmed == "Exception data:":
			o.brace = true
			return inFrames, true
		case indented && isFrame(trimmed):
			o.count(true)
			o.cause = false
			o.brace = strings.HasSuffix(t, " {")
			return inFrames, true
		case o.lang == "php" && (rePHPFrame.MatchString(t) || t == "Stack trace:" || strings.HasPrefix(trimmed, "thrown in ") || strings.HasPrefix(t, "Next ")):
			o.count(t[0] == '#')
			return inFrames, true
		case o.lang == "elixir" && indented && reElixirFrame.MatchString(t):
			o.count(true)
			return inFrames, true
		case (o.lang == "dart" || o.lang == "") && (reDartFrame.MatchString(t) || t == "<asynchronous suspension>"):
			o.count(true)
			return inFrames, true
		case o.lang == "ruby" && (indented || strings.HasSuffix(t, "'")) && reRubyFrame.MatchString(t): // Rails does not indent them
			o.count(true)
			o.cause = false
			return inFrames, true
		case o.lang == "ruby" && o.frames > 0 && reRubyHead.MatchString(t) && headline(t) != headline(o.headerText()):
			return inFrames, true // its cause; the same line again is the next crash
		case o.lang == "ruby" && o.frames > 0 && strings.Contains(t, "Information for cause: "):
			o.cause = true
			return inFrames, true
		case strings.HasPrefix(trimmed, "Caused by:"), strings.HasPrefix(trimmed, "Suppressed: "), strings.HasPrefix(trimmed, "---> "),
			strings.HasPrefix(trimmed, "--- End of "), strings.HasPrefix(trimmed, "nested exception is:"), strings.HasPrefix(trimmed, "[cause]: "):
			if o.state == inHeader {
				o.lang = orStr(o.lang, "trace")
			}
			o.cause = !strings.HasPrefix(trimmed, "--- End of ")
			return inFrames, true
		case o.cause && indented:
			return inFrames, true
		case o.state == inFrames && (o.lang == "php" && t == "" || o.lang == "ruby" && (blankText(t) || t[0] == '[' && reTag.MatchString(strings.TrimSpace(t)))): // Rails parts an error from its cause
			return inFrames, true
		}
	case inPython:
		if o.frames > 0 && pyChained(t) {
			return inPyEnd, true
		}
		if o.group() && t != "" { // every line of it is indented
			o.count(indented && rePyFile.MatchString(t))
			return inPython, indented && !strings.HasSuffix(t, groupHead)
		}
		switch {
		case indented || t == "" || strings.HasPrefix(t, "> File "): // loguru marks the frame it was called in
			o.count(rePyFile.MatchString(t))
			return inPython, true
		case o.frames > 0 && rePyType.MatchString(t):
			return inPyEnd, true
		}
	case inPyEnd:
		if pyChained(t) {
			return inPyEnd, true
		}
		if strings.HasSuffix(t, "Traceback (most recent call last):") && pyChainedIn(o) {
			return inPython, true
		}
	case inGoPanic:
		switch {
		case reGoroutine.MatchString(t):
			return inGoFirst, true
		case t == "", t[0] == '\t', strings.HasPrefix(t, "[signal "), t == "runtime stack:", reGoCall.MatchString(t):
			return inGoPanic, true
		}
	case inGoFirst:
		switch {
		case reGoroutine.MatchString(t):
			return inGoRest, true
		case t == "", t[0] == '\t', strings.HasPrefix(t, "created by "), reGoCall.MatchString(t), strings.HasPrefix(t, "..."):
			o.count(t != "" && t[0] == '\t')
			return inGoFirst, true
		}
	case inGoRest:
		if t == "" || t[0] == '\t' || reGoroutine.MatchString(t) || strings.HasPrefix(t, "created by ") || reGoCall.MatchString(t) || strings.HasPrefix(t, "...") ||
			strings.HasPrefix(t, "exit status ") {
			return inGoRest, true
		}
	case inRust:
		switch {
		case o.frames == 0 && len(o.head) == 1 && strings.HasSuffix(o.head[0], ":"):
			return inRust, true
		case t == "stack backtrace:", strings.HasPrefix(t, "note: "):
			o.count(t[0] == 's')
			return inRust, true
		case o.frames > 0 && indented && (reRustFrame.MatchString(t) || strings.HasPrefix(trimmed, "at ")):
			return inRust, true
		}
	}
	return 0, false
}

const groupHead = "+ Exception Group Traceback (most recent call last):"

func (o *join) group() bool { return strings.HasSuffix(o.head[0], groupHead) }

func (o *join) count(frame bool) {
	if frame {
		o.frames++
	}
}

// invocation reads the line Kild writes itself after a function call (core/functions/invoke.go): m[1] is the error.
func invocation(t string) (m []string) {
	if strings.Contains(t, " → ") {
		m = reInvocation.FindStringSubmatch(t)
	}
	return m
}

func pyChained(t string) bool {
	return strings.HasPrefix(t, "During handling of the above exception") || strings.HasPrefix(t, "The above exception was the direct cause")
}

// pyChainedIn: the sentence that announces the next traceback is among the last lines.
func pyChainedIn(o *join) bool {
	last := o.head
	if len(o.tail) > 0 {
		last = o.tail
	}
	return len(last) > 0 && pyChained(last[len(last)-1])
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- first lines ----

var (
	reANSI      = regexp.MustCompile("\x1b(?:\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[@-Z\\\\-_])")
	reJavaHead  = regexp.MustCompile(`(?:^|[\s\[("'>:|])((?:[A-Za-z_$][\w$]*(?:\.|::|\\|/|\$))*[A-Za-z_$]?[\w$]*(?:Exception|Error|Throwable|Failure|Fault)|error)(?: \[[A-Za-z0-9_]+\]| \((?:0x[0-9A-Fa-f]+|-?\d+)\))?(?::(?:\s+(.*))?|\s*)$`)
	reRubyHead  = regexp.MustCompile("^(?:.*?[\\s:])?([^\\s:][^:]*):(\\d+):in [`'](.+?)': (.*) \\(([A-Z][\\w:]*)\\)$")
	reRailsHead = regexp.MustCompile(`^\s*(?:[A-Z], \[[^\]]*\] +[A-Z]+ -- [^:]*: )?(?:\[[^\]]*\] )*(?:Information for(?: cause)?: |\S+ )?([A-Z][\w:]*(?:Error|Exception|Invalid|NotFound|Missing)|[A-Z]\w*(?:::\w+)+) \((.*)\):$`)
	// The same with a message of several lines: the one with "):" comes later.
	reRailsOpen   = regexp.MustCompile(`^\s*(?:[A-Z], \[[^\]]*\] +[A-Z]+ -- [^:]*: )?(?:\[[^\]]*\] )*(?:Information for(?: cause)?: )?([A-Z][\w:]*(?:Error|Exception|Invalid|NotFound|Missing)|[A-Z]\w*(?:::\w+)+) \(([^)]*)$`)
	reGoroutine   = regexp.MustCompile(`^goroutine \d+ (?:[^\[]*)\[[^\]]+\]:$`)
	reGoCall      = regexp.MustCompile(`^[\w./\-~%*()\[\]{}@·]+\(.*\)$`)
	reRustHead    = regexp.MustCompile(`thread '([^']*)'(?: \(\d+\))? panicked at (?:'(.*)', )?(\S+?):(\d+)(?::\d+)?:?$`)
	reRustFrame   = regexp.MustCompile(`^\s+\d+: `)
	rePHPHead     = regexp.MustCompile(`(?:^|\s)(?:PHP )?(?:Fatal error|Parse error|Recoverable fatal error):\s+(?:Uncaught )?`)
	rePHPFrame    = regexp.MustCompile(`^#\d+ `)
	reDartFrame   = regexp.MustCompile(`^#\d+\s+.+ \(.+\)$`)
	reElixirHead  = regexp.MustCompile(`(?:^|\s)\*\* \(([A-Za-z][\w.]*)\) ?(.*)$`)
	reElixirFrame = regexp.MustCompile(`^\s+(?:\([\w]+ [^)]+\) )?(?:[^\s:]+\.(?:exs?|erl|eex|heex|leex):\d+: .+|:?[\w.:"]+\(.*\)|\S+/\d+)$`)
	reRubyFrame   = regexp.MustCompile("^\\s*(?:from |\\d+: from )?\\S.*?:\\d+:in [`']")
	rePyFile      = regexp.MustCompile(`^[\s|>]*File ".+", line \d+`)
	rePySyntax    = regexp.MustCompile(`^  File ".+", line \d+$`)
	reRubyLog     = regexp.MustCompile(`^(?:.*? : )?(.*) \(([A-Z][\w:]*)\)$`)
	reMonolog     = regexp.MustCompile(`\[object\] \(([\w\\]+)\(code: [^)]*\): (.*) at (\S+?):(\d+)\)$`)
	reRecord      = regexp.MustCompile(`^[\[(]?(?:\d{2,4}[-/.]\d\d[-/.]\d{2,4}[T ,]|\d\d:\d\d:\d\d|[A-Z][a-z]{2} [ \d]\d \d\d:\d\d)` +
		`|^[A-Z], \[\d{4}-|^(?:time|ts|level|lvl)=` +
		`|^[\[<(]?(?:FATAL|PANIC|CRITICAL|CRIT|EMERGENCY|ALERT|SEVERE|ERROR|WARNING|WARN|NOTICE|INFO|DEBUG|TRACE)[\]>)]?[\s:|]` +
		`|^\[(?i:fatal|panic|critical|error|warning|warn|notice|info|debug|trace) *\]`)
	rePyType     = regexp.MustCompile(`^(?:[^\s.():]+\.)*[A-Za-z_][^\s.():]*(?::\s|:?$)`)
	reInvocation = regexp.MustCompile(`^\S+ .*→ \d{1,3} in \d+ ms(?:: (.*))?$`)
)

// isFrame: a stack frame as Java, JavaScript and .NET print it, without its indent.
func isFrame(t string) bool {
	return strings.HasPrefix(t, "at ") && !strings.HasPrefix(t, "at [Source: ") || strings.HasPrefix(t, "eval at ") || strings.HasPrefix(t, "... ") && len(t) > 4 && t[4] >= '0' && t[4] <= '9'
}

// headMax is how much of a line is looked at for the beginning of a trace.
const headMax = 4 << 10

// record: the line starts with a time or a level, as each entry of a logger does.
func record(t string) bool { return reRecord.MatchString(cut(t, 100)) }

func records(lines []Line) bool {
	for _, l := range lines {
		if record(l.Text) {
			return true
		}
	}
	return false
}

func blankText(t string) bool { return strings.TrimSpace(t) == "" }

func blank(lines []Line) bool {
	for _, l := range lines {
		if !blankText(l.Text) {
			return false
		}
	}
	return true
}

// lowerError: "error: x", as Bun and many tools print it, names no type.
func lowerError(t string) bool {
	h := firstJavaHead(t)
	return h != nil && h[1] == "error"
}

// bareFrames is the language when t is the first line of the frames of an error
// that first, a logger's line, already named: Ruby's Logger and Monolog (Laravel, Symfony).
func bareFrames(first, t string) string {
	switch {
	case strings.HasSuffix(t, "'") && strings.HasSuffix(first, ")") && reRubyFrame.MatchString(t) && !reRubyHead.MatchString(first) && reRubyLog.MatchString(first):
		return "ruby"
	case strings.TrimSpace(t) == "[stacktrace]" && reMonolog.MatchString(first):
		return "php"
	}
	return ""
}

// header says whether a line begins a stack trace. A line without any of the
// words costs a few searches, which is what the benchmark holds to a microsecond.
func header(t string) (lang string, st state, ok bool) {
	if strings.HasPrefix(t, "{") { // JSON is read as such (structured)
		return "", 0, false
	}
	if len(t) > headMax {
		t = t[:headMax]
	}
	if strings.Contains(t, "panic") { // before the types: "panic: runtime error: x" ends like one
		switch {
		case strings.HasPrefix(t, "panic: "), strings.Contains(t, "panic: runtime error: "), strings.Contains(t, "http: panic serving "):
			return "go", inGoPanic, true
		case strings.Contains(t, "panicked at ") && reRustHead.MatchString(t):
			return "rust", inRust, true
		}
	}
	if strings.HasSuffix(t, "):") && reRailsHead.MatchString(t) || railsOpen(t) {
		return "ruby", inHeader, true
	}
	if strings.Contains(t, "rror") || strings.Contains(t, "xception") || strings.Contains(t, "hrowable") || strings.Contains(t, "ailure") || strings.Contains(t, "Fault") {
		if strings.Contains(t, "atal error:") {
			if strings.HasPrefix(t, "fatal error: ") {
				return "go", inGoPanic, true
			}
			if rePHPHead.MatchString(t) {
				return "php", inHeader, true
			}
		}
		if t == "Unhandled exception:" {
			return "dart", inHeader, true
		}
		if strings.Contains(t, "** (") && reElixirHead.MatchString(t) {
			return "elixir", inHeader, true
		}
		if strings.Contains(t, ":in ") && reRubyHead.MatchString(t) {
			return "ruby", inHeader, true
		}
		if isJavaHead(t) {
			return "", inHeader, true
		}
	}
	switch {
	case strings.Contains(t, " panic: "):
		return "go", inGoPanic, true
	case strings.HasSuffix(t, "Traceback (most recent call last):"):
		return "python", inPython, true
	case strings.Contains(t, "** (") && reElixirHead.MatchString(t):
		return "elixir", inHeader, true
	case strings.Contains(t, ":in ") && reRubyHead.MatchString(t):
		return "ruby", inHeader, true
	}
	return "", 0, false
}

func railsOpen(t string) bool {
	i := strings.LastIndexByte(t, '(')
	return i > 1 && t[i-1] == ' ' && word(t[i-2]) && strings.IndexByte(t[i:], ')') < 0 && reRailsOpen.MatchString(t)
}

func isJavaHead(t string) bool {
	if t[0] == '#' {
		return false
	}
	if t[0] == ' ' || t[0] == '\t' {
		if strings.HasPrefix(strings.TrimLeft(t, " \t"), "at ") {
			return false
		}
	}
	// A cheap look before the pattern: the word is followed by a colon, a code or the end.
	for _, w := range [...]string{"Error", "Exception", "Throwable", "Failure", "Fault", "error"} {
		for from := 0; ; {
			i := strings.Index(t[from:], w)
			if i < 0 {
				break
			}
			from += i + len(w)
			if from == len(t) || t[from] == ':' || strings.HasPrefix(t[from:], " [") || strings.HasPrefix(t[from:], " (") {
				return reJavaHead.MatchString(t) || firstJavaHead(t) != nil
			}
		}
	}
	return false
}

// firstJavaHead finds the type and message in a first line: the type named
// last before the message, so "error: Uncaught (in promise) TypeError: x" is a TypeError.
func firstJavaHead(t string) []string {
	best := reJavaType.FindStringSubmatchIndex(t)
	if best == nil {
		return nil
	}
	typ, rest := t[best[2]:best[3]], t[best[1]:]
	if i := strings.Index(rest, "Uncaught "); i == 0 {
		if in := reJavaType.FindStringSubmatchIndex(rest); in != nil {
			typ, rest = rest[in[2]:in[3]], rest[in[1]:]
		}
	}
	if typ == "Error" || typ == "error" || typ == "Exception" { // console.error("Error:", err)
		if in := reJavaType.FindStringSubmatchIndex(rest); in != nil && in[0] == 0 {
			typ, rest = rest[in[2]:in[3]], rest[in[1]:]
		}
	}
	return []string{t, typ, strings.TrimSpace(rest)}
}

var reJavaType = regexp.MustCompile(`(?:^|[\s\[("'>:|])((?:[A-Za-z_$][\w$]*(?:\.|::|\\|/|\$))*[A-Za-z_$]?[\w$]*(?:Exception|Error|Throwable|Failure|Fault)|error)(?: \[[A-Za-z0-9_]+\]| \((?:0x[0-9A-Fa-f]+|-?\d+)\))?(?::\s|:?$)`)

// qualified: the type has its package (java.lang.X, System.X).
func qualified(t string) bool {
	h := firstJavaHead(t)
	return h != nil && strings.Contains(h[1], ".")
}

// headline is a first line without what differs between two prints of one error.
func headline(t string) string {
	if h := firstJavaHead(t); h != nil {
		return h[1] + ": " + h[2]
	}
	return reStamp.ReplaceAllString(t, "")
}

// orphan: a line from the middle of a trace.
func orphan(t string) bool {
	if t == "" {
		return false
	}
	switch t[0] {
	case ' ', '\t':
		s := strings.TrimLeft(t, " \t")
		return isFrame(s) || strings.HasPrefix(s, `File "`) && rePyFile.MatchString(t) || strings.HasPrefix(s, "from ") && reRubyFrame.MatchString(t) ||
			t[0] == '\t' && strings.HasPrefix(t, "\t/") && strings.Contains(t, ".go:")
	case '#':
		return rePHPFrame.MatchString(t)
	case 'g':
		return strings.HasPrefix(t, "goroutine ") && reGoroutine.MatchString(t)
	case 'C':
		return strings.HasPrefix(t, "Caused by: ")
	}
	return false
}

// ---- messages without a trace ----

var levelWords = map[string]string{"FATAL": "fatal", "PANIC": "fatal", "CRITICAL": "fatal", "CRIT": "fatal", "EMERG": "fatal", "EMERGENCY": "fatal", "ALERT": "fatal",
	"SEVERE": "error", "ERROR": "error", "ERR": "error", "WARN": "warn", "WARNING": "warn", "INFO": "info", "NOTICE": "info", "DEBUG": "info", "TRACE": "info"}

var (
	reLevelField = regexp.MustCompile(`(?i)(?:"(?:level|lvl|severity|log\.level|loglevel|@l)"\s*:\s*"?|(?:^|\s)(?:level|lvl|severity)=["']?)([a-z]+|\d+)`)
	reStamp      = regexp.MustCompile(`^[\s\[(]*(?:\d{2,4}[-/]\d\d[-/]\d\d(?:[T ]\d\d:\d\d(?::\d\d)?(?:[.,]\d+)?)?|\d\d:\d\d:\d\d(?:[.,]\d+)?)\s*(?:Z|UTC|[+-]\d\d:?\d\d)?[\])]?[\s:|-]*`)
	reLevelStart = regexp.MustCompile(`^(?:\[\d+\]\s*)?[\[<(]?(?i:fatal|panic|critical|crit|emerg|emergency|alert|severe|error|err|warn|warning)[\]>)]?(?:[:\s|-]+|$)`)
	reRubyStart  = regexp.MustCompile(`^[A-Z], \[[^\]]*\] +[A-Z]+ -- [^:]*: `)
	reLogfmtMsg  = regexp.MustCompile(`(?:^|\s)(?:msg|message)=(?:"((?:[^"\\]|\\.)*)"|(\S+))`)
	reLogfmtErr  = regexp.MustCompile(`(?:^|\s)(?:err|error)=(?:"((?:[^"\\]|\\.)*)"|(\S+))`)
)

// statedLevel is the level a line itself states: a field, or a word where
// loggers put it. A line on stderr or the word "error" in a sentence states none.
func statedLevel(t string) string {
	if strings.HasPrefix(t, "npm ERR!") || strings.HasPrefix(t, "npm error") { // npm about the exit of the app, line by line
		return "info"
	}
	if strings.Contains(t, `"@l"`) || strings.Contains(t, "evel") || strings.Contains(t, "lvl") || strings.Contains(t, "everity") {
		if m := reLevelField.FindStringSubmatch(t); m != nil {
			w := strings.ToUpper(m[1])
			if l := levelWords[w]; l != "" {
				return l
			}
			switch {
			case len(w) == 2 && w >= "60": // pino, bunyan
				return "fatal"
			case len(w) == 2 && w >= "50":
				return "error"
			case len(w) == 3 && w >= "500":
				return "fatal"
			case len(w) == 3 && w >= "400":
				return "error"
			case len(w) == 3 && w >= "300":
				return "warn"
			}
			return "info"
		}
	}
	const window = 96
	if len(t) > window {
		t = t[:window]
	}
	for i := 0; i < len(t); {
		c := t[i]
		if (c < 'A' || c > 'Z') && c != '[' && c != '<' {
			i++
			continue
		}
		open := c == '[' || c == '<'
		s := i
		if open {
			s++
		} else if i > 0 && word(t[i-1]) {
			i++
			continue
		}
		e := s
		for e < len(t) && word(t[e]) {
			e++
		}
		if n := e - s; n >= 3 && n <= 9 {
			w, c := t[s:e], e
			for open && c < len(t) && t[c] == ' ' { // structlog: [error    ]
				c++
			}
			if open && c < len(t) && (t[c] == ']' || t[c] == '>') {
				w = strings.ToUpper(w)
			}
			if l := levelWords[w]; l != "" {
				return l
			}
		}
		i = max(e, i+1)
	}
	return ""
}

func word(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func (j *joiner) stated(l Line) bool {
	if lv := statedLevel(l.Text); lv != "" {
		return j.lim.levels[lv]
	}
	return l.Stated && (j.lim.levels[l.Level] || l.Level == "error" && j.lim.levels["fatal"])
}

// namedHeader: the line is only "SomeError: message", as an uncaught error
// without a trace is printed. "Error: 0" is ordinary output (edge case 8).
func namedHeader(t string) bool {
	h := firstJavaHead(t)
	if h == nil || !strings.HasPrefix(t, h[1]) && !strings.HasPrefix(t, "Uncaught ") {
		return false
	}
	switch h[1] {
	case "Error", "error", "Exception", "Failure", "Fault":
		return false
	}
	return true
}

// readMessage takes the type and the message out of a line: without the time
// and the level, and only the message of a line of fields.
func readMessage(t string) (typ, msg string) {
	if m := reLogfmtMsg.FindStringSubmatch(t); m != nil {
		msg = m[1] + m[2]
		if e := reLogfmtErr.FindStringSubmatch(t); e != nil {
			msg += ": " + e[1] + e[2]
		}
		return "", strings.ReplaceAll(msg, `\"`, `"`)
	}
	t = strings.TrimSpace(reStamp.ReplaceAllString(reRubyStart.ReplaceAllString(t, ""), ""))
	if reTag.MatchString(t) { // Rails begins an error with a line of its own that says nothing
		return "", ""
	}
	t = strings.TrimSpace(reLevelStart.ReplaceAllString(t, ""))
	if namedHeader(t) {
		h := firstJavaHead(t)
		return h[1], h[2]
	}
	return "", t
}

func leftOut(n int) string { return "… " + itoa(n) + " lines left out (issues.join.max_lines) …" }
