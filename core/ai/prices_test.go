package ai_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// catalog is a trimmed models.dev api.json: providers by id, models with cost
// per million tokens, plus entries the parser must skip without losing the rest.
const catalog = `{
 "anthropic": {"id":"anthropic","name":"Anthropic","npm":"@ai-sdk/anthropic","models":{
   "claude-opus-5-5":{"id":"claude-opus-5-5","name":"Claude Opus 5.5","limit":{"context":1000000,"output":128000},"cost":{"input":4,"output":20,"cache_read":0.2,"cache_write":5}},
   "claude-old":{"id":"claude-old","name":"Claude Old","cost":{"input":1,"output":5}}}},
 "openai": {"id":"openai","name":"OpenAI","models":{
   "gpt-6.3-astra":{"id":"gpt-6.3-astra","name":"GPT-6.3 Astra","cost":{"input":8,"output":40,"tiers":[{"input":16}]}},
   "text-embedding-3-large":{"id":"text-embedding-3-large","cost":{"input":0.13}}}},
 "openrouter": {"id":"openrouter","api":"https://openrouter.ai/api/v1","models":{
   "anthropic/claude-opus-5.5":{"name":"Anthropic: Claude Opus 5.5","cost":{"input":4.5,"output":21}}}},
 "deepseek": {"id":"deepseek","api":"https://api.deepseek.com","npm":"@ai-sdk/openai-compatible","models":{
   "deepseek-v4-flash":{"name":"DeepSeek V4 Flash","cost":{"input":0.15,"output":0.6}}}},
 "lmstudio": {"id":"lmstudio","api":"http://127.0.0.1:1234/v1","models":{"qwen/qwen3-coder-30b":{"name":"Qwen3 Coder 30B","cost":{"input":0,"output":0}}}},
 "broken": {"id":"broken","models":{"x":{"cost":{"input":"cheap","output":1}}}},
 "odd": "not a provider"
}`

func newPrices(t *testing.T, body string) (*ai.Prices, *atomic.Int32, context.Context) {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_test")
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hits := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if body == "" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "ai.prices.url", srv.URL+"/api.json", ""); err != nil {
		t.Fatal(err)
	}
	return &ai.Prices{Config: cfg, Store: st, Log: slog.New(slog.DiscardHandler)}, hits, ctx
}

func capsOf(ids ...string) *aiv1.Capabilities {
	c := &aiv1.Capabilities{}
	for _, id := range ids {
		c.Models = append(c.Models, &aiv1.Model{Id: id, DisplayName: id})
	}
	return c
}

func notes(c *aiv1.Capabilities) []string {
	var out []string
	for _, m := range c.Models {
		out = append(out, m.Note)
	}
	return out
}

func TestPricesFetchStoreAndAnnotate(t *testing.T) {
	p, hits, ctx := newPrices(t, catalog)
	if st := p.Status(); st.FetchedAt != nil || !strings.HasSuffix(st.Source, "/api.json") {
		t.Fatalf("before the first fetch: %+v", st)
	}
	st, err := p.Refresh(ctx)
	if err != nil || st.FetchedAt == nil || st.Providers != 5 || st.Models != 6 || st.Error != "" {
		t.Fatalf("refresh: %+v %v", st, err)
	}

	// Anthropic with no base URL set: by component; the lifecycle word stays, the name fills in.
	c := capsOf("claude-opus-5-5", "claude-old", "claude-unknown")
	c.Models[1].Note = "deprecated"
	p.Annotate("ai/anthropic", nil, c)
	if got := strings.Join(notes(c), "|"); got != "$4/M in · $20/M out|$1/M in · $5/M out · deprecated|" {
		t.Errorf("anthropic notes: %q", got)
	}
	if c.Models[0].DisplayName != "Claude Opus 5.5" {
		t.Errorf("name fallback: %q", c.Models[0].DisplayName)
	}

	// OpenAI by host; an owner name gives way to the price; an unpriced model gets none.
	c = capsOf("gpt-6.3-astra", "text-embedding-3-large")
	c.Models[0].Note = "system"
	p.Annotate("ai/openai", []byte(`{"baseUrl":"https://api.openai.com/v1"}`), c)
	if got := strings.Join(notes(c), "|"); got != "$8/M in · $40/M out|" {
		t.Errorf("openai notes: %q", got)
	}

	// showPricing off: no notes, names still fill in.
	c = capsOf("gpt-6.3-astra")
	p.Annotate("ai/openai", []byte(`{"showPricing":false}`), c)
	if c.Models[0].Note != "" || c.Models[0].DisplayName != "GPT-6.3 Astra" {
		t.Errorf("showPricing false: %v", c.Models[0])
	}

	// OpenAI-compatible servers by the API URL models.dev gives (path prefix), and local LM Studio by host and port.
	c = capsOf("deepseek-v4-flash")
	p.Annotate("ai/openai", []byte(`{"baseUrl":"https://api.deepseek.com/v1/"}`), c)
	if c.Models[0].Note != "$0.15/M in · $0.6/M out" {
		t.Errorf("deepseek by API URL: %q", c.Models[0].Note)
	}
	c = capsOf("qwen/qwen3-coder-30b")
	p.Annotate("ai/openai", []byte(`{"baseUrl":"http://127.0.0.1:1234/v1"}`), c)
	if c.Models[0].Note != "free" {
		t.Errorf("lm studio: %q", c.Models[0].Note)
	}
	for _, base := range []string{"http://localhost:11434/v1", "http://127.0.0.1:9999/v1", "not a url"} {
		c = capsOf("deepseek-v4-flash")
		p.Annotate("ai/openai", []byte(`{"baseUrl":"`+base+`"}`), c)
		if c.Models[0].Note != "" {
			t.Errorf("%s is no known provider, got %q", base, c.Models[0].Note)
		}
	}

	// OpenRouter: its own live price wins; models.dev's when the list had none.
	c = capsOf("anthropic/claude-opus-5.5", "anthropic/claude-opus-5.5")
	c.Models[0].Note = "$5/M in · $25/M out"
	p.Annotate("ai/openrouter", []byte(`{"baseUrl":"https://openrouter.ai/api/v1"}`), c)
	if got := strings.Join(notes(c), "|"); got != "$5/M in · $25/M out|$4.5/M in · $21/M out" {
		t.Errorf("openrouter notes: %q", got)
	}

	// A drop-in component without a base URL maps to nothing.
	c = capsOf("claude-opus-5-5")
	p.Annotate("ai/fake", nil, c)
	if c.Models[0].Note != "" {
		t.Errorf("ai/fake: %q", c.Models[0].Note)
	}

	// A restart reads the stored catalog instead of fetching again.
	again := &ai.Prices{Config: p.Config, Store: p.Store, Log: p.Log}
	if err := again.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if st := again.Status(); st.FetchedAt == nil || st.Models != 6 || hits.Load() != 1 {
		t.Errorf("after load: %+v, %d fetches", st, hits.Load())
	}
}

