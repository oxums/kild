// Package issues joins the errors in the logs, gives equal ones one
// fingerprint and counts them (D375).
//
// The log path hands every finished, redacted line to Offer, which puts it
// into a bounded queue and returns: reading for errors never blocks a log line
// and never changes one. One goroutine (Run) takes the lines from the queue,
// joins stack traces (join.go), reads them (trace.go), names them (print.go)
// and saves what it counted in one batch per project (store.go), in a projdb
// file, so nothing of it reaches the system database.
//
// Log text is written by strangers. It is redacted once more after joining,
// because a secret that spans lines is no match line by line; control
// characters are removed; and every size and number has a limit: the queue, the
// unfinished traces, the text of an occurrence, new issues per hour, issues
// per project.
//
// Sources: Google's exception detector for Fluentd (the rules per language)
// and "How Error Reporting groups errors"; Sentry's event grouping and its
// states; OpenTelemetry's semantic conventions for exceptions in logs; Fluent
// Bit's multiline parsing (timeouts).
package issues

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/projdb"
)

var instance = config.Instance

// Events for notifications, webhooks and automations.
const (
	EventNew   = "issue.new"
	EventBack  = "issue.regressed"
	EventSpike = "issue.spiking"
)

func init() {
	for _, e := range []notify.EventType{
		{Name: EventNew, Group: "Errors", Title: "New error", Description: "A service printed or reported an error it never had before. At most issues.alerts.max_per_hour per service.", Severity: notify.Info},
		{Name: EventBack, Group: "Errors", Title: "Error came back", Description: "A resolved error occurred in a newer deployment, or an ignored one as often as you allowed.", Severity: notify.Info},
		{Name: EventSpike, Group: "Errors", Title: "Error suddenly frequent", Description: "A known error occurs many times more often than usual (issues.spike.min, issues.spike.factor).", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// ErrGone: the service does not exist any more.
var ErrGone = errors.New("the service is gone")

// FieldFrom is the field of a notification that says who reported the error, when it was an SDK (FromSDK).
// Automations look at it: anybody who has a service's key can send errors.
const (
	FieldFrom = "Reported by"
	FromSDK   = "SDK"
)

// Alert is news about issues of one service.
type Alert struct {
	Event      string
	Project    string
	Issues     []Issue // more than one: they came at once
	Deployment string
	Recent     int64 // occurrences in the last ten minutes, for a spike
	Last       bool  // issues.alerts.max_per_hour is reached: no more this hour
	FromSDK    bool  // SDKs caused it, not the logs: anybody who has the key can
}

// Options connect the service to the server.
type Options struct {
	DB     *projdb.Manager
	Config *config.Resolver
	Log    *slog.Logger
	// Place says which project and environment a service is in. ErrGone: none.
	Place func(ctx context.Context, service string) (project, env string, err error)
	// Deployments looks deployments up; unknown ones are left out.
	Deployments func(ctx context.Context, ids []string) (map[string]Deployment, error)
	Redact      func(service, text string) string
	// Chain is where a project's settings come from, its workspace among them; env may be empty.
	Chain func(project, env string) config.Chain
	// Changed is told which issues of a project changed, at most once a second per project.
	// No ids: more than can be named.
	Changed func(project string, ids []string)
	// MapsChanged is told that the source maps of a deployment were read or uploaded. Nil: nobody.
	MapsChanged func(project, service, deployment string)
	Alert       func(ctx context.Context, a Alert)

	// For errors that SDKs send (sdk.go). HasKey says whether a service takes them; it is asked for every error.
	HasKey func(service string) bool
	Live   func(ctx context.Context, service string) (Live, error)
	// ReadMaps gives the source maps of a deployment that want takes. put stores one that is not a file of a site and
	// returns its hash, "" for one that is over a limit.
	ReadMaps func(ctx context.Context, service, dep string, want func(path string) bool, put func(io.Reader) (hash string, size int64, err error)) ([]MapFile, error)
	OpenSite func(hash string) (io.ReadCloser, error) // a file of a static site
	MapDir   string                                   // where the source maps from images and uploads are kept
	Now      func() time.Time
}

// Service finds, counts and serves the errors of every project.
type Service struct {
	o    Options
	now  func() time.Time
	on   atomic.Bool
	q    queue
	sq   *sdkQueue
	maps mapState
	live map[string]liveAt // only runSDK's goroutine uses it

	// Only Run's goroutine uses these.
	j       *joiner
	batch   map[string]map[string]*group // project → service and full fingerprint
	groups  int
	bytes   int
	places  map[string]place
	marks   map[string]marker
	told    map[string]told // service → notifications this hour
	swept   time.Time
	toSweep []string // projects, one per step
	saved   time.Time
	start   int64                          // ms
	before  map[string]map[[2]string]int64 // project → deployment and replica → its newest error of before the start
	used    [][]Line                       // read chunks of the queue, to use again
	twins   map[string][]*twin             // service → errors from its logs that an SDK may report too

	recentMu sync.Mutex             // a write that took too long goes on beside the next one
	minutes  map[string]*[10]minute // issue → its last ten minutes

	mu       sync.Mutex
	problems map[string]IssueProblem        // project → why counting stopped
	dropped  map[string]uint64              // service → lines skipped since the start
	pending  map[string]map[string]struct{} // project → changed issues not told yet
	saidAt   map[string]time.Time
}

type place struct {
	project, env string
	on           bool
}

type minute struct{ at, n int64 }

type told struct {
	hour int64
	n    int
}

// IssueProblem is why a project's errors are not counted right now.
type IssueProblem struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason" doc:"What happened and what to do about it."`
}

// New makes a Service. Call Run to start it.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Chain == nil {
		o.Chain = chainOf
	}
	s := &Service{o: o, now: o.Now, batch: map[string]map[string]*group{}, places: map[string]place{}, marks: map[string]marker{},
		minutes: map[string]*[10]minute{}, told: map[string]told{}, problems: map[string]IssueProblem{}, dropped: map[string]uint64{},
		pending: map[string]map[string]struct{}{}, saidAt: map[string]time.Time{}}
	s.start, s.before = s.now().UnixMilli(), map[string]map[[2]string]int64{}
	s.q.wake = make(chan struct{}, 1)
	s.sq, s.live, s.twins = newSDKQueue(), map[string]liveAt{}, map[string][]*twin{}
	s.maps.init()
	s.j = newJoiner(o.Now, s.found)
	s.j.red = s.redact
	s.settings()
	o.Config.OnChange(func(_ config.Ref, key string) {
		if strings.HasPrefix(key, "issues.") {
			s.settings()
		}
	})
	return s
}

