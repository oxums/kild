package conformance

import (
	"encoding/json"
	"errors"
	"strings"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
)

// The ai suite (docs/10 "Model providers"): a provider streams one turn,
// reports its models and counts tokens. Scenarios that call the model skip
// when the provider is unavailable (no key); provider packages run the suite
// against a local emulator of their API, and ai/fake answers these prompts
// from its default script.

// AIToolPrompt is the prompt of the tool scenario; ai/fake's default script answers it.
const AIToolPrompt = "What time is it? Call the get_time tool, then tell me."

func aiClient(t *T) aiv1connect.AIServiceClient {
	c := t.Conn()
	return aiv1connect.NewAIServiceClient(c.HTTPClient, c.BaseURL)
}

func aiCaps(t *T) *aiv1.Capabilities {
	res, err := aiClient(t).GetCapabilities(t.Context(), connect.NewRequest(&aiv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

func aiAvailable(t *T) *aiv1.Capabilities {
	caps := aiCaps(t)
	if !caps.Available {
		t.Skipf("the provider is not available here: %s", caps.UnavailableReason)
	}
	return caps
}

type aiTurn struct {
	text  strings.Builder
	tools []*aiv1.Block
	done  *aiv1.Done
	dones int
}

// aiStream runs one turn and checks the stream's shape: deltas, complete
// tool calls, exactly one done last, whose message repeats both.
func aiStream(t *T, req *aiv1.StreamRequest) *aiTurn {
	st, err := aiClient(t).Stream(t.Context(), connect.NewRequest(req))
	t.Must(err, "Stream")
	defer func() { _ = st.Close() }()
	var out aiTurn
	for st.Receive() {
		if out.done != nil {
			t.Errorf("an event came after done: %v", st.Msg())
		}
		switch ev := st.Msg().Event.(type) {
		case *aiv1.StreamResponse_Text:
			out.text.WriteString(ev.Text.Text)
		case *aiv1.StreamResponse_ToolUse:
			out.tools = append(out.tools, ev.ToolUse)
		case *aiv1.StreamResponse_Done:
			out.done, out.dones = ev.Done, out.dones+1
		}
	}
	t.Must(st.Err(), "Stream")
	if out.dones != 1 {
		t.Fatalf("%d done events, want exactly 1", out.dones)
	}
	m := out.done.Message
	if m == nil || m.Role != "assistant" {
		t.Fatalf("done carries no assistant message: %v", out.done)
	}
	var text strings.Builder
	var uses []*aiv1.Block
	for _, b := range m.Content {
		switch b.Type {
		case aiv1.BlockType_BLOCK_TYPE_TEXT:
			text.WriteString(b.Text)
		case aiv1.BlockType_BLOCK_TYPE_TOOL_USE:
			uses = append(uses, b)
		}
	}
	if text.String() != out.text.String() {
		t.Errorf("streamed text %q, but the message says %q", out.text.String(), text.String())
	}
	if len(uses) != len(out.tools) {
		t.Errorf("%d tool calls streamed, %d in the message", len(out.tools), len(uses))
	}
	return &out
}

var getTimeTool = &aiv1.Tool{Name: "get_time", Description: "The current time of day.",
	InputSchema: []byte(`{"type":"object","properties":{"zone":{"type":"string","description":"IANA time zone"}},"additionalProperties":false}`)}

func user(text string) *aiv1.Message {
	return &aiv1.Message{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}}
}

func init() {
	Register("ai",
		Scenario{Name: "capabilities", Description: "capabilities name the provider and its models, the default among them, and why when unavailable", Run: func(t *T) {
			caps := aiCaps(t)
			if caps.Provider == "" {
				t.Errorf("no provider name")
			}
			if !caps.Available {
				if caps.UnavailableReason == "" {
					t.Errorf("unavailable without a reason: it must say how to fix it (which key, which setting)")
				}
				return
			}
			if len(caps.Models) == 0 {
				t.Fatalf("no models")
			}
			found := false
			for _, m := range caps.Models {
				found = found || m.Id == caps.DefaultModel
				if m.ContextTokens == 0 {
					t.Errorf("model %s has no context size", m.Id)
				}
				if m.Id == caps.DefaultModel && strings.Join(m.EffortLevels, ",") != strings.Join(caps.EffortLevels, ",") {
					t.Errorf("effort_levels %v differ from the default model %s's %v: they must be the default model's", caps.EffortLevels, m.Id, m.EffortLevels)
				}
			}
			if !found {
				t.Errorf("default model %q is not among %v", caps.DefaultModel, caps.Models)
			}
		}},
		Scenario{Name: "stream-text", Description: "a plain prompt streams text deltas and ends with one done whose message is that text", Run: func(t *T) {
			aiAvailable(t)
			out := aiStream(t, &aiv1.StreamRequest{Messages: []*aiv1.Message{user("Say hello in five words or fewer.")}, MaxTokens: 256})
			if strings.TrimSpace(out.text.String()) == "" {
				t.Errorf("no text")
			}
			if out.done.StopReason != "end_turn" && out.done.StopReason != "max_tokens" {
				t.Errorf("stop reason %q, want end_turn", out.done.StopReason)
			}
			if out.done.Usage == nil || out.done.Usage.OutputTokens == 0 {
				t.Errorf("no usage: %v", out.done.Usage)
			}
		}},
		Scenario{Name: "tool-roundtrip", Description: "a tool call arrives complete with JSON input and stop reason tool_use; its result continues the turn", Run: func(t *T) {
			aiAvailable(t)
			msgs := []*aiv1.Message{user(AIToolPrompt)}
			req := &aiv1.StreamRequest{Messages: msgs, Tools: []*aiv1.Tool{getTimeTool}, MaxTokens: 1024}
			out := aiStream(t, req)
			if out.done.StopReason != "tool_use" || len(out.tools) == 0 {
				t.Fatalf("stop reason %q with %d tool calls, want tool_use with get_time", out.done.StopReason, len(out.tools))
			}
			call := out.tools[0]
			var in map[string]any
			if call.Name != "get_time" || call.Id == "" || json.Unmarshal(call.Input, &in) != nil {
				t.Fatalf("tool call %v: want get_time with an id and a JSON object input", call)
			}
			res := &aiv1.Message{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: call.Id, Text: "12:00"}}}
			req.Messages = append(msgs, out.done.Message, res) // the assistant message replayed unchanged
			out = aiStream(t, req)
			if out.done.StopReason != "end_turn" || strings.TrimSpace(out.text.String()) == "" {
				t.Errorf("after the result: stop %q, text %q; want an answer", out.done.StopReason, out.text.String())
			}
		}},
		Scenario{Name: "count-tokens", Description: "CountTokens counts a prompt with tools (exactly or as a stated estimate)", Run: func(t *T) {
			aiAvailable(t)
			res, err := aiClient(t).CountTokens(t.Context(), connect.NewRequest(&aiv1.CountTokensRequest{
				System: "You are terse.", Messages: []*aiv1.Message{user("Count me.")}, Tools: []*aiv1.Tool{getTimeTool}}))
			t.Must(err, "CountTokens")
			if res.Msg.InputTokens == 0 {
				t.Errorf("0 tokens")
			}
		}},
		Scenario{Name: "bad-model", Description: "an unknown model fails the stream with an error that names it", Run: func(t *T) {
			aiAvailable(t)
			st, err := aiClient(t).Stream(t.Context(), connect.NewRequest(&aiv1.StreamRequest{Model: "no-such-model-kild", Messages: []*aiv1.Message{user("hi")}}))
			if err == nil {
				for st.Receive() { //nolint:revive // drain
				}
				err = st.Err()
				_ = st.Close()
			}
			var ce *connect.Error
			if err == nil || !errors.As(err, &ce) || !strings.Contains(err.Error(), "no-such-model-kild") {
				t.Errorf("error %v: want a connect error naming the model", err)
			}
		}},
	)
}
