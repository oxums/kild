// Package gateway lets an agent that is not Kild's own ask a model through
// Kild: an endpoint in the shape of OpenAI's Chat Completions
// (POST /v1/chat/completions, streamed), for one agent and as long as it runs.
// What answers is what Kild's own agent would have asked (ai.Line): the same
// provider, model, effort, limits, cost counting and retries.
//
// The agent runs beside code that can read whatever it reads, so whoever has
// the token is a stranger. The token is worth turns of this one model while the
// agent runs, within Limits, and nothing else: no other path or model is
// served, and a request is taken apart and built anew, so no header and no
// field that Kild does not know reaches the provider. No provider key is ever
// here. The token ends with the context given to New, and it is blotted out of
// every request, so a model that is shown `env` never reads it.
//
// A model's answer has parts that only its provider can read, such as signed
// reasoning, and it wants them back unchanged. They stay on this side: an
// answer is kept as it was and put back when the agent sends it again, so
// nothing in the sandbox can make one up.
package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/ai"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// Path is the only one that is served.
const Path = "/v1/chat/completions"

// Limits bound what one token is worth. Tokens, CostMicros and Turns: 0 is no limit.
type Limits struct {
	AtOnce     int           // model turns at a time; more wait
	Body       int64         // bytes of one request
	Write      time.Duration // how long a piece of an answer may wait for its reader
	Tokens     uint64        // of all turns together
	CostMicros uint64
	Turns      int           // of the agent's own conversation (ai.loop.max_turns), from what the user said last
	Retry      time.Duration // how long a model that does not answer is asked again
}

// Options describe the agent.
type Options struct {
	Limits Limits
	// Rules end the system prompt of every request, also a helper's.
	Rules string
	// Helper reports a request that is not the agent's own conversation (a
	// subagent's, a summary): it is answered and counted, but Emit does not hear it.
	Helper func(system, lastUser string) bool
	// Notes says what is added to the results of tools before the model reads them, one
	// for each ("": nothing). later, when it is not nil, adds more that takes its time.
	// It hears the results of this run once. Those of a run before it come with every
	// request: about them it says the same every time, or prompt caches miss.
	Notes func(ctx context.Context, results []Result) (notes []string, later func() []string)
	// Own are tools beside the agent's. The agent does not know of them: Call answers
	// for them on this side, and what they said is put back into the conversation.
	Own  []*aiv1.Tool
	Call func(ctx context.Context, call *aiv1.Block) string
	// Asks hears each request of the agent's own conversation before the model does,
	// with what the user's side said since the last answer, a text each. It reports
	// whether the user said something new: the turns are counted from there. nil: never.
	Asks func(said []string) bool
	// Emit hears the agent's own conversation: its text, its tool calls, their
	// results, its turns, and a "note" when the model has to be asked again.
	// Used hears what a helper's turn took. Both may be called at the same time.
	Emit func(ai.LoopEvent)
	Used func(*ai.TokenUsage)
}

// Result is what a tool of the agent said.
type Result struct {
	ID, Tool string
	Input    []byte // as the model gave it; nil when it is not New
	Text     string
	New      bool // of a call in this run
}

// Asker is an *ai.Line.
type Asker interface {
	Turn(ctx context.Context, r ai.Request, emit func(ai.LoopEvent)) (*aiv1.Done, error)
	PromptTokens(u *aiv1.Usage) uint64
}

// Gateway serves one agent.
type Gateway struct {
	Token string
	Model string      // the only one that it takes
	Info  *aiv1.Model // what is known of it; nil: nothing

	ctx   context.Context //nolint:containedctx // the agent's life, longer than each request
	o     Options
	line  Asker
	slots chan struct{}
	run   string // begins the ids it makes up

	mu     sync.Mutex
	asked  bool
	used   ai.Amount
	turns  int
	made   int
	cause  error             // the limit that ended it
	failed error             // why the last turn of the agent's own conversation failed
	noted  bool              // a failure was told in a note since that conversation last had an answer
	down   time.Time         // since when the model does not answer; zero: it did
	last   string            // the last text in that conversation, until Said takes it
	ids    map[string]bool   // tool call ids handed out
	open   map[string]string // calls of the agent's own conversation without a result yet: id to tool

	answers map[string]*answer     // by the id of their first call
	texts   map[string]*answer     // those without a call, by their text
	given   map[string]*aiv1.Block // calls by the id that the agent knows
	notes   map[string]string      // what Notes said of their results
}

