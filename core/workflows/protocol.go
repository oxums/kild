package workflows

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// The protocol between Kild and an app, version 1. sdk/workflows/PROTOCOL.md
// is its documentation, sdk/workflows/conversations its test for both ends.
const (
	Protocol = 1
	// Path is the only one: the signature covers the body, so what is asked for is in the body.
	Path = "/.kild/workflows"
	// Mark is on every answer of an SDK. Without it something else answered: a
	// framework without the route, a proxy, a page that answers everything.
	Mark = "Kild-Workflows"
)

// PathPattern is Path however somebody writes it: routers and frameworks
// differ in what they take for the same path. Nobody but Kild asks there, so
// routers close it. What still gets through (percent signs, a rule that
// rewrites) meets the signature, which is what protects it.
const PathPattern = `(?i)^/+\.kild/+workflows(/.*)?$`

var pathRE = regexp.MustCompile(PathPattern)

// IsPath reports whether p is where the SDK answers.
func IsPath(p string) bool { return pathRE.MatchString(p) }

// Kinds of steps.
const (
	KindRun   = "run"
	KindSleep = "sleep"
	KindWait  = "wait"
	KindStart = "start" // another workflow, and go on
	KindCall  = "call"  // another workflow, and wait for its result
	KindSend  = "send"  // an event
)

// States of a step.
const (
	StepOpen    = "open"
	StepDone    = "done"
	StepFailed  = "failed"
	StepSkipped = "skipped" // the run ended without it
)

// Request is what Kild asks an app. Kind of request: describe (which
// workflows do you have), run (run the function from its start), step (run
// it up to this step and do the step).
type Request struct {
	Protocol int    `json:"protocol"`
	Type     string `json:"type"`
	// ValidMs is how old this request may be when it arrives.
	ValidMs  int64    `json:"validMs"`
	Workflow string   `json:"workflow,omitempty"`
	Run      *RunInfo `json:"run,omitempty"`
	Event    *Event   `json:"event,omitempty"`
	Step     string   `json:"step,omitempty"`
	// Asked is when Kild learned of the step (ms). One that Retry took back is asked for again under
	// the same name: with this, and with RetriedAt, the app knows that a result it still has is not the one.
	Asked int64      `json:"asked,omitempty"`
	Steps []StepInfo `json:"steps,omitempty"`
	// Undo is what a request of the type undo is about. Step is then the step's id with #undo behind.
	Undo *UndoInfo `json:"undo,omitempty"`
	// Announce: name a new step before running it. Set after a try without an
	// answer, so that a crash belongs to a step and not to the whole run.
	Announce bool `json:"announce,omitempty"`
	Attempt  int  `json:"attempt,omitempty"` // 1 is the first
	// Retries is how many tries come after the first; the app knows with it which one is the last.
	Retries    int   `json:"retries,omitempty"`
	TimeoutMs  int64 `json:"timeoutMs,omitempty"`
	PatienceMs int64 `json:"patienceMs,omitempty"`
	BeatMs     int64 `json:"beatMs,omitempty"`
	NameMs     int64 `json:"nameMs,omitempty"`   // a run request that does a step for longer says which one
	MaxBytes   int   `json:"maxBytes,omitempty"` // of one result
}

// RunInfo names the run to the app.
type RunInfo struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
	Parent    string    `json:"parent,omitempty"`
	// RetriedAt is when somebody last tried the run again after it had failed.
	RetriedAt *time.Time `json:"retriedAt,omitempty"`
}

// Event is what starts a run or ends a wait.
type Event struct {
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name"`
	Data  json.RawMessage `json:"data"`
	Match string          `json:"match,omitempty"`
	At    time.Time       `json:"at"`
	// Queue is where a message came from, and Headers came with a call of the webhook, with lower-case names.
	Queue   string            `json:"queue,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// StepInfo is a step the run already has. Steps are sent in the order they were first asked for.
type StepInfo struct {
	Position int             `json:"position"` // 1 is the first the code asked for. A request for one step carries only some
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	State    string          `json:"state"`         // open, done, failed
	Seq      int             `json:"seq,omitempty"` // the how-manieth that finished: results are handed out in this order
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *Error          `json:"error,omitempty"`
}

// Error is what is kept of an error of the app: never its other fields, which may hold secrets.
type Error struct {
	Name    string `json:"name,omitempty"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Stack   string `json:"stack,omitempty"`
	Step    string `json:"step,omitempty"` // the step that failed, when the workflow failed because of it
}

