package anthropic

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
)

func searchParams(t *testing.T, c Config, model string, ws *aiv1.WebSearch, text string) map[string]json.RawMessage {
	t.Helper()
	off := false
	c.ListModels = &off
	req := &aiv1.StreamRequest{Model: model, System: "be brief", WebSearch: ws, Tools: []*aiv1.Tool{
		{Name: "a", InputSchema: []byte(`{"type":"object"}`)},
		{Name: "b", InputSchema: []byte(`{"type":"object"}`)},
	}, Messages: []*aiv1.Message{{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}}}}
	p, err := (&adapter{}).params(fill(c), req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestWebSearchTool(t *testing.T) {
	ws := &aiv1.WebSearch{Enabled: true, MaxUses: 3, AllowedDomains: []string{"go.dev"}, BlockedDomains: []string{"spam.example"}}
	m := searchParams(t, Config{}, "", ws, "hi")
	var tl []map[string]json.RawMessage
	_ = json.Unmarshal(m["tools"], &tl)
	if len(tl) != 3 {
		t.Fatalf("tools = %s", m["tools"])
	}
	// Last, after the client tools; the breakpoint stays on the last client tool.
	if got := string(tl[2]["type"]); got != `"web_search_20250305"` || string(tl[2]["name"]) != `"web_search"` || string(tl[2]["max_uses"]) != "3" {
		t.Errorf("web search tool = %v", tl[2])
	}
	if string(tl[2]["allowed_domains"]) != `["go.dev"]` || tl[2]["blocked_domains"] != nil {
		t.Errorf("domains: allowed %s blocked %s (the API refuses both)", tl[2]["allowed_domains"], tl[2]["blocked_domains"])
	}
	if _, ok := tl[2]["cache_control"]; ok {
		t.Error("cache_control on the web search tool")
	}
	if got := string(tl[1]["cache_control"]); got != `{"ttl":"1h","type":"ephemeral"}` {
		t.Errorf("last client tool cache_control = %s", got)
	}
	// Byte-stable across turns.
	m2 := searchParams(t, Config{}, "", ws, "something else")
	if !bytes.Equal(m["tools"], m2["tools"]) || !bytes.Equal(m["system"], m2["system"]) {
		t.Errorf("prefix not stable:\n%s\n%s", m["tools"], m2["tools"])
	}

	// Blocked domains alone; max uses 0 leaves the provider's default; another version.
	m = searchParams(t, Config{WebSearchTool: "web_search_20260209"}, "", &aiv1.WebSearch{Enabled: true, BlockedDomains: []string{"spam.example"}}, "hi")
	tl = nil
	_ = json.Unmarshal(m["tools"], &tl)
	if string(tl[2]["blocked_domains"]) != `["spam.example"]` || tl[2]["max_uses"] != nil || string(tl[2]["type"]) != `"web_search_20260209"` {
		t.Errorf("web search tool = %v", tl[2])
	}

	// Off or unset: exactly the request without it (unsupported models: TestWebSearchUnsupportedModel).
	plain, _ := json.Marshal(searchParams(t, Config{}, "", nil, "hi"))
	off, _ := json.Marshal(searchParams(t, Config{}, "", &aiv1.WebSearch{MaxUses: 3}, "hi"))
	if !bytes.Equal(plain, off) {
		t.Errorf("disabled: request differs:\n%s\n%s", plain, off)
	}
}

// A model the live list says has no web search never gets the tool.
func TestWebSearchUnsupportedModel(t *testing.T) {
	a := &adapter{}
	c := fill(Config{Models: []ModelConf{{ID: "claude-x"}}})
	s := a.source(c)
	s.Static[0].NoWebSearch = true
	if a.cat.CanSearch(s, "claude-x") {
		t.Error("CanSearch true for a model without web search")
	}
	if !a.cat.CanSearch(a.source(fill(Config{})), "claude-opus-5-5") {
		t.Error("CanSearch false for claude-opus-5-5")
	}
}

func TestWebSearchStream(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := new(bytes.Buffer)
		_, _ = raw.ReadFrom(r.Body)
		bodies = append(bodies, raw.String())
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(event, data string) { aitest.SSE(w, event, data) }
		send("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}`)
		send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\": \"go 1.26 release\"}"}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
		send("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://go.dev/doc/go1.26","title":"Go 1.26 Release Notes","encrypted_content":"enc-1","page_age":"February 2026"},{"type":"web_search_result","url":"https://go.dev/blog/go1.26","title":"Go 1.26 is released","encrypted_content":"enc-2"}]}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":1}`)
		send("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"server_tool_use","id":"srvtoolu_2","name":"web_search","input":{}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"query\": \"more\"}"}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":2}`)
		send("content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_2","content":{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":3}`)
		send("content_block_start", `{"type":"content_block_start","index":4,"content_block":{"type":"text","text":"","citations":null}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":4,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://go.dev/doc/go1.26","title":"Go 1.26 Release Notes","encrypted_index":"ei-1","cited_text":"Go 1.26"}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":4,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://go.dev/doc/go1.26","title":"Go 1.26 Release Notes","encrypted_index":"ei-2","cited_text":"Go 1.26 again"}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":"Go 1.26 shipped in February."}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":4}`)
		send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":9}}`)
		send("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	c, _ := aitest.Start(t, New, map[string]any{"apiKey": "test-key", "baseUrl": srv.URL, "maxRetries": 0, "listModels": false})
	turn, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("what's new in go?")}, WebSearch: &aiv1.WebSearch{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodies[0], `{"name":"web_search","type":"web_search_20250305"}`) {
		t.Errorf("request tools: %s", bodies[0])
	}
	if len(turn.Tools) != 0 {
		t.Errorf("server tools sent as client tool calls: %v", turn.Tools)
	}
	if len(turn.Server) != 4 {
		t.Fatalf("server tool events = %v", turn.Server)
	}
	use, res, failed := turn.Server[0], turn.Server[1], turn.Server[3]
	if use.Type != aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE || use.Id != "srvtoolu_1" || use.Name != "web_search" || string(use.Input) != `{"query":"go 1.26 release"}` {
		t.Errorf("use = %v", use)
	}
	if !strings.Contains(string(use.Raw), `"query": "go 1.26 release"`) && !strings.Contains(string(use.Raw), `"query":"go 1.26 release"`) {
		t.Errorf("use raw lost the streamed input: %s", use.Raw)
	}
	want := `{"query":"go 1.26 release","sources":[{"title":"Go 1.26 Release Notes","url":"https://go.dev/doc/go1.26"},{"title":"Go 1.26 is released","url":"https://go.dev/blog/go1.26"}]}`
	if res.Type != aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT || res.ToolUseId != "srvtoolu_1" || res.Text != want || res.IsError {
		t.Errorf("result = %v\nwant text %s", res, want)
	}
	if !strings.Contains(string(res.Raw), "enc-1") {
		t.Errorf("result raw lost encrypted_content: %s", res.Raw)
	}
	if !failed.IsError || !strings.Contains(failed.Text, "ai.web_search.max_uses") || !strings.Contains(failed.Text, `"query":"more"`) {
		t.Errorf("failed search = %v", failed)
	}
	cite := " ([Go 1.26 Release Notes](https://go.dev/doc/go1.26))"
	if turn.Text != "Go 1.26 shipped in February."+cite {
		t.Errorf("streamed text = %q", turn.Text)
	}
	msg := turn.Done.Message
	if len(msg.Content) != 5 || msg.Content[4].Text != "Go 1.26 shipped in February."+cite {
		t.Fatalf("done = %v", msg.Content)
	}
	if !strings.Contains(string(msg.Content[4].Raw), "ei-1") || strings.Contains(string(msg.Content[4].Raw), "([Go") {
		t.Errorf("text raw = %s", msg.Content[4].Raw)
	}

	// The next turn replays every block raw, unchanged.
	msgs, err := messages([]*aiv1.Message{aitest.User("q"), msg})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(msgs[1])
	for _, s := range []string{`"server_tool_use"`, `"web_search_tool_result"`, "enc-2", "ei-2", "max_uses_exceeded", "go 1.26 release"} {
		if !strings.Contains(string(out), s) {
			t.Errorf("replay lacks %s: %s", s, out)
		}
	}
	if strings.Contains(string(out), "([Go") {
		t.Errorf("replay carries Kild's links: %s", out)
	}
}
