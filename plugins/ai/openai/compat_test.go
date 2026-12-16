package openai

import (
	"context"
	"encoding/json"
	"testing"
)

func TestFromCompatKeepsBehaviour(t *testing.T) {
	in := `{"baseUrl":"http://gpu:8000/v1","apiKey":"kild:sealed:fake","defaultModel":"qwen3-coder","maxTokens":8000,"headers":[{"name":"X-A","value":"b"}]}`
	out, err := FromCompat(json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"api": "chat-completions", "baseUrl": "http://gpu:8000/v1", "defaultModel": "qwen3-coder", "maxTokens": 8000.0,
		"maxTokensField": "max_tokens", "listModels": false, "reasoningEffort": false, "maxRetries": 0.0}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if got["apiKey"] != "kild:sealed:fake" {
		t.Errorf("sealed key not kept: %v", got["apiKey"])
	}
	if ms, _ := got["models"].([]any); len(ms) != 1 || ms[0].(map[string]any)["id"] != "qwen3-coder" {
		t.Errorf("models = %v, want just the default model", got["models"])
	}
	// The result must configure ai/openai.
	p, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), out); err != nil {
		t.Fatalf("ai/openai refuses the migrated config: %v", err)
	}
}

func TestFromCompatEmpty(t *testing.T) {
	out, err := FromCompat(nil)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	if got["baseUrl"] != "http://localhost:11434/v1" || got["api"] != "chat-completions" || got["models"] != nil {
		t.Errorf("got %v", got)
	}
}
