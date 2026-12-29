package issues

// Errors that Sentry's SDKs send, from servers and from browsers (D384). Whoever has read a page's source
// has the key that adds them, so they are strangers' input with a queue, limits, a budget for new entries and
// a share of the file of their own: a flood of them costs an error from the logs nothing.
//
// A request's goroutine cuts and redacts the event (SDK). One goroutine finds the original places of
// built JavaScript (sourcemaps.go) and hands the event to Run, which counts it like an error from the logs.
//
// An error that a service prints and also sends counts once: the printed one counts, and what the SDK knows
// is kept with it as an occurrence.

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/issues/envelope"
	"github.com/lu2000luk/kild/core/projdb"
)

// StreamSDK is the stream of an occurrence that an SDK sent.
const StreamSDK = "sdk"

// What an issue is made of (Issue.Kind).
const (
	KindLog   = ""      // the logs have it, SDKs may too
	KindSDK   = "sdk"   // only SDKs reported it
	KindNoise = "noise" // the service's one entry for errors of extensions and of scripts from elsewhere
)

// NoiseTitle is the message of that entry.
const NoiseTitle = "Errors of browser extensions and of scripts from other sites"

var (
	// ErrNoError: the event is a transaction, a report of a policy or the like.
	ErrNoError = errors.New("the event is not an error")
	// ErrBusy: more errors wait than may; the sender tries again later.
	ErrBusy = errors.New("too many errors are waiting to be read")
)

// IssueReport is what an SDK sent along with an error.
type IssueReport struct {
	Trace       *IssueTrace       `json:"trace"`
	FromBrowser bool              `json:"fromBrowser"`
	SDK         string            `json:"sdk,omitempty" doc:"Name and version of the SDK."`
	Page        string            `json:"page,omitempty" doc:"The address of the page or the request, without what is behind the question mark."`
	Browser     string            `json:"browser,omitempty"`
	OS          string            `json:"os,omitempty"`
	Country     string            `json:"country,omitempty" doc:"Two letters. The visitor's address itself is not kept."`
	Release     string            `json:"release,omitempty"`
	Environment string            `json:"environment,omitempty"`
	Level       string            `json:"level,omitempty"`
	Breadcrumbs []IssueBreadcrumb `json:"breadcrumbs" nullable:"false" doc:"What happened before, oldest first."`
	Tags        []IssueTag        `json:"tags" nullable:"false"`
	Cut         bool              `json:"cut,omitempty" doc:"Some of it was left out: it was more than issues.sdk.details.max_bytes."`
}

// IssueBreadcrumb is something that happened before an error.
type IssueBreadcrumb struct {
	At       time.Time `json:"at,omitzero"`
	Category string    `json:"category,omitempty" doc:"Such as ui.click, fetch, navigation or console."`
	Level    string    `json:"level,omitempty"`
	Message  string    `json:"message,omitempty"`
	Method   string    `json:"method,omitempty"`
	URL      string    `json:"url,omitempty" doc:"Without what is behind the question mark."`
	Status   string    `json:"status,omitempty"`
	From     string    `json:"from,omitempty"`
	To       string    `json:"to,omitempty"`
}

// IssueTag is a tag the app set.
type IssueTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Limits of one event: enough for every trace a person reads.
const (
	sdkExceptions = 10
	sdkFrames     = 100
	sdkCodeFrames = 10 // of each error, that keep the code around them
	sdkTags       = 20
	sdkText       = 1000
)

// SDKLimits are how much of an event is read.
func (s *Service) SDKLimits() envelope.Limits {
	return envelope.Limits{Exceptions: sdkExceptions, Frames: sdkFrames, Tags: sdkTags, Breadcrumbs: SetSDKBreadcrumbs.Get(s.o.Config, instance)}
}

// sdkItem is one event on its way.
type sdkItem struct {
	Line
	got    time.Time
	tr     *IssueTrace
	rep    *IssueReport
	print  []string          // the app's own fingerprint
	images map[string]string // built file → Debug ID
	noise  bool
	unsure bool // its places could not be looked up just now, so it may be an error that is known
	text   string
	data   []byte // rep, as it is stored
	size   int

	// Made by prepare, so that Run, which also reads the logs, only compares.
	names      []errorName // of each exception
	base, full string      // its fingerprints
}

