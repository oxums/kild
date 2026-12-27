package openai_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
	"github.com/lu2000luk/kild/plugins/ai/openai"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator is a small stand-in for OpenAI's Responses API: GET /v1/models,
// POST /v1/responses streaming a reasoning item, text and a function call as
// output items, POST /v1/responses/input_tokens. A turn after a tool call is
// refused unless the reasoning item came back with its encrypted content and
// without its id (stateless replay). No real model is called.
type emulator struct {
	mu         sync.Mutex
	bodies     []map[string]any
	failModels atomic.Bool
	limit      atomic.Int32 // answer this many 429s first
}

var models = map[string]bool{"gpt-6.3-astra": true, "gpt-6.1-terra": true}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if key != "test-key" && key != "user-key" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided","code":"invalid_api_key"}}`))
		return
	}
	switch r.URL.Path {
	case "/v1/models":
		if e.failModels.Load() {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
			return
		}
		if key == "user-key" {
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-6-luna","created":5}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"text-embedding-4","created":9},{"id":"gpt-custom","created":3},{"id":"gpt-6.3-astra","created":2},{"id":"gpt-6.1-terra","created":1}]}`))
		return
	case "/v1/responses/input_tokens":
		_, _ = w.Write([]byte(`{"object":"response.input_tokens","input_tokens":42}`))
		return
	case "/v1/responses":
	default:
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":{"message":"Invalid URL"}}`))
		return
	}
	if e.limit.Load() > 0 {
		e.limit.Add(-1)
		w.Header().Set("Retry-After", "0.01")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached","code":"rate_limit_exceeded"}}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	e.mu.Lock()
	e.bodies = append(e.bodies, body)
	e.mu.Unlock()
	model, _ := body["model"].(string)
	if !models[model] {
		w.WriteHeader(404)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"The model %s does not exist or you do not have access to it.","code":"model_not_found"}}`, model)
		return
	}
	input, _ := body["input"].([]any)
	last, _ := input[len(input)-1].(map[string]any)
	text, call := "Hello there!", false
	switch {
	case last["type"] == "function_call_output":
		raw, _ := json.Marshal(input)
		if !strings.Contains(string(raw), `"encrypted_content":"enc-1"`) || strings.Contains(string(raw), `"rs_1"`) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"reasoning item not replayed statelessly"}}`))
			return
		}
		text = "It is noon."
	case body["tools"] != nil && strings.Contains(fmt.Sprint(input[0]), "get_time"):
		text, call = "Checking.", true
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(typ, rest string) { aitest.SSE(w, typ, `{"type":"`+typ+`"`+rest+`}`) }
	send("response.created", `,"response":{"status":"in_progress"}`)
	send("response.output_item.done", `,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc-1"}`)
	for _, part := range strings.SplitAfter(text, " ") {
		b, _ := json.Marshal(part)
		send("response.output_text.delta", `,"output_index":1,"item_id":"msg_1","delta":`+string(b))
	}
	tb, _ := json.Marshal(text)
	send("response.output_item.done", `,"output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":`+string(tb)+`,"annotations":[]}]}`)
	if call {
		send("response.function_call_arguments.delta", `,"output_index":2,"item_id":"fc_1","delta":"{\"zone\":"}`)
		send("response.output_item.done", `,"output_index":2,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"get_time","arguments":"{\"zone\":\"UTC\"}"}`)
	}
	send("response.completed", `,"response":{"model":"`+model+`-2026","status":"completed","usage":{"input_tokens":20,"output_tokens":5,"input_tokens_details":{"cached_tokens":8,"cache_write_tokens":3}}}`)
}

func start(t *testing.T) (*emulator, string) {
	em := &emulator{}
	srv := httptest.NewServer(em)
	t.Cleanup(srv.Close)
	return em, srv.URL + "/v1"
}

