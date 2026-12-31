package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/ai"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// The wire format: a Chat Completions request read into Kild's own messages,
// and a turn written as chat.completion.chunk events. It is the other way round
// of plugins/ai/internal/chat, which asks a server that speaks it.

// request is a model turn that the agent asks for.
type request struct {
	system    string
	messages  []*aiv1.Message
	tools     []*aiv1.Tool
	maxTokens int
	helper    bool
	results   []result // its tool messages, in order
	said      []string // by the user's side since the last answer
	later     func()   // adds what Notes had to wait for
}

type result struct {
	id, text string
	tool     string
	block    *aiv1.Block // as the model reads it, notes included
}

var errModel = errors.New("only this task's model is served here")

// maxItems bounds the messages, parts, calls and tools of a request together:
// a body of small ones would take many times its size in memory.
const maxItems = 50_000

// maxNoted bounds how much of a request's results from before this run Options.Notes looks at: all of them come again with
// each request. Those of this run it hears once.
// shortcut: in a longer conversation what comes after that gets no note, keep these notes too if one is ever missed.
const maxNoted = 1 << 20

// piece is JSON inside a request's body, and not a copy of it: json.RawMessage
// would be one more for each level that a text is down.
type piece []byte

func (p *piece) UnmarshalJSON(b []byte) error { *p = b; return nil }

// count is a number of tokens. encoding/json copies one that is too long for an int into its error, six times over.
type count int

func (n *count) UnmarshalJSON(b []byte) error {
	if len(b) > 20 {
		return errors.New("max_tokens: a whole number was expected")
	}
	return json.Unmarshal(b, (*int)(n))
}

// items reads JSON lists, each item by itself.
type items struct{ left int }

func (l *items) each(list piece, fn func(piece) error) error {
	if len(list) == 0 || string(list) == "null" {
		return nil
	}
	if list[0] != '[' {
		return errors.New("a list was expected")
	}
	for rest := bytes.TrimSpace(list[1 : len(list)-1]); len(rest) > 0; {
		if l.left--; l.left < 0 {
			return fmt.Errorf("a request may have %d messages, parts, calls and tools", maxItems)
		}
		var one piece
		one, rest = first(rest)
		if err := fn(one); err != nil {
			return err
		}
	}
	return nil
}

// first cuts the first value off what a JSON list has inside. That it is JSON was checked with the whole body.
func first(list piece) (one, rest piece) {
	depth, quoted := 0, false
	for i := 0; i < len(list); i++ {
		switch c := list[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			return list[:i], list[i+1:]
		}
	}
	return list, nil
}

func (g *Gateway) read(ctx context.Context, body []byte) (*request, error) {
	if !utf8.Valid(body) { // a command printed them. encoding/json makes three bytes of each
		body = bytes.ToValidUTF8(body, []byte("?"))
	}
	var in struct {
		Model         string `json:"model"`
		Stream        bool   `json:"stream"`
		Messages      piece  `json:"messages"`
		Tools         piece  `json:"tools"`
		MaxTokens     count  `json:"max_tokens"`
		MaxCompletion count  `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("the request is not a chat completion: %w", err)
	}
	if in.Model != g.Model {
		return nil, fmt.Errorf("%w: %s", errModel, g.Model)
	}
	if !in.Stream {
		return nil, errors.New(`only streamed answers are served here: send "stream": true`)
	}
	req := &request{maxTokens: int(max(in.MaxTokens, in.MaxCompletion))}
	l := &items{left: maxItems}
	c := &conversation{g: g, l: l, req: req, ids: map[string]string{}, tools: map[string]string{}, back: map[*answer]bool{}}
	if err := l.each(in.Messages, c.add); err != nil {
		return nil, fmt.Errorf("messages: %w", err)
	}
	if len(req.messages) == 0 {
		return nil, errors.New("messages: there is none to answer")
	}
	if err := l.each(in.Tools, func(raw piece) error {
		var t struct {
			Function struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Parameters  piece  `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		if !portable.MatchString(t.Function.Name) {
			return fmt.Errorf("%.100q is not the name of a function", t.Function.Name)
		}
		req.tools = append(req.tools, &aiv1.Tool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: object(t.Function.Parameters, `{"type":"object"}`)})
		return nil
	}); err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	if len(req.tools) > 0 && len(g.o.Own) > 0 {
		req.tools = append(slices.DeleteFunc(req.tools, func(t *aiv1.Tool) bool { return g.isOwn(t.Name) }), g.o.Own...)
	}
	system := strings.Join(c.system, "\n\n")
	req.helper = g.o.Helper != nil && g.o.Helper(system, c.lastUser)
	req.system = strings.TrimSpace(system + "\n\n" + g.o.Rules)
	g.note(ctx, req)
	return req, nil
}

