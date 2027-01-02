// Package workflow is durable workflows for Kild. A workflow is a function of your app. The result of each step is
// stored by Kild, so after a crash, a deploy or a week of waiting it goes on after the last finished step.
//
//	var Signup = workflow.New("signup", func(ctx context.Context, e workflow.Event) (any, error) {
//		var in NewUser
//		if err := e.Decode(&in); err != nil {
//			return nil, err
//		}
//		user, err := workflow.Run(ctx, "create user", func(ctx context.Context) (User, error) {
//			return db.CreateUser(ctx, in)
//		})
//		if err != nil {
//			return nil, err
//		}
//		if err := workflow.Sleep(ctx, "wait a day", 24*time.Hour); err != nil {
//			return nil, err
//		}
//		reply, err := workflow.WaitForEvent(ctx, "reply", "mail.replied", workflow.Match(user.ID), workflow.Timeout(72*time.Hour))
//		if err != nil || reply != nil {
//			return nil, err
//		}
//		return nil, workflow.Do(ctx, "remind", func(ctx context.Context) error {
//			return mail.Remind(ctx, user, workflow.StepOf(ctx).Key)
//		})
//	}, workflow.OnEvent("user.created"))
//
//	http.Handle(workflow.Path, workflow.Serve(Signup))
//
// The function runs from its start again after every step, and the steps that are done give their stored result at
// once. So whatever is not the same every time (the clock, chance, the order of a map, a database, a request) belongs
// into a step, and a step may run a second time if its answer gets lost: give its Key to services that know
// idempotency keys.
//
// When the function has to wait, its goroutine ends, and what it deferred runs then too. Steps side by side are made
// with [All] and [Race], not with the go statement: that is how they meet their results in the same order every time.
//
// Standard library only. This file is all there is, so it can be copied into an app. The protocol:
// https://github.com/oxums/kild/blob/master/sdk/workflows/PROTOCOL.md
package workflow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	Version  = "0.1.0"
	Path     = "/.kild/workflows" // where Kild asks: mount the handler of Serve here
	protocol = 1
	mark     = "kild-workflows"
	undoMark = "#undo" // behind the id of a step: the step that takes it back
)

// ---- errors ----

type noRetry struct{ error }

func (e noRetry) Unwrap() error { return e.error }

// NoRetry marks an error of a step or a workflow: trying again does not help.
func NoRetry(err error) error {
	if err == nil {
		return nil
	}
	return noRetry{err}
}

type retryAfter struct {
	error
	after time.Duration
}

func (e retryAfter) Unwrap() error { return e.error }

// RetryAfter marks an error of a step or a workflow with the time to wait before the next try.
func RetryAfter(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return retryAfter{err, after}
}

// Failure is what is known of an error of a step or a run.
type Failure struct {
	Name    string `json:"name,omitempty"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Stack   string `json:"stack,omitempty"`
}

func (f *Failure) Error() string { return f.Message }

// StepError is what a step gives the workflow after its last try. Find it with [errors.As].
type StepError struct {
	Step string
	Failure
}

func (e *StepError) Error() string { return e.Message }

// Error is why Kild refused [StartRun] or [SendEvent]. Status is 0 when it could not be reached.
type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string { return e.Message }

// errEnded is for steps in a defer of a function that ends because it has to wait.
var errEnded = errors.New("the workflow waits, and goes on from its start later")

// readable gives an error that can be asked for its text. One whose own code panics then would end the app, and not only
// the run: mostly it is a nil pointer that became an error by being returned as one.
func readable(err error) (out error) {
	if err == nil {
		return nil
	}
	defer func() {
		if v := recover(); v != nil {
			if r := reflect.ValueOf(err); r.Kind() == reflect.Pointer && r.IsNil() { // the next try would end like this one
				out = final("the code gave a nil %T as its error, which is an error to Go. Return a plain nil instead", err)
				return
			}
			out = fmt.Errorf("the code gave an error of the type %T that cannot be read, because its own code panicked: %v", err, v)
		}
	}()
	toWire(err)
	isFinal(err)
	afterMs(err)
	_ = errors.Is(err, context.DeadlineExceeded)
	return err
}

func final(format string, args ...any) error { return noRetry{fmt.Errorf(format, args...)} }

func isFinal(err error) bool {
	var n noRetry
	return errors.As(err, &n)
}

type panicked struct {
	value any
	stack []byte
}

func (p *panicked) Error() string { return fmt.Sprint("panic: ", p.value) }

func (p *panicked) Unwrap() error { err, _ := p.value.(error); return err }

type wireError struct {
	Failure
	Step string `json:"step,omitempty"`
}

// toWire keeps these fields and no others: an error may hold a request with its passwords.
func toWire(err error) *wireError {
	if s, ok := err.(*StepError); ok { //nolint:errorlint // this one itself; a wrapped one is below
		return &wireError{s.Failure, s.Step}
	}
	w := &wireError{Failure: Failure{Name: errorName(err), Message: cut(cmp.Or(err.Error(), "the error has no text"))}}
	for e := err; e != nil && w.Code == ""; e = errors.Unwrap(e) {
		switch x := e.(type) { //nolint:errorlint // every one of the chain is looked at
		case interface{ ErrorCode() string }: // AWS
			w.Code = cut(x.ErrorCode())
		case interface{ SQLState() string }: // Postgres
			w.Code = cut(x.SQLState())
		}
	}
	var p *panicked
	if errors.As(err, &p) {
		w.Stack = cut(string(p.stack))
	}
	var s *StepError
	if errors.As(err, &s) {
		w.Step = s.Step
	}
	return w
}

// errorName is the type of the first error in the chain that has one of its own.
func errorName(err error) string {
	for ; err != nil; err = errors.Unwrap(err) {
		switch e := err.(type) { //nolint:errorlint // every one of the chain is looked at
		case noRetry:
			return "NoRetryError"
		case retryAfter:
			return "RetryAfterError"
		case *panicked:
			return "panic"
		default:
			t := reflect.TypeOf(e)
			if t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			if p := t.PkgPath(); t.Name() != "" && p != "errors" && p != "fmt" {
				return t.Name()
			}
		}
	}
	return "Error"
}

func cut(s string) string { return strings.ToValidUTF8(s[:min(len(s), 65536)], "") }

// ---- values ----

const most = 1<<53 - 1

func ms(d time.Duration) (int64, error) {
	if d < 0 {
		return 0, final("%s is no length of time to wait", d)
	}
	return int64((d + time.Millisecond/2) / time.Millisecond), nil
}

// limitMs is the time for a step or a wait. Kild takes 0 for "none was given".
func limitMs(d time.Duration) (int64, error) { n, err := ms(d); return max(1, n), err }

// text is what Kild compares as text. Empty would mean that there is none, and then a wait hears every event.
func text(v any, what string) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case fmt.Stringer: // a UUID
		if r := reflect.ValueOf(v); r.Kind() != reflect.Pointer || !r.IsNil() {
			s = x.String()
		}
	default:
		switch r := reflect.ValueOf(v); r.Kind() {
		case reflect.String:
			s = r.String()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			s = fmt.Sprint(v)
		default:
			return "", final("%s is a %T, and has to be text or a whole number", what, v)
		}
	}
	if s == "" {
		return "", final("%s is empty, and has to be text or a number", what)
	}
	return s, nil
}

var (
	longNumber = regexp.MustCompile(`\d{16}`)
	literal    = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|-?\d[\d.eE+-]*`)
)