func (e *Error) Error() string {
	if e.Name == "" || e.Name == "Error" {
		return e.Message
	}
	return e.Name + ": " + e.Message
}

// Answer is what an app says.
type Answer struct {
	Status int      `json:"status"`
	SDK    string   `json:"sdk,omitempty"`
	Steps  []Asked  `json:"steps,omitempty"`
	Result rawValue `json:"result,omitempty"`
	Error  *Error   `json:"error,omitempty"`
	// RetryAfterMs is how long to wait, when the code knows it.
	RetryAfterMs int64        `json:"retryAfterMs,omitempty"`
	Mismatch     *Mismatch    `json:"mismatch,omitempty"`
	Workflows    []Definition `json:"workflows,omitempty"` // describe, and the known ones with a 404

	lost bool // there was no answer, and this stands for it
}

// rawValue keeps the difference between null and nothing.
type rawValue = json.RawMessage

// Asked is a step of an answer: new, or done or failed when it ran right away.
type Asked struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	State string `json:"state"` // new, done, failed
	// Seen is the seq of the last result the code had when it asked for this step. nil: all that the request carried.
	Seen *int `json:"seen,omitempty"`

	Result       rawValue `json:"result,omitempty"`
	Error        *Error   `json:"error,omitempty"`
	Final        bool     `json:"final,omitempty"` // failed, and trying again does not help
	RetryAfterMs int64    `json:"retryAfterMs,omitempty"`

	Retries   *int       `json:"retries,omitempty"`   // run
	Undo      bool       `json:"undo,omitempty"`      // run: the code can take it back
	TimeoutMs int64      `json:"timeoutMs,omitempty"` // run, wait
	Ms        int64      `json:"ms,omitempty"`        // sleep
	Until     *time.Time `json:"until,omitempty"`     // sleep
	Event     string     `json:"event,omitempty"`     // wait, send
	Match     string     `json:"match,omitempty"`     // wait, send
	Workflow  string     `json:"workflow,omitempty"`  // start, call
	Service   string     `json:"service,omitempty"`   // start, call
	Key       string     `json:"key,omitempty"`       // start, call: starting twice is one run; send: the event's id
	Data      rawValue   `json:"data,omitempty"`      // start, call, send
}

// Mismatch is where the code and the stored steps part.
type Mismatch struct {
	Position int    `json:"position"` // 1 is the first step
	Was      string `json:"was"`
	Is       string `json:"is,omitempty"`
}

func (m *Mismatch) String() string {
	if m.Is == "" {
		return fmt.Sprintf("step %d was `%s`, and the code does not ask for it any more", m.Position, m.Was)
	}
	return fmt.Sprintf("step %d was `%s` and is now `%s`", m.Position, m.Was, m.Is)
}

// Definition is one workflow of an app.
type Definition struct {
	Name      string    `json:"name"`
	On        []Trigger `json:"on,omitempty"`
	Retries   *int      `json:"retries,omitempty"`
	TimeoutMs int64     `json:"timeoutMs,omitempty"`
	rules               // limit, rate
}

