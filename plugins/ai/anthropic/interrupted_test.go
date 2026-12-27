package anthropic

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
)

func rawBlockOf(kind aiv1.BlockType, raw string) *aiv1.Block {
	return &aiv1.Block{Type: kind, Raw: []byte(raw), Provider: provider}
}

// types lists the block types of each message sent, "role: a b c".
func types(t *testing.T, in []*aiv1.Message) []string {
	t.Helper()
	msgs, err := messages(in)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		raw, _ := json.Marshal(m)
		var v struct {
			Role    string     `json:"role"`
			Content []rawBlock `json:"content"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		s := v.Role + ":"
		for _, b := range v.Content {
			s += " " + b.Type
		}
		out = append(out, s)
	}
	return out
}

// Stopping an answer that asked for a web search next to one of Kild's tools
// left the search without a result, and the API then refused every message
// after it ("web_search tool use with id … was found without a corresponding
// web_search_tool_result block").
func TestStoppedServerToolIsAnswered(t *testing.T) {
	think := rawBlockOf(aiv1.BlockType_BLOCK_TYPE_OPAQUE, `{"type":"thinking","thinking":"","signature":"s"}`)
	search := rawBlockOf(aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE, `{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"go"}}`)
	found := rawBlockOf(aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}`)
	call := rawBlockOf(aiv1.BlockType_BLOCK_TYPE_TOOL_USE, `{"type":"tool_use","id":"toolu_1","name":"get-project","input":{}}`)
	result := &aiv1.Message{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: "toolu_1", Text: "Cancelled"}}}
	assistant := func(b ...*aiv1.Block) *aiv1.Message { return &aiv1.Message{Role: "assistant", Content: b} }
	said := func(text string) *aiv1.Block {
		q, _ := json.Marshal(text)
		b := rawBlockOf(aiv1.BlockType_BLOCK_TYPE_TEXT, `{"type":"text","text":`+string(q)+`}`)
		b.Text = text
		return b
	}
	for name, c := range map[string]struct {
		in   []*aiv1.Message
		want string
	}{
		"stopped in Kild's tool": {[]*aiv1.Message{aitest.User("q"), assistant(think, search, call), result, aitest.User("never mind")},
			"user: text|assistant: thinking server_tool_use web_search_tool_result tool_use|user: tool_result|user: text"},
		"stopped, results and text in one message": {[]*aiv1.Message{aitest.User("q"), assistant(search, call), {Role: "user", Content: append(result.Content[:1:1], aitest.User("no").Content...)}},
			"user: text|assistant: server_tool_use web_search_tool_result tool_use|user: tool_result text"},
		"nothing in front of a thinking block": {[]*aiv1.Message{aitest.User("q"), assistant(search, think, call), result, aitest.User("no")},
			"user: text|assistant: server_tool_use thinking web_search_tool_result tool_use|user: tool_result|user: text"},
		"stopped after a pause": {[]*aiv1.Message{aitest.User("q"), assistant(search), aitest.User("no")},
			"user: text|assistant: server_tool_use web_search_tool_result|user: text"},
		// The API runs the search now: an answer made up here would take its place.
		"still open: only results came back": {[]*aiv1.Message{aitest.User("q"), assistant(search, call), result},
			"user: text|assistant: server_tool_use tool_use|user: tool_result"},
		"still open: paused": {[]*aiv1.Message{aitest.User("q"), assistant(search)},
			"user: text|assistant: server_tool_use"},
		"answered in the next turn": {[]*aiv1.Message{aitest.User("q"), assistant(search, call), result, assistant(found), aitest.User("thanks")},
			"user: text|assistant: server_tool_use tool_use|user: tool_result|assistant: web_search_tool_result|user: text"},
		"a turn without a word is left out": {[]*aiv1.Message{aitest.User("q"), assistant(), aitest.User("again")},
			"user: text|user: text"},
		// Cut off at the length limit as its text began: the API sends an empty block, and refuses it back.
		"cut off before the first word": {[]*aiv1.Message{aitest.User("q"), assistant(think, said("")), aitest.User("again")},
			"user: text|assistant: thinking|user: text"},
		"nothing but a blank line": {[]*aiv1.Message{aitest.User("q"), assistant(said("\n")), aitest.User("again")},
			"user: text|user: text"},
	} {
		if got := strings.Join(types(t, c.in), "|"); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
	}
	msgs, err := messages([]*aiv1.Message{aitest.User("q"), assistant(search), aitest.User("no")})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(msgs[1])
	if want := `{"content":{"error_code":"unavailable","type":"web_search_tool_result_error"},"tool_use_id":"srvtoolu_1","type":"web_search_tool_result"}`; !strings.Contains(string(raw), want) {
		t.Errorf("sent %s\nwant %s in it", raw, want)
	}
}

// A note saved between two messages changes the instructions, and with them
// Claude refuses the thinking made before: the conversation goes on without
// it, asks no more than once in vain, and keeps the thinking made since.
func TestThinkingOfAChangedConversation(t *testing.T) {
	var asked []string // the thinking in each request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sigs := slices.DeleteFunc([]string{"old-1", "old-2", "new"}, func(s string) bool { return !strings.Contains(string(body), s) })
		asked = append(asked, strings.Join(sigs, " "))
		if strings.Contains(string(body), "old-") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set `thinking.block_binding.prefix_mismatch_behavior` to \\\"drop_block\\\".\"}}"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		aitest.SSE(w, "message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`)
		aitest.SSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Yes."}}`)
		aitest.SSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
		aitest.SSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
		aitest.SSE(w, "message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	c, _ := aitest.Start(t, New, map[string]any{"apiKey": "test-key", "baseUrl": srv.URL, "maxRetries": 0, "listModels": false})
	thought := func(sig string) *aiv1.Message {
		return &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{
			rawBlockOf(aiv1.BlockType_BLOCK_TYPE_OPAQUE, `{"type":"thinking","thinking":"","signature":"`+sig+`"}`),
			{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "Yes."}}}
	}
	history := []*aiv1.Message{aitest.User("one"), thought("old-1"), aitest.User("two"), thought("old-2"), aitest.User("three")}
	for range 2 {
		turn, err := aitest.Stream(c, &aiv1.StreamRequest{Model: "claude-opus-5-6", System: "changed", Messages: history})
		if err != nil {
			t.Fatal(err)
		}
		if turn.Done == nil || turn.Done.StopReason != "end_turn" {
			t.Fatalf("turn %+v", turn)
		}
		history = append(history, thought("new"), aitest.User("four"))
	}
	if got := strings.Join(asked, "|"); got != "old-1 old-2||new" {
		t.Errorf("thinking sent per request: %q, want the old once, none on the second try, then the new alone", got)
	}
}