// settings reads what Offer needs, so that a log line does not resolve a setting.
func (s *Service) settings() {
	s.on.Store(SetEnabled.Get(s.o.Config, instance))
	s.q.limit(SetQueue.Get(s.o.Config, instance), SetQueueBytes.Get(s.o.Config, instance))
}

// Enabled reports whether errors of a project are grouped.
func (s *Service) Enabled(project, env string) bool {
	return SetEnabled.Get(s.o.Config, instance) && SetProject.Get(s.o.Config, s.o.Chain(project, env))
}

func chainOf(project, env string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: project}}
	if env != "" {
		c = append(c, config.Ref{Scope: config.ScopeEnvironment, ID: env})
	}
	return c
}

// ---- the queue ----

// Offer takes finished log lines of one stream, after redaction. It never blocks and keeps
// no more than their text. Lines offered together stay together: a function's runs
// print at the same time. Lines Kild writes itself are not errors of the
// app: the last words of a crash are copies (core/deploy/lastwords.go).
func (s *Service) Offer(lines ...Line) {
	if !s.on.Load() || len(lines) == 0 {
		return
	}
	switch lines[0].Stream {
	case "system", "build", "http":
		return
	}
	s.q.push(lines...)
}

// Exception takes an error that came whole, not redacted: from OpenTelemetry. It never blocks.
func (s *Service) Exception(l Line, typ, msg, stack string) {
	if !s.on.Load() {
		return
	}
	// Cut to what is kept only after redaction: half a secret would not be known as one.
	l.Text, l.exc = cutMiddle(stack, maxStack), &IssueException{Type: cutMiddle(typ, maxStack), Message: cutMiddle(msg, maxStack)}
	s.q.push(l)
}

