package gemini_test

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
	"github.com/lu2000luk/kild/plugins/ai/gemini"
	"github.com/lu2000luk/kild/plugins/ai/internal/aitest"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator stands in for the Gemini API: paged GET /v1beta/models,
// streamGenerateContent?alt=sse with text parts, a trailing signature part
// and function calls carrying an id and a thought signature, and
// countTokens. A turn after a function call is refused unless the call part
// came back with its signature and the response with the call's id, as the
// API does. No real model is called.
type emulator struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-goog-api-key") != "test-key" {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`))
		return
	}
	if r.URL.Path == "/v1beta/models" {
		if r.URL.Query().Get("pageToken") == "p2" {
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-4-carbon","displayName":"Gemini 4 Carbon","inputTokenLimit":1048576,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent","countTokens"],"thinking":true},
			 {"name":"models/gemini-x-exp","displayName":"Gemini X Exp","inputTokenLimit":32768,"outputTokenLimit":8192,"supportedGenerationMethods":["generateContent"],"thinking":false}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-embedding-2","supportedGenerationMethods":["embedContent"]},
		 {"name":"models/gemini-4-hydrogen","displayName":"Gemini 4 Hydrogen","inputTokenLimit":1048576,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent","countTokens"],"thinking":true}],"nextPageToken":"p2"}`))
		return
	}
	model, method, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1beta/models/"), ":")
	if model != "gemini-4-hydrogen" && model != "gemini-4-carbon" {
		w.WriteHeader(404)
		_, _ = fmt.Fprintf(w, `{"error":{"code":404,"message":"models/%s is not found for API version v1beta, or is not supported for generateContent.","status":"NOT_FOUND"}}`, model)
		return
	}
	if method == "countTokens" {
		_, _ = w.Write([]byte(`{"totalTokens":42}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	e.mu.Lock()
	e.bodies = append(e.bodies, body)
	e.mu.Unlock()
	contents, _ := body["contents"].([]any)
	last, _ := json.Marshal(contents[len(contents)-1])
	text, call := "Hello there!", false
	switch {
	case strings.Contains(string(last), "functionResponse"):
		prev, _ := json.Marshal(contents[len(contents)-2])
		if !strings.Contains(string(prev), `"thoughtSignature":"sig-g1"`) || !strings.Contains(string(last), `"id":"fc-1"`) || !strings.Contains(string(last), `"name":"get_time"`) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Function call is missing a thought_signature","status":"INVALID_ARGUMENT"}}`))
			return
		}
		text = "It is noon."
	case body["tools"] != nil && strings.Contains(fmt.Sprint(contents[0]), "get_time"):
		text, call = "Checking.", true
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(parts, finish string) {
		aitest.SSE(w, "", `{"candidates":[{"content":{"role":"model","parts":[`+parts+`]}`+finish+`}],"modelVersion":"`+model+`-001"}`)
	}
	for _, p := range strings.SplitAfter(text, " ") {
		b, _ := json.Marshal(p)
		send(`{"text":`+string(b)+`}`, "")
	}
	if call {
		send(`{"functionCall":{"id":"fc-1","name":"get_time","args":{"zone":"UTC"}},"thoughtSignature":"sig-g1"}`, `,"finishReason":"STOP"`)
	} else {
		send(`{"text":"","thoughtSignature":"sig-t"}`, `,"finishReason":"STOP"`)
	}
	aitest.SSE(w, "", `{"candidates":[],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":4,"thoughtsTokenCount":3,"cachedContentTokenCount":5}}`)
}

func setup(t *testing.T) (*emulator, string) {
	em := &emulator{}
	srv := httptest.NewServer(em)
	t.Cleanup(srv.Close)
	return em, srv.URL + "/v1beta"
}

func TestConformance(t *testing.T) {
	_, base := setup(t)
	raw, _ := json.Marshal(map[string]any{"apiKey": "test-key", "baseUrl": base, "maxRetries": 0})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "ai", Config: raw,
		Definition: component.Definition{ID: gemini.ID, Mode: component.ModeInProc, Factory: gemini.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestModelsThinkingAndSignatures(t *testing.T) {
	em, base := setup(t)
	c, p := aitest.Start(t, gemini.New, map[string]any{"apiKey": "test-key", "baseUrl": base, "maxRetries": 0, "safetyThreshold": "BLOCK_ONLY_HIGH"})

	caps := aitest.Caps(t, c, true, "")
	if !caps.Available || !caps.ModelsLive || fmt.Sprint(modelIDs(caps)) != "[gemini-4-hydrogen gemini-4-carbon gemini-x-exp]" {
		t.Fatalf("refresh (two pages, embedding hidden): %v", caps)
	}
	if fmt.Sprint(caps.EffortLevels) != "[low medium high xhigh]" || !caps.ExactTokenCount {
		t.Errorf("caps: %v", caps)
	}
	// Per model: Carbon has its own levels; the experimental one says it cannot think.
	if m := caps.Models[1]; fmt.Sprint(m.EffortLevels) != "[low medium high]" || m.Note != "" {
		t.Errorf("gemini-4-carbon: %v", m)
	}
	if m := caps.Models[2]; len(m.EffortLevels) != 0 || m.Note != "experimental" || m.ContextTokens != 32768 {
		t.Errorf("gemini-x-exp: %v", m)
	}

	out, err := aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, Effort: "max"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "Hello there!" || out.Done.Usage.OutputTokens != 7 || out.Done.Usage.CacheReadTokens != 5 {
		t.Errorf("turn: %q %v", out.Text, out.Done)
	}
	b := em.bodies[len(em.bodies)-1]
	gen, _ := b["generationConfig"].(map[string]any)
	if fmt.Sprint(gen["thinkingConfig"]) != "map[thinkingLevel:XHIGH]" || b["safetySettings"] == nil {
		t.Errorf("max on Gemini 4 Hydrogen: %v; safety %v", gen, b["safetySettings"])
	}
	// The text part's trailing signature is replayed on the one merged part.
	next := []*aiv1.Message{aitest.User("hi"), out.Done.Message, aitest.User("again")}
	if _, err := aitest.Stream(c, &aiv1.StreamRequest{Model: "gemini-4-carbon", Messages: next, Effort: "max"}); err != nil {
		t.Fatal(err)
	}
	b = em.bodies[len(em.bodies)-1]
	raw, _ := json.Marshal(b["contents"])
	if !strings.Contains(string(raw), `{"text":"Hello there!","thoughtSignature":"sig-t"}`) {
		t.Errorf("replayed history %s: want the text part whole with its signature", raw)
	}
	if gen, _ := b["generationConfig"].(map[string]any); fmt.Sprint(gen["thinkingConfig"]) != "map[thinkingLevel:HIGH]" {
		t.Errorf("max on Gemini 4 Carbon (low…high): %v", gen)
	}

	_, err = aitest.Stream(c, &aiv1.StreamRequest{Messages: []*aiv1.Message{aitest.User("hi")}, ApiKey: "AIza-wrong"})
	if err == nil || !strings.Contains(err.Error(), "refused the API key") || strings.Contains(err.Error(), "AIza-wrong") {
		t.Errorf("bad key: %v", err)
	}
	res := p.Test(context.Background(), []byte(`{"apiKey":"nope","baseUrl":"`+base+`"}`))
	if res.Ok || res.Steps[1].Name != "API key accepted" || res.Steps[1].Ok {
		t.Errorf("test with a bad key: %v", res)
	}
}

func modelIDs(c *aiv1.Capabilities) []string {
	var out []string
	for _, m := range c.Models {
		out = append(out, m.Id)
	}
	return out
}