// encode writes a value for Kild. What cannot be written fails for good: the code ran, and would only run again.
func encode(v any, what string, limit int) (out json.RawMessage, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = nil, final("%s cannot be stored as JSON: its own code for that panicked: %v", what, p)
		}
	}()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		var u *json.UnsupportedValueError
		if errors.As(err, &u) && (u.Value.Kind() == reflect.Float64 || u.Value.Kind() == reflect.Float32) {
			return nil, final("%s has a number that JSON does not know: NaN or Infinity. Give null or a text instead", what)
		}
		return nil, readable(final("%s cannot be stored as JSON: %w", what, err))
	}
	out = bytes.TrimSuffix(b.Bytes(), []byte("\n"))
	switch string(out) {
	case "null":
		return nil, nil
	case "{}":
		if t := hidden(v); t != nil {
			return nil, final("%s is a %s, and none of its fields would be stored: JSON has only those with a capital first letter. Rename them, or give back what you need of it", what, t)
		}
	}
	if longNumber.Match(out) {
		for _, n := range literal.FindAll(out, -1) {
			if n[0] == '"' || bytes.ContainsAny(n, ".eE") {
				continue
			}
			// It survives a reader that has only doubles, in full or in the short form that JavaScript writes.
			f, err := strconv.ParseFloat(string(n), 64)
			if err != nil || strconv.FormatFloat(f, 'f', 0, 64) != string(n) && strconv.FormatFloat(f, 'f', -1, 64) != string(n) {
				return nil, final("%s has the whole number %.40s, which readers of JSON round, because it is beyond 2^53. Write it as text", what, n)
			}
		}
	}
	if len(out) > limit {
		return nil, final("%s has %s, and %s is the most (workflows.step.max_result). Store the data in a bucket and use its name", what, size(len(out)), size(limit))
	}
	return out, nil
}

// hidden is the type of a struct that has fields, and none that JSON sees.
func hidden(v any) reflect.Type {
	if _, own := v.(json.Marshaler); own {
		return nil // it says itself what is stored
	}
	r := reflect.ValueOf(v)
	for r.Kind() == reflect.Pointer {
		r = r.Elem()
	}
	if r.Kind() != reflect.Struct || r.NumField() == 0 || slices.ContainsFunc(reflect.VisibleFields(r.Type()), reflect.StructField.IsExported) {
		return nil
	}
	return r.Type()
}

func size(n int) string {
	f, unit := float64(n), " bytes"
	switch {
	case n >= 1<<20:
		f, unit = f/(1<<20), " MiB"
	case n >= 1<<10:
		f, unit = f/(1<<10), " KiB"
	}
	return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0") + unit
}

func decode[T any](b json.RawMessage, what string) (v T, err error) {
	if len(b) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, final("%s does not fit into %s: %w. It was stored by an earlier step of this run: read it into a type that fits, or give the step another name", what, reflect.TypeFor[T](), err)
	}
	return v, nil
}

// ---- what a workflow gets ----

// Event is what started a run, or what a step waited for.
type Event struct {
	Name    string            `json:"name"` // start, schedule, queue, webhook, or the name the event was sent with
	Data    json.RawMessage   `json:"data,omitempty"`
	ID      string            `json:"id,omitempty"`
	Match   string            `json:"match,omitempty"`
	Queue   string            `json:"queue,omitempty"`   // where a message came from
	Headers map[string]string `json:"headers,omitempty"` // of a webhook's call, with lower-case names and without those that hold a password or the signature
	At      time.Time         `json:"at"`
}

// Decode reads the data into v. Data that does not fit fails the run for good: it will not fit the next time.
func (e Event) Decode(v any) error {
	if len(e.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(e.Data, v); err != nil {
		return final("the data of the event %q does not fit: %w", e.Name, err)
	}
	return nil
}

// RunInfo is about the run a ctx belongs to.
type RunInfo struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
	Parent    string    `json:"parent,omitempty"` // the run that started this one
}

// StepInfo is about the step a ctx belongs to.
type StepInfo struct {
	ID      string
	Key     string // the same on every try of this step, and no other step has it: an idempotency key for the services you call
	Attempt int    // 1 is the first try
	LastTry bool   // no try comes after this one
}

type scopeKey struct{}

type scope struct {
	run    RunInfo
	step   *StepInfo
	branch *branch
}

func scopeOf(ctx context.Context) scope { s, _ := ctx.Value(scopeKey{}).(scope); return s }

// RunOf gives the run of a ctx that came from a workflow or a step. Elsewhere its ID is empty.
func RunOf(ctx context.Context) RunInfo { return scopeOf(ctx).run }

// StepOf gives the step of the ctx that its function got. Elsewhere its Key is empty.
func StepOf(ctx context.Context) StepInfo {
	if s := scopeOf(ctx).step; s != nil {
		return *s
	}
	return StepInfo{}
}

// Undoing is what the function of [Undo] gets.
type Undoing[T any] struct {
	Result T // what the step gave. Empty when Uncertain
	// Uncertain: the step failed, or its answer got lost, so it may have done all, a part or nothing. Look before you take something back.
	Uncertain bool
	Cause     *Failure // why the run failed. nil: somebody cancelled it
}

// ---- options ----

// The options of a workflow and of each kind of step. An option that does not belong to a step does not compile there.
type (
	FlowOption  interface{ flow(*Workflow) }
	RunOption   interface{ run(*wanted) }
	WaitOption  interface{ wait(*wanted) }
	StartOption interface{ start(*wanted) }
	CallOption  interface{ call(*wanted) }
	SendOption  interface{ send(*wanted) }
)

// Retries is how often a step is tried after the first time, at most 100. For a workflow: the default of its steps,
// else the setting workflows.step.retries.
type Retries int

func (n Retries) flow(f *Workflow) { f.def.Retries = f.must(tries(n)) }
func (n Retries) run(w *wanted)    { w.wire.Retries = w.take(tries(n)) }

func tries(n Retries) (*int64, error) {
	if n < 0 {
		return nil, final("retries is %d, and has to be a whole number from 0 to 100", n)
	}
	v := int64(min(n, 100))
	return &v, nil
}

// Timeout is how long one try of a step may take, or how long to wait for an event. For a workflow: the default of
// its steps, else the setting workflows.step.timeout.
type Timeout time.Duration

func (t Timeout) flow(f *Workflow) {
	n, err := limitMs(time.Duration(t))
	f.def.TimeoutMs = *f.must(&n, err)
}
func (t Timeout) run(w *wanted) {
	n, err := limitMs(time.Duration(t))
	w.wire.TimeoutMs = n
	w.fail(err)
}
func (t Timeout) wait(w *wanted) { t.run(w) }

type undoOption func(ctx context.Context, u undoInfo) error

func (f undoOption) run(w *wanted) { w.undo, w.wire.Undo = f, true }

// Undo takes back what a step did. T is what the step gives. Kild calls it when the run has failed for good, or was
// cancelled with undo: for the last step first. It is tried again like a step (workflows.undo.retries), so it has to
// cope with being called twice.
func Undo[T any](fn func(ctx context.Context, u Undoing[T]) error) RunOption {
	return undoOption(func(ctx context.Context, i undoInfo) error {
		v, err := decode[T](i.Result, "the result of the step")
		if err != nil {
			return err
		}
		return fn(ctx, Undoing[T]{v, i.Uncertain, i.Error})
	})
}

type textOption struct {
	what  string
	value any
}

func (o textOption) wait(w *wanted)  { o.send(w) }
func (o textOption) start(w *wanted) { o.send(w) }
func (o textOption) send(w *wanted) {
	s, err := text(o.value, o.what)
	if o.what == "match" {
		w.wire.Match = s
	} else {
		w.wire.Key = s
	}
	w.fail(err)
}