// note adds the notes to the results of a request: those that are known, and with req.later those that take their time.
func (g *Gateway) note(ctx context.Context, req *request) {
	if g.o.Notes == nil {
		return
	}
	var ask []Result
	var at []int
	old := 0
	g.mu.Lock()
	for i, r := range req.results {
		note, known := g.notes[r.id]
		if known {
			req.results[i].add(note)
			continue
		}
		call := g.given[r.id]
		if call == nil {
			if old += len(r.text); old > maxNoted {
				continue
			}
		}
		ask, at = append(ask, Result{ID: r.id, Tool: r.tool, Input: call.GetInput(), Text: r.text, New: call != nil}), append(at, i)
	}
	g.mu.Unlock()
	if len(ask) == 0 {
		return
	}
	notes, later := g.o.Notes(ctx, ask)
	for i, note := range notes {
		req.results[at[i]].add(note)
	}
	keep := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		for i, a := range ask {
			if a.New {
				g.notes[a.ID] = notes[i]
			}
		}
	}
	if later == nil {
		keep()
		return
	}
	req.later = func() {
		for i, more := range later() {
			req.results[at[i]].add(more)
			notes[i] = strings.TrimSpace(notes[i] + "\n" + more)
		}
		if ctx.Err() == nil { // else it gave up waiting: the agent asks again, and may hear more then
			keep()
		}
	}
}

func (r *result) add(note string) {
	if note != "" {
		r.text += "\n" + note
		r.block.Text = r.text
	}
}

func (g *Gateway) isOwn(tool string) bool {
	return slices.ContainsFunc(g.o.Own, func(t *aiv1.Tool) bool { return t.Name == tool })
}

// object is a copy of raw when it is a JSON object, else other.
func object(raw []byte, other string) []byte {
	if b := bytes.TrimSpace(raw); len(b) > 0 && b[0] == '{' && json.Valid(b) {
		return bytes.Clone(b) // the body does not stay for it
	}
	return []byte(other)
}

// conversation puts Kild's messages together.
type conversation struct {
	g        *Gateway
	l        *items
	req      *request
	system   []string
	lastUser string
	ids      map[string]string // a call's id as handed out to the provider's own, in answers that were put back
	tools    map[string]string // a call's id to its tool
	back     map[*answer]bool  // put back already: an answer stands once in a conversation
}

