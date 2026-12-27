// Package openrouter is ai/openrouter: hundreds of models from many
// providers through OpenRouter's OpenAI-compatible Chat Completions API
// (https://openrouter.ai/api/v1), per openrouter.ai/docs:
//   - models are listed live from GET /models?supported_parameters=tools
//     (only models that take tools are offered), with context_length,
//     top_provider.max_completion_tokens, pricing and reasoning.supported_efforts;
//   - effort goes as the unified reasoning: {effort}, and the streamed
//     reasoning_details are replayed unchanged on the next turn;
//   - provider routing (order, allow_fallbacks, sort, data_collection,
//     require_parameters) and model fallbacks (models) are instance settings;
//   - app attribution: HTTP-Referer and X-OpenRouter-Title (plus the legacy X-Title);
//   - usage is always in the last chunk (usage: {include} is deprecated);
//   - prompt caching (openrouter.ai/docs/features/prompt-caching): anthropic/*
//     models get top-level cache_control, and prompt_cache_key (a hash of the
//     system prompt and tools) keeps turns on the same provider's cache;
//   - GET /key proves the key (the model list is public);
//   - fast requests ask for the priority service tier and the provider with
//     the highest throughput, what the :nitro suffix does
//     (openrouter.ai/docs/guides/features/service-tiers); where no provider has
//     a priority tier, the request runs and costs as usual;
//   - web search is the openrouter:web_search server tool
//     (openrouter.ai/docs/guides/features/server-tools/web-search, which
//     replaces the deprecated web plugin and :online), on every model: native
//     search where the model's provider has one, Exa otherwise.
package openrouter