// answer is what the model said, and the ids that its calls got. The agent
// does not know of calls to Options.Own: before are whole turns with nothing
// else in them, own the results of those that stood beside its calls.
type answer struct {
	msg    *aiv1.Message
	ids    []string
	before []*aiv1.Message
	own    []*aiv1.Block
}

// Ask serves the model of l, with the limits of o in front of l's own Check.
func Ask(ctx context.Context, s *ai.Service, l *ai.Loop, o Options) (*Gateway, error) {
	g := New(ctx, nil, "", o)
	own := *l
	own.Check = func(ctx context.Context) error {
		if err := g.within(); err != nil || l.Check == nil {
			return err
		}
		if err := l.Check(ctx); err != nil {
			return limitError{err}
		}
		return nil
	}
	own.Spent = func(ctx context.Context, a ai.Amount) {
		g.mu.Lock()
		g.used.Tokens, g.used.CostMicros = g.used.Tokens+a.Tokens, g.used.CostMicros+a.CostMicros
		g.mu.Unlock()
		if l.Spent != nil {
			l.Spent(ctx, a)
		}
	}
	line, err := s.Open(ctx, &own)
	if err != nil {
		return nil, err
	}
	g.line, g.Model = line, line.Model
	if caps, err := s.ProviderCaps(ctx, line.Instance, false, ""); err == nil { // without it the agent works too: it learns the limits by hitting them
		g.Model = cmp.Or(g.Model, caps.GetDefaultModel())
		if i := slices.IndexFunc(caps.GetModels(), func(m *aiv1.Model) bool { return m.Id == g.Model }); i >= 0 {
			g.Info = caps.Models[i]
		}
	}
	g.Model = cmp.Or(g.Model, "default")
	return g, nil
}

// New serves line until ctx ends.
func New(ctx context.Context, line Asker, model string, o Options) *Gateway {
	return &Gateway{Token: prefix + rand.Text(), Model: model, ctx: ctx, o: o, line: line, slots: make(chan struct{}, max(o.Limits.AtOnce, 1)),
		run: strings.ToLower(rand.Text()[:8]), ids: map[string]bool{}, open: map[string]string{}, answers: map[string]*answer{}, texts: map[string]*answer{},
		given: map[string]*aiv1.Block{}, notes: map[string]string{}}
}

// limitError ends the agent: asking again does not help.
type limitError struct{ error }

func (e limitError) Unwrap() error { return e.error }

func (g *Gateway) within() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch l := g.o.Limits; {
	case l.Tokens > 0 && g.used.Tokens >= l.Tokens:
		return limitError{fmt.Errorf("stopped at %d tokens, the most one run may use (coding.fx.max_tokens): ask for a smaller step, or raise the limit in Settings → Coding", l.Tokens)}
	case l.CostMicros > 0 && g.used.CostMicros >= l.CostMicros:
		return limitError{fmt.Errorf("stopped at %s, the most one run may cost (coding.fx.max_usd): ask for a smaller step, or raise the limit in Settings → Coding", ai.Money(l.CostMicros))}
	}
	return nil
}

// State is what the gateway knows of the agent's own conversation.
type State struct {
	Asked  bool  // the model was asked at all
	Cause  error // the limit that ended it
	Failed error // why its last turn failed; nil after one that did not
}

func (g *Gateway) State() State {
	g.mu.Lock()
	defer g.mu.Unlock()
	return State{Asked: g.asked, Cause: g.cause, Failed: g.failed}
}

// Said takes the agent's last words: the text of an answer that nobody took yet.
func (g *Gateway) Said() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	last := g.last
	g.last = ""
	return last
}

// Unanswered takes the calls that got no result: id to tool.
func (g *Gateway) Unanswered() map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	open := g.open
	g.open = map[string]string{}
	return open
}

