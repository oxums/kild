package coding

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/ai/gateway"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// How Kild and fx speak: the Agent Client Protocol (agentclientprotocol.com),
// as editors do with it. JSON-RPC over fx's input and output, one object a
// line. Kild opens a session and gives it the prompt. What the user says while
// fx works is a prompt too, marked as steering: fx reads it after the tools
// that run now, or right after the answer when that ends first. Once all of
// them are answered Kild closes fx's input, and fx ends.
//
// fx says when a step takes a message (takes). Where it stands in the
// conversation shows in the request to the model behind that (asks).

// steer is a message that fx was given while it works.
type steer struct {
	QueuedMessage
	request int           // its number; 0: fx has no session yet
	taken   bool          // a step of fx has it, so fx does not give it back
	read    bool          // it is in the conversation
	gone    chan struct{} // closed once fx has read it, or never will
}

func (m *steer) goes() {
	select {
	case <-m.gone:
	default:
		close(m.gone)
	}
}

// acpAnswer is what fx says to a request of Kild.
type acpAnswer struct {
	Result struct {
		SessionID string `json:"sessionId"`
		Meta      struct {
			Fx struct {
				Steering string `json:"steering"` // absorbed: by the turn before; dropped; "": it had a turn of its own
			} `json:"fx"`
		} `json:"_meta"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (a acpAnswer) err() error {
	if a.Error == nil {
		return nil
	}
	return errors.New(cmp.Or(tail(gateway.Blot(a.Error.Message), 2000), "an error without a word"))
}

// ask sends fx a request; then hears the answer. The caller holds mu.
func (f *fxRun) ask(method string, params map[string]any, then func(acpAnswer)) (request int) {
	if !f.put(map[string]any{"jsonrpc": "2.0", "id": f.asked + 1, "method": method, "params": params}) {
		return 0
	}
	f.asked++
	f.open[f.asked] = then
	return f.asked
}

// put gives fx a line, unless its input is closed or full of what it does not
// read: a stranger can have Kild answer very much. The caller holds mu.
func (f *fxRun) put(v any) bool {
	if f.closed {
		return false
	}
	b, _ := json.Marshal(v)
	select {
	case f.in <- append(b, '\n'):
		return true
	default:
		return false
	}
}

func prompt(session, text string) map[string]any {
	return map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": text}}}
}

// begin opens the conversation. The caller holds mu.
func (f *fxRun) begin() {
	refused := func(a acpAnswer) bool { // nothing is open then, so fx ends
		f.failed = a.err()
		return f.failed != nil
	}
	f.ask("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}, "clientInfo": map[string]any{"name": "kild", "version": "1"}}, func(a acpAnswer) {
		if refused(a) {
			return
		}
		method, params := "session/new", map[string]any{"cwd": f.s.workdir(), "mcpServers": []any{}}
		if f.session != "" {
			method, params["sessionId"] = "session/resume", f.session
		}
		f.ask(method, params, func(a acpAnswer) {
			if refused(a) {
				return
			}
			if f.session == "" && fxSession.MatchString(a.Result.SessionID) {
				f.session = a.Result.SessionID
			}
			if f.session == "" {
				f.failed = errors.New("it did not say which session it works in")
				return
			}
			f.alarm.Stop()
			f.talks = true
			f.ask("session/prompt", prompt(f.session, f.prompt), f.turned)
			for _, m := range slices.Clone(f.steers) {
				f.sends(m)
			}
		})
	})
}

// turned hears how a turn of fx ended. The caller holds mu.
func (f *fxRun) turned(a acpAnswer) {
	f.answered, f.failed = true, nil
	if err := a.err(); err != nil {
		f.failed = errors.New("fx stopped with an error: " + err.Error())
	}
}

// steer gives fx a message while it works. The caller holds flip.
func (f *fxRun) steer(m QueuedMessage) {
	f.still(func() {
		given := &steer{QueuedMessage: m, gone: make(chan struct{})}
		f.steers = append(f.steers, given)
		if f.talks { // else begin does it, behind the prompt
			f.sends(given)
		}
	})
}

// sends is the way of a message to fx. What fx does not take (it is too long, or there are too many) stays in line for
// the next answer. The caller holds mu.
func (f *fxRun) sends(m *steer) {
	leaves := func() {
		f.steers = slices.DeleteFunc(f.steers, func(is *steer) bool { return is == m })
		m.goes()
	}
	ask := prompt(f.session, m.Text)
	ask["_meta"] = map[string]any{"fx": map[string]any{"steer": true}}
	if m.request = f.ask("session/prompt", ask, func(a acpAnswer) {
		how := a.Result.Meta.Fx.Steering
		switch {
		case m.read && how == "": // it came too late for the turn, and had one of its own
			f.turned(a)
		case m.read || m.taken:
		case a.Error != nil || how == "dropped":
			leaves()
		default: // fx has read it, and Kild did not see where
			f.late = append(f.late, m.ID)
		}
	}); m.request == 0 {
		leaves()
	}
}

// asks hears a request of fx to its model. A message that stands in it is read: from now on it is in the conversation.
func (f *fxRun) asks(said []string) (heard bool) {
	defer f.s.flip(f.r.ID)()
	f.still(func() {
		var ids []string
		for _, text := range said {
			for _, m := range f.steers {
				if !m.read && (text != f.prompt || f.heard > 0) && strings.Contains("\n"+text+"\n", "\n"+m.Text+"\n") { // fx puts words of its own around it
					m.read, ids = true, append(ids, m.ID)
					break
				}
			}
		}
		for _, m := range f.steers {
			if m.taken && !m.read { // fx summed up before it asked, and has these words in its summary
				m.read, ids = true, append(ids, m.ID)
			}
		}
		heard = f.reads(ids)
	})
	return heard
}

// reads takes what fx has read out of the line. The caller holds flip and mu.
func (f *fxRun) reads(ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	is := func(id string) bool { return slices.Contains(ids, id) }
	said := f.t.reads(func(m QueuedMessage) bool { return is(m.ID) })
	for _, text := range said {
		f.l.Messages = append(f.l.Messages, ai.UserText(text))
	}
	for _, m := range f.steers {
		if is(m.ID) {
			m.goes()
		}
	}
	return len(said) > 0
}

// spoke keeps what fx said in a turn that came to its end. Of its words between two messages of the user the last stay:
// its whole conversation is in the sandbox. The caller holds mu.
func (f *fxRun) spoke() {
	if text := f.g.Said(); text != "" {
		said := &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}}
		if n := len(f.l.Messages); f.l.Messages[n-1].Role == "assistant" {
			f.l.Messages[n-1] = said
		} else {
			f.l.Messages = append(f.l.Messages, said)
		}
	}
	f.heard = len(f.l.Messages)
}

// takes hears that a step of fx has a message. The caller holds mu.
func (f *fxRun) takes(request int) {
	for _, m := range f.steers {
		if request != 0 && m.request == request && !m.taken && !m.read {
			m.taken, f.late = true, append(f.late, m.ID)
			m.goes()
		}
	}
}

// takeBack returns when fx has given a message back or read it, or does not answer. has: a step has it, so it stays.
func (f *fxRun) takeBack(ctx context.Context, id string) (has bool) {
	var m *steer
	var gone chan struct{}
	f.still(func() {
		i := slices.IndexFunc(f.steers, func(m *steer) bool { return m.ID == id })
		if i < 0 {
			return
		}
		if m = f.steers[i]; m.request == 0 {
			f.steers = slices.Delete(f.steers, i, i+1)
		} else if !m.taken && f.put(map[string]any{"jsonrpc": "2.0", "method": "$/cancel_request", "params": map[string]any{"requestId": m.request}}) {
			gone = m.gone
		}
	})
	if gone != nil {
		select {
		case <-gone:
		case <-ctx.Done():
		case <-time.After(f.silence):
		}
	}
	f.still(func() { has = m != nil && m.taken })
	return has
}

// listen reads what fx says. The conversation itself comes through the gateway: this says when a tool is over, when a
// step takes a message and how a turn ended. Broken lines and what Kild does not know are skipped.
func (f *fxRun) listen(out io.Reader) {
	in := bufio.NewReaderSize(out, 64<<10)
	for {
		line, err := readLine(in, fxLine)
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Update struct {
					Kind   string `json:"sessionUpdate"`
					CallID string `json:"toolCallId"`
					Status string `json:"status"`
					Meta   struct {
						Fx struct {
							Steering struct {
								Request int `json:"requestId"`
							} `json:"steering"`
						} `json:"fx"`
					} `json:"_meta"`
				} `json:"update"`
			} `json:"params"`
			acpAnswer
		}
		if json.Unmarshal(line, &m) == nil {
			f.still(func() {
				switch u := m.Params.Update; {
				case m.Method == "session/update":
					if u.Kind == "user_message_chunk" {
						f.takes(u.Meta.Fx.Steering.Request)
					} else if u.Kind == "tool_call_update" && (u.Status == "completed" || u.Status == "failed") {
						f.t.ended(u.CallID, u.Status == "failed")
					}
				case m.Method != "":
					f.asksKild(m.ID, m.Method)
				default:
					var request int
					if json.Unmarshal(m.ID, &request) != nil || f.open[request] == nil {
						return
					}
					then := f.open[request]
					delete(f.open, request)
					if then(m.acpAnswer); len(f.open) == 0 && !f.closed {
						f.closed = true
						close(f.in)
						f.alarm.Reset(f.silence)
					}
				}
			})
		}
		if err != nil {
			return
		}
	}
}

// asksKild answers a request of fx, or it would wait for ever. fxUnread of these may wait in memory, so each is short.
// The caller holds mu.
func (f *fxRun) asksKild(id json.RawMessage, method string) {
	if len(id) == 0 || len(id) > 100 {
		return
	}
	answer := map[string]any{"jsonrpc": "2.0", "id": id}
	if method == "session/request_permission" { // fx may do all that it wants in its sandbox. So this is a hook of the repository, which wants a person to say yes
		answer["result"] = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	} else {
		answer["error"] = map[string]any{"code": -32601, "message": fmt.Sprintf("Kild has no %.100s", method)}
	}
	f.put(answer)
}

// readLine reads up to the next newline; of a line longer than limit nothing is left.
func readLine(in *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for long := false; ; {
		part, err := in.ReadSlice('\n')
		if long = long || len(line)+len(part) > limit; long {
			line = nil
		} else {
			line = append(line, part...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}
