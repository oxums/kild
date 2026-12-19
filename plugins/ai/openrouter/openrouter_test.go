package openrouter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/plugins/ai/openrouter"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator stands in for OpenRouter: a public GET /api/v1/models (filtered
// by supported_parameters), GET /api/v1/key, and streamed Chat Completions
// with reasoning_details in pieces. A turn after a tool call is refused
// unless the assistant message came back with its reasoning_details whole.
type emulator struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
}

const modelList = `{"data":[
 {"id":"anthropic/claude-sonnet-5.5","name":"Anthropic: Claude Sonnet 5.5","context_length":1000000,"top_provider":{"max_completion_tokens":128000},
  "pricing":{"prompt":"0.000003","completion":"0.000015"},"supported_parameters":["tools","reasoning","max_tokens"],"reasoning":{"supported_efforts":["max","low","high","medium"]}},
 {"id":"meta/llama-5","name":"Meta: Llama 5","context_length":256000,"pricing":{"prompt":"0","completion":"0"},"supported_parameters":["tools","max_tokens"]}%s]}`

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/models" { // public
		extra := ""
		if r.URL.Query().Get("supported_parameters") != "tools" {
			extra = `,{"id":"old/no-tools","supported_parameters":["max_tokens"]}`
		}
		_, _ = fmt.Fprintf(w, modelList, extra)
		return
	}
	if r.Header.Get("Authorization") != "Bearer test-key" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"message":"No auth credentials found","code":401}}`))
		return
	}
	if r.URL.Path == "/api/v1/key" {
		_, _ = w.Write([]byte(`{"data":{"label":"sk-or-v1-abc...","usage":0,"limit":null,"is_free_tier":false}}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	e.mu.Lock()
	e.bodies, e.headers = append(e.bodies, body), append(e.headers, r.Header.Clone())
	e.mu.Unlock()
	model, _ := body["model"].(string)
	if model != "anthropic/claude-sonnet-5.5" && model != "meta/llama-5" {
		w.WriteHeader(400)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"%s is not a valid model ID","code":400}}`, model)
		return
	}
	msgs, _ := body["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)
	text, call := "Hello there!", false
	switch {
	case last["role"] == "tool":
		prev, _ := json.Marshal(msgs[len(msgs)-2])
		if !strings.Contains(string(prev), `"text":"Let me think."`) || !strings.Contains(string(prev), `"signature":"sig-or"`) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"reasoning_details missing or modified","code":400}}`))
			return
		}
		text = "It is noon."
	case body["tools"] != nil && strings.Contains(fmt.Sprint(msgs[0]), "get_time"):
		text, call = "Checking.", true
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte(": OPENROUTER PROCESSING\n\n"))
	send := func(s string) { aitest.SSE(w, "", s) }
	send(`{"model":"` + model + `","choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","text":"Let me ","signature":null,"index":0}]}}]}`)
	send(`{"model":"` + model + `","choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","text":"think.","signature":"sig-or","index":0}]}}]}`)
	for _, p := range strings.SplitAfter(text, " ") {
		b, _ := json.Marshal(p)
		send(`{"model":"` + model + `","choices":[{"delta":{"content":` + string(b) + `}}]}`)
	}
	if call {
		send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_or1","type":"function","function":{"name":"get_time","arguments":""}}]}}]}`)
		send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"zone\":\"UTC\"}"}}]},"finish_reason":"tool_calls"}]}`)
	} else {
		send(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	}
	send(`{"choices":[],"usage":{"prompt_tokens":30,"completion_tokens":6,"cost":0.0001,"prompt_tokens_details":{"cached_tokens":10,"cache_write_tokens":4}}}`)
	send(`[DONE]`)
}

func setup(t *testing.T) (*emulator, string) {
	em := &emulator{}
	srv := httptest.NewServer(em)
	t.Cleanup(srv.Close)
	return em, srv.URL + "/api/v1"
}

func cfg(base string, extra map[string]any) map[string]any {
	c := map[string]any{"apiKey": "test-key", "baseUrl": base, "maxRetries": 0}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func TestConformance(t *testing.T) {
	_, base := setup(t)
	raw, _ := json.Marshal(cfg(base, nil))
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "ai", Config: raw,
		Definition: component.Definition{ID: openrouter.ID, Mode: component.ModeInProc, Factory: openrouter.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestModelsRoutingAndReasoning(t *testing.T) {
	em, base := setup(t)
	c, p := aitest.Start(t, openrouter.New, cfg(base, map[string]any{"providerOrder": []string{"anthropic", "google-vertex"},
		"allowFallbacks": false, "providerSort": "throughput", "dataCollection": "deny", "fallbackModels": []string{"meta/llama-5"}}))

	caps := aitest.Caps(t, c, true, "")
	if !caps.Available || !caps.ModelsLive || len(caps.Models) != 2 {
		t.Fatalf("refresh: %v", caps)
	}
	if fmt.Sprint(caps.EffortLevels) != "[low medium high max]" {
		t.Errorf("effort levels %v: want the default model's, lowest first", caps.EffortLevels)
	}
	if m := caps.Models[0]; m.ContextTokens != 1_000_000 || m.MaxOutputTokens != 128_000 {
		t.Errorf("sizes: %v", m)
	}
	if m := caps.Models[0]; m.Note != "$3/M in · $15/M out" || fmt.Sprint(m.EffortLevels) != "[low medium high max]" {
		t.Errorf("per-model note and effort: %q %v", m.Note, m.EffortLevels)
	}
	if m := caps.Models[1]; m.Id != "meta/llama-5" || m.Note != "free" || len(m.EffortLevels) != 0 {
		t.Errorf("a free model without reasoning: %v", m)
	}
	opts, _ := p.ResolveOptions(context.Background(), &componentv1.ResolveOptionsRequest{Rpc: "models", Config: mustJSON(cfg(base, nil))})
	if len(opts) != 2 || !strings.Contains(opts[0].Description, "$3/M in · $15/M out") || !strings.Contains(opts[1].Description, "free") {
		t.Errorf("options: %v", opts)
	}

	out, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, Effort: "xhigh"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "Hello there!" || out.Done.Usage.CacheWriteTokens != 4 || out.Done.Message.Content[0].Type != aiv1.BlockType_BLOCK_TYPE_OPAQUE {
		t.Errorf("turn: %q %v", out.Text, out.Done)
	}
	b, h := em.bodies[len(em.bodies)-1], em.headers[len(em.headers)-1]
	want := `"provider":{"allow_fallbacks":false,"data_collection":"deny","order":["anthropic","google-vertex"],"sort":"throughput"}`
	if raw := string(mustJSON(b)); !strings.Contains(raw, want) || !strings.Contains(raw, `"reasoning":{"effort":"max"}`) ||
		!strings.Contains(raw, `"models":["anthropic/claude-sonnet-5.5","meta/llama-5"]`) || strings.Contains(raw, "reasoning_effort") {
		t.Errorf("body %s: want routing %s, effort xhigh → max (the model's nearest), fallbacks", raw, want)
	}
	if raw := string(mustJSON(b)); !strings.Contains(raw, `"cache_control":{"type":"ephemeral"}`) || !strings.Contains(raw, `"prompt_cache_key":"kild-`) {
		t.Errorf("claude prompt caching: %s", raw)
	}
	if h.Get("HTTP-Referer") == "" || h.Get("X-OpenRouter-Title") != "Kild" {
		t.Errorf("attribution headers: %v", h)
	}

	_, _ = aitest.Stream(c, &aiv1.StreamRequest{Model: "meta/llama-5", Messages: []*aiv1.Message{aitest.User("hi")}, Effort: "high"})
	if b := em.bodies[len(em.bodies)-1]; b["reasoning"] != nil {
		t.Errorf("reasoning sent to a model without it: %v", b["reasoning"])
	}
	if b := em.bodies[len(em.bodies)-1]; b["cache_control"] != nil || b["prompt_cache_retention"] != nil {
		t.Errorf("cache_control sent to a non-Claude model: %v", b)
	}

	res := p.Test(context.Background(), mustJSON(cfg(base, map[string]any{"apiKey": "bad"})))
	if res.Ok || len(res.Steps) < 2 || res.Steps[1].Ok || !strings.Contains(res.Message, "refused the API key") {
		t.Errorf("test with a bad key (the model list is public, /key is not): %v", res)
	}
	nc, _ := aitest.Start(t, openrouter.New, map[string]any{"baseUrl": base})
	if caps := aitest.Caps(t, nc, false, ""); caps.Available || !strings.Contains(caps.UnavailableReason, "API key") {
		t.Errorf("without a key: %v", caps)
	}
	if caps := aitest.Caps(t, nc, true, "test-key"); !caps.Available { // a user's own key makes it answer
		t.Errorf("with a user's own key: %v", caps)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