const prefix = "kfx_"

var tokens = regexp.MustCompile(prefix + `[A-Z2-7]{26}`)

// Blot takes every token out of what comes from a sandbox: this run's, and
// those of runs before it.
func Blot[T ~string | ~[]byte](s T) T {
	b := []byte(s)
	if !tokens.Match(b) { // almost always: no copy
		return s
	}
	return T(tokens.ReplaceAllLiteral(b, []byte("[token]")))
}

// Drain waits until the turns that still run are over, for at most d: cut
// short, they would be used and not counted. It is for when the agent has ended.
func (g *Gateway) Drain(d time.Duration) {
	late := time.After(d)
	for range cap(g.slots) { // who has a place works on a turn
		select {
		case g.slots <- struct{}{}:
		case <-late:
			return
		case <-g.ctx.Done():
			return
		}
	}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const ended = "This token has ended: it was for one run of a coding task."
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case subtle.ConstantTimeCompare([]byte(token), []byte(g.Token)) != 1:
		refuse(w, http.StatusUnauthorized, "invalid_api_key", "This is not the token of the coding task that runs here.")
		return
	case g.ctx.Err() != nil:
		refuse(w, http.StatusUnauthorized, "invalid_api_key", ended)
		return
	case r.URL.Path != Path || r.Method != http.MethodPost:
		refuse(w, http.StatusNotFound, "unknown_url", "Only POST "+Path+" is served here.")
		return
	}
	// A place first, then the body: what waits stays in the sandbox.
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	case <-r.Context().Done():
		return
	case <-g.ctx.Done():
		refuse(w, http.StatusUnauthorized, "invalid_api_key", ended)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.o.Limits.Body))
	if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
		refuse(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("A request may have %d bytes (coding.fx.max_body).", tooBig.Limit))
		return
	} else if err != nil {
		return
	}
	ctx, leaves := context.WithCancel(r.Context()) // the request, but not longer than the agent
	defer leaves()
	defer context.AfterFunc(g.ctx, leaves)()
	req, err := g.read(ctx, Blot(body))
	if errors.Is(err, errModel) {
		refuse(w, http.StatusNotFound, "model_not_found", err.Error())
	} else if err != nil {
		refuse(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("%.500s", err))
	} else {
		g.answer(ctx, w, req)
	}
}

// answer asks the model. The turn goes on to its end when the caller leaves or
// stops reading: cut short, it would be used and not counted.
func (g *Gateway) answer(ctx context.Context, w http.ResponseWriter, req *request) {
	heard := false
	if !req.helper {
		for _, r := range req.results {
			g.close(r, false)
		}
		for id, tool := range g.Unanswered() { // it goes on without them, so they never come
			g.o.Emit(ai.LoopEvent{Type: "tool_result", ToolID: id, Tool: tool, Result: "The agent put this result into a summary, so it is not here."})
		}
		heard = g.o.Asks != nil && g.o.Asks(req.said)
	}
	g.mu.Lock()
	g.asked = true
	if heard {
		g.turns = 0
	}
	g.mu.Unlock()
	if req.later != nil {
		if req.later(); ctx.Err() != nil { // nobody reads the answer any more
			return
		}
	}
	out := &stream{w: w, id: "chatcmpl-" + rand.Text(), model: g.Model, at: time.Now().Unix(), wait: g.o.Limits.Write}
	for all := (&answer{}); ; {
		done, more := g.turn(ctx, req, out, all)
		if done != nil {
			out.end(done, g.line.PromptTokens(done.Usage))
		}
		if !more {
			return
		}
	}
}