// Trigger starts a workflow: an event, a schedule, a queue or a webhook.
type Trigger struct {
	Event    string `json:"event,omitempty"`
	Cron     string `json:"cron,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	Queue    string `json:"queue,omitempty"`
	Webhook  string `json:"webhook,omitempty"` // how its calls are checked, one of HookKinds
}

// Raw is an answer as it came over HTTP.
type Raw struct {
	Status int
	Header http.Header
	Body   []byte
}

// Unreached means the app never got the request, or refused it without
// looking at it: nothing ran, so it uses up no try.
type Unreached struct {
	Reason string        // what is wrong and what to do, for the page
	Again  time.Duration // when it knows
	// Planned: it is meant to be so, as with an app that sleeps at night. Nobody has to be told, however long it takes.
	Planned bool
}

func (e *Unreached) Error() string { return e.Reason }

// errNotSDK: something that is not the SDK answered.
type errNotSDK struct{ msg string }

func (e errNotSDK) Error() string { return e.msg }

// read turns an answer into an Answer. It is an Unreached when no app code of
// the workflow can have run, else an error that uses up a try.
func (r *Raw) read() (*Answer, error) {
	if r.Header.Get(Mark) == "" {
		return nil, r.stranger()
	}
	body := r.Body
	if _, _, rest, ok := doingIn(body); ok {
		body = rest
	}
	var a Answer
	err := json.Unmarshal(bytes.TrimSpace(body), &a)
	if err == nil && a.Status == 0 {
		if a.Status = r.Status; r.Status == http.StatusAccepted { // sent in parts: only the last one knows the status
			err = errors.New("it names no status")
		}
	}
	if errors.As(err, new(*json.UnmarshalTypeError)) {
		return nil, fmt.Errorf("the app's answer has a value of the wrong type (%w). Update the Workflows SDK in the app", err)
	}
	if err != nil {
		return nil, fmt.Errorf("the app's answer is not complete (%w). It usually means that the process ended while the step ran: look at the service's logs", err)
	}
	if a.Status == http.StatusUnauthorized {
		return nil, &Unreached{Reason: a.refused()}
	}
	return &a, nil
}

func (a *Answer) refused() string {
	code, msg := "", "it gave no reason"
	if a.Error != nil {
		code, msg = a.Error.Code, a.Error.Message
	}
	switch code {
	case "no_key":
		return "The app has no KILD_WORKFLOW_KEY. It was started before Workflows was turned on: deploy the service again."
	case "body":
		return "The app could not read the request: " + msg + "."
	case "too_old":
		return "The app refused the request because it was signed too long ago: " + msg + ". The clocks of this server and of the app's machine differ: turn on time synchronisation (timedatectl set-ntp true), or raise workflows.signature.tolerance."
	}
	return "The app refused the signature of the request: " + msg + ". It uses another KILD_WORKFLOW_KEY than Kild gave it: remove that variable from the service, if you set it, and deploy again."
}

// stranger explains an answer without the mark.
func (r *Raw) stranger() error {
	what := fmt.Sprintf("status %d", r.Status)
	if t := Excerpt(r.Body, 200); t != "" {
		what += ": " + t
	}
	switch {
	case r.Status == http.StatusTooManyRequests || r.Status == http.StatusServiceUnavailable:
		e := &Unreached{Reason: "The app is busy and asked to come back later (" + what + ")."}
		if s := r.Header.Get("Retry-After"); s != "" {
			if d, err := time.ParseDuration(s + "s"); err == nil {
				e.Again = d
			}
		}
		return e
	case r.Status == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("the app takes no request of this size (%s). Raise the body limit of its framework: a request carries all results of the run so far", what)
	case r.Status >= 500:
		return errNotSDK{fmt.Sprintf("the app failed before the workflow began (%s). Look at the service's logs", what)}
	}
	return &Unreached{Reason: fmt.Sprintf("No workflow handler answers at %s (%s). Add the handler of the Workflows SDK to the app at this path, for every method and before any catch-all route, and deploy again.", Path, what)}
}

// Excerpt is the beginning of a text, on one line, without control characters.
func Excerpt(b []byte, n int) string {
	if len(b) > 4*n {
		b = b[:4*n]
	}
	s := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == utf8.RuneError {
			return ' '
		}
		return r
	}, string(b))), " ")
	if len(s) > n {
		s = strings.TrimSpace(s[:cut(s, n)]) + "…"
	}
	return s
}

// cut is the last place up to n where s can be cut without breaking a character.
func cut(s string, n int) int {
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return min(n, len(s))
}

// shorten cuts an error to what is kept.
func (e *Error) shorten(limit int) {
	for _, f := range []*string{&e.Name, &e.Code} {
		*f = (*f)[:cut(*f, min(limit, 200))]
	}
	if r := []rune(e.Step); len(r) > maxStep { // else it stays whole: Retry looks for the step with it
		e.Step = string(r[:maxStep])
	}
	if len(e.Message) > limit {
		e.Message = e.Message[:cut(e.Message, limit)] + "…"
	}
	if room := max(0, limit-len(e.Message)); len(e.Stack) > room {
		e.Stack = e.Stack[:cut(e.Stack, room)]
	}
}

// doingIn finds the line {"doing":"<step id>","undo":true}, with which an answer that takes long may begin.
func doingIn(b []byte) (step string, undo bool, rest []byte, ok bool) {
	b = bytes.TrimLeft(b, " \t\r\n")
	if !bytes.HasPrefix(b, []byte(`{"doing":`)) {
		return "", false, nil, false
	}
	line, rest, ok := bytes.Cut(b, []byte("\n"))
	var x struct {
		Doing string `json:"doing"`
		Undo  bool   `json:"undo"`
	}
	if !ok || json.Unmarshal(line, &x) != nil {
		return "", false, nil, false
	}
	return x.Doing, x.Undo, rest, true
}

// ReadBody reads an answer of at most limit bytes. doing, which may be nil, learns at once which step the app does, and whether its code can undo it.
func ReadBody(r io.Reader, limit int64, doing func(step string, undo bool)) ([]byte, error) {
	var b []byte
	var err error
	blank := 0 // signs of life at the beginning. They are looked at once, however many come
	for buf := make([]byte, 32<<10); err == nil && int64(len(b)) <= limit; {
		var n int
		n, err = r.Read(buf)
		b = append(b, buf[:n]...)
		for ; doing != nil && blank < len(b) && strings.IndexByte(" \t\r\n", b[blank]) >= 0; blank++ {
		}
		if doing == nil || blank == len(b) {
			continue
		}
		if step, undo, _, ok := doingIn(b[blank:]); ok {
			doing(step, undo)
			doing = nil
		} else if len(b)-blank > 4<<10 { // no name of a step is that long: it is the answer
			doing = nil
		}
	}
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("the app's answer broke off (%w). It usually means that the process ended while the step ran: look at the service's logs", err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("the app's answer is larger than %s. Return less from a step, start fewer workflows at once, or raise workflows.step.max_result", Bytes(limit))
	}
	return b, nil
}

// Bytes writes a size the way the settings page does.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return trimZero(float64(n)/(1<<30)) + " GiB"
	case n >= 1<<20:
		return trimZero(float64(n)/(1<<20)) + " MiB"
	case n >= 1<<10:
		return trimZero(float64(n)/(1<<10)) + " KiB"
	}
	return fmt.Sprintf("%d bytes", n)
}

func trimZero(f float64) string { return strings.TrimSuffix(fmt.Sprintf("%.1f", f), ".0") }

var (
	nameOK  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	eventOK = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)
)

const (
	maxID   = 200        // characters of a step, a key, an event's id and a match
	maxStep = maxID + 12 // a step that has the name of an earlier one gets "#" and a number
)

func tooLong(s string) bool { return utf8.RuneCountInString(s) > maxID }

// check looks at what an app says about its workflows.
func (d *Definition) check(maxTriggers int) error {
	if !nameOK.MatchString(d.Name) {
		return fmt.Errorf("the workflow name %q is not usable: letters, digits, dots, dashes and underscores, at most 100", Excerpt([]byte(d.Name), 100))
	}
	if len(d.On) > maxTriggers {
		return fmt.Errorf("workflow `%s` has %d triggers, and %d is the most (workflows.list.max_triggers)", d.Name, len(d.On), maxTriggers)
	}
	if err := d.rules.check(d.Name); err != nil {
		return err
	}
	hook := ""
	for _, t := range d.On {
		if err := t.check(d.Name); err != nil {
			return err
		}
		if t.Webhook != "" && hook != "" && t.Webhook != hook {
			return fmt.Errorf("workflow `%s` has two webhooks. It has one address, so its calls are checked in one way: keep one", d.Name)
		}
		hook = cmp.Or(t.Webhook, hook)
	}
	return nil
}

var errUnknownKind = errors.New("unknown kind")

// check looks at a step an app asks for. Its error ends the run: the code asks for something that cannot be.
func (a *Asked) check(maxResult int) error {
	name := Excerpt([]byte(a.ID), 60)
	if a.ID == "" || utf8.RuneCountInString(a.ID) > maxStep || !utf8.ValidString(a.ID) {
		return fmt.Errorf("a step needs a name of 1 to %d characters, and got %q", maxID, name)
	}
	if tooLong(a.Match) || tooLong(a.Key) {
		return fmt.Errorf("the match and the key of step `%s` have at most %d characters", name, maxID)
	}
	if len(a.Data) > maxResult {
		return fmt.Errorf("the data of step `%s` has %s, and %s is the most (workflows.step.max_result). Store it in a bucket and send its name", name, Bytes(int64(len(a.Data))), Bytes(int64(maxResult)))
	}
	switch a.Kind {
	case KindRun, KindSleep:
	case KindWait, KindSend:
		if !eventOK.MatchString(a.Event) {
			return fmt.Errorf("step `%s` names the event %q, which is no usable name: letters, digits and . _ : / -, at most 200", name, Excerpt([]byte(a.Event), 100))
		}
	case KindStart, KindCall:
		if !nameOK.MatchString(a.Workflow) {
			return fmt.Errorf("step `%s` starts the workflow %q, which is no usable name", name, Excerpt([]byte(a.Workflow), 100))
		}
	default:
		return fmt.Errorf("%w: step `%s` is of the kind %q. The app's SDK is newer than this Kild: update Kild, then continue the run", errUnknownKind, name, Excerpt([]byte(a.Kind), 40))
	}
	return nil
}