// errorName is what an error in the logs and one of an SDK are compared by.
type errorName struct {
	typ, msg string
	untyped  bool
}

func nameOf(e *IssueException) errorName {
	m, _, _ := strings.Cut(strings.TrimSpace(e.Message), "\n")
	return errorName{untyped: e.Type == "", typ: e.Type[strings.LastIndexAny(e.Type, `.\:*`)+1:], // without its module, which some leave out
		msg: template(strings.TrimSuffix(strings.TrimPrefix(m, "runtime error: "), " ("+e.Type+")"))}
}

// SDK takes an event, redacts it and puts it into the queue. country is of the browser that sent it.
func (s *Service) SDK(service string, ev *envelope.Event, sentAt time.Time, country string) error {
	switch ev.Type {
	case "", "event", "error", "default":
	default:
		return ErrNoError
	}
	if len(ev.Exceptions) == 0 && ev.Message == "" {
		return ErrNoError
	}
	it := s.sdkItem(service, ev, sentAt, country)
	c := s.o.Config
	if !s.sq.push(it, SetSDKQueue.Get(c, instance), SetSDKQueueBytes.Get(c, instance)) {
		return ErrBusy
	}
	return nil
}

func (s *Service) sdkItem(service string, ev *envelope.Event, sentAt time.Time, country string) *sdkItem {
	now := s.now()
	browser := inBrowser(ev)
	it := &sdkItem{got: now, Line: Line{Resource: service, Stream: StreamSDK, TimeMs: s.sdkTime(ev.Time, sentAt, now)}, images: map[string]string{}}
	rep := &IssueReport{FromBrowser: browser, Breadcrumbs: []IssueBreadcrumb{}, Tags: []IssueTag{}}
	tr := &IssueTrace{Language: language(string(ev.Platform)), Exceptions: make([]IssueException, 0, len(ev.Exceptions)+1)}
	it.tr, it.rep, rep.Trace = tr, rep, tr

	// Every text goes through the redactor in one go, and is cut to its length after it: half a secret is not known as one.
	var texts []*string
	var most []int
	keepLines := func(to *string, v string, n int) {
		*to = v
		if v != "" {
			texts, most = append(texts, to), append(most, n)
		}
	}
	// Only a message has lines. A type or a file with some would write lines of its own into notifications.
	keep := func(to *string, v string, n int) { keepLines(to, oneLine(v), n) }
	plain := func(v string) string { // an address in a text loses its query too
		if browser {
			return reQuery.ReplaceAllString(cutMiddle(v, maxStack), "$1")
		}
		return v
	}
	own := slices.ContainsFunc(ev.Exceptions, func(x envelope.Exception) bool {
		return slices.ContainsFunc(x.Frames, func(f envelope.Frame) bool { return f.InApp != nil && *f.InApp })
	})
	for i := range ev.Exceptions {
		x := ev.Exceptions[len(ev.Exceptions)-1-i]                        // the outermost first, as most languages print it
		x.Frames = slices.Collect(func(yield func(envelope.Frame) bool) { // without those that say nothing
			for _, f := range x.Frames {
				if (f.AbsPath != "" || f.Filename != "" || f.Function != "") && !yield(f) {
					return
				}
			}
		})
		e := IssueException{Frames: make([]IssueFrame, len(x.Frames))}
		code := 0
		for k := range x.Frames {
			f, to := x.Frames[len(x.Frames)-1-k], &e.Frames[k]
			file := orStr(string(f.AbsPath), string(f.Filename))
			if strings.Contains(file, "://") {
				file = pageOf(file)
			}
			keep(&to.Function, functionName(tr.Language, string(f.Module), string(f.Function)), 300)
			keep(&to.File, file, 300)
			to.Line, to.Column = int(f.Line), int(f.Column)
			// An SDK that marks none as the app's own does not know which are (Java without a setting).
			to.Library = own && f.InApp != nil && !*f.InApp
			if n := SetMapContext.Get(s.o.Config, instance); f.Code != nil && *f.Code != "" && !to.Library && code < sdkCodeFrames && n > 0 && to.Line > 0 {
				code++
				before := envelope.Lines(f.Before, n, true)
				to.CodeLine = max(to.Line-len(before), 1)
				to.Code = slices.Concat(before, []string{string(*f.Code)}, envelope.Lines(f.After, n, false))
				for l := range to.Code {
					keep(&to.Code[l], strings.TrimRight(to.Code[l], "\r\n"), 300)
				}
			}
		}
		tr.Exceptions = append(tr.Exceptions, e)
		to := &tr.Exceptions[i]
		keep(&to.Type, typeName(tr.Language, string(x.Module), string(x.Type)), 200)
		keepLines(&to.Message, plain(string(x.Value)), sdkText)
	}
	if len(tr.Exceptions) == 0 {
		tr.Exceptions = append(tr.Exceptions, IssueException{Frames: []IssueFrame{}})
		keepLines(&tr.Exceptions[0].Message, plain(ev.Message), sdkText)
	}
	tr.Cause = len(tr.Exceptions) - 1

	var shift time.Duration // how far the visitor's clock was off: the steps before the error keep their distance to it
	if d := time.UnixMilli(it.TimeMs).Sub(ev.Time); !ev.Time.IsZero() && d.Abs() > time.Second {
		shift = d
	}
	rep.Breadcrumbs = make([]IssueBreadcrumb, len(ev.Breadcrumbs))
	for i, b := range ev.Breadcrumbs {
		to := &rep.Breadcrumbs[i]
		if at := b.Time.Add(shift); !b.Time.IsZero() && at.Year() >= 1 && at.Year() <= 9999 { // JSON has no other years
			to.At = at
		}
		keep(&to.Category, string(b.Category), 60)
		keep(&to.Level, string(b.Level), 20)
		keepLines(&to.Message, plain(string(b.Message)), 500)
		keep(&to.Method, b.Data["method"], 20)
		keep(&to.URL, pageOf(b.Data["url"]), 500)
		keep(&to.Status, b.Data["status_code"], 20)
		keep(&to.From, pageOf(b.Data["from"]), 500)
		keep(&to.To, pageOf(b.Data["to"]), 500)
	}
	rep.Tags = make([]IssueTag, len(ev.Tags))
	for i, t := range ev.Tags {
		keep(&rep.Tags[i].Key, t[0], 100)
		keep(&rep.Tags[i].Value, t[1], 300)
	}
	it.print = make([]string, len(ev.Fingerprint))
	for i, p := range ev.Fingerprint {
		keep(&it.print[i], p, 300)
	}
	b, sys := userAgent(ev.UserAgent)
	if ev.Browser.Name != "" {
		b = strings.TrimSpace(string(ev.Browser.Name) + " " + string(ev.Browser.Version))
	}
	if ev.OS.Name != "" {
		sys = string(ev.OS.Name)
	}
	keep(&rep.Browser, b, 60)
	keep(&rep.OS, sys, 60)
	keep(&rep.SDK, strings.TrimSpace(string(ev.SDK.Name)+" "+string(ev.SDK.Version)), 100)
	keep(&rep.Page, pageOf(ev.URL), 500)
	keep(&rep.Release, string(ev.Release), 200)
	keep(&rep.Environment, string(ev.Environment), 100)
	keep(&rep.Level, string(ev.Level), 20)
	keep(&it.TraceID, string(ev.TraceID), 64)
	keep(&it.SpanID, string(ev.SpanID), 32)
	if browser {
		rep.Country = cut(clean(country), 2)
	} else {
		keep(&it.Replica, string(ev.ServerName), 200)
	}
	s.redactAll(service, texts)
	for i, t := range texts {
		*t = strings.Clone(cut(*t, most[i])) // the copy lets go of the whole request
	}
	for _, im := range ev.Images {
		if len(im.CodeFile) <= 1000 && len(im.DebugID) <= 40 {
			it.images[strings.Clone(pageOf(string(im.CodeFile)))] = strings.Clone(string(im.DebugID))
		}
	}
	it.noise = browser && noise(tr)
	it.size = 1000 + len(rep.Breadcrumbs)*int(unsafe.Sizeof(IssueBreadcrumb{})) + len(rep.Tags)*int(unsafe.Sizeof(IssueTag{}))
	for i := range tr.Exceptions {
		it.size += int(unsafe.Sizeof(IssueException{})) + cap(tr.Exceptions[i].Frames)*int(unsafe.Sizeof(IssueFrame{}))
	}
	for _, t := range texts {
		it.size += len(*t) + 40
	}
	for file, id := range it.images {
		it.size += len(file) + len(id) + 80
	}
	return it
}