// turn asks the model once, for all. done is the end of the answer; more: the
// model has only called tools of Options.Own, and goes on with what they said.
func (g *Gateway) turn(ctx context.Context, req *request, out *stream, all *answer) (done *aiv1.Done, more bool) {
	g.mu.Lock()
	if !req.helper && g.cause == nil && g.o.Limits.Turns > 0 && g.turns >= g.o.Limits.Turns {
		g.cause = ai.ErrTurns(g.o.Limits.Turns)
	}
	cause := g.cause
	g.mu.Unlock()
	if cause != nil {
		out.fail(http.StatusTooManyRequests, "insufficient_quota", told["insufficient_quota"])
		return nil, false
	}
	first := true
	done, err := g.line.Turn(g.ctx, ai.Request{System: req.system, Messages: ai.Mend(req.messages), Tools: req.tools, MaxTokens: req.maxTokens}, func(e ai.LoopEvent) {
		if e.Type != "text" && e.Type != "tool_call" || g.isOwn(e.Tool) {
			return
		}
		if e.Type == "tool_call" {
			e.ToolID = g.handOut(e.ToolID, e.Tool, req.helper)
			all.ids = append(all.ids, e.ToolID)
		}
		if !req.helper {
			g.o.Emit(e)
		}
		if e.Type == "tool_call" {
			out.call(len(all.ids)-1, e.ToolID, e.Tool, string(e.Input))
			return
		}
		if first && out.text.Len() > 0 { // its words before a tool of ours, which the agent does not see
			out.say("\n\n")
		}
		first = false
		out.say(e.Text)
	})
	if err != nil {
		for _, id := range all.ids { // the agent throws a broken answer away
			g.close(result{id: id, text: "Not run: the answer broke off before its end."}, true)
		}
		g.fail(req, out, err)
		return nil, false
	}
	var own []*aiv1.Block
	for _, b := range done.Message.GetContent() {
		if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_USE && g.isOwn(b.Name) {
			own = append(own, b)
		}
	}
	more = len(own) > 0 && len(all.ids) == 0 && done.StopReason == "tool_use"
	g.keep(done, all, strings.TrimSpace(out.text.String()), req.helper, more)
	if req.helper {
		g.o.Used(ai.Tokens(done.Usage))
	} else {
		g.o.Emit(ai.TurnEvent(done))
	}
	if done.StopReason != "tool_use" { // cut off: what they ask for may be incomplete
		return done, false
	}
	results := make([]*aiv1.Block, len(own))
	for i, b := range own {
		results[i] = &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: b.Id, Text: g.o.Call(ctx, b)}
	}
	if ctx.Err() != nil && len(own) > 0 {
		return nil, false
	}
	if more {
		turns := []*aiv1.Message{done.Message, {Role: "user", Content: results}}
		all.before, req.messages = append(all.before, turns...), append(req.messages, turns...)
		return nil, true
	}
	g.mu.Lock()
	all.own = results
	g.mu.Unlock()
	return done, false
}

// calls are the tool calls of msg that the agent knows of.
func (g *Gateway) calls(msg *aiv1.Message) (out []*aiv1.Block) {
	for _, b := range msg.GetContent() {
		if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_USE && !g.isOwn(b.Name) {
			out = append(out, b)
		}
	}
	return out
}

// tooLong is how a provider says that a conversation does not fit; an agent shortens it then.
var tooLong = regexp.MustCompile(`(?i)longer than the model's context|context_length_exceeded|context window|maximum context|(prompt|input) is too long|too many input tokens`)

// told is what the agent hears about a failed turn. The words of the provider
// can hold its address or a part of the key, so they stay on this side: State
// and the notes have them, for the task's page.
var told = map[string]string{
	"server_error":            "The model did not answer. The task in Kild says why.",
	"rate_limit_exceeded":     "The model's provider asks to wait. The task in Kild says why.",
	"insufficient_quota":      "This task has reached a limit. The task in Kild says which.",
	"context_length_exceeded": "This conversation is longer than the model's context window.",
	"invalid_request_error":   "The model's provider refused this request. The task in Kild says why.",
	"permission_denied":       "The model's provider refused Kild. The task in Kild says why.",
}

