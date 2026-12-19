package anthropic

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

func cacheParams(t *testing.T, c Config, text string) map[string]json.RawMessage {
	t.Helper()
	off := false
	c.ListModels = &off
	req := &aiv1.StreamRequest{System: "be brief", Tools: []*aiv1.Tool{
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

func TestCacheBreakpoints(t *testing.T) {
	m := cacheParams(t, Config{}, "hi")
	var tl []map[string]json.RawMessage
	_ = json.Unmarshal(m["tools"], &tl)
	if _, ok := tl[0]["cache_control"]; ok {
		t.Errorf("first tool has a breakpoint: %s", m["tools"])
	}
	if got := string(tl[1]["cache_control"]); got != `{"ttl":"1h","type":"ephemeral"}` {
		t.Errorf("last tool cache_control = %s", got)
	}
	if !strings.Contains(string(m["system"]), `"cache_control":{"ttl":"1h","type":"ephemeral"}`) {
		t.Errorf("system = %s", m["system"])
	}
	if got := string(m["cache_control"]); got != `{"type":"ephemeral"}` {
		t.Errorf("top-level cache_control = %s", got)
	}

	// Same prefix, other conversation: tools and system are byte-identical.
	m2 := cacheParams(t, Config{}, "something else")
	if !bytes.Equal(m["tools"], m2["tools"]) || !bytes.Equal(m["system"], m2["system"]) {
		t.Errorf("prefix not stable:\n%s\n%s", m["tools"], m2["tools"])
	}

	// 5m: no ttl at all.
	m = cacheParams(t, Config{PromptCacheTTL: "5m"}, "hi")
	if strings.Contains(string(m["tools"])+string(m["system"]), "ttl") || !strings.Contains(string(m["system"]), "cache_control") {
		t.Errorf("5m: tools %s system %s", m["tools"], m["system"])
	}

	off := false
	m = cacheParams(t, Config{PromptCaching: &off}, "hi")
	all, _ := json.Marshal(m)
	if strings.Contains(string(all), "cache_control") {
		t.Errorf("caching off still sends cache_control: %s", all)
	}
}