// oneLine puts a text on one line.
func oneLine(s string) string {
	if !strings.ContainsAny(s, "\r\n\u0085\u2028\u2029") {
		return s
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', 0x85, 0x2028, 0x2029:
			return ' '
		}
		return r
	}, s)
}

// redactAll redacts many short texts at once: one by one, an event with a thousand of them costs a thousand passes.
func (s *Service) redactAll(service string, texts []*string) {
	const between = "\n\x1e\n"
	list := make([]string, len(texts))
	for i, t := range texts {
		list[i] = strings.ReplaceAll(clean(cutMiddle(*t, maxStack)), between, "")
	}
	out := strings.Split(s.redact(service, strings.Join(list, between)), between)
	for i, t := range texts {
		if len(out) == len(list) {
			*t = out[i]
		} else { // a secret that seemed to go over two of them
			*t = s.redact(service, list[i])
		}
	}
}

// sdkTime is when an event happened, by this server's clock: a visitor's may be years off.
func (s *Service) sdkTime(at, sent, now time.Time) int64 {
	if at.IsZero() {
		return now.UnixMilli()
	}
	if skew := now.Sub(sent); !sent.IsZero() && skew.Abs() > 5*time.Second { // below that it is the way here
		at = at.Add(skew)
	}
	if at.After(now) || now.Sub(at) > min(SetSDKAge.Get(s.o.Config, instance), SetRetention.Get(s.o.Config, instance)) {
		return now.UnixMilli()
	}
	return at.UnixMilli()
}