// fail tells the agent what went wrong. It asks again after a 503, a 429 for
// speed and an answer that just breaks off, for as long as those last. So Kild
// ends that after Limits.Retry: after everything else the agent ends.
func (g *Gateway) fail(req *request, out *stream, err error) {
	status, code := http.StatusServiceUnavailable, "server_error"
	var limit limitError
	switch {
	case errors.As(err, &limit):
		status, code, err = http.StatusTooManyRequests, "insufficient_quota", limit.error
	case errors.Is(err, ai.ErrSpend):
		status, code = http.StatusTooManyRequests, "insufficient_quota"
	default:
		switch connect.CodeOf(err) {
		case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound:
			status, code = http.StatusBadRequest, "invalid_request_error"
			if tooLong.MatchString(err.Error()) {
				code = "context_length_exceeded"
			}
		case connect.CodePermissionDenied, connect.CodeUnauthenticated:
			status, code = http.StatusForbidden, "permission_denied"
		case connect.CodeResourceExhausted:
			status, code = http.StatusTooManyRequests, "rate_limit_exceeded"
		}
	}
	words, note, again := told[code], "", code == "server_error" || code == "rate_limit_exceeded"
	g.mu.Lock()
	switch {
	case again:
		if g.down.IsZero() {
			g.down = time.Now()
		}
		if again = time.Since(g.down) < g.o.Limits.Retry; !again {
			status, code = http.StatusBadRequest, "invalid_request_error"
			if g.o.Limits.Retry > 0 {
				err = fmt.Errorf("%w. It was asked again for %s (coding.fx.retry_for)", err, g.o.Limits.Retry)
			}
		} else if note = "The model did not answer, so it is asked again. "; out.begun {
			note = "The model broke off its answer, so it is asked again. "
		}
	case req.helper && (code == "invalid_request_error" || code == "permission_denied"): // the conversation's own failure is the task's
		note = "The model refused a request of a subagent, or for a summary. "
	}
	if code == "insufficient_quota" && g.cause == nil {
		g.cause = err
	}
	if !req.helper {
		g.failed = err
	}
	if g.noted || g.ctx.Err() != nil { // once until it answers again: an agent can ask very often
		note = ""
	}
	g.noted = g.noted || note != ""
	g.mu.Unlock()
	if note != "" {
		g.o.Emit(ai.LoopEvent{Type: "note", Text: note + err.Error()})
	}
	if again && out.begun { // an error in the middle of an answer would end the agent
		panic(http.ErrAbortHandler)
	}
	out.fail(status, code, words)
}

var portable = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// handOut gives a call the id that the agent knows it by: the provider's own,
// unless that is taken or has characters that agents replace.
func (g *Gateway) handOut(id, tool string, helper bool) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !portable.MatchString(id) || g.ids[id] {
		g.made++
		id = fmt.Sprintf("call_%s_%d", g.run, g.made)
	}
	g.ids[id] = true
	if !helper {
		g.open[id] = tool
	}
	return id
}

// keep remembers an answer as the provider gave it. said is all that the agent
// read of it; more: it is not over.
func (g *Gateway) keep(done *aiv1.Done, a *answer, said string, helper, more bool) {
	a.msg = done.Message
	text := strings.TrimSpace(ai.Text(done.Message))
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = time.Time{}
	for i, b := range g.calls(done.Message) {
		if i < len(a.ids) {
			g.given[a.ids[i]] = b
		}
	}
	if len(a.ids) > 0 {
		g.answers[a.ids[0]] = a
	} else if said != "" && !more {
		g.texts[said] = a
	}
	if helper {
		return
	}
	g.turns++
	g.failed, g.noted = nil, false
	if done.StopReason == "refusal" {
		g.failed = errors.New(done.Refusal)
	}
	if text != "" {
		g.last = text
	}
}

// close tells the result of a call of the agent's own conversation, once.
func (g *Gateway) close(r result, isError bool) {
	g.mu.Lock()
	tool, open := g.open[r.id]
	delete(g.open, r.id)
	g.mu.Unlock()
	if !open {
		return
	}
	g.o.Emit(ai.LoopEvent{Type: "tool_result", ToolID: r.id, Tool: tool, Result: r.text, IsError: isError})
}

// refuse answers in the shape of OpenAI's errors.
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem(status, code, message))
}

func problem(status int, code, message string) map[string]any {
	kind := "invalid_request_error"
	switch {
	case code == "insufficient_quota":
		kind = code
	case status == http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case status >= 500:
		kind = "server_error"
	}
	return map[string]any{"error": map[string]any{"message": message, "type": kind, "param": nil, "code": code}}
}
