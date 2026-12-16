package anthropic_test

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
	"github.com/lu2000luk/kild/plugins/ai/anthropic"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator is a small stand-in for the Messages API: it streams the event
// sequence the real API sends (message_start, a thinking block with a
// signature, text or a tool_use built from input_json_delta, message_delta,
// message_stop), and refuses a second turn whose replayed thinking block lost
// its signature, as the API does. No real model is called.
type emulator struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// SDK v2 sends the key as a Bearer token; older clients use x-api-key.
	if r.Header.Get("x-api-key") != "test-key" && r.Header.Get("Authorization") != "Bearer test-key" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	e.mu.Lock()
	e.bodies = append(e.bodies, body)
	e.mu.Unlock()
	model, _ := body["model"].(string)
	if !strings.HasPrefix(model, "claude-") {
		w.WriteHeader(404)
		_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"not_found_error","message":"model: %s"}}`, model)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/count_tokens") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"input_tokens":42}`))
		return
	}
	msgs, _ := body["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	hasResult := strings.Contains(fmt.Sprint(last["content"]), "tool_result")
	if hasResult { // the replayed assistant turn must keep its thinking block whole
		prev, _ := json.Marshal(msgs[len(msgs)-2])
		if !strings.Contains(string(prev), `"signature":"sig-1"`) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking block was modified"}}`))
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event, data string) { _, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data) }
	send("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"`+model+`","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1,"cache_read_input_tokens":8,"cache_creation_input_tokens":0}}}`)
	send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`)
	send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`)
	send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	_, wantsTool := body["tools"]
	text, stop := "Hello there!", "end_turn"
	switch {
	case hasResult:
		text = "It is 12:00."
	case wantsTool && strings.Contains(fmt.Sprint(msgs[0]), "get_time"):
		text, stop = "Checking.", "tool_use"
	}
	send("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
	for _, w := range strings.SplitAfter(text, " ") {
		b, _ := json.Marshal(w)
		send("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":`+string(b)+`}}`)
	}
	send("content_block_stop", `{"type":"content_block_stop","index":1}`)
	if stop == "tool_use" {
		send("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"zone\":"}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"UTC\"}"}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":2}`)
	}
	send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stop+`","stop_sequence":null},"usage":{"output_tokens":9}}`)
	send("message_stop", `{"type":"message_stop"}`)
}

func TestConformance(t *testing.T) {
	em := &emulator{}
	srv := httptest.NewServer(em)
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"apiKey": "test-key", "baseUrl": srv.URL, "maxRetries": 0})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "ai", Config: cfg,
		Definition: component.Definition{ID: anthropic.ID, Mode: component.ModeInProc, Factory: anthropic.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)

	// The request shape the guidance asks for, on the first streamed turn.
	em.mu.Lock()
	defer em.mu.Unlock()
	var first map[string]any
	for _, b := range em.bodies {
		if b["stream"] == true {
			first = b
			break
		}
	}
	if first == nil {
		t.Fatal("no streamed request reached the emulator")
	}
	if first["model"] != "claude-opus-5-5" {
		t.Errorf("default model %v, want claude-opus-5-5", first["model"])
	}
	if cc, _ := first["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("no top-level automatic prompt caching: %v", first["cache_control"])
	}
	if first["fallbacks"] != "default" {
		t.Errorf("fallbacks %v, want default for claude-opus-5-5", first["fallbacks"])
	}
	if _, ok := first["thinking"]; ok {
		t.Errorf("thinking set (%v); Claude 5 models think adaptively when it is omitted", first["thinking"])
	}
	if _, ok := first["tool_choice"]; ok {
		t.Errorf("tool_choice set (%v); current models refuse forced tool choice", first["tool_choice"])
	}
}

func TestUnavailableWithoutKey(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "ai", Filter: "capabilities",
		Definition: component.Definition{ID: anthropic.ID, Mode: component.ModeInProc, Factory: anthropic.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