var reQuery = regexp.MustCompile(`((?:https?|wss?)://[^\s?#"'<>()]+)[?#][^\s"'<>()]*`)

// pageOf is an address without what a visitor typed or was sent: query, fragment, name and password.
func pageOf(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	if scheme, rest, ok := strings.Cut(u, "://"); ok {
		host, tail, _ := strings.Cut(rest, "/")
		if i := strings.LastIndexByte(host, '@'); i >= 0 {
			u = scheme + "://" + host[i+1:]
			if len(rest) > len(host) {
				u += "/" + tail
			}
		}
	}
	return u
}

func inBrowser(ev *envelope.Event) bool {
	if ev.Platform != "javascript" {
		return false
	}
	name := string(ev.SDK.Name)
	for _, server := range []string{".node", ".bun", ".deno", ".cloudflare", ".vercel-edge", ".serverless", ".aws", ".google-cloud"} {
		if strings.Contains(name, server) {
			return false
		}
	}
	return true
}

func language(platform string) string {
	switch platform {
	case "node", "bun", "deno":
		return "javascript"
	case "csharp":
		return "dotnet"
	case "javascript", "python", "go", "php", "ruby", "java", "elixir", "dart", "rust":
		return platform
	}
	return ""
}

// functionName is a call as the language prints it, so that an error has the same frames in the logs.
func functionName(lang, module, fn string) string {
	if fn == "?" || fn == "<unknown>" {
		return ""
	}
	switch lang {
	case "go", "java", "dotnet":
		if module != "" && fn != "" && !strings.HasPrefix(fn, module+".") {
			return module + "." + fn
		}
	}
	return fn
}

// typeName is an error's type as the language prints it.
func typeName(lang, module, typ string) string {
	switch lang {
	case "java", "dotnet", "python":
		if module != "" && typ != "" && module != "builtins" && module != "__main__" && !strings.HasPrefix(typ, module+".") {
			return module + "." + typ
		}
	}
	return typ
}

// noise is an error the site cannot do anything about: of an extension, or of a script from elsewhere, of which
// the browser tells nothing.
func noise(tr *IssueTrace) bool {
	e := tr.cause()
	for _, f := range e.Frames {
		if f.File != "" {
			return strings.Contains(f.File, "-extension://") || strings.HasPrefix(f.File, "webkit-masked-url:")
		}
	}
	return strings.HasPrefix(strings.TrimSpace(e.Message), "Script error")
}