// maxStack is how much of a stack trace or a message from OpenTelemetry is read; issues.events.max_bytes of it are kept.
const maxStack = 256 << 10

func (l *Line) size() int {
	n := len(l.Text)
	if l.exc != nil {
		n += len(l.exc.Type) + len(l.exc.Message)
	}
	return n
}

// chunk is how many lines the queue makes room for at once. It never grows an
// array: copying megabytes while every log reader waits for the lock is
// the one thing Offer must not do.
const chunk = 256

type queue struct {
	mu       sync.Mutex
	chunks   [][]Line // each made with room for chunk lines
	head     int      // the first line of the first one that was not dropped
	n        int
	bytes    int
	maxLines int
	maxBytes int
	spare    [][]Line // empty ones, to use again
	dropped  map[string]uint64
	wake     chan struct{}
}

func (q *queue) limit(lines, bytes int) {
	q.mu.Lock()
	q.maxLines, q.maxBytes = lines, bytes
	q.mu.Unlock()
}

func (q *queue) push(lines ...Line) {
	q.mu.Lock()
	for i := range lines {
		k := len(q.chunks) - 1
		if k < 0 || len(q.chunks[k]) == chunk {
			var c []Line
			if s := len(q.spare); s > 0 {
				c, q.spare = q.spare[s-1], q.spare[:s-1]
			} else {
				c = make([]Line, 0, chunk)
			}
			q.chunks = append(q.chunks, c)
			k++
		}
		q.chunks[k] = append(q.chunks[k], lines[i])
		q.n++
		q.bytes += lines[i].size()
	}
	for q.n > q.maxLines || q.bytes > q.maxBytes && q.n > 1 { // the oldest goes
		old := &q.chunks[0][q.head]
		if q.dropped == nil {
			q.dropped = map[string]uint64{}
		}
		q.dropped[old.Resource]++
		q.bytes -= old.size()
		*old = Line{}
		q.n--
		if q.head++; q.head == chunk {
			q.spare = append(q.spare, q.chunks[0][:0])
			q.chunks[0] = nil
			q.chunks, q.head = q.chunks[1:], 0
		}
	}
	half := q.n > q.maxLines/2 || q.bytes > q.maxBytes/2
	q.mu.Unlock()
	if half {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
}

// take empties the queue. used are chunks of the last time, cleared.
func (q *queue) take(used [][]Line) (chunks [][]Line, dropped map[string]uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	chunks, dropped = q.chunks, q.dropped
	if q.head > 0 {
		chunks[0] = chunks[0][q.head:]
	}
	q.chunks, q.head, q.n, q.bytes, q.dropped = nil, 0, 0, 0, nil
	q.spare = used[:min(len(used), 16)] // enough for 20 000 lines a second; the rest of a burst's memory is given back
	return chunks, dropped
}

// Dropped is how many lines of these services were skipped since the start,
// because they came faster than they could be read.
func (s *Service) Dropped(services []string) (n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range services {
		n += s.dropped[id]
	}
	return n
}

// AnyDropped reports whether any line was skipped since the start.
func (s *Service) AnyDropped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dropped) > 0
}

// ProblemOf is why a project's errors are not counted right now, or nil.
func (s *Service) ProblemOf(project string) *IssueProblem {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.problems[project]; ok {
		return &p
	}
	return nil
}

// ---- the worker ----

// poll is how often the queue is read when it is not half full: lines are
// taken many at a time, which costs less than waking up for each.
const poll = 200 * time.Millisecond