// matchOption is for events.
type matchOption interface {
	WaitOption
	SendOption
}

// Match is what an event is about, text or a whole number: a wait hears only events that were sent with the same one.
func Match(v any) matchOption { return textOption{"match", v} }

// Key makes starting twice with the same key one run: text or a whole number.
func Key(v any) StartOption { return textOption{"key", v} }

// ID is that of an event, text or a whole number. The same event with the same id counts once (workflows.event.keep).
func ID(v any) SendOption { return textOption{"id", v} }

// Service is the name of the one that has the workflow. Default: this one, else the only one of the environment that has it.
type Service string

func (s Service) start(w *wanted) { s.call(w) }
func (s Service) call(w *wanted) {
	if w.wire.Service = string(s); s == "" {
		w.fail(final("service is empty, and has to be a text"))
	}
}

// ---- what a workflow is ----

type trigger struct {
	Event    string `json:"event,omitempty"`
	Cron     string `json:"cron,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	Queue    string `json:"queue,omitempty"`
	Webhook  string `json:"webhook,omitempty"`
}

func (t trigger) flow(f *Workflow) { f.def.On = append(f.def.On, t) }

// OnEvent starts a run with each event of this name.
func OnEvent(name string) FlowOption { return trigger{Event: name} }

// OnCron starts runs at the times of a cron line, in a time zone like "Europe/Berlin". An empty one is UTC.
func OnCron(line, timezone string) FlowOption { return trigger{Cron: line, Timezone: timezone} }

// OnQueue starts a run with each message of a queue.
func OnQueue(name string) FlowOption { return trigger{Queue: name} }

// OnWebhook starts a run with each call of the workflow's own address. check says how a call is checked: "github",
// "stripe" and "standard" (Standard Webhooks, Svix) by their signature, "secret" by a header, or "open": not at all, so
// anyone with the address can start the workflow.
func OnWebhook(check string) FlowOption { return trigger{Webhook: check} }

// Limit is how many runs of a workflow are worked on at once. A run that sleeps or waits for something else does not count.
type Limit struct {
	AtOnce int `json:"atOnce,omitempty"` // runs at once, for each value of Per
	Total  int `json:"total,omitempty"`  // runs at once over all values of Per, which take turns
	// Per counts for each value of something in the event, like "event.data.customer". Without it: all runs together.
	Per string `json:"per,omitempty"`
	// WhenFull is "wait" for its turn, "replace": the oldest run is cancelled for the new one, or "drop": the new one is
	// cancelled. The last two count a run until it is over.
	WhenFull string `json:"whenFull,omitempty"`
}

func (l Limit) flow(f *Workflow) {
	f.def.Limit = &l
	f.per(l.Per)
	switch n := 1_000_000; {
	case l.AtOnce == 0 && l.Total == 0 || l.AtOnce < 0 || l.Total < 0 || l.AtOnce > n || l.Total > n:
		f.no("has a limit without a number: Limit{AtOnce: 10} or Limit{Total: 50}, from 1 to 1000000")
	case !slices.Contains([]string{"", "wait", "replace", "drop"}, l.WhenFull):
		f.no(`has a limit with WhenFull %q, and it can be "wait", "replace" or "drop"`, l.WhenFull)
	case l.Total > 0 && l.WhenFull != "" && l.WhenFull != "wait":
		f.no(`has a limit with a Total, which only goes with WhenFull: "wait"`)
	}
}

// Rate is how many runs of a workflow begin in a time.
type Rate struct {
	Starts   int
	Every    time.Duration
	Per      string // see Limit
	WhenFull string // "wait" or "drop"
}

func (r Rate) flow(f *Workflow) {
	f.def.Rate = &rate{r.Starts, r.Every.Milliseconds(), r.Per, r.WhenFull}
	f.per(r.Per)
	switch {
	case r.Starts < 1 || r.Starts > 1_000_000:
		f.no("has a rate without a number: Rate{Starts: 100, Every: time.Hour}, from 1 to 1000000")
	case r.Every < time.Second || r.Every > 30*24*time.Hour:
		f.no("has a rate for %s, and it can be from 1s to 30 days", r.Every)
	case !slices.Contains([]string{"", "wait", "drop"}, r.WhenFull):
		f.no(`has a rate with WhenFull %q, and it can be "wait" or "drop"`, r.WhenFull)
	}
}

type rate struct {
	Starts   int    `json:"starts"`
	EveryMs  int64  `json:"everyMs"`
	Per      string `json:"per,omitempty"`
	WhenFull string `json:"whenFull,omitempty"`
}

type definition struct {
	Name      string    `json:"name"`
	On        []trigger `json:"on,omitempty"`
	Retries   *int64    `json:"retries,omitempty"`
	TimeoutMs int64     `json:"timeoutMs,omitempty"`
	Limit     *Limit    `json:"limit,omitempty"`
	Rate      *rate     `json:"rate,omitempty"`
}

// Workflow is made by [New].
type Workflow struct {
	def definition
	fn  func(ctx context.Context, e Event) (any, error)
}

// Name is for [Start], [Call] and [StartRun].
func (f *Workflow) Name() string { return f.def.Name }

func (f *Workflow) no(format string, args ...any) {
	panic(fmt.Sprintf("the workflow %q %s", f.def.Name, fmt.Sprintf(format, args...)))
}

func (f *Workflow) must(n *int64, err error) *int64 {
	if err != nil {
		f.no("has a wrong option: %s", err)
	}
	return n
}

var (
	goodName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	goodPer  = regexp.MustCompile(`^event\.(name|match|data(\.[\w$-]{1,100}){0,10})$`)
)

func (f *Workflow) per(path string) {
	if path != "" && !goodPer.MatchString(path) {
		f.no(`counts per %q. Write where the value is in the event, like "event.data.customer"`, path)
	}
}

// New makes a workflow: of its name, its function, and what starts it ([OnEvent], [OnCron], [OnQueue], [OnWebhook],
// besides [StartRun] and the Run button). [Retries] and [Timeout] are for its steps, unless they say their own. It
// panics when an option makes no sense, so that the mistake shows when the app starts.
func New[T any](name string, fn func(ctx context.Context, e Event) (T, error), opts ...FlowOption) *Workflow {
	f := &Workflow{definition{Name: name}, func(ctx context.Context, e Event) (any, error) { return fn(ctx, e) }}
	if !goodName.MatchString(name) {
		panic(fmt.Sprintf("%q is no usable name for a workflow: letters, digits, dots, dashes and underscores, at most 100", name))
	}
	if fn == nil {
		f.no("has no function")
	}
	for _, o := range opts {
		o.flow(f)
	}
	for _, t := range f.def.On {
		if t.Event+t.Cron+t.Queue+t.Webhook == "" {
			f.no("has a trigger that is empty")
		}
		if t.Webhook != "" && !slices.Contains([]string{"github", "stripe", "standard", "secret", "open"}, t.Webhook) {
			f.no(`has a webhook that is checked as %q, and it can be "github", "stripe", "standard", "secret" or "open"`, t.Webhook)
		}
	}
	return f
}

// ---- steps ----

// Run runs the function once and stores what it returns, as JSON. One that fails is tried again, and then Run gives a
// [*StepError]. Options: [Retries], [Timeout], [Undo].
func Run[T any](ctx context.Context, name string, fn func(ctx context.Context) (T, error), opts ...RunOption) (v T, err error) {
	w := &wanted{wire: asked{Kind: "run"}}
	if fn == nil {
		return v, final("the step %q has no function", name)
	}
	w.fn = func(ctx context.Context) (any, error) { return fn(ctx) }
	for _, o := range opts {
		o.run(w)
	}
	b, err := ask(ctx, name, w)
	if err != nil {
		return v, err
	}
	return decode[T](b, fmt.Sprintf("the result of step %q", name))
}

// Do is [Run] for a function that only gives an error.
func Do(ctx context.Context, name string, fn func(ctx context.Context) error, opts ...RunOption) error {
	_, err := Run(ctx, name, func(ctx context.Context) (any, error) { return nil, fn(ctx) }, opts...)
	return err
}

// Sleep waits without using anything: the service may sleep, restart or be deployed meanwhile.
func Sleep(ctx context.Context, name string, d time.Duration) error {
	n, err := ms(d)
	_, err = ask(ctx, name, &wanted{wire: asked{Kind: "sleep", Ms: &n}, err: err})
	return err
}

// SleepUntil is [Sleep] to a moment.
func SleepUntil(ctx context.Context, name string, t time.Time) error {
	w := &wanted{wire: asked{Kind: "sleep", Until: t.UTC().Format("2006-01-02T15:04:05.000Z07:00")}}
	if y := t.UTC().Year(); y < 1 || y > 9999 {
		w.err = final("the step %q waits until the year %d, and dates end with 9999", name, y)
	}
	_, err := ask(ctx, name, w)
	return err
}

// WaitForEvent waits for an event sent after this run began. One that came before this step counts too, once. It
// gives nil when none came in time. Options: [Match], [Timeout].
func WaitForEvent(ctx context.Context, name, event string, opts ...WaitOption) (*Event, error) {
	w := &wanted{wire: asked{Kind: "wait", Event: event}}
	w.word(event, "the event")
	for _, o := range opts {
		o.wait(w)
	}
	b, err := ask(ctx, name, w)
	if err != nil || len(b) == 0 {
		return nil, err
	}
	return decode[*Event](b, "the event")
}

// Start starts another workflow and goes on. It gives the id of its run. Options: [Key], [Service].
func Start(ctx context.Context, name, workflow string, data any, opts ...StartOption) (string, error) {
	w := &wanted{wire: asked{Kind: "start", Workflow: workflow}, data: data}
	w.word(workflow, "the workflow")
	for _, o := range opts {
		o.start(w)
	}
	return askID(ctx, name, w)
}

// Call starts another workflow, waits for it and gives its result, or a [*StepError] if it fails. Option: [Service].
func Call[T any](ctx context.Context, name, workflow string, data any, opts ...CallOption) (v T, err error) {
	w := &wanted{wire: asked{Kind: "call", Workflow: workflow}, data: data}
	w.word(workflow, "the workflow")
	for _, o := range opts {
		o.call(w)
	}
	b, err := ask(ctx, name, w)
	if err != nil {
		return v, err
	}
	return decode[T](b, fmt.Sprintf("the result of workflow %q", workflow))
}

// Send sends an event, exactly once. It gives its id. Options: [Match], [ID].
func Send(ctx context.Context, name, event string, data any, opts ...SendOption) (string, error) {
	w := &wanted{wire: asked{Kind: "send", Event: event}, data: data}
	w.word(event, "the event")
	for _, o := range opts {
		o.send(w)
	}
	return askID(ctx, name, w)
}

func askID(ctx context.Context, name string, w *wanted) (string, error) {
	b, err := ask(ctx, name, w)
	if err != nil {
		return "", err
	}
	v, err := decode[struct {
		ID string `json:"id"`
	}](b, "the id")
	return v.ID, err
}

// All runs branches of a workflow side by side, each with steps of its own, and waits for all of them. The first
// error ends the others where they wait, and All gives it. The steps they had asked for come to their end.
//
// Only one branch runs at a time, and they change places where a step waits, so they may share variables.
func All(ctx context.Context, branches ...func(ctx context.Context) error) error {
	_, err := fork(ctx, branches, func(done []*branch) bool { return len(done) == len(branches) || done[len(done)-1].err != nil })
	return err
}

// Race is [All] that only waits for the first branch to end. It gives its index and its error.
func Race(ctx context.Context, branches ...func(ctx context.Context) error) (int, error) {
	if len(branches) == 0 {
		return -1, final("a race without branches never ends")
	}
	return fork(ctx, branches, func([]*branch) bool { return true })
}

// ---- one pass through a workflow's function ----

type asked struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	State        string          `json:"state"`
	Seen         *int64          `json:"seen,omitempty"`
	Retries      *int64          `json:"retries,omitempty"`
	TimeoutMs    int64           `json:"timeoutMs,omitempty"`
	Undo         bool            `json:"undo,omitempty"`
	Ms           *int64          `json:"ms,omitempty"`
	Until        string          `json:"until,omitempty"`
	Event        string          `json:"event,omitempty"`
	Match        string          `json:"match,omitempty"`
	Workflow     string          `json:"workflow,omitempty"`
	Service      string          `json:"service,omitempty"`
	Key          string          `json:"key,omitempty"`
	Data         json.RawMessage `json:"data,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Error        *wireError      `json:"error,omitempty"`
	Final        bool            `json:"final,omitempty"`
	RetryAfterMs *int64          `json:"retryAfterMs,omitempty"`
}

