package anthropic

import (
	"encoding/json"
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