// userAgent names the browser and the system well enough to see whether an error is of one of them only.
func userAgent(ua string) (browser, os string) {
	for _, b := range []struct{ token, name string }{{"Edg/", "Edge"}, {"EdgA/", "Edge"}, {"OPR/", "Opera"}, {"SamsungBrowser/", "Samsung Internet"}, {"Firefox/", "Firefox"},
		{"FxiOS/", "Firefox"}, {"CriOS/", "Chrome"}, {"HeadlessChrome/", "Chrome"}, {"Chrome/", "Chrome"}, {"Version/", "Safari"}} {
		if _, v, ok := strings.Cut(ua, b.token); ok && (b.name != "Safari" || strings.Contains(ua, "Safari/")) {
			end := strings.IndexFunc(v, func(r rune) bool { return r < '0' || r > '9' })
			if end < 0 {
				end = len(v)
			}
			browser = strings.TrimSpace(b.name + " " + v[:min(end, 6)])
			break
		}
	}
	for _, o := range []struct{ token, name string }{{"iPhone", "iOS"}, {"iPad", "iPadOS"}, {"Android", "Android"}, {"Windows", "Windows"}, {"Mac OS X", "macOS"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"}} {
		if strings.Contains(ua, o.token) {
			return browser, o.name
		}
	}
	return browser, ""
}

// ---- the queue ----

// sdkQueue holds events by service, so that none waits behind another's flood.
type sdkQueue struct {
	mu    sync.Mutex
	by    map[string][]*sdkItem // waiting
	count map[string]int        // waiting and ready
	held  map[string]int        // their bytes
	order []string
	next  int
	ready []*sdkItem
	n     int
	bytes int
	wake  chan struct{}
}

func newSDKQueue() *sdkQueue {
	return &sdkQueue{by: map[string][]*sdkItem{}, count: map[string]int{}, held: map[string]int{}, wake: make(chan struct{}, 1)}
}

func (q *sdkQueue) push(it *sdkItem, most, bytes int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	id := it.Resource
	if q.n >= most || q.count[id] >= max(most/4, 1) || q.n > 0 && q.bytes+it.size > bytes || q.count[id] > 0 && q.held[id]+it.size > bytes/4 {
		return false
	}
	if q.by[id] == nil {
		q.order = append(q.order, id)
	}
	q.by[id] = append(q.by[id], it)
	q.count[id]++
	q.n++
	q.weigh(id, it.size)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return true
}

// due takes the first event that need not wait any longer, one service after the other.
func (q *sdkQueue) due(ok func(*sdkItem) bool) *sdkItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	for range q.order {
		q.next %= len(q.order)
		id := q.order[q.next]
		list := q.by[id]
		i := slices.IndexFunc(list, ok)
		if i < 0 {
			q.next++
			continue
		}
		it := list[i]
		if list = slices.Delete(list, i, i+1); len(list) == 0 {
			delete(q.by, id)
			q.order = slices.Delete(q.order, q.next, q.next+1)
		} else {
			q.by[id] = list
			q.next++
		}
		return it
	}
	return nil
}

func (q *sdkQueue) weigh(id string, by int) {
	q.bytes += by
	if q.held[id] += by; q.held[id] <= 0 {
		delete(q.held, id)
	}
}

// hand puts a prepared event in line to be counted. By now it also has the code around its places and what is stored of it.
func (q *sdkQueue) hand(it *sdkItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	more := 2*len(it.data) + len(it.text)
	it.size += more
	q.weigh(it.Resource, more)
	q.ready = append(q.ready, it)
}

// done takes up to n events that are ready to be counted.
func (q *sdkQueue) done(n int) []*sdkItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	n = min(n, len(q.ready))
	out := slices.Clone(q.ready[:n])
	q.ready = slices.Delete(q.ready, 0, n)
	for _, it := range out {
		q.n--
		q.weigh(it.Resource, -it.size)
		if q.count[it.Resource]--; q.count[it.Resource] <= 0 {
			delete(q.count, it.Resource)
		}
	}
	return out
}

// ---- reading ----

// runSDK prepares events until ctx ends.
func (s *Service) runSDK(ctx context.Context) {
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.sq.wake:
		}
		s.prepareDue(ctx, false)
	}
}

