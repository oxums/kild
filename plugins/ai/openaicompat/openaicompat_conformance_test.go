package openaicompat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/ai/openaicompat"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator answers POST /v1/chat/completions the way OpenAI-compatible
// servers stream: chat.completion.chunk events, tool calls in pieces by
// index, a usage chunk, then [DONE]. No real model is called.
func emulator(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key or path"}}`))
			return
		}
		var body struct {
			Model    string           `json:"model"`
			Messages []map[string]any `json:"messages"`
			Tools    []any            `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "qwen3-coder" {
			w.WriteHeader(404)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"model %s not found"}}`, body.Model)
			return
		}
		last := body.Messages[len(body.Messages)-1]
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(s string) { _, _ = fmt.Fprintf(w, "data: %s\n\n", s) }
		switch {
		case last["role"] == "tool":
			if last["tool_call_id"] != "call_abc" {
				t.Errorf("tool result for %v, want call_abc", last["tool_call_id"])
			}
			send(`{"model":"qwen3-coder","choices":[{"delta":{"content":"It is "}}]}`)
			send(`{"model":"qwen3-coder","choices":[{"delta":{"content":"noon."},"finish_reason":"stop"}]}`)
		case len(body.Tools) > 0 && strings.Contains(fmt.Sprint(last["content"]), "get_time"):
			send(`{"model":"qwen3-coder","choices":[{"delta":{"content":"Checking."}}]}`)
			send(`{"model":"qwen3-coder","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_abc","type":"function","function":{"name":"get_time","arguments":""}}]}}]}`)
			send(`{"model":"qwen3-coder","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"zone\":"}}]}}]}`)
			send(`{"model":"qwen3-coder","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"UTC\"}"}}]},"finish_reason":"tool_calls"}]}`)
		default:
			send(`{"model":"qwen3-coder","choices":[{"delta":{"content":"Hello "}}]}`)
			send(`{"model":"qwen3-coder","choices":[{"delta":{"content":"there!"},"finish_reason":"stop"}]}`)
		}
		send(`{"model":"qwen3-coder","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":4}}`)
		send(`[DONE]`)
	}))
}

func TestConformance(t *testing.T) {
	srv := emulator(t)
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"apiKey": "test-key", "baseUrl": srv.URL + "/v1", "defaultModel": "qwen3-coder"})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "ai", Config: cfg,
		Definition: component.Definition{ID: openaicompat.ID, Mode: component.ModeInProc, Factory: openaicompat.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
