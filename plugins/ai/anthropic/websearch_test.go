package anthropic

import (
	"bytes"
	"encoding/json"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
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

	// Off or unset: exactly the request without it.
	plain, _ := json.Marshal(searchParams(t, Config{}, "", nil, "hi"))
	off, _ := json.Marshal(searchParams(t, Config{}, "", &aiv1.WebSearch{MaxUses: 3}, "hi"))
	if !bytes.Equal(plain, off) {
		t.Errorf("disabled: request differs:\n%s\n%s", plain, off)
	}
}