func cfg(base string, extra map[string]any) map[string]any {
	c := map[string]any{"apiKey": "test-key", "baseUrl": base, "maxRetries": 0}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func TestConformance(t *testing.T) {
	_, base := start(t)
	raw, _ := json.Marshal(cfg(base, nil))
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "ai", Config: raw,
		Definition: component.Definition{ID: openai.ID, Mode: component.ModeInProc, Factory: openai.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestModelsLiveFallbackAndKeys(t *testing.T) {
	em, base := start(t)
	c, _ := aitest.Start(t, openai.New, cfg(base, nil))

	caps := aitest.Caps(t, c, true, "")
	if !caps.Available || !caps.ModelsLive || caps.Models[0].Id != "gpt-6.3-astra" {
		t.Fatalf("refresh: %v", caps)
	}
	ids := fmt.Sprint(caps.Models)
	if strings.Contains(ids, "embedding") || !strings.Contains(ids, "gpt-custom") {
		t.Errorf("live list %s: want gpt-custom, no embedding models", ids)
	}
	if fmt.Sprint(caps.EffortLevels) != "[low medium high xhigh max]" {
		t.Errorf("effort levels %v, want GPT-6.3 Astra's", caps.EffortLevels)
	}
	if caps.Models[0].ContextTokens != 1_050_000 {
		t.Errorf("built-in sizes not merged: %v", caps.Models[0])
	}
	// GET /models gives no levels: known ids take the table's, others the instance's levels (prices are Kild's, from models.dev).
	if m := caps.Models[0]; m.Note != "" || fmt.Sprint(m.EffortLevels) != "[low medium high xhigh max]" {
		t.Errorf("per-model note and effort: %q %v", m.Note, m.EffortLevels)
	}
	for _, m := range caps.Models {
		if m.Id == "gpt-custom" && fmt.Sprint(m.EffortLevels) != fmt.Sprint(kit.Scale) {
			t.Errorf("unknown model's effort %v, want the instance's levels", m.EffortLevels)
		}
	}
	if c2 := aitest.Caps(t, c, false, ""); !c2.ModelsLive { // the cached list answers the hot path
		t.Errorf("hot path after refresh not live: %v", c2)
	}

	own := aitest.Caps(t, c, true, "user-key") // a user's own key lists what it may use
	if !own.Available || !strings.Contains(fmt.Sprint(own.Models), "gpt-6-luna") {
		t.Errorf("own key: %v", own)
	}
	bad := aitest.Caps(t, c, true, "sk-wrong-123")
	if bad.Available || !strings.Contains(bad.UnavailableReason, "refused the API key") || strings.Contains(bad.UnavailableReason, "sk-wrong") {
		t.Errorf("bad key: available %v, reason %q (must explain, never echo the key)", bad.Available, bad.UnavailableReason)
	}

	em.failModels.Store(true)
	c3, _ := aitest.Start(t, openai.New, cfg(base, nil))
	down := aitest.Caps(t, c3, true, "")
	if down.Available || !strings.Contains(down.UnavailableReason, "overloaded or failing") {
		t.Errorf("refresh while listing fails: %v", down)
	}
	fb := aitest.Caps(t, c3, false, "")
	if !fb.Available || fb.ModelsLive || len(fb.Models) != len(openai.Builtin) {
		t.Errorf("fallback: %v", fb)
	}

	// modelsFallback (turned ai/openai-compat instances): the configured models only stand in while listing fails.
	mine := map[string]any{"models": []map[string]any{{"id": "qwen3-coder"}}, "modelsFallback": true, "defaultModel": "qwen3-coder"}
	c4, _ := aitest.Start(t, openai.New, cfg(base, mine))
	if fb := aitest.Caps(t, c4, false, ""); fb.ModelsLive || len(fb.Models) != 1 || fb.Models[0].Id != "qwen3-coder" {
		t.Errorf("configured fallback while listing fails: %v", fb)
	}
	em.failModels.Store(false)
	if lv := aitest.Caps(t, c4, true, ""); !lv.ModelsLive || !strings.Contains(fmt.Sprint(lv.Models), "gpt-custom") {
		t.Errorf("live list over the configured fallback: %v", lv)
	}
}

func TestRequestShapeRetryAndErrors(t *testing.T) {
	em, base := start(t)
	c, p := aitest.Start(t, openai.New, cfg(base, map[string]any{"maxRetries": 2, "retryBackoffMs": 10}))
	em.limit.Store(1) // one 429, then the retry gets through
	out, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, Effort: "minimal", User: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "Hello there!" || out.Done.Usage.CacheReadTokens != 8 || out.Done.Usage.CacheWriteTokens != 3 || out.Done.Model != "gpt-6.3-astra-2026" {
		t.Errorf("turn: %q %v", out.Text, out.Done)
	}
	b := em.bodies[len(em.bodies)-1]
	if r, _ := b["reasoning"].(map[string]any); r["effort"] != "low" {
		t.Errorf("effort minimal on GPT-6.3 Astra sent as %v, want low (its lowest)", b["reasoning"])
	}
	if b["store"] != false || fmt.Sprint(b["include"]) != "[reasoning.encrypted_content]" || b["safety_identifier"] != "u1" {
		t.Errorf("request shape: %v", b)
	}
	key, _ := b["prompt_cache_key"].(string)
	if !strings.HasPrefix(key, "kild-") || b["prompt_cache_retention"] != nil {
		t.Errorf("prompt cache params: %v", b)
	}
	// Same system and tools, another conversation: the same key.
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("other")}}); err != nil {
		t.Fatal(err)
	}
	if b := em.bodies[len(em.bodies)-1]; b["prompt_cache_key"] != key {
		t.Errorf("prompt_cache_key changed with the messages: %v vs %v", b["prompt_cache_key"], key)
	}
	_, err = aitest.Stream(c, &aiv1.StreamRequest{System: "be brief", Messages: []*aiv1.Message{aitest.User("hi")}})
	if b := em.bodies[len(em.bodies)-1]; err != nil || b["prompt_cache_key"] == key {
		t.Errorf("prompt_cache_key ignores the system prompt: %v %v", err, b["prompt_cache_key"])
	}
	c2, _ := aitest.Start(t, openai.New, cfg(base, map[string]any{"promptCacheKey": false, "promptCacheRetention": "24h"}))
	if _, err := aitest.Stream(c2, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}}); err != nil {
		t.Fatal(err)
	}
	if b := em.bodies[len(em.bodies)-1]; b["prompt_cache_key"] != nil || b["prompt_cache_retention"] != "24h" {
		t.Errorf("cache key off, retention 24h: %v", b)
	}

	em.limit.Store(5)
	_, err = aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}})
	if err == nil || !strings.Contains(err.Error(), "rate limiting") || !strings.Contains(err.Error(), "maxRetries") {
		t.Errorf("rate limit: %v", err)
	}
	em.limit.Store(0)

	res := p.Test(context.Background(), mustJSON(cfg(base, nil)))
	if !res.Ok || len(res.Steps) != 4 {
		t.Errorf("test connection: %v", res)
	}
	res = p.Test(context.Background(), mustJSON(cfg(base, map[string]any{"apiKey": "nope"})))
	if res.Ok || res.Steps[1].Name != "API key accepted" || res.Steps[1].Ok {
		t.Errorf("test with a bad key: %v", res)
	}
	res = p.Test(context.Background(), mustJSON(cfg(base, map[string]any{"defaultModel": "gpt-9"})))
	if res.Ok || !strings.Contains(res.Message, "gpt-9") {
		t.Errorf("test with a missing default model: %v", res)
	}
	opts, _ := p.ResolveOptions(context.Background(), optsReq(cfg(base, nil), "custom"))
	if len(opts) != 2 || opts[0].Value != "gpt-custom" || opts[1].Group != "Custom" {
		t.Errorf("options: %v", opts)
	}
}

