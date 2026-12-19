package openrouter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/plugins/ai/openrouter"
)

func TestWebSearch(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		aitest.SSE(w, "", `{"model":"anthropic/claude-sonnet-5.5","choices":[{"index":0,"delta":{"content":"Go 1.26 is out."}}]}`)
		// A server tool call OpenRouter reports: never Kild's to run.
		aitest.SSE(w, "", `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"srv_1","type":"function","function":{"name":"openrouter:web_search","arguments":"{}"}}]}}]}`)
		aitest.SSE(w, "", `{"choices":[{"index":0,"delta":{"annotations":[{"type":"url_citation","url_citation":{"url":"https://go.dev/doc/go1.26","title":"Go 1.26 Release Notes","content":"…","start_index":0,"end_index":15}},{"type":"url_citation","url_citation":{"url":"https://go.dev/doc/go1.26","title":"again"}}]},"finish_reason":"stop"}]}`)
		aitest.SSE(w, "", `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		aitest.SSE(w, "", `[DONE]`)
	}))
	defer srv.Close()
	c, _ := aitest.Start(t, openrouter.New, cfg(srv.URL, map[string]any{"listModels": false}))
	tools := []*aiv1.Tool{{Name: "get_time", InputSchema: []byte(`{"type":"object"}`)}}
	ws := &aiv1.WebSearch{Enabled: true, MaxUses: 3, BlockedDomains: []string{"spam.example"}}
	out, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("news?")}, Tools: tools, WebSearch: ws})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bodies[0]["tools"])
	if !strings.HasSuffix(string(raw), `{"parameters":{"excluded_domains":["spam.example"],"max_uses":3},"type":"openrouter:web_search"}]`) || !strings.HasPrefix(string(raw), `[{"function"`) {
		t.Errorf("tools (server tool last): %s", raw)
	}
	if len(out.Tools) != 0 || out.Done.StopReason != "end_turn" {
		t.Errorf("a server tool call came out as Kild's: %v (stop %s)", out.Tools, out.Done.StopReason)
	}
	cited := "Go 1.26 is out. ([Go 1.26 Release Notes](https://go.dev/doc/go1.26))"
	if out.Text != cited {
		t.Errorf("text %q", out.Text)
	}
	if len(out.Server) != 2 || out.Server[1].Text != `{"query":"","sources":[{"title":"Go 1.26 Release Notes","url":"https://go.dev/doc/go1.26"}]}` || out.Server[0].Name != "web_search" {
		t.Errorf("server blocks %v", out.Server)
	}
	if got := out.Done.Message.Content; len(got) != 3 || got[2].Text != cited {
		t.Errorf("done %v", got)
	}

	// Allowed domains win; off: no server tool at all.
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("x")}, WebSearch: &aiv1.WebSearch{Enabled: true, AllowedDomains: []string{"go.dev"}}}); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(bodies[1]["tools"])
	if string(raw) != `[{"parameters":{"allowed_domains":["go.dev"]},"type":"openrouter:web_search"}]` {
		t.Errorf("tools %s", raw)
	}
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("x")}, Tools: tools}); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(bodies[2])
	if strings.Contains(string(raw), "openrouter:web_search") {
		t.Errorf("web search off: %s", raw)
	}
	if !aitest.Caps(t, c, false, "").WebSearch {
		t.Error("capability not reported")
	}
}