type wanted struct {
	wire   asked
	data   any
	fn     func(ctx context.Context) (any, error)
	undo   undoOption
	err    error // the first thing that is wrong with its options
	branch *branch
}

func (w *wanted) fail(err error) { w.err = cmp.Or(w.err, err) }

func (w *wanted) take(n *int64, err error) *int64 { w.fail(err); return n }

func (w *wanted) word(s, what string) {
	if s == "" {
		w.fail(final("%s is empty, and has to be a text", what))
	}
}

type stored struct {
	Position int             `json:"position"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	State    string          `json:"state"`
	Seq      int64           `json:"seq"`
	Result   json.RawMessage `json:"result"`
	Error    *Failure        `json:"error"`
}

type undoInfo struct {
	Result    json.RawMessage `json:"result"`
	Uncertain bool            `json:"uncertain"`
	Error     *Failure        `json:"error"`
}

type runWire struct {
	RunInfo
	RetriedAt string `json:"retriedAt"`
}

type request struct {
	Protocol   int      `json:"protocol"`
	Type       string   `json:"type"`
	ValidMs    int64    `json:"validMs"`
	Workflow   string   `json:"workflow"`
	Run        runWire  `json:"run"`
	Event      Event    `json:"event"`
	Steps      []stored `json:"steps"`
	Step       string   `json:"step"`
	Undo       undoInfo `json:"undo"`
	Asked      *int64   `json:"asked"`
	Announce   bool     `json:"announce"`
	Attempt    int      `json:"attempt"`
	Retries    int      `json:"retries"`
	TimeoutMs  int64    `json:"timeoutMs"`
	BeatMs     int64    `json:"beatMs"`
	NameMs     int64    `json:"nameMs"`
	MaxBytes   int      `json:"maxBytes"`
	PatienceMs int64    `json:"patienceMs"` // of no use here: a branch that waits for nothing of Kild's is seen at once
}

type answer struct {
	Status       int             `json:"status"`
	SDK          string          `json:"sdk,omitempty"`
	Workflows    []definition    `json:"workflows,omitempty"`
	Steps        []*asked        `json:"steps,omitzero"` // none is a list too
	Result       json.RawMessage `json:"result,omitempty"`
	Mismatch     *mismatch       `json:"mismatch,omitempty"`
	Error        *wireError      `json:"error,omitempty"`
	RetryAfterMs *int64          `json:"retryAfterMs,omitempty"`
}

type mismatch struct {
	Position int    `json:"position"`
	Was      string `json:"was"`
	Is       string `json:"is,omitempty"`
}

// play goes once through the function. Its goroutine and those of the branches take turns: whoever runs owns all of
// its fields, and hands them over through parked and branch.resume. So there is no lock, and always the same order.
type play struct {
	flow   *Workflow
	req    *request
	ctx    context.Context
	parked chan *branch // who ran waits now, or has ended
	ready  []*branch    // who can run, in order
	live   []*branch    // who has not ended, the oldest first
	stored map[string]*stored
	asked  map[string]*wanted
	fresh  []*wanted
	counts map[string]int
	seen   int64 // seq of the last result that was handed out, and of the last one there is
	last   int64
	over   atomic.Bool // there is an answer, and who waits is to end
	fault  atomic.Pointer[error]
	doing  atomic.Pointer[asked] // the step that is done right away, so that Kild can show it while it runs
}

// branch is the function of the workflow, or one of an All or a Race.
type branch struct {
	play   *play
	fn     func(ctx context.Context) error
	resume chan turn
	id     string // of its goroutine
	began  bool
	ended  bool
	err    error
	value  any // what the function of the workflow returned
	parent *branch
	forks  *forks
	given  turn // what it goes on with
}

type turn struct {
	end    bool
	result json.RawMessage
	err    error
}

type forks struct {
	all    []*branch
	done   []*branch // in the order in which they ended
	enough func(done []*branch) bool
}

// goroutine is the number of the one that calls. Go has no better way to tell who asks, and a step that is asked for
// by another goroutine than that of its branch has to be refused: it would make the order a matter of luck.
func goroutine() string {
	var b [40]byte
	id, _, _ := strings.Cut(strings.TrimPrefix(string(b[:runtime.Stack(b[:], false)]), "goroutine "), " ")
	return id
}

// here gives the branch that ctx belongs to, if this is its turn.
func here(ctx context.Context, what string) (*branch, error) {
	s := scopeOf(ctx)
	b := s.branch
	switch {
	case s.step != nil:
		err := final("%s was asked for inside of step %q. Steps cannot be nested: call it in the workflow, before or after that step", what, s.step.ID)
		b.play.fault.CompareAndSwap(nil, &err)
		return nil, err
	case b == nil:
		return nil, final("%s was asked for outside of a workflow. Use the ctx that the function of the workflow got", what)
	case b.id != goroutine():
		err := final("%s was asked for by another goroutine than that of the workflow, or with the ctx of another function. Use the ctx that each function gets, and workflow.All for steps side by side. A step cannot ask for another step", what)
		b.play.fault.CompareAndSwap(nil, &err)
		return nil, err
	case b.play.over.Load() || b.ended:
		return nil, errEnded
	}
	return b, nil
}

// ask gives the result of a step. If there is none yet, the goroutine ends here, and the function runs again later.
func ask(ctx context.Context, name string, w *wanted) (json.RawMessage, error) {
	b, err := here(ctx, fmt.Sprintf("step %q", name))
	if err != nil {
		return nil, err
	}
	p := b.play
	if n := len([]rune(name)); n == 0 || n > 200 {
		return nil, final("a step needs a name of 1 to 200 characters")
	}
	if strings.Contains(name, "#") {
		return nil, final("the step name %q has a #, which Kild uses to count steps of the same name", name)
	}
	if w.err == nil && w.data != nil {
		w.wire.Data, w.err = encode(w.data, fmt.Sprintf("The data of step %q", name), p.req.MaxBytes)
	}
	if w.err != nil {
		return nil, w.err
	}
	p.counts[name]++
	if w.wire.ID = name; p.counts[name] > 1 {
		w.wire.ID = fmt.Sprintf("%s#%d", name, p.counts[name])
	}
	if p.seen < p.last {
		seen := p.seen
		w.wire.Seen = &seen
	}
	w.wire.State, w.branch = "new", b
	p.asked[w.wire.ID] = w
	if p.stored[w.wire.ID] == nil {
		p.fresh = append(p.fresh, w)
	}
	t := b.park()
	return t.result, t.err
}

// park gives the turn back, and comes back with what the branch goes on with, or not at all.
func (b *branch) park() turn {
	b.play.parked <- b
	t := <-b.resume
	if t.end {
		b.ended = true
		runtime.Goexit()
	}
	return t
}

func fork(ctx context.Context, fns []func(ctx context.Context) error, enough func(done []*branch) bool) (int, error) {
	b, err := here(ctx, "a branch")
	if err != nil || len(fns) == 0 {
		return -1, err
	}
	f := &forks{enough: enough}
	for _, fn := range fns {
		f.all = append(f.all, &branch{play: b.play, fn: fn, parent: b, resume: make(chan turn)})
	}
	b.forks = f
	b.play.ready = append(b.play.ready, f.all...)
	t := b.park()
	b.forks = nil
	return slices.Index(f.all, f.done[len(f.done)-1]), t.err
}

// start runs the function of the branch in a goroutine.
func (b *branch) start() {
	p := b.play
	b.began = true
	p.live = append(p.live, b)
	ctx := context.WithValue(p.ctx, scopeKey{}, scope{run: p.req.Run.RunInfo, branch: b})
	go func() {
		returned := false
		defer func() {
			if v := recover(); v != nil {
				b.err = &panicked{v, debug.Stack()}
			} else if !returned && !b.ended {
				b.err = final("the workflow ended its goroutine with runtime.Goexit, which tests do with FailNow. Return an error instead")
			}
			b.ended = true
			p.parked <- b
		}()
		b.id = goroutine()
		b.err = b.fn(ctx)
		returned = true
	}()
}

// settle lets everything run that can run now. It reports false when a branch is still busy when the time is over.
func (p *play) settle(timeout <-chan time.Time) bool {
	for len(p.ready) > 0 {
		b := p.ready[0]
		p.ready = p.ready[1:]
		if !b.began {
			b.start()
		} else {
			b.resume <- b.given
		}
		select {
		case <-p.parked:
		case <-timeout:
			return false
		}
		if !b.ended {
			continue
		}
		p.live = slices.DeleteFunc(p.live, func(x *branch) bool { return x == b })
		if up := b.parent; up != nil && up.forks != nil {
			if up.forks.done = append(up.forks.done, b); up.forks.enough(up.forks.done) {
				p.ready = slices.DeleteFunc(p.ready, func(x *branch) bool { return x.under(up) })
				p.end(func(x *branch) bool { return x.under(up) })
				up.given = turn{err: b.err}
				p.ready = append(p.ready, up)
			}
		}
	}
	return true
}

func (b *branch) under(up *branch) bool {
	for b = b.parent; b != nil; b = b.parent {
		if b == up {
			return true
		}
	}
	return false
}

// end ends branches where they wait, the youngest first and one after the other, since their defers may share variables.
func (p *play) end(which func(*branch) bool) {
	for i := len(p.live) - 1; i >= 0; i-- {
		if b := p.live[i]; which(b) {
			b.resume <- turn{end: true}
			<-p.parked
			p.live = slices.Delete(p.live, i, i+1)
		}
	}
}

func (p *play) run() *answer {
	timer := time.NewTimer(time.Duration(p.req.TimeoutMs) * time.Millisecond)
	until := time.Now().Add(time.Duration(p.req.TimeoutMs) * time.Millisecond)
	defer timer.Stop()
	root := &branch{play: p, resume: make(chan turn)}
	root.fn = func(ctx context.Context) (err error) { root.value, err = p.flow.fn(ctx, p.req.Event); return err }
	p.ready = []*branch{root}
	a, busy := p.replay(root, timer.C, until)
	p.over.Store(true)
	// Nobody has to wait for the defers of the function, which may take their time.
	go func() {
		if busy {
			if b := <-p.parked; b.ended {
				p.live = slices.DeleteFunc(p.live, func(x *branch) bool { return x == b })
			}
		}
		p.end(func(*branch) bool { return true })
	}()
	return a
}

// replay gives the answer. busy: a branch is still at work, and has not parked.
func (p *play) replay(root *branch, timeout <-chan time.Time, until time.Time) (a *answer, busy bool) {
	req := p.req
	var finished []*stored // in the order in which the steps finished
	for i := range req.Steps {
		s := &req.Steps[i]
		if p.stored[s.ID] = s; s.Seq > 0 {
			finished = append(finished, s)
			p.last = max(p.last, s.Seq)
		}
	}
	slices.SortFunc(finished, func(a, b *stored) int { return cmp.Compare(a.Seq, b.Seq) })
	aim := strings.TrimSuffix(req.Step, undoMark) // the step that this request is about: the function runs as far as there
	if req.Type != "undo" {
		aim = req.Step
	}
	for {
		if !p.settle(timeout) {
			return &answer{Status: 500, Error: &wireError{Failure: Failure{Name: "TimeoutError", Message: fmt.Sprintf(
				"The code between the steps took longer than %s, or waits for something that never comes. Put what takes time into a step", time.Duration(req.TimeoutMs)*time.Millisecond)}}}, true
		}
		if f := p.fault.Load(); f != nil {
			return failed(*f), false
		}
		if w := p.asked[aim]; aim != "" && w != nil {
			if w.wire.Kind != "run" {
				return p.mismatch(p.stored[aim], w), false
			}
			left := time.Until(until)
			if req.Type == "undo" {
				return &answer{Status: 206, Steps: []*asked{p.takeBack(w, left)}}, false
			}
			return &answer{Status: 206, Steps: []*asked{p.work(w, left)}}, false
		}
		if root.ended {
			break
		}
		// The results one after the other: so branches side by side meet their results, and name new steps, in the same
		// order every time.
		if len(finished) > 0 {
			if s := finished[0]; p.asked[s.ID] != nil {
				w := p.asked[s.ID]
				if w.wire.Kind != s.Kind {
					return p.mismatch(s, w), false
				}
				finished, p.seen = finished[1:], s.Seq
				if w.branch.ended {
					continue // it lost a race
				}
				w.branch.given = turn{result: s.Result}
				if s.State == "failed" {
					w.branch.given = turn{err: &StepError{Step: s.ID, Failure: Failure{Message: "the step failed"}}}
					if s.Error != nil {
						w.branch.given.err = &StepError{Step: s.ID, Failure: *s.Error}
					}
				}
				p.ready = append(p.ready, w.branch)
				continue
			}
		}
		// Everybody waits, and for nothing that is there.
		if s := p.missing(finished); s != nil {
			return p.mismatch(s, p.asked[s.ID]), false
		}
		if aim != "" {
			return p.mismatch(p.stored[aim], nil), false
		}
		return p.name(time.Until(until)), false
	}
	if root.err != nil {
		return failed(root.err), false
	}
	if s := p.missing(nil); s != nil {
		return p.mismatch(s, p.asked[s.ID]), false
	}
	if aim != "" {
		return p.mismatch(p.stored[aim], nil), false
	}
	b, err := encode(root.value, fmt.Sprintf("The result of the workflow %q", p.flow.def.Name), req.MaxBytes)
	if err != nil {
		return failed(err), false
	}
	return &answer{Status: 200, Result: b}, false
}

// missing is a step of the request that the code did not ask for. left: the results that were not handed out.
func (p *play) missing(left []*stored) *stored {
	if len(left) > 0 {
		return left[0]
	}
	for i := range p.req.Steps {
		if s := &p.req.Steps[i]; p.asked[s.ID] == nil || p.asked[s.ID].wire.Kind != s.Kind {
			return s
		}
	}
	return nil
}

func (p *play) mismatch(was *stored, is *wanted) *answer {
	if was == nil { // a request for a step that it does not carry
		was = &stored{Position: len(p.req.Steps), ID: p.req.Step}
	}
	m := &mismatch{Position: was.Position, Was: was.ID}
	if is == nil && len(p.fresh) > 0 {
		is = p.fresh[0]
	}
	if is != nil {
		if m.Is = is.wire.ID; m.Is == was.ID {
			m.Is, m.Was = m.Is+" ("+is.wire.Kind+")", m.Was+" ("+was.Kind+")"
		}
	}
	return &answer{Status: 409, Mismatch: m}
}

// name tells Kild the new steps. A single one that nothing runs beside is done right away.
func (p *play) name(left time.Duration) *answer {
	open := slices.ContainsFunc(p.req.Steps, func(s stored) bool { return s.State == "open" })
	if len(p.fresh) == 1 && p.fresh[0].wire.Kind == "run" && !open && !p.req.Announce {
		w := p.fresh[0]
		own := time.Duration(w.wire.TimeoutMs) * time.Millisecond
		if own <= left {
			p.doing.Store(&asked{ID: w.wire.ID, Undo: w.wire.Undo})
			d, s := *p.work(w, cmp.Or(own, left)), w.wire
			s.State, s.Result, s.Error, s.Final, s.RetryAfterMs = d.State, d.Result, d.Error, d.Final, d.RetryAfterMs
			return &answer{Status: 206, Steps: []*asked{&s}}
		}
	}
	// Kild reads a limited answer. What does not fit is named the next time.
	a, room := &answer{Status: 206, Steps: []*asked{}}, p.req.MaxBytes*2
	for _, w := range p.fresh {
		if len(a.Steps) > 0 && room <= 0 {
			break
		}
		a.Steps = append(a.Steps, &w.wire)
		room -= len(w.wire.Data)
	}
	return a
}

func failed(err error) *answer {
	err = readable(err)
	status := 500
	var s *StepError
	if isFinal(err) || errors.As(err, &s) {
		status = 422
	}
	return &answer{Status: status, Error: toWire(err), RetryAfterMs: afterMs(err)}
}

func afterMs(err error) *int64 {
	var r retryAfter
	if !errors.As(err, &r) {
		return nil
	}
	n := max(0, r.after.Milliseconds())
	return &n
}

// ---- doing a step ----

// memo is a step that runs, or whose result Kild may not have yet. If Kild restarts or an answer gets lost, it asks
// again and the step does not run twice.
type memo struct {
	done      chan struct{}
	out       *asked
	asked     *int64
	retriedAt string
	at        time.Time
}

const (
	keepTime  = 10 * time.Minute
	keepBytes = 16 << 20
	keepCount = 1000
)

var memory = struct {
	sync.Mutex
	steps map[string]*memo
}{steps: map[string]*memo{}}

// forget drops the results that Kild has, and what is old or too much.
func forget(req *request) {
	memory.Lock()
	defer memory.Unlock()
	for _, s := range req.Steps {
		if s.State != "open" {
			delete(memory.steps, req.Run.ID+"/"+s.ID)
		}
	}
	type kept struct {
		key string
		*memo
	}
	var done []kept
	bytes := 0
	for k, m := range memory.steps {
		if m.out != nil {
			done = append(done, kept{k, m})
			bytes += len(m.out.Result)
		}
	}
	slices.SortFunc(done, func(a, b kept) int { return a.at.Compare(b.at) })
	for i, m := range done {
		if len(done)-i <= keepCount && bytes <= keepBytes && time.Since(m.at) < keepTime {
			break
		}
		delete(memory.steps, m.key)
		bytes -= len(m.out.Result)
	}
}

func (p *play) work(w *wanted, limit time.Duration) *asked {
	key := p.req.Run.ID + "/" + w.wire.ID
	memory.Lock()
	// Retry takes steps back, and then what is known of one with this name is over. Kild says when it asked for the step,
	// unless that was done right away in a request of the function: then only the time of the last Retry tells.
	if m := memory.steps[key]; m != nil {
		same := m.retriedAt == p.req.Run.RetriedAt
		if m.asked != nil {
			same = p.req.Asked != nil && *m.asked == *p.req.Asked
		}
		if same {
			memory.Unlock()
			<-m.done
			return m.out
		}
	}
	m := &memo{done: make(chan struct{}), asked: p.req.Asked, retriedAt: p.req.Run.RetriedAt}
	memory.steps[key] = m
	memory.Unlock()
	out := p.do(w, key, max(limit, time.Millisecond))
	memory.Lock()
	m.out, m.at = out, time.Now()
	if out.State != "done" && memory.steps[key] == m {
		delete(memory.steps, key) // the next try runs it again
	}
	memory.Unlock()
	close(m.done)
	return out
}

// takeBack undoes a step. If it still runs in this process, it gets to its end first, and then it is known what it did.
func (p *play) takeBack(w *wanted, limit time.Duration) *asked {
	until := time.Now().Add(limit)
	back := &wanted{wire: asked{ID: w.wire.ID + undoMark, Kind: "undo"}}
	if w.undo == nil {
		back.wire.State, back.wire.Final = "failed", true
		back.wire.Error = &wireError{Failure: Failure{Name: "NoRetryError", Message: fmt.Sprintf("The code of this version has no undo for step %q", w.wire.ID)}}
		return &back.wire
	}
	info := p.req.Undo
	if info.Uncertain {
		memory.Lock()
		m := memory.steps[p.req.Run.ID+"/"+w.wire.ID]
		memory.Unlock()
		if m != nil {
			if <-m.done; m.out.State == "done" { // it ends by itself, at the latest after its time
				info.Result, info.Uncertain = m.out.Result, false
			}
		}
	}
	back.fn = func(ctx context.Context) (any, error) { return nil, w.undo(ctx, info) }
	return p.work(back, time.Until(until))
}

func (p *play) do(w *wanted, key string, limit time.Duration) *asked {
	out := &asked{ID: w.wire.ID, Kind: w.wire.Kind, State: "failed"}
	retries, attempt := p.req.Retries, 1
	if w.wire.Retries != nil {
		retries = int(*w.wire.Retries)
	}
	if p.req.Step != "" {
		attempt = p.req.Attempt
	}
	// The branch is in it for an error that helps, should the code ask for a step in here.
	s := scope{run: p.req.Run.RunInfo, step: &StepInfo{w.wire.ID, key, attempt, attempt > retries}, branch: w.branch}
	if s.branch == nil {
		s.branch = &branch{play: p}
	}
	ctx, cancel := context.WithTimeout(context.WithValue(p.ctx, scopeKey{}, s), limit)
	defer cancel()
	type result struct {
		value any
		err   error
	}
	done := make(chan result, 1)
	go func() {
		r := result{err: final("the step ended its goroutine with runtime.Goexit, which tests do with FailNow. Return an error instead")}
		defer func() {
			if v := recover(); v != nil {
				r = result{err: &panicked{v, debug.Stack()}}
			}
			done <- r
		}()
		v, err := w.fn(ctx)
		r = result{v, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done(): // one that does not look at its ctx goes on for nobody
		r.err = context.DeadlineExceeded
	}
	r.err = readable(r.err)
	if errors.Is(r.err, context.DeadlineExceeded) && ctx.Err() != nil {
		out.Error = &wireError{Failure: Failure{Name: "TimeoutError", Message: fmt.Sprintf("The step took longer than %s (workflows.step.timeout, or Timeout in the code)", limit.Round(100*time.Millisecond))}}
		return out
	}
	if r.err == nil && w.wire.Kind != "undo" {
		out.Result, r.err = encode(r.value, fmt.Sprintf("The result of step %q", w.wire.ID), p.req.MaxBytes)
	}
	if r.err != nil {
		out.Error, out.Final, out.RetryAfterMs = toWire(r.err), isFinal(r.err), afterMs(r.err)
		return out
	}
	out.State = "done"
	return out
}

// ---- the handler ----

// Handler answers Kild's requests for some workflows. It is made by [Serve].
type Handler struct {
	Secret string // default: the variable KILD_WORKFLOW_KEY, which Kild sets when Workflows is on for the service
	flows  []*Workflow
}

// Serve makes the handler for these workflows. Mount it at [Path]: http.Handle(workflow.Path, workflow.Serve(Signup)).
// It panics when two have the same name.
func Serve(flows ...*Workflow) *Handler {
	for i, f := range flows {
		if slices.ContainsFunc(flows[:i], func(x *Workflow) bool { return x.def.Name == f.def.Name }) {
			panic(fmt.Sprintf("two workflows are named %q. Give one of them another name", f.def.Name))
		}
	}
	return &Handler{flows: flows}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Kild asks for workflows with signed POST requests to "+Path+".", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set(mark, strconv.Itoa(protocol))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	body, err := io.ReadAll(r.Body)
	if err != nil { // who asked is gone, or something in the app limits what can be read
		reply(w, &answer{Status: 401, Error: &wireError{Failure: Failure{Code: "body", Message: fmt.Sprintf(
			"the body of the request cannot be read: %v. Put the handler before whatever limits or reads it", err)}}}, true)
		return
	}
	a, p := h.take(r, body)
	if p == nil {
		reply(w, a, true)
		return
	}
	done := make(chan *answer, 1)
	go func() { done <- p.run() }() // a connection that closes ends no step
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // the WriteTimeout of the server is not meant for an answer that takes its time
	beat := time.Duration(p.req.BeatMs) * time.Millisecond
	wait := beat
	if name := time.Duration(p.req.NameMs) * time.Millisecond; name > 0 && name < beat {
		wait = name
	}
	named := false
	for first := true; ; first = false {
		var late <-chan time.Time
		if beat > 0 {
			late = time.After(wait)
		}
		select {
		case a := <-done:
			reply(w, a, first)
			return
		case <-late:
		}
		// A space now and then keeps the connection: some servers and proxies close a silent one.
		if first {
			w.WriteHeader(http.StatusAccepted)
		}
		sign := []byte(" ")
		if s := p.doing.Load(); s != nil && !named {
			named = true
			sign, _ = json.Marshal(struct { //nolint:errchkjson // a text
				Doing string `json:"doing"`
				Undo  bool   `json:"undo,omitempty"`
			}{s.ID, s.Undo})
			sign = append(sign, '\n')
		}
		if _, err := w.Write(sign); err != nil {
			return
		}
		_ = rc.Flush()
		wait = beat
	}
}

func reply(w http.ResponseWriter, a *answer, whole bool) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(a) // texts, numbers and JSON that is checked
	if whole {
		w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
		w.WriteHeader(a.Status)
	}
	_, _ = w.Write(b.Bytes())
}

// take gives an answer, or the pass that will give one.
func (h *Handler) take(r *http.Request, body []byte) (*answer, *play) {
	no := func(status int, code, format string, args ...any) (*answer, *play) {
		return &answer{Status: status, Error: &wireError{Failure: Failure{Code: code, Message: fmt.Sprintf(format, args...)}}}, nil
	}
	key := cmp.Or(h.Secret, os.Getenv("KILD_WORKFLOW_KEY"))
	if key == "" {
		return no(401, "no_key", "KILD_WORKFLOW_KEY is not set")
	}
	id, at, signature := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"), r.Header.Get("webhook-signature")
	if id == "" || at == "" || signature == "" {
		return no(401, "signature", "the request is not signed")
	}
	if len(body) == 0 {
		return no(401, "body", "something in the app read the body before the workflow handler. Put the handler before it")
	}
	sec, err := strconv.ParseInt(at, 10, 64)
	if err != nil || !verify(key, id, at, body, signature) {
		return no(401, "signature", "the signature does not fit the request")
	}
	req := &request{}
	bad := json.Unmarshal(body, req)
	if signed, now := time.Unix(sec, 0), time.Now(); now.Sub(signed).Abs() > time.Duration(req.ValidMs)*time.Millisecond && (bad == nil || req.ValidMs > 0) {
		return no(401, "too_old", "it was signed at %s, and here it is %s", signed.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if req.Protocol != protocol {
		return no(400, "protocol", "Kild asked in version %d of the protocol, and the Go SDK %s speaks version %d.", req.Protocol, Version, protocol)
	}
	if bad != nil {
		return failed(fmt.Errorf("the request cannot be read: %w", bad)), nil
	}
	if req.Type == "describe" {
		a := &answer{Status: 200, SDK: "go/" + Version, Workflows: []definition{}}
		for _, f := range h.flows {
			a.Workflows = append(a.Workflows, f.def)
		}
		return a, nil
	}
	i := slices.IndexFunc(h.flows, func(f *Workflow) bool { return f.def.Name == req.Workflow })
	if i < 0 {
		a := &answer{Status: 404}
		for _, f := range h.flows {
			a.Workflows = append(a.Workflows, definition{Name: f.def.Name})
		}
		return a, nil
	}
	forget(req)
	return nil, &play{flow: h.flows[i], req: req, ctx: context.WithoutCancel(r.Context()), parked: make(chan *branch),
		stored: map[string]*stored{}, asked: map[string]*wanted{}, counts: map[string]int{}}
}

// verify is Standard Webhooks: HMAC-SHA256 over id, time and body.
func verify(secret, id, at string, body []byte, signatures string) bool {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || len(key) == 0 {
		return false
	}
	m := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(m, "%s.%s.", id, at)
	_, _ = m.Write(body)
	want := base64.StdEncoding.EncodeToString(m.Sum(nil))
	fits := false
	for s := range strings.SplitSeq(signatures, " ") {
		version, sig, _ := strings.Cut(s, ",")
		fits = hmac.Equal([]byte(sig), []byte(want)) && version == "v1" || fits
	}
	return fits
}

// ---- starting and sending from anywhere in the app ----

// Started is what became of [StartRun]. Created is false when the key was used before: ID is that run then.
type Started struct {
	ID      string `json:"id"`
	Created bool   `json:"created"`
}

// Sent is what became of [SendEvent].
type Sent struct {
	ID      string   `json:"id"`
	Started []string `json:"started"` // the runs it started
	Woken   int      `json:"woken"`   // steps that waited for it
	Again   bool     `json:"again"`   // it was sent before, and did nothing now
}

// StartRun starts a workflow from anywhere in the app. Inside of a workflow use [Start]. Options: [Key], [Service].
func StartRun(ctx context.Context, workflow string, data any, opts ...StartOption) (out Started, err error) {
	w := &wanted{}
	w.word(workflow, "the workflow")
	for _, o := range opts {
		o.start(w)
	}
	err = post(ctx, "runs", w, data, map[string]string{"workflow": workflow, "service": w.wire.Service, "key": cmp.Or(w.wire.Key, rand.Text())}, &out)
	return out, err
}

// SendEvent sends an event to all workflows of the environment. Inside of a workflow use [Send]. Options: [Match], [ID].
func SendEvent(ctx context.Context, name string, data any, opts ...SendOption) (out Sent, err error) {
	w := &wanted{}
	w.word(name, "the event")
	for _, o := range opts {
		o.send(w)
	}
	err = post(ctx, "events", w, data, map[string]string{"name": name, "match": w.wire.Match, "id": cmp.Or(w.wire.Key, rand.Text())}, &out)
	return out, err
}

func post(ctx context.Context, what string, w *wanted, data any, fields map[string]string, out any) error {
	url, token := os.Getenv("KILD_WORKFLOW_URL"), os.Getenv("KILD_WORKFLOW_TOKEN")
	switch {
	case url == "" || token == "":
		return &Error{Code: "no_env", Message: "KILD_WORKFLOW_URL and KILD_WORKFLOW_TOKEN are not set. Turn on Workflows for this service in Kild and deploy it"}
	case !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://"):
		return &Error{Code: "no_address", Message: fmt.Sprintf("KILD_WORKFLOW_URL is %q and names no server, because Kild does not know at which address its services reach it. Set dataapi.public_url in Kild's settings and deploy this service again", url)}
	case w.err != nil:
		return w.err
	}
	body := map[string]any{}
	for k, v := range fields {
		if v != "" {
			body[k] = v
		}
	}
	if id := RunOf(ctx).ID; id != "" {
		body["from"] = id
	}
	b, err := encode(data, "The data", math.MaxInt)
	if err != nil {
		return err
	}
	if b != nil {
		body["data"] = b
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for try := 0; ; try++ { // it carries a key or an id, so repeating it does nothing twice
		after, err := postOnce(ctx, url+"/"+what, token, raw, out)
		var e *Error
		if err == nil || try == 4 || ctx.Err() != nil || errors.As(err, &e) && e.Status != 0 && e.Status != 429 && e.Status < 500 {
			return err
		}
		if after == 0 {
			after = time.Duration(float64(250*time.Millisecond<<try) * (0.75 + mrand.Float64()/4))
		}
		select {
		case <-time.After(min(after, 30*time.Second)):
		case <-ctx.Done():
			return err
		}
	}
}

// The token and the data go to Kild and nowhere else, so a redirect is an answer and is not followed.
var kild = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func postOnce(ctx context.Context, url, token string, raw []byte, out any) (after time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, &Error{Code: "unreachable", Message: fmt.Sprintf("Kild could not be reached at %s: %s", url, err)}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kild-workflows-go/"+Version)
	res, err := kild.Do(req)
	if err != nil {
		return 0, &Error{Code: "unreachable", Message: fmt.Sprintf("Kild could not be reached: %s", err)}
	}
	defer res.Body.Close() //nolint:errcheck // it was only read
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if res.StatusCode < 300 && err == nil {
		if err = json.Unmarshal(b, out); err == nil {
			return 0, nil
		}
	}
	if res.StatusCode < 300 { // the answer broke off
		return 0, &Error{Code: "unreachable", Message: fmt.Sprintf("Kild's answer could not be read: %s", err)}
	}
	sec, _ := strconv.Atoi(res.Header.Get("Retry-After"))
	var p struct{ Code, Title, Detail string }
	_ = json.Unmarshal(b, &p) // a proxy answers with a page
	answer := fmt.Sprintf("Kild answered with status %d", res.StatusCode)
	if to := res.Header.Get("Location"); to != "" {
		answer += " and points to " + to + ". Set dataapi.public_url in Kild's settings to the address that answers by itself, and deploy this service again"
	}
	return time.Duration(max(0, sec)) * time.Second, &Error{res.StatusCode, p.Code, cmp.Or(p.Detail, p.Title, answer)}
}
