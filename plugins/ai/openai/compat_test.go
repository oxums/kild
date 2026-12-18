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
		"maxTokensField": "max_tokens", "listModels": true, "modelsFallback": true, "reasoningEffort": false, "maxRetries": 0.0}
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

func TestMigrateListsCompatInstancesLive(t *testing.T) {
	// What FromCompat wrote before models were listed live.
	old := `{"api":"chat-completions","baseUrl":"http://gpu:8000/v1","defaultModel":"qwen3-coder","models":[{"id":"qwen3-coder"}],` +
		`"listModels":false,"maxTokensField":"max_tokens","reasoningEffort":false,"effortLevels":["low","medium","high"],"maxRetries":0,"maxTokens":16000}`
	out, notes, err := Migrate(context.Background(), 1, json.RawMessage(old))
	if err != nil || len(notes) != 1 {
		t.Fatalf("migrate: %v %v", err, notes)
	}
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	if got["listModels"] != true || got["modelsFallback"] != true || got["baseUrl"] != "http://gpu:8000/v1" {
		t.Errorf("got %v", got)
	}
	// A native instance that turned listing off keeps it off; a new FromCompat config needs nothing.
	native := `{"api":"chat-completions","listModels":false,"maxTokensField":"max_tokens"}`
	fresh, _ := FromCompat(json.RawMessage(`{"defaultModel":"m"}`))
	for _, in := range []string{native, string(fresh)} {
		if out, notes, _ := Migrate(context.Background(), 1, json.RawMessage(in)); string(out) != in || notes != nil {
			t.Errorf("changed %s into %s", in, out)
		}
	}
}