func (c *conversation) add(raw piece) error {
	var m struct {
		Role       string `json:"role"`
		Content    piece  `json:"content"`
		ToolCalls  piece  `json:"tool_calls"`
		ToolCallID string `json:"tool_call_id"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	blocks, err := c.content(m.Content)
	if err != nil {
		return err
	}
	if m.Role != "user" && len(blocks) > 0 && (len(blocks) > 1 || blocks[0].Type != aiv1.BlockType_BLOCK_TYPE_TEXT) {
		return fmt.Errorf("only a user's message takes images, not one of %.100q", m.Role)
	}
	texts := make([]string, len(blocks))
	for i, b := range blocks {
		texts[i] = b.Text
	}
	text := strings.Join(texts, "") // once: there may be many, and each may be long
	switch m.Role {
	case "system", "developer":
		c.system = append(c.system, text)
	case "user":
		c.lastUser, c.req.said = text, append(c.req.said, text)
		if len(blocks) > 0 {
			c.user(true, blocks...)
		}
	case "tool":
		id := m.ToolCallID
		if own, ok := c.ids[id]; ok {
			id = own
		}
		b := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: id, Text: text}
		c.req.results = append(c.req.results, result{m.ToolCallID, text, c.tools[m.ToolCallID], b})
		c.user(false, b)
	case "assistant":
		c.req.said = nil
		return c.assistant(blocks, text, m.ToolCalls)
	default:
		return fmt.Errorf("%.100q is not a role", m.Role)
	}
	return nil
}

// user adds to what the user's side says: the results of one answer's calls
// belong into one message, and the words that follow them too.
func (c *conversation) user(words bool, blocks ...*aiv1.Block) {
	if n := len(c.req.messages); n > 0 && c.req.messages[n-1].Role == "user" {
		last := c.req.messages[n-1]
		if last.Content[len(last.Content)-1].Type == aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT {
			last.Content = append(last.Content, blocks...)
			return
		}
	}
	c.req.messages = append(c.req.messages, &aiv1.Message{Role: "user", Content: blocks})
}

func (c *conversation) assistant(blocks []*aiv1.Block, text string, calls piece) error {
	var ids []string
	if err := c.l.each(calls, func(raw piece) error {
		var t struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		ids, c.tools[t.ID] = append(ids, t.ID), t.Function.Name
		blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: t.ID, Name: t.Function.Name, Input: object([]byte(t.Function.Arguments), `{}`)})
		return nil
	}); err != nil {
		return err
	}
	if a := c.g.recall(text, ids); a != nil && !c.back[a] {
		c.back[a] = true
		for i, b := range c.g.calls(a.msg) {
			c.ids[a.ids[i]] = b.Id
		}
		c.req.messages = append(append(c.req.messages, a.before...), a.msg)
		if len(a.own) > 0 {
			c.user(false, slices.Clone(a.own)...)
		}
	} else if len(blocks) > 0 {
		c.req.messages = append(c.req.messages, &aiv1.Message{Role: "assistant", Content: blocks})
	}
	return nil
}

// recall finds the answer that the agent sends back: by its calls, or by its
// text when it has none. One that the agent changed (a call left out) is not it.
func (g *Gateway) recall(text string, ids []string) *answer {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(ids) == 0 {
		return g.texts[strings.TrimSpace(text)]
	}
	a := g.answers[ids[0]]
	if a == nil || len(a.ids) != len(ids) {
		return nil
	}
	for i := range ids {
		if a.ids[i] != ids[i] {
			return nil
		}
	}
	return a
}

// content reads a text, or a list of texts and images; texts in a row become one.
func (c *conversation) content(raw piece) ([]*aiv1.Block, error) {
	var out []*aiv1.Block
	var row []string
	text := func(s string) {
		if len(row) > 0 || s != "" {
			row = append(row, s)
		}
	}
	end := func() {
		if len(row) > 0 {
			out = append(out, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: strings.Join(row, "\n")})
		}
		row = nil
	}
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		text(s)
		end()
		return out, nil
	}
	err := c.l.each(raw, func(raw piece) error {
		var p struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		switch p.Type {
		case "text":
			text(p.Text)
			return nil
		case "image_url": // never one to fetch: Kild would ask an address for the sandbox
			media, data, ok := strings.Cut(strings.TrimPrefix(p.ImageURL.URL, "data:"), ";base64,")
			b, err := base64.StdEncoding.DecodeString(data)
			if !ok || err != nil || !strings.HasPrefix(p.ImageURL.URL, "data:image/") {
				return errors.New("an image comes as a data: URL with base64")
			}
			end()
			out = append(out, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_IMAGE, MediaType: strings.Clone(media), Data: b})
			return nil
		}
		return fmt.Errorf("%.100q is not a part that is taken here: text and image_url are", p.Type)
	})
	end()
	return out, err
}

// stream writes an answer. Nothing is sent before there is something to say, so
// what fails at once still has its HTTP status.
type stream struct {
	w     http.ResponseWriter
	id    string
	model string
	at    int64
	wait  time.Duration
	begun bool
	text  strings.Builder // all that it said
}

func (s *stream) say(text string) {
	s.text.WriteString(text)
	s.delta(map[string]any{"content": text})
}

func (s *stream) event(data []byte) {
	rc := http.NewResponseController(s.w)
	if s.wait > 0 { // a reader that stops must not hold up the turn
		_ = rc.SetWriteDeadline(time.Now().Add(s.wait))
	}
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = rc.Flush()
}

func (s *stream) chunk(choices []any, usage any) {
	b, _ := json.Marshal(map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.at, "model": s.model, "choices": choices, "usage": usage})
	s.event(b)
}

func (s *stream) begin() {
	if s.begun {
		return
	}
	s.begun = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-store")
	s.w.WriteHeader(http.StatusOK)
	s.delta(map[string]any{"role": "assistant", "content": ""})
}

func (s *stream) delta(d map[string]any) {
	s.begin()
	s.chunk([]any{map[string]any{"index": 0, "delta": d, "finish_reason": nil}}, nil)
}

// maxPiece keeps an event well below what a reader takes (fx: 1 MiB).
const maxPiece = 128 << 10

func (s *stream) call(i int, id, name, args string) {
	s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": ""}}}})
	for len(args) > 0 {
		n := min(len(args), maxPiece)
		for n < len(args) && !utf8.RuneStart(args[n]) {
			n--
		}
		s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": args[:n]}}}})
		args = args[n:]
	}
}

func (s *stream) end(done *aiv1.Done, prompt uint64) {
	s.begin()
	finish := map[string]string{"tool_use": "tool_calls", "max_tokens": "length", "refusal": "content_filter"}[done.StopReason]
	if finish == "" {
		finish = "stop"
	}
	s.chunk([]any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}, nil)
	if u := ai.Tokens(done.Usage); u != nil {
		s.chunk([]any{}, map[string]any{"prompt_tokens": prompt, "completion_tokens": u.Output, "total_tokens": prompt + u.Output,
			"prompt_tokens_details": map[string]any{"cached_tokens": u.CacheRead}})
	}
	s.event([]byte("[DONE]"))
}

func (s *stream) fail(status int, code, message string) {
	if !s.begun {
		refuse(s.w, status, code, message)
		return
	}
	b, _ := json.Marshal(problem(status, code, message))
	s.event(b)
}