import (
	"net/http"
	"slices"
	"strings"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/chat"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "ai/openrouter"

// Builtin is the fallback list when the model list cannot be had.
var Builtin = []kit.Model{
	{ID: "anthropic/claude-sonnet-5.5", Name: "Anthropic: Claude Sonnet 5.5", Context: 1_000_000, MaxOut: 128_000, Inputs: kit.Multimodal},
	{ID: "anthropic/claude-opus-5.5", Name: "Anthropic: Claude Opus 5.5", Context: 1_000_000, MaxOut: 128_000, Inputs: kit.Multimodal},
	{ID: "openai/gpt-6.3-astra", Name: "OpenAI: GPT-6.3 Astra", Context: 1_050_000, MaxOut: 128_000, Inputs: kit.Multimodal},
	{ID: "google/gemini-4-hydrogen", Name: "Google: Gemini 4 Hydrogen", Context: 1_048_576, MaxOut: 65_536, Inputs: kit.Multimodal},
}

func ptr[T any](v T) *T { return &v }

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "OpenRouter",
  "properties": {
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API key", "x-action": "test",
      "description": "An OpenRouter key (openrouter.ai/keys). Stored sealed. People can also bring their own key in Settings → AI.",
      "x-ui": {"group": "Connection", "order": 1, "widget": "password"}},
    "baseUrl": {"type": "string", "default": "https://openrouter.ai/api/v1", "pattern": "^https?://", "title": "API URL",
      "description": "Up to and including /api/v1.", "x-ui": {"group": "Connection", "order": 2, "widget": "url"}},
    "appUrl": {"type": "string", "default": "https://github.com/oxums/kild", "title": "App URL",
      "description": "Sent as HTTP-Referer: who the requests come from in OpenRouter's rankings and your activity. Empty: not sent.", "x-ui": {"group": "Connection", "order": 3, "widget": "url", "advanced": true}},
    "appName": {"type": "string", "default": "Kild", "title": "App name",
      "description": "Sent as X-OpenRouter-Title (and X-Title). Empty: not sent.", "x-ui": {"group": "Connection", "order": 4, "advanced": true}},
    "headers": {"type": "array", "default": [], "title": "Extra headers",
      "items": {"type": "object", "properties": {"name": {"type": "string"}, "value": {"type": "string"}}, "required": ["name"]},
      "x-ui": {"group": "Connection", "order": 5, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 5, "maximum": 3600, "title": "Turn timeout",
      "x-ui": {"group": "Connection", "order": 6, "unit": "s", "advanced": true}},
    "maxRetries": {"type": "integer", "default": 2, "minimum": 0, "maximum": 10, "title": "Retries",
      "description": "Retries of rate-limited (429) or failing (5xx) requests, waiting Retry-After or backing off.", "x-ui": {"group": "Connection", "order": 7, "advanced": true}},
    "retryBackoffMs": {"type": "integer", "default": 1000, "minimum": 50, "maximum": 60000, "title": "First retry wait",
      "description": "Doubled on each retry.", "x-ui": {"group": "Connection", "order": 8, "unit": "ms", "advanced": true}},
    "defaultModel": {"type": "string", "default": "anthropic/claude-sonnet-5.5", "title": "Default model",
      "description": "An OpenRouter model id (provider/model). Pick from the live list or type one.",
      "x-options": {"rpc": "models", "dependsOn": ["baseUrl", "apiKey", "toolsOnly"]}, "x-ui": {"group": "Models", "order": 10}},
    "fallbackModels": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Fallback models",
      "description": "Tried in order when the model is down, rate limited or refuses (OpenRouter's models parameter).", "x-ui": {"group": "Models", "order": 11, "widget": "tags"}},
    "listModels": {"type": "boolean", "default": true, "title": "List models live", "x-ui": {"group": "Models", "order": 12, "advanced": true}},
    "toolsOnly": {"type": "boolean", "default": true, "title": "Only models with tools",
      "description": "Offer only models that support tool calling (the assistant needs tools).", "x-ui": {"group": "Models", "order": 13, "advanced": true}},
    "showPricing": {"type": "boolean", "default": true, "title": "Show prices",
      "description": "Show each model's price per million tokens in the model picker.", "x-ui": {"group": "Models", "order": 14, "advanced": true}},
    "models": {"type": "array", "title": "Models offered", "default": [],
      "items": {"type": "object", "properties": {"id": {"type": "string"}, "name": {"type": "string"},
        "contextTokens": {"type": "integer", "minimum": 1}, "maxOutputTokens": {"type": "integer", "minimum": 1},
        "effortLevels": {"type": "array", "items": {"type": "string"}}}, "required": ["id"]},
      "description": "Empty: every model of the live list. Set: exactly these.", "x-ui": {"group": "Models", "order": 15, "advanced": true}},
    "modelCacheMinutes": {"type": "integer", "default": 60, "minimum": 1, "maximum": 10080, "title": "Model list cache",
      "x-ui": {"group": "Models", "order": 16, "unit": "min", "advanced": true}},
    "listTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 300, "title": "Model list timeout",
      "x-ui": {"group": "Models", "order": 17, "unit": "s", "advanced": true}},
    "contextTokens": {"type": "integer", "default": 128000, "minimum": 1024, "maximum": 100000000, "title": "Context of unknown models",
      "x-ui": {"group": "Models", "order": 18, "unit": "tokens", "advanced": true}},
    "maxTokens": {"type": "integer", "default": 32000, "minimum": 64, "maximum": 1000000, "title": "Longest reply",
      "description": "max_tokens of each turn (reasoning included) when the caller sets none.", "x-ui": {"group": "Generation", "order": 20, "unit": "tokens"}},
    "reasoningEffort": {"type": "boolean", "default": true, "title": "Send reasoning effort",
      "description": "Pass the effort as reasoning.effort to models that reason.", "x-ui": {"group": "Generation", "order": 21}},
    "effort": {"type": "string", "default": "", "enum": ["", "none", "minimal", "low", "medium", "high", "xhigh", "max"], "title": "Effort",
      "description": "How hard models think when the caller sets none. Empty: each model's default. Mapped to the nearest level the model has.", "x-ui": {"group": "Generation", "order": 22}},
    "effortLevels": {"type": "array", "items": {"type": "string"}, "default": ["none", "minimal", "low", "medium", "high", "xhigh", "max"], "title": "Effort levels of unknown models",
      "x-ui": {"group": "Generation", "order": 23, "widget": "tags", "advanced": true}},
    "promptCaching": {"type": "boolean", "default": true, "title": "Prompt caching for Claude",
      "description": "Send cache_control on anthropic/* models so the tools, system prompt and conversation prefix are cached between turns (cheaper, faster). Other providers cache on their own.", "x-ui": {"group": "Generation", "order": 24, "advanced": true}},
    "promptCacheKey": {"type": "boolean", "default": true, "title": "Prompt cache key",
      "description": "Send prompt_cache_key, a short hash of the system prompt and tools, which OpenRouter uses to route turns that share them to the same provider and its cache.", "x-ui": {"group": "Generation", "order": 25, "advanced": true}},
    "providerOrder": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Provider order",
      "description": "Provider slugs to try first, in order (e.g. anthropic, openai, google-vertex). Empty: OpenRouter's load balancing.", "x-ui": {"group": "Routing", "order": 30, "widget": "tags"}},
    "allowFallbacks": {"type": "boolean", "default": true, "title": "Allow other providers",
      "description": "When the preferred providers are down, let OpenRouter use others.", "x-ui": {"group": "Routing", "order": 31}},
    "providerSort": {"type": "string", "default": "", "enum": ["", "price", "throughput", "latency"], "title": "Prefer",
      "description": "Sort providers by lowest price, highest throughput or lowest latency. Empty: OpenRouter's default balance.", "x-ui": {"group": "Routing", "order": 32}},
    "dataCollection": {"type": "string", "default": "allow", "enum": ["allow", "deny"], "title": "Providers that store data",
      "description": "deny: only providers that do not collect or train on your prompts.", "x-ui": {"group": "Routing", "order": 33, "widget": "radio"}},
    "requireParameters": {"type": "boolean", "default": false, "title": "Require full parameter support",
      "description": "Only use providers that support every parameter sent (tools, reasoning).", "x-ui": {"group": "Routing", "order": 34, "advanced": true}}
  }
}`)

// Spec is ai/openrouter.
func Spec() *chat.Spec {
	return &chat.Spec{
		Info: sdk.Info{
			ID: ID, Kind: "ai", Version: "0.1.0", DisplayName: "OpenRouter", Icon: "svgl:openrouter",
			Description: "Hundreds of models from every major lab through one key, with provider routing, fallbacks and per-model prices.",
			DocsURL:     "docs/10-functions-sandboxes-ai.md#model-providers",
			Contracts:   map[string][]string{"ai": {"1.0"}}, InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Provider: "openrouter", Name: "OpenRouter", BillingURL: "https://openrouter.ai/settings/credits",
		Defaults: chat.Config{BaseURL: "https://openrouter.ai/api/v1", API: chat.ChatAPI, DefaultModel: "anthropic/claude-sonnet-5.5",
			ListModels: ptr(true), ModelCacheMinutes: 60, ContextTokens: 128_000, MaxTokens: 32_000, MaxTokensField: "max_tokens",
			ReasoningEffort: ptr(true), EffortLevels: kit.Scale, IncludeUsage: ptr(true), IncludeReasoning: ptr(false), RequestTimeoutSecs: 600,
			ListTimeoutSecs: 15, MaxRetries: ptr(2), RetryBackoffMs: 1000, AppURL: "https://github.com/oxums/kild", AppName: ptr("Kild"),
			ToolsOnly: ptr(true), ShowPricing: ptr(true), AllowFallbacks: ptr(true), DataCollection: "allow",
			PromptCaching: ptr(true), PromptCacheKey: ptr(true)},
		Builtin:  Builtin,
		NeedsKey: func(*chat.Config) bool { return true },
		CheckKey: true,
		Header: func(c *chat.Config, r *http.Request) {
			if c.AppURL != "" {
				r.Header.Set("HTTP-Referer", c.AppURL)
			}
			if c.AppName != nil && *c.AppName != "" {
				r.Header.Set("X-OpenRouter-Title", *c.AppName)
				r.Header.Set("X-Title", *c.AppName)
			}
		},
		ListQuery: func(c *chat.Config) string {
			if *c.ToolsOnly {
				return "?supported_parameters=tools"
			}
			return ""
		},
		Body:        body,
		PromptCache: true,
		CacheKey:    true,
		WebSearch:   webSearch,
		Fast:        fast,
	}
}

// fast asks for the priority tier and the quickest provider, unless the
// instance has an order of its own.
func fast(c *chat.Config, b map[string]any) {
	b["service_tier"] = "priority"
	if c.ProviderSort != "" || len(c.ProviderOrder) > 0 {
		return
	}
	p, _ := b["provider"].(map[string]any)
	if p == nil {
		p = map[string]any{}
		b["provider"] = p
	}
	p["sort"] = "throughput"
}

// webSearch adds the openrouter:web_search server tool, last.
func webSearch(_ *chat.Config, _ string, ws *aiv1.WebSearch, b map[string]any) bool {
	p := map[string]any{}
	if ws.MaxUses > 0 {
		p["max_uses"] = ws.MaxUses
	}
	if len(ws.AllowedDomains) > 0 {
		p["allowed_domains"] = slices.Clone(ws.AllowedDomains)
	} else if len(ws.BlockedDomains) > 0 {
		p["excluded_domains"] = slices.Clone(ws.BlockedDomains)
	}
	tool := map[string]any{"type": "openrouter:web_search"}
	if len(p) > 0 {
		tool["parameters"] = p
	}
	tools, _ := b["tools"].([]map[string]any)
	b["tools"] = append(tools, tool)
	if _, ok := b["tool_choice"]; !ok {
		b["tool_choice"] = "auto"
	}
	return true
}

// body adds OpenRouter's request extras to a Chat Completions body.
func body(c *chat.Config, model string, b map[string]any) {
	if e, ok := b["reasoning_effort"]; ok {
		delete(b, "reasoning_effort")
		b["reasoning"] = map[string]any{"effort": e}
	}
	if *c.PromptCaching && strings.HasPrefix(model, "anthropic/") {
		b["cache_control"] = map[string]any{"type": "ephemeral"}
	}
	if len(c.FallbackModels) > 0 {
		models := []string{model}
		for _, m := range c.FallbackModels {
			if m != "" && !slices.Contains(models, m) {
				models = append(models, m)
			}
		}
		b["models"] = models
	}
	p := map[string]any{}
	if len(c.ProviderOrder) > 0 {
		p["order"] = c.ProviderOrder
	}
	if !*c.AllowFallbacks {
		p["allow_fallbacks"] = false
	}
	if c.ProviderSort != "" {
		p["sort"] = c.ProviderSort
	}
	if c.DataCollection == "deny" {
		p["data_collection"] = "deny"
	}
	if c.RequireParameters {
		p["require_parameters"] = true
	}
	if len(p) > 0 {
		b["provider"] = p
	}
}

// New is the Factory.
var New = chat.Factory(Spec())

func init() { sdk.Register(ID, New) }