// Run reads lines until ctx ends, then saves what it has.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(poll)
	defer t.Stop()
	s.j.lim.settleTo = s.now().Add(settle)
	s.saved = s.now()
	var side sync.WaitGroup
	side.Go(func() { s.runSDK(ctx) })
	side.Go(func() { s.runMaps(ctx) })
	for {
		select {
		case <-ctx.Done():
			s.drain()
			// What is not complete is dropped: half a trace has another fingerprint than the whole.
			side.Wait()
			short, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			s.prepareDue(short, true)
			stop()
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			s.sdkStep(math.MaxInt, 3*time.Second)
			s.save(end)
			cancel()
			return
		case <-t.C:
		case <-s.q.wake:
		}
		s.step(ctx)
		s.sweepNext(ctx)
	}
}

// step reads what waits, ends what is complete and saves when it is time.
func (s *Service) step(ctx context.Context) {
	s.drain()
	func() {
		defer s.rescue("")
		s.j.expire()
	}()
	func() {
		defer s.rescue("")
		s.sdkStep(200, poll/2)
	}()
	if s.full() || s.now().Sub(s.saved) >= SetFlush.Get(s.o.Config, instance) {
		s.save(context.WithoutCancel(ctx)) // a stop waits for it: what is in the batch is nowhere else
		s.saved = s.now()
	}
	s.tell()
}

// settle is how long after the start a line like "KeyError: 'x'" may be the end
// of a trace whose beginning the last process read (edge case 11).
const settle = 15 * time.Second

func (s *Service) full() bool { return s.groups >= batchMax || s.bytes >= batchBytesMax }

func (s *Service) drain() {
	chunks, dropped := s.q.take(s.used)
	if len(dropped) > 0 {
		s.mu.Lock()
		for id, n := range dropped {
			s.dropped[id] += n
		}
		s.mu.Unlock()
	}
	s.j.lim = s.limits(s.j.lim.settleTo)
	s.used = nil // the queue has them now
	for _, lines := range chunks {
		for i := range lines {
			s.read(lines[i])
			lines[i] = Line{}
			if s.full() {
				s.save(context.Background())
			}
		}
		if cap(lines) == chunk {
			s.used = append(s.used, lines[:0])
		}
	}
}

// rescue is for text of strangers: if one ever finds a mistake in the reading,
// the unfinished errors are lost, not the server.
func (s *Service) rescue(resource string) {
	if r := recover(); r != nil {
		s.o.Log.Error("reading log lines for errors failed; they are skipped. This is a mistake in Kild, please report it", "service", resource, "panic", r, "stack", string(debug.Stack()))
		lim := s.j.lim
		s.j = newJoiner(s.now, s.found)
		s.j.red = s.redact
		s.j.lim = lim
	}
}

// read takes one line.
func (s *Service) read(l Line) {
	defer s.rescue(l.Resource)
	if l.exc == nil {
		s.j.add(l)
		return
	}
	f := s.j.fromStack(l, s.redact(l.Resource, l.exc.Type), s.redact(l.Resource, l.exc.Message), s.redact(l.Resource, l.Text))
	f.exc = nil
	s.found(f)
}

func (s *Service) limits(settleTo time.Time) limits {
	c := s.o.Config
	levels, _ := parseLevels(SetLevels.Get(c, instance)) // checked when it was set
	return limits{wait: SetWait.Get(c, instance), lines: SetJoinLines.Get(c, instance), bytes: SetJoinBytes.Get(c, instance), message: SetMessageLines.Get(c, instance),
		levels: levels, open: SetQueueBytes.Get(c, instance), settleTo: settleTo}
}

func parseLevels(v string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, w := range strings.Split(v, ",") {
		switch w = strings.ToLower(strings.TrimSpace(w)); w {
		case "":
		case "warn", "error", "fatal":
			out[w] = true
		default:
			return nil, fmt.Errorf("%q is not a level: use fatal, error and warn, separated by commas", w)
		}
	}
	return out, nil
}

// placeOf is where a service is and whether its errors count, asked once per save.
func (s *Service) placeOf(service string) place {
	p, ok := s.places[service]
	if !ok {
		var err error
		if p.project, p.env, err = s.o.Place(context.Background(), service); err == nil {
			p.on = s.Enabled(p.project, p.env)
		}
		s.places[service] = p
	}
	return p
}