func TestPricesFailuresExplainAndKeepOldPrices(t *testing.T) {
	p, _, ctx := newPrices(t, "")
	st, err := p.Refresh(ctx)
	if err == nil || !strings.Contains(st.Error, "503") || !strings.Contains(st.Error, "ai.prices.url") || st.FailedAt == nil || st.FetchedAt != nil {
		t.Fatalf("server down: %+v %v", st, err)
	}
	c := capsOf("claude-opus-5-5")
	p.Annotate("ai/anthropic", nil, c)
	if c.Models[0].Note != "" {
		t.Errorf("no catalog, yet a note: %q", c.Models[0].Note)
	}

	inst := config.Ref{Scope: config.ScopeInstance}
	for _, tc := range []struct{ url, want string }{
		{"", "empty, so model prices are off"},
		{"ftp://example.com/x", "not an http(s) URL"},
		{"http://127.0.0.1:1/api.json", "could not reach"},
	} {
		if err := p.Config.Set(inst, "ai.prices.url", tc.url, ""); err != nil {
			t.Fatal(err)
		}
		if st, _ := p.Refresh(ctx); !strings.Contains(st.Error, tc.want) {
			t.Errorf("%q: %q, want %q", tc.url, st.Error, tc.want)
		}
	}

	for _, tc := range []struct{ body, want string }{
		{`<html>maintenance</html>`, "not models.dev's catalog"},
		{`{"x":{"models":{}}}`, "lists no model prices"},
	} {
		q, _, ctx := newPrices(t, tc.body)
		if st, _ := q.Refresh(ctx); !strings.Contains(st.Error, tc.want) {
			t.Errorf("%s: %q, want %q", tc.body, st.Error, tc.want)
		}
	}

	big, _, ctx := newPrices(t, `{"a":{"models":{"m":{"cost":{"input":1,"output":2}}}},"pad":"`+strings.Repeat("x", 1<<20)+`"}`)
	if err := big.Config.Set(inst, "ai.prices.max_bytes", 1<<20, ""); err != nil {
		t.Fatal(err)
	}
	if st, _ := big.Refresh(ctx); !strings.Contains(st.Error, "ai.prices.max_bytes") {
		t.Errorf("too large: %q", st.Error)
	}

	// A failed refresh keeps the prices fetched before.
	ok, _, ctx := newPrices(t, catalog)
	if _, err := ok.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_ = ok.Config.Set(inst, "ai.prices.url", "http://127.0.0.1:1/api.json", "")
	st, _ = ok.Refresh(ctx)
	c = capsOf("claude-opus-5-5")
	ok.Annotate("ai/anthropic", nil, c)
	if st.Error == "" || st.FetchedAt == nil || c.Models[0].Note == "" {
		t.Errorf("old prices lost after a failed refresh: %+v %q", st, c.Models[0].Note)
	}
}

func TestPriceNote(t *testing.T) {
	for _, tc := range []struct {
		in, out float64
		want    string
	}{{3, 15, "$3/M in · $15/M out"}, {0.1, 0.5, "$0.1/M in · $0.5/M out"}, {0.0241, 1.25, "$0.024/M in · $1.25/M out"}, {0, 0, "free"}} {
		if got := ai.PriceNote(tc.in, tc.out); got != tc.want {
			t.Errorf("%v/%v: %q, want %q", tc.in, tc.out, got, tc.want)
		}
	}
}
