package gemini_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/gemini"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
)

func TestGoogleSearch(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		aitest.SSE(w, "", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Go 1.26 is out."}]}}]}`)
		aitest.SSE(w, "", `{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["go 1.26","go 1.26"],"searchEntryPoint":{"renderedContent":"<div></div>"},"groundingChunks":[{"web":{"uri":"https://vertexaisearch.cloud.google.com/r/1","title":"go.dev"}}],"groundingSupports":[{"segment":{"startIndex":0,"endIndex":15,"text":"Go 1.26 is out."},"groundingChunkIndices":[0]}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`)
	}))
	defer srv.Close()
	tools := []*aiv1.Tool{{Name: "get_time", InputSchema: []byte(`{"type":"object"}`)}}
	ws := &aiv1.WebSearch{Enabled: true, MaxUses: 3, AllowedDomains: []string{"go.dev"}}

	// Off on the instance (the default): the request is as without it.
	c, _ := aitest.Start(t, gemini.New, map[string]any{"apiKey": "test-key", "baseUrl": srv.URL + "/v1beta", "maxRetries": 0, "listModels": false})
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("news?")}, Tools: tools, WebSearch: ws}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(bodies[0]["tools"]); strings.Contains(string(raw), "google_search") {
		t.Errorf("googleSearch off, tools %s", raw)
	}
	if aitest.Caps(t, c, false, "").WebSearch {
		t.Error("capability reported with googleSearch off")
	}

	c, _ = aitest.Start(t, gemini.New, map[string]any{"apiKey": "test-key", "baseUrl": srv.URL + "/v1beta", "maxRetries": 0, "listModels": false, "googleSearch": true})
	out, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("news?")}, Tools: tools, WebSearch: ws})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bodies[1]["tools"])
	if !strings.HasSuffix(string(raw), `,{"google_search":{}}]`) || !strings.HasPrefix(string(raw), `[{"functionDeclarations"`) {
		t.Errorf("tools %s", raw)
	}
	cited := "Go 1.26 is out. ([go.dev](https://vertexaisearch.cloud.google.com/r/1))"
	if out.Text != cited || len(out.Tools) != 0 {
		t.Errorf("text %q tools %v", out.Text, out.Tools)
	}
	if len(out.Server) != 2 || string(out.Server[0].Input) != `{"query":"go 1.26"}` ||
		out.Server[1].Text != `{"query":"go 1.26","sources":[{"title":"go.dev","url":"https://vertexaisearch.cloud.google.com/r/1"}]}` {
		t.Errorf("server blocks %v", out.Server)
	}
	content := out.Done.Message.Content
	last := content[len(content)-1]
	for _, b := range content {
		if b.Type == aiv1.BlockType_BLOCK_TYPE_TEXT && b.Text == cited {
			if strings.Contains(string(b.Raw), "([go.dev]") {
				t.Errorf("raw part carries Kild's links: %s", b.Raw)
			}
			last = nil
		}
	}
	if last != nil {
		t.Errorf("no cited text block: %v", content)
	}
	if !aitest.Caps(t, c, false, "").WebSearch {
		t.Error("capability not reported for gemini-4-hydrogen")
	}

	// A model before Gemini 3 cannot search beside function calls: no tool.
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Model: "gemini-2.5-flash", Messages: []*aiv1.Message{aitest.User("x")}, Tools: tools, WebSearch: ws}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(bodies[2]["tools"]); strings.Contains(string(raw), "google_search") {
		t.Errorf("gemini-2.5-flash got google_search: %s", raw)
	}
}