func (s *Service) markerOf(project string) marker {
	patterns := func(v string) (out []string) {
		for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' }) {
			if p = strings.TrimSpace(p); strings.Trim(p, "*") != "" {
				out = append(out, p)
			}
		}
		return out
	}
	c := s.o.Chain(project, "")
	return marker{exclude: patterns(SetExclude.Get(s.o.Config, c)), include: patterns(SetInclude.Get(s.o.Config, c))}
}

// Read reads an occurrence's text and marks the frames that are the app's own.
func (s *Service) Read(project, text string) *IssueTrace {
	tr := Parse(text)
	s.markerOf(project).mark(tr)
	return tr
}

// counted reports whether an error was counted before the last stop: without a
// log store, or when that does not answer, the collector reads all that a
// container printed again.
func (s *Service) counted(project string, l Line) bool {
	if l.TimeMs >= s.start || l.Deployment == "" || l.Replica == "" || l.Stream == "otlp" || l.Stream == StreamSDK {
		return false
	}
	m, ok := s.before[project]
	if !ok {
		m = map[[2]string]int64{}
		s.before[project] = m
		if s.o.DB.Exists(project, File) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error { return newestEvents(ctx, q, m) }); err != nil {
				s.o.Log.Warn("which errors were counted before the restart could not be read; some may count twice", "project", project, "err", err)
			}
		}
	}
	return l.TimeMs <= m[[2]string{cut(l.Deployment, 64), cut(clean(l.Replica), 200)}]
}

// found counts one whole error.
func (s *Service) found(f found) {
	p := s.placeOf(f.Resource)
	if !p.on {
		return
	}
	if s.counted(p.project, f.Line) {
		return
	}
	mark, ok := s.marks[p.project]
	if !ok {
		mark = s.markerOf(p.project)
		s.marks[p.project] = mark
	}
	text, tr := s.safe(f.Resource, f.text, f.tr)
	mark.mark(tr)
	e := tr.cause()
	if f.mixed {
		e = &IssueException{Type: e.Type, Message: e.Message}
		tr = &IssueTrace{Exceptions: []IssueException{*e}}
	}
	if e.Type == "" && e.Message == "" {
		if len(e.Frames) == 0 {
			return
		}
		e.Type = "Error"
	}
	now := s.now().UnixMilli()
	ev := event{at: f.TimeMs, dep: cut(f.Deployment, 64), replica: cut(clean(f.Replica), 200), stream: cut(clean(f.Stream), 40), seq: f.Seq, traceID: cut(clean(f.TraceID), 64), spanID: cut(clean(f.SpanID), 32), mixed: f.mixed,
		text: cutMiddle(text, SetEventBytes.Get(s.o.Config, instance)), typ: cut(e.Type, 200), msg: cut(e.Message, 1000)}
	// A clock that is ahead must not keep an error on top for ever.
	if ev.at > now || ev.at < now-SetRetention.Get(s.o.Config, instance).Milliseconds() {
		ev.at = now
	}
	ev.fn, ev.file, ev.line = culprit(e)
	if !f.mixed {
		ev.fn, ev.file, ev.line = culprit(tr.origin())
	}
	ev.fn, ev.file = cut(ev.fn, 300), cut(ev.file, 300)

	base, full := fingerprint(tr, SetFrames.Get(s.o.Config, instance)), fingerprint(tr, -1)
	s.remember(f.Line, tr, base, full)
	s.add(p.project, f.Resource+"\x00"+full, &group{service: f.Resource, env: p.env, tr: tr, base: base}, ev, 1)
}

