package openai_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/plugins/ai/openai"
)

// searchServer is the Responses API answering with a web_search_call item and
// a message whose text cites a source.
func searchServer(t *testing.T, bodies *[]map[string]any) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		*bodies = append(*bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(typ, rest string) { aitest.SSE(w, typ, `{"type":"`+typ+`"`+rest+`}`) }
		send("response.output_item.done", `,"output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"go 1.26","sources":[{"type":"url","url":"https://go.dev/doc/go1.26"},{"type":"url","url":"https://go.dev/doc/go1.26"}]}}`)
		send("response.output_item.done", `,"output_index":1,"item":{"id":"ws_2","type":"web_search_call","status":"completed","action":{"type":"open_page","url":"https://go.dev/doc/go1.26"}}`)
		send("response.output_text.delta", `,"output_index":2,"delta":"Go 1.26 is out."`)
		send("response.output_item.done", `,"output_index":2,"item":{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Go 1.26 is out.","annotations":[{"type":"url_citation","start_index":0,"end_index":15,"url":"https://go.dev/doc/go1.26","title":"Go 1.26 Release Notes"}]}]}`)
		send("response.completed", `,"response":{"model":"gpt-6.3-astra","status":"completed","usage":{"input_tokens":20,"output_tokens":5}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

func TestWebSearch(t *testing.T) {
	var bodies []map[string]any
	base := searchServer(t, &bodies)
	c, _ := aitest.Start(t, openai.New, cfg(base, map[string]any{"listModels": false}))
	tools := []*aiv1.Tool{{Name: "get_time", InputSchema: []byte(`{"type":"object"}`)}}
	ws := &aiv1.WebSearch{Enabled: true, MaxUses: 2, AllowedDomains: []string{"go.dev"}}
	out, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("news?")}, Tools: tools, WebSearch: ws})
	if err != nil {
		t.Fatal(err)
	}
	b := bodies[0]
	raw, _ := json.Marshal(b["tools"])
	if !strings.HasSuffix(string(raw), `{"filters":{"allowed_domains":["go.dev"]},"type":"web_search"}]`) || !strings.HasPrefix(string(raw), `[{"description"`) {
		t.Errorf("tools (web_search last): %s", raw)
	}
	if b["max_tool_calls"] != float64(2) || !strings.Contains(strings.Join(anyStrings(b["include"]), ","), "web_search_call.action.sources") {
		t.Errorf("request: max_tool_calls %v include %v", b["max_tool_calls"], b["include"])
	}

	// One search (open_page stays private), its sources once each.
	if len(out.Tools) != 0 || len(out.Server) != 2 {
		t.Fatalf("tools %v server %v", out.Tools, out.Server)
	}
	if u := out.Server[0]; u.Id != "ws_1" || u.Name != "web_search" || string(u.Input) != `{"query":"go 1.26"}` || u.Type != aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE {
		t.Errorf("use %v", u)
	}
	if r := out.Server[1]; r.Text != `{"query":"go 1.26","sources":[{"title":"go.dev","url":"https://go.dev/doc/go1.26"}]}` || r.ToolUseId != "ws_1" {
		t.Errorf("result %v", r)
	}
	cited := "Go 1.26 is out. ([Go 1.26 Release Notes](https://go.dev/doc/go1.26))"
	if out.Text != cited || out.Done.StopReason != "end_turn" {
		t.Errorf("text %q stop %s", out.Text, out.Done.StopReason)
	}
	content := out.Done.Message.Content
	if len(content) != 4 || content[3].Text != cited || content[2].Type != aiv1.BlockType_BLOCK_TYPE_OPAQUE {
		t.Fatalf("done %v", content)
	}

	// Replayed: the web_search_call items whole (id and status are required), the message as sent.
	_, err = aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("news?"), out.Done.Message, aitest.User("thanks")}, WebSearch: ws})
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(bodies[1]["input"])
	if !strings.Contains(string(in), `"id":"ws_1"`) || !strings.Contains(string(in), `"status":"completed"`) || strings.Contains(string(in), "([Go") {
		t.Errorf("replayed input %s", in)
	}

	// Off: the request has no trace of it.
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("news?")}, Tools: tools}); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(bodies[2])
	if strings.Contains(string(raw), "web_search") || bodies[2]["max_tool_calls"] != nil {
		t.Errorf("web search off: %s", raw)
	}

	// Chat Completions (compatible servers): never.
	c2, _ := aitest.Start(t, openai.New, cfg(base, map[string]any{"listModels": false, "api": "chat-completions"}))
	caps := aitest.Caps(t, c2, false, "")
	if caps.WebSearch {
		t.Error("web search offered on Chat Completions")
	}
	if !aitest.Caps(t, c, false, "").WebSearch {
		t.Error("web search not offered on the Responses API")
	}
}

func anyStrings(v any) []string {
	l, _ := v.([]any)
	out := make([]string, 0, len(l))
	for _, s := range l {
		str, _ := s.(string)
		out = append(out, str)
	}
	return out
}