// prepareDue makes events ready. The ones of a server wait until its log lines were read, and those with
// built files until the source maps of a deployment that just went live were. all: nothing waits.
func (s *Service) prepareDue(ctx context.Context, all bool) {
	c := s.o.Config
	hold, most := SetWait.Get(c, instance)+time.Second, SetMapWait.Get(c, instance)
	for ctx.Err() == nil {
		now := s.now()
		it := s.sq.due(func(it *sdkItem) bool {
			age := now.Sub(it.got)
			return all || (it.rep.FromBrowser || age >= hold) && (age >= most || !s.maps.busy(it.Resource))
		})
		if it == nil {
			return
		}
		s.prepare(ctx, it)
	}
}

func (s *Service) prepare(ctx context.Context, it *sdkItem) {
	defer func() {
		if r := recover(); r != nil {
			s.o.Log.Error("reading an error from an SDK failed; it is skipped. This is a mistake in Kild, please report it", "service", it.Resource, "panic", r)
			it.tr = nil
		}
		s.sq.hand(it)
	}()
	project, env, err := s.o.Place(ctx, it.Resource)
	if err != nil {
		it.tr = nil
		return
	}
	if r := it.rep.Release; strings.HasPrefix(r, domain.PrefixDeployment+"_") && len(r) <= 64 {
		it.Deployment = r // save checks that it is one of this service
	}
	if it.tr.Language == "javascript" && !it.noise {
		s.original(ctx, project, env, it)
	}
	if it.Deployment == "" && s.o.Live != nil {
		if l := s.liveOf(ctx, it.Resource); l.Deployment != "" {
			switch c := commitOf(it.rep.Release); {
			case c != "" && l.Commit != "": // it says itself whether it is of this one
				if strings.HasPrefix(strings.ToLower(l.Commit), c) {
					it.Deployment = l.Deployment
				}
			case it.TimeMs-l.Since.UnixMilli() >= SetSDKSettle.Get(s.o.Config, instance).Milliseconds():
				it.Deployment = l.Deployment
			}
		}
	}
	s.markerOf(project).mark(it.tr)
	if e := it.tr.cause(); e.Type == "" && e.Message == "" {
		e.Type = "Error"
	}
	for i := range it.tr.Exceptions {
		it.names = append(it.names, nameOf(&it.tr.Exceptions[i]))
	}
	it.base = fingerprint(it.tr, SetFrames.Get(s.o.Config, instance))
	it.full = fingerprint(it.tr, -1)
	it.text = cutMiddle(printed(it.tr), SetEventBytes.Get(s.o.Config, instance))
	it.data = it.rep.fit(SetSDKDetails.Get(s.o.Config, instance))
}

var reCommit = regexp.MustCompile(`(?i)(?:^|@)([0-9a-f]{7,64})$`)