// add puts one occurrence into the batch. fresh is the group it starts when there is none under key. n is 0 for one
// that was counted already.
func (s *Service) add(project, key string, fresh *group, ev event, n int64) {
	ev.typ, ev.fn, ev.file = oneLine(ev.typ), oneLine(ev.fn), oneLine(ev.file) // they are lines of notifications
	byKey := s.batch[project]
	if byKey == nil {
		byKey = map[string]*group{}
		s.batch[project] = byKey
	}
	g := byKey[key]
	if g == nil {
		g = fresh
		g.first, g.last, g.hours, g.deps = ev.at, ev.at, map[int64]int64{}, map[string]*depCount{}
		byKey[key] = g
		s.groups++
		s.bytes += len(ev.text)
	}
	g.n += n
	g.first, g.last = min(g.first, ev.at), max(g.last, ev.at)
	g.hours[ev.at/hourMs] += n
	if len(g.deps) >= 100 { // OTLP says which deployment, and may say anything
		if g.deps[ev.dep] == nil {
			ev.dep = ""
		}
	}
	d := g.deps[ev.dep]
	if d == nil {
		d = &depCount{first: ev.at, last: ev.at}
		g.deps[ev.dep] = d
	}
	d.n += n
	d.first, d.last = min(d.first, ev.at), max(d.last, ev.at)
	g.events = append(g.events, ev)
	s.bytes += len(ev.text) + len(ev.data)
	if keep := SetKeep.Get(s.o.Config, instance); len(g.events) > keep {
		s.bytes -= len(g.events[0].text) + len(g.events[0].data)
		g.events = slices.Delete(g.events, 0, 1)
	}
}

func (s *Service) redact(service, text string) string {
	if s.o.Redact != nil {
		text = s.o.Redact(service, text)
	}
	return text
}

// safe redacts the whole text again (a secret over several lines is no match
// line by line, and JSON hid what it escaped), makes it fit to show, and reads it.
func (s *Service) safe(service, text string, tr *IssueTrace) (string, *IssueTrace) {
	red := func(t string) string {
		t = s.redact(service, t)
		if c := clean(t); c != t { // what was taken out may have stood in the middle of a secret
			t = s.redact(service, c)
		}
		return t
	}
	was := text
	text = red(text)
	if tr == nil {
		return text, Parse(text)
	}
	for i := range tr.Exceptions {
		e := &tr.Exceptions[i]
		e.Type, e.Message = red(e.Type), red(e.Message) // they may be from another field than the text
		if text != was {
			for k := range e.Frames {
				f := &e.Frames[k]
				f.Function, f.File, f.Text = red(f.Function), red(f.File), red(f.Text)
			}
		}
	}
	return text, tr
}

// save writes the batch, one transaction per project.
func (s *Service) save(ctx context.Context) {
	batch := s.batch
	s.batch, s.groups, s.bytes = map[string]map[string]*group{}, 0, 0
	s.places, s.marks = map[string]place{}, map[string]marker{} // settings and services may have changed
	if len(batch) == 0 {
		return
	}
	c := s.o.Config
	set := saveSettings{frames: SetFrames.Get(c, instance), newMax: SetNewMax.Get(c, instance), keep: SetKeep.Get(c, instance), max: SetMax.Get(c, instance),
		spikeMin: int64(SetSpikeMin.Get(c, instance)), spikeFactor: int64(SetSpikeFactor.Get(c, instance)), spikeAgain: SetSpikeAgain.Get(c, instance), sdkMax: SetSDKMax.Get(c, instance), share: SetSDKShare.Get(c, instance)}
	now := s.now().UnixMilli()
	for project, byKey := range batch {
		groups := make([]*group, 0, len(byKey))
		ids := map[string]bool{}
		for _, g := range byKey {
			if pl := s.placeOf(g.service); pl.project != project { // deleted since: its file must not come back
				continue
			}
			groups = append(groups, g)
			for d := range g.deps {
				if d != "" {
					ids[d] = true
				}
			}
		}
		if len(groups) == 0 {
			continue
		}
		slices.SortFunc(groups, func(a, b *group) int { // the logs come first: what an SDK sent joins them
			if (a.kind == KindLog) != (b.kind == KindLog) {
				return cmp.Compare(a.kind, b.kind)
			}
			return cmp.Compare(a.first, b.first)
		})
		deps := map[string]Deployment{}
		if s.o.Deployments != nil && len(ids) > 0 {
			var err error
			if deps, err = s.o.Deployments(ctx, keys(ids)); err != nil {
				// Not knowing how old a deployment is must not open a resolved error again.
				s.o.Log.Warn("the deployments of errors could not be read; what they print now opens no resolved error", "project", project, "err", err)
				deps = map[string]Deployment{}
				for _, g := range groups {
					for d := range g.deps {
						deps[d] = Deployment{Service: g.service}
					}
				}
			}
		}
		for _, g := range groups { // what a workload says about itself may be wrong (OTLP)
			for d, n := range g.deps {
				if d != "" && deps[d].Service != g.service {
					delete(g.deps, d)
					merge(g, n)
					for i := range g.events {
						if g.events[i].dep == d {
							g.events[i].dep = ""
						}
					}
				}
			}
		}
		var w *writer
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := s.o.DB.Write(wctx, project, File, func(tx *sql.Tx) error {
			w = &writer{tx: tx, ctx: wctx, now: now, set: set, deps: deps, recent: s.recent}
			if groups[len(groups)-1].kind != KindLog {
				var err error
				if w.counting, err = w.tight(fileMax(s)); err != nil {
					return err
				}
			}
			for _, g := range groups {
				if err := w.save(g); err != nil {
					return err
				}
			}
			return nil
		})
		cancel()
		if err != nil {
			s.failed(project, err)
			continue
		}
		s.mu.Lock()
		delete(s.problems, project)
		s.mu.Unlock()
		s.changed(project, w.touched)
		s.alert(ctx, project, w.news)
	}
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	for id, m := range s.minutes {
		if now/60_000-slices.MaxFunc(m[:], func(a, b minute) int { return int(a.at - b.at) }).at >= 10 {
			delete(s.minutes, id)
		}
	}
}