func TestUnreachable(t *testing.T) {
	c, _ := aitest.Start(t, openai.New, cfg("http://127.0.0.1:1/v1", nil))
	caps := aitest.Caps(t, c, true, "")
	if caps.Available || !strings.Contains(caps.UnavailableReason, "connection refused") && !strings.Contains(caps.UnavailableReason, "could not reach") {
		t.Errorf("unreachable: %v", caps)
	}
}

func optsReq(c map[string]any, q string) *componentv1.ResolveOptionsRequest {
	return &componentv1.ResolveOptionsRequest{Rpc: "models", Config: mustJSON(c), Query: q}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// Reasoning is encrypted for the organization of the key that made it. After
// a switch of keys the conversation goes on without the old reasoning and
// what hangs on it.
func TestReasoningOfAnotherKey(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked = append(asked, string(body))
		if strings.Contains(string(body), "enc-old") {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"The encrypted content for item rs_1 could not be verified. Reason: Encrypted content organization_id did not match the target organization.","type":"invalid_request_error","code":"invalid_encrypted_content"}}`))
			return
		}
		aitest.SSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","delta":"Yes."}`)
		aitest.SSE(w, "response.completed", `{"type":"response.completed","response":{"status":"completed"}}`)
	}))
	defer srv.Close()
	c, _ := aitest.Start(t, openai.New, cfg(srv.URL, map[string]any{"listModels": false, "defaultModel": "gpt-6.3-astra"}))
	raw := func(kind aiv1.BlockType, item string) *aiv1.Block {
		return &aiv1.Block{Type: kind, Provider: "openai/responses", Raw: []byte(item)}
	}
	history := []*aiv1.Message{aitest.User("one"), {Role: "assistant", Content: []*aiv1.Block{
		raw(aiv1.BlockType_BLOCK_TYPE_OPAQUE, `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc-old"}`),
		raw(aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE, `{"id":"ws_1","type":"web_search_call","status":"completed"}`),
		raw(aiv1.BlockType_BLOCK_TYPE_TEXT, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"First answer."}]}`),
	}}, aitest.User("two")}
	for range 2 {
		if turn, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: history}); err != nil || turn.Text != "Yes." {
			t.Fatalf("turn %+v, %v", turn, err)
		}
	}
	if len(asked) != 3 {
		t.Fatalf("%d requests, want the refused one, its second try, and one for the next message", len(asked))
	}
	for _, body := range asked[1:] {
		if strings.Contains(body, "reasoning\",") || strings.Contains(body, "web_search_call") || !strings.Contains(body, "First answer.") {
			t.Errorf("sent %s\nwant the answer without the reasoning and the search made with it", body)
		}
	}
}