// commitOf is the commit a release is named after, also as shop@1a2b3c4, or "".
func commitOf(release string) string {
	if m := reCommit.FindStringSubmatch(release); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

// Live is the deployment of a service that answers now.
type Live struct {
	Deployment, Commit string
	Since              time.Time
}

// liveOf remembers the answer for a moment: a flood asks once.
func (s *Service) liveOf(ctx context.Context, service string) Live {
	now := s.now()
	if l, ok := s.live[service]; ok && now.Sub(l.at) < 5*time.Second {
		return l.Live
	}
	if len(s.live) > 1000 {
		clear(s.live)
	}
	l, err := s.o.Live(ctx, service)
	if err != nil {
		l = Live{} // the error is kept without its deployment
	}
	s.live[service] = liveAt{l, now}
	return l
}

type liveAt struct {
	Live
	at time.Time
}

// printed is an error as JavaScript would print it: what search, notifications and assistants read.
func printed(tr *IssueTrace) string {
	var b strings.Builder
	for i, e := range tr.Exceptions {
		if i > 0 {
			b.WriteString("Caused by: ")
		}
		b.WriteString(prefixed(e.Type) + e.Message + "\n")
		for k := range e.Frames {
			f := &e.Frames[k]
			at := f.File
			if f.Line > 0 {
				at += ":" + itoa(f.Line)
				if f.Column > 0 {
					at += ":" + itoa(f.Column)
				}
			}
			if f.Text = "at " + at; f.Function != "" {
				f.Text = "at " + f.Function + " (" + at + ")"
			}
			b.WriteString("    " + f.Text + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// fit is the report as JSON of at most n bytes: the code goes first, then what happened before, then frames.
func (r *IssueReport) fit(n int) []byte {
	code := func(keep int) func() {
		return func() {
			for i := range r.Trace.Exceptions {
				for k := range r.Trace.Exceptions[i].Frames {
					if f := &r.Trace.Exceptions[i].Frames[k]; k >= keep || !f.App {
						f.Code, f.CodeLine = nil, 0
					}
				}
			}
		}
	}
	crumbs := func(keep int) func() {
		return func() { r.Breadcrumbs = r.Breadcrumbs[max(len(r.Breadcrumbs)-keep, 0):] }
	}
	frames := func(keep int) func() {
		return func() {
			for i := range r.Trace.Exceptions {
				e := &r.Trace.Exceptions[i]
				e.Frames = e.Frames[:min(len(e.Frames), keep)]
			}
		}
	}
	b, _ := json.Marshal(r) // only texts and numbers
	for _, less := range []func(){code(5), code(1), code(0), crumbs(10), crumbs(0), func() { r.Tags = []IssueTag{} }, frames(20), frames(5), frames(1)} {
		if len(b) <= n {
			break
		}
		less()
		r.Cut = true
		b, _ = json.Marshal(r)
	}
	if len(b) > n {
		r.Trace.Exceptions, r.Trace.Cause = r.Trace.Exceptions[r.Trace.Cause:][:1], 0
		b, _ = json.Marshal(r)
	}
	return b
}

// ---- counting ----

// twin is an error from the logs that an SDK may report too.
type twin struct {
	at    int64
	trace string
	dep   string
	tr    *IssueTrace // what its fingerprint is made of
	name  errorName
	base  string // the fingerprints it was counted with
	full  string
	seen  time.Time
	used  bool
}

const (
	twinKeep = 30 * time.Second // an SDK sends within seconds
	twinMax  = 500              // per service: a database that is away fails every request
)

// remember keeps an error from the logs for a moment when its service has an SDK.
func (s *Service) remember(l Line, tr *IssueTrace, base, full string) {
	if !s.Takes(l.Resource) || SetSDKSame.Get(s.o.Config, instance) == 0 {
		return
	}
	add := func(slim *IssueTrace, name errorName) {
		list := append(s.twins[l.Resource], &twin{at: l.TimeMs, trace: strings.Clone(l.TraceID), dep: strings.Clone(l.Deployment), tr: slim, name: name, base: base, full: full, seen: s.now()})
		s.twins[l.Resource] = list[max(len(list)-twinMax, 0):]
	}
	if i := slices.IndexFunc(s.twins[l.Resource], func(t *twin) bool { return t.full == full }); i >= 0 { // the same again
		add(s.twins[l.Resource][i].tr, s.twins[l.Resource][i].name)
		return
	}
	slim := &IssueTrace{Language: tr.Language, Cause: tr.Cause, Exceptions: make([]IssueException, len(tr.Exceptions))}
	for i, e := range tr.Exceptions {
		x := IssueException{Type: strings.Clone(cut(e.Type, 200)), Message: strings.Clone(cut(e.Message, sdkText)), Frames: make([]IssueFrame, len(e.Frames))}
		for k, f := range e.Frames {
			x.Frames[k] = IssueFrame{Function: strings.Clone(f.Function), File: strings.Clone(f.File), App: f.App}
		}
		slim.Exceptions[i] = x
	}
	name := nameOf(slim.cause())
	name.typ, name.msg = strings.Clone(name.typ), strings.Clone(name.msg)
	add(slim, name)
}

// forget drops the twins that are too old, once per step.
func (s *Service) forget() {
	for id, list := range s.twins {
		i := slices.IndexFunc(list, func(t *twin) bool { return s.now().Sub(t.seen) < twinKeep })
		if i < 0 {
			delete(s.twins, id)
		} else {
			s.twins[id] = list[i:]
		}
	}
}

// twinOf finds the error from the logs that an SDK's is the same as. Each is one only once.
func (s *Service) twinOf(it *sdkItem) *twin {
	if it.rep.FromBrowser {
		return nil
	}
	within := SetSDKSame.Get(s.o.Config, instance).Milliseconds()
	var best *twin
	for _, t := range s.twins[it.Resource] {
		away := max(t.at-it.TimeMs, it.TimeMs-t.at)
		if t.used || away > within {
			continue
		}
		for _, e := range it.names {
			c := t.name
			sameType := e.typ == c.typ
			// Go's logs say panic where the SDK names the error's type; a logger may name none.
			loose := it.tr.Language == "go" || c.untyped || e.untyped
			if e.msg != "" && e.msg == c.msg && (sameType || loose) || sameType && !e.untyped && t.trace != "" && t.trace == it.TraceID {
				if best == nil || away < max(best.at-it.TimeMs, it.TimeMs-best.at) {
					best = t
				}
				break
			}
		}
	}
	if best != nil {
		best.used = true
	}
	return best
}

// sdkStep counts what is ready, no more than n events and no longer than most: log lines wait meanwhile.
func (s *Service) sdkStep(n int, most time.Duration) {
	s.forget()
	for from := s.now(); n > 0 && s.now().Sub(from) < most; n -= 10 {
		list := s.sq.done(min(n, 10))
		if len(list) == 0 {
			return
		}
		for _, it := range list {
			s.sdkFound(it)
			if s.full() {
				s.save(context.Background())
			}
		}
	}
}

func (s *Service) sdkFound(it *sdkItem) {
	if it.tr == nil {
		return
	}
	p := s.placeOf(it.Resource)
	if !p.on {
		return
	}
	e := it.tr.cause()
	ev := event{at: it.TimeMs, dep: it.Deployment, replica: it.Replica, stream: StreamSDK, traceID: it.TraceID, spanID: it.SpanID, text: it.text, data: it.data, typ: e.Type, msg: e.Message}
	ev.fn, ev.file, ev.line = culprit(it.tr.origin())
	g := &group{service: it.Resource, env: p.env, tr: it.tr, base: it.base, kind: KindSDK, unsure: it.unsure}
	key := "sdk\x00" + it.Resource + "\x00"
	if it.noise {
		g.kind = KindNoise
		s.add(p.project, key+"noise", g, ev, 1)
		return
	}
	if t := s.twinOf(it); t != nil {
		g.tr, g.base, g.alias = t.tr, t.base, it.base
		ev.dep = orStr(t.dep, ev.dep)
		s.add(p.project, key+"twin\x00"+t.full, g, ev, 0)
		return
	}
	full := it.full
	if it.unsure { // not together with one that has its place
		full += "?"
	}
	if len(it.print) > 0 { // the app says itself what is the same
		g.base = customPrint(it.print, it.base)
		g.unsure = it.unsure && g.base != customPrint(it.print, "") // it is made of the place too
		full = g.base
	}
	s.add(p.project, key+full, g, ev, 1)
}

// ---- reading what is kept ----

func reportOf(data []byte) *IssueReport {
	if len(data) == 0 {
		return nil
	}
	r := &IssueReport{}
	if json.Unmarshal(data, r) != nil || r.Trace == nil || r.Trace.Cause >= len(r.Trace.Exceptions) {
		return nil
	}
	return r
}

// TraceOf is an occurrence's trace: as the SDK sent it, or read out of its text.
func (s *Service) TraceOf(project string, o Occurrence) *IssueTrace {
	if o.Report == nil {
		return s.Read(project, o.Text)
	}
	s.markerOf(project).mark(o.Report.Trace)
	return o.Report.Trace
}

// tight reports whether a project's file is so full that errors of SDKs are only counted.
func (w *writer) tight(ofBytes int64) (bool, error) {
	if w.set.share <= 0 {
		return false, nil
	}
	pages, err := w.num(`PRAGMA page_count`)
	if err != nil {
		return false, err
	}
	free, err := w.num(`PRAGMA freelist_count`)
	if err != nil {
		return false, err
	}
	size, err := w.num(`PRAGMA page_size`)
	return (pages-free)*size > ofBytes/100*int64(w.set.share), err
}

func fileMax(s *Service) int64 { return int64(projdb.SetFileMax.Get(s.o.Config, instance)) }

// hostOf is the server of an address, or "".
func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Host
}

func position(path string, line, col int) string {
	return path + ":" + strconv.Itoa(line) + ":" + strconv.Itoa(col)
}