func merge(g *group, n *depCount) {
	d := g.deps[""]
	if d == nil {
		g.deps[""] = n
		return
	}
	d.n += n.n
	d.first, d.last = min(d.first, n.first), max(d.last, n.last)
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (s *Service) failed(project string, err error) {
	reason := "The errors found just now could not be saved: " + err.Error() + ". The logs themselves are not affected. Kild tries again with the next ones."
	switch {
	case projdb.IsFull(err):
		reason = "This project's file of errors is full, so new ones are not counted. The logs themselves are not affected. Delete errors you do not need, keep them for less time (issues.retention), or raise projdb.file.max_bytes. If the disk itself is full, free space on the server."
	case errors.Is(err, projdb.ErrCorrupt):
		reason = "This project's file of errors was damaged. Kild moved it aside and counts again from now in a new one. The logs themselves are not affected."
	}
	s.mu.Lock()
	_, known := s.problems[project]
	s.problems[project] = IssueProblem{At: s.now().UTC(), Reason: reason}
	s.mu.Unlock()
	if !known {
		s.o.Log.Warn("errors of a project are not counted", "project", project, "err", err)
	}
	s.changed(project, nil)
}

// recent counts an issue's last ten minutes. It holds only issues that occurred in them.
func (s *Service) recent(id string, n, last int64) int64 {
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	m := s.minutes[id]
	if m == nil {
		m = &[10]minute{}
		s.minutes[id] = m
	}
	now := s.now().UnixMilli() / 60_000
	if t := last / 60_000; now-t < 10 { // old lines read after a restart are no spike
		slot := &m[t%10]
		if slot.at != t {
			*slot = minute{at: t}
		}
		slot.n += n
	}
	sum := int64(0)
	for _, x := range m {
		if now-x.at < 10 {
			sum += x.n
		}
	}
	return sum
}

// alert announces news, new issues that came at once together.
func (s *Service) alert(ctx context.Context, project string, all []news) {
	if s.o.Alert == nil {
		return
	}
	hour := s.now().UnixMilli() / hourMs
	// What SDKs sent has a number of its own, also when it is about an error of the logs: anybody can send it, and what
	// the logs say must still be told.
	by := func(n news) string {
		if n.from == KindLog {
			return n.issue.Service
		}
		return n.issue.Service + " " + n.from
	}
	send := func(id string, a Alert) {
		t := s.told[id]
		if t.hour != hour {
			t = told{hour: hour}
		}
		limit := SetAlerts.Get(s.o.Config, instance)
		t.n++
		s.told[id] = t
		if t.n > limit {
			return
		}
		a.Project, a.Last, a.FromSDK = project, t.n == limit, strings.Contains(id, " ")
		s.o.Alert(ctx, a)
	}
	fresh := map[string][]news{}
	var order []string
	for _, n := range all {
		if n.kind != EventNew {
			send(by(n), Alert{Event: n.kind, Issues: []Issue{n.issue}, Deployment: n.dep, Recent: n.n})
			continue
		}
		id := by(n)
		if fresh[id] == nil {
			order = append(order, id)
		}
		fresh[id] = append(fresh[id], n)
	}
	for _, id := range order {
		a := Alert{Event: EventNew, Deployment: fresh[id][0].dep}
		for _, n := range fresh[id] {
			a.Issues = append(a.Issues, n.issue)
		}
		if len(a.Issues) <= 3 {
			for i := range a.Issues {
				send(id, Alert{Event: EventNew, Issues: a.Issues[i : i+1], Deployment: fresh[id][i].dep})
			}
			continue
		}
		send(id, a)
	}
}

// changed notes issues for the live topic; tell sends them.
func (s *Service) changed(project string, ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.pending[project]
	if m == nil {
		m = map[string]struct{}{}
		s.pending[project] = m
	}
	for _, id := range ids {
		m[id] = struct{}{}
	}
}

// tell publishes what changed, at most once a second per project.
func (s *Service) tell() {
	if s.o.Changed == nil {
		return
	}
	type out struct {
		project string
		ids     []string
	}
	var send []out
	s.mu.Lock()
	for p, m := range s.pending {
		if s.now().Sub(s.saidAt[p]) < time.Second {
			continue
		}
		o := out{project: p}
		for id := range m {
			if len(o.ids) == 100 { // too many to name: read everything again
				o.ids = nil
				break
			}
			o.ids = append(o.ids, id)
		}
		send = append(send, o)
		delete(s.pending, p)
		s.saidAt[p] = s.now()
	}
	s.mu.Unlock()
	for _, o := range send {
		s.o.Changed(o.project, o.ids)
	}
}

// sweepNext cleans up one project at a time, each once an hour: log lines wait meanwhile.
func (s *Service) sweepNext(ctx context.Context) {
	if len(s.toSweep) > 0 {
		p := s.toSweep[0]
		s.toSweep = s.toSweep[1:]
		if err := s.sweep(ctx, p); err != nil && ctx.Err() == nil {
			s.o.Log.Warn("old errors of a project were not removed; the next hour tries again", "project", p, "err", err)
		}
		return
	}
	if s.now().Sub(s.swept) < time.Hour {
		return
	}
	s.swept = s.now()
	s.toSweep = s.o.DB.Projects(File)
	s.mu.Lock()
	ids := slices.Collect(maps.Keys(s.dropped))
	s.mu.Unlock()
	for _, id := range ids { // of services that are gone
		if _, _, err := s.o.Place(ctx, id); errors.Is(err, ErrGone) {
			s.mu.Lock()
			delete(s.dropped, id)
			s.mu.Unlock()
		}
	}
	hour := s.now().UnixMilli() / hourMs
	for id, t := range s.told {
		if t.hour != hour {
			delete(s.told, id)
		}
	}
}

// DeleteService removes the errors of a deleted service (edge case 20).
func (s *Service) DeleteService(ctx context.Context, project, service string) error {
	return s.deleteWhere(ctx, project, "service", service)
}

// DeleteEnvironment removes the errors of a deleted environment.
func (s *Service) DeleteEnvironment(ctx context.Context, project, env string) error {
	return s.deleteWhere(ctx, project, "env", env)
}

// DeleteProject removes a deleted project's file.
func (s *Service) DeleteProject(ctx context.Context, project string) error {
	s.mu.Lock()
	delete(s.problems, project)
	delete(s.pending, project)
	delete(s.saidAt, project)
	s.mu.Unlock()
	return errors.Join(s.o.DB.Delete(ctx, project, File), s.deleteMaps(project))
}
