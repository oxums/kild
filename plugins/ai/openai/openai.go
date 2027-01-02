// Package openai is ai/openai: OpenAI's models through the Responses API by
// default, or any OpenAI-compatible server (Ollama, vLLM, LM Studio,
// llama.cpp, LiteLLM, Azure-style gateways) through Chat Completions with a
// custom API URL. Several instances may run side by side, each with its own
// URL, key and models.
//
// Why Responses for OpenAI itself: OpenAI's guides (developers.openai.com,
// "Reasoning models" and "Migrate to the Responses API") say current GPT
// models need it for tool calling, Chat Completions refuses tools with
// reasoning effort above none since GPT-5.4, and reasoning items must be
// replayed between turns, which only Responses returns. Compatible servers
// speak Chat Completions, so "api" switches the wire per instance.
//
// Web search is OpenAI's built-in web_search tool, on the Responses API only
// (developers.openai.com/api/docs/guides/tools-web-search: Chat Completions
// searches only with dedicated search models).
package openai

import (
	"net/http"
	"slices"
	"strings"

	aiv1 "github.com/oxums/kild/gen/kild/ai/v1"
	"github.com/oxums/kild/plugins/ai/internal/chat"
	"github.com/oxums/kild/plugins/ai/internal/kit"
	sdk "github.com/oxums/kild/sdk/go"
)

const ID = "ai/openai"

// Builtin is the fallback model list (developers.openai.com/api/docs/models,
// December 2026), used when the API cannot be listed. GET /models gives no
// levels or sizes, so live entries with these ids take theirs from here.
// Prices are not here: Kild adds them from models.dev (D120).
var Builtin = []kit.Model{
	{ID: "gpt-6.3-astra", Name: "GPT-6.3 Astra", Context: 1_050_000, MaxOut: 128_000, Effort: []string{"low", "medium", "high", "xhigh", "max"}, Inputs: kit.Multimodal},
	{ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol", Context: 1_050_000, MaxOut: 128_000, Effort: []string{"low", "medium", "high", "xhigh", "max"}, Inputs: kit.Multimodal},
	{ID: "gpt-6.1-terra", Name: "GPT-6.1 Terra", Context: 1_050_000, MaxOut: 128_000, Effort: []string{"none", "low", "medium", "high", "xhigh", "max"}, Inputs: kit.Multimodal},
	{ID: "gpt-6-luna", Name: "GPT-6 Luna", Context: 1_050_000, MaxOut: 128_000, Effort: []string{"none", "low", "medium", "high", "xhigh", "max"}, Inputs: kit.Multimodal},
}

// HideModels hides what cannot chat with tools from the live list.
const HideModels = `embed|tts|whisper|dall-e|image|audio|realtime|transcri|moderation|davinci|babbage|sora|live|voice`

func ptr[T any](v T) *T { return &v }

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "OpenAI",
  "properties": {
    "baseUrl": {"type": "string", "default": "https://api.openai.com/v1", "pattern": "^(https?|kild)://", "title": "API URL",
      "description": "Up to and including /v1. OpenAI: https://api.openai.com/v1. Any OpenAI-compatible server works too (Ollama http://localhost:11434/v1, vLLM http://HOST:8000/v1, LM Studio http://localhost:1234/v1); set API to Chat Completions for those. A service of Kild: kild://ENVIRONMENT/SERVICE:PORT/v1 with their ids, which Use as Kild's assistant in its menu fills in.",
      "x-ui": {"group": "Connection", "order": 1, "widget": "url"}},
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API key", "x-action": "test",
      "description": "Sent as a Bearer token (platform.openai.com → API keys). Stored sealed. Local servers usually need none. People can also bring their own key in Settings → AI.",
      "x-ui": {"group": "Connection", "order": 2, "widget": "password"}},
    "api": {"type": "string", "default": "responses", "enum": ["responses", "chat-completions"], "title": "API",
      "description": "Responses: OpenAI's own API (tools with reasoning, replayed reasoning, exact token counts). Chat Completions: what compatible servers speak.",
      "x-ui": {"group": "Connection", "order": 3, "widget": "radio"}},
    "organization": {"type": "string", "default": "", "title": "Organization",
      "description": "Sent as OpenAI-Organization, for keys that belong to several organizations. Empty: the key's default.", "x-ui": {"group": "Connection", "order": 4, "advanced": true}},
    "project": {"type": "string", "default": "", "title": "Project",
      "description": "Sent as OpenAI-Project. Empty: the key's default project.", "x-ui": {"group": "Connection", "order": 5, "advanced": true}},
    "headers": {"type": "array", "default": [], "title": "Extra headers",
      "items": {"type": "object", "properties": {"name": {"type": "string"}, "value": {"type": "string"}}, "required": ["name"]},
      "description": "Added to every request, e.g. for a gateway.", "x-ui": {"group": "Connection", "order": 6, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 5, "maximum": 3600, "title": "Turn timeout",
      "description": "The longest one model turn may take, streaming included.", "x-ui": {"group": "Connection", "order": 7, "unit": "s", "advanced": true}},
    "maxRetries": {"type": "integer", "default": 2, "minimum": 0, "maximum": 10, "title": "Retries",
      "description": "Retries of rate-limited (429) or failing (5xx) requests, waiting Retry-After or backing off.", "x-ui": {"group": "Connection", "order": 8, "advanced": true}},
    "retryBackoffMs": {"type": "integer", "default": 1000, "minimum": 50, "maximum": 60000, "title": "First retry wait",
      "description": "Doubled on each retry.", "x-ui": {"group": "Connection", "order": 9, "unit": "ms", "advanced": true}},
    "defaultModel": {"type": "string", "default": "gpt-6.3-astra", "title": "Default model",
      "description": "Used when the assistant or a coding task names no model. Pick from the list or type any model the server knows.",
      "x-options": {"rpc": "models", "dependsOn": ["baseUrl", "apiKey", "api", "organization", "project"]}, "x-ui": {"group": "Models", "order": 10}},
    "listModels": {"type": "boolean", "default": true, "title": "List models live",
      "description": "Ask GET /models for the models this key may use. Turn off for servers without it; the configured or built-in list is used.", "x-ui": {"group": "Models", "order": 11}},
    "models": {"type": "array", "title": "Models offered", "default": [],
      "items": {"type": "object", "properties": {"id": {"type": "string"}, "name": {"type": "string"},
        "contextTokens": {"type": "integer", "minimum": 1}, "maxOutputTokens": {"type": "integer", "minimum": 1},
        "effortLevels": {"type": "array", "items": {"type": "string"}}}, "required": ["id"]},
      "description": "Empty: the live list (or GPT-6.3 Astra, 6.2 Sol, 6.1 Terra, 6 Luna). Set: exactly these, unless Only when listing fails is on.", "x-ui": {"group": "Models", "order": 12, "advanced": true}},
    "modelsFallback": {"type": "boolean", "default": false, "title": "Only when listing fails",
      "description": "On: the live list is offered, and Models offered only stands in when it can't be had (listing off, or the server has no GET /models). Off: exactly the models in Models offered.", "x-ui": {"group": "Models", "order": 12.5, "advanced": true}},
    "hideModels": {"type": "string", "default": "embed|tts|whisper|dall-e|image|audio|realtime|transcri|moderation|davinci|babbage|sora|live|voice", "title": "Hide models matching",
      "description": "A regular expression: live-listed models whose id matches are not offered (they cannot chat with tools).", "x-ui": {"group": "Models", "order": 13, "advanced": true}},
    "modelCacheMinutes": {"type": "integer", "default": 60, "minimum": 1, "maximum": 10080, "title": "Model list cache",
      "description": "How long a live model list is reused before it is asked again (in the background).", "x-ui": {"group": "Models", "order": 14, "unit": "min", "advanced": true}},
    "listTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 300, "title": "Model list timeout",
      "x-ui": {"group": "Models", "order": 15, "unit": "s", "advanced": true}},
    "showPricing": {"type": "boolean", "default": true, "title": "Show prices",
      "description": "Show each model's price per million tokens in the model picker, from models.dev (Settings → AI → Refresh prices), for OpenAI and the compatible providers it knows.", "x-ui": {"group": "Models", "order": 15.5, "advanced": true}},
    "contextTokens": {"type": "integer", "default": 128000, "minimum": 1024, "maximum": 100000000, "title": "Context of unknown models",
      "description": "The context size assumed for models whose size nobody states.", "x-ui": {"group": "Models", "order": 16, "unit": "tokens", "advanced": true}},
    "maxTokens": {"type": "integer", "default": 32000, "minimum": 64, "maximum": 1000000, "title": "Longest reply",
      "description": "Output tokens of each turn (reasoning included) when the caller sets none.", "x-ui": {"group": "Generation", "order": 20, "unit": "tokens"}},
    "maxTokensField": {"type": "string", "default": "max_completion_tokens", "enum": ["max_completion_tokens", "max_tokens"], "title": "Longest-reply field",
      "description": "Chat Completions only: OpenAI takes max_completion_tokens; many compatible servers want max_tokens.", "x-ui": {"group": "Generation", "order": 21, "advanced": true}},
    "reasoningEffort": {"type": "boolean", "default": true, "title": "Send reasoning effort",
      "description": "Pass the effort to the model (reasoning.effort, or reasoning_effort on Chat Completions). Turn off for servers that refuse it.", "x-ui": {"group": "Generation", "order": 22}},
    "effort": {"type": "string", "default": "", "enum": ["", "none", "minimal", "low", "medium", "high", "xhigh", "max"], "title": "Effort",
      "description": "How hard the model thinks when the caller sets none. Empty: the model's own default. Mapped to the nearest level the model has.", "x-ui": {"group": "Generation", "order": 23}},
    "effortLevels": {"type": "array", "items": {"type": "string"}, "default": ["none", "minimal", "low", "medium", "high", "xhigh", "max"], "title": "Effort levels of unknown models",
      "description": "Levels offered for models whose levels nobody states, lowest first.", "x-ui": {"group": "Generation", "order": 24, "widget": "tags", "advanced": true}},
    "includeUsage": {"type": "boolean", "default": true, "title": "Ask for usage",
      "description": "Chat Completions: stream_options.include_usage, for token accounting. Turn off for servers that refuse it.", "x-ui": {"group": "Generation", "order": 25, "advanced": true}},
    "includeReasoning": {"type": "boolean", "default": true, "title": "Keep encrypted reasoning",
      "description": "Responses: ask for reasoning.encrypted_content so reasoning carries across turns without storing anything at OpenAI.", "x-ui": {"group": "Generation", "order": 26, "advanced": true}},
    "store": {"type": "boolean", "default": false, "title": "Store responses at OpenAI",
      "description": "Responses: let OpenAI keep responses (store true). Off: Kild keeps the history and OpenAI stores nothing.", "x-ui": {"group": "Generation", "order": 27, "advanced": true}},
    "promptCacheKey": {"type": "boolean", "default": true, "title": "Prompt cache key",
      "description": "Send prompt_cache_key, a short hash of the system prompt and tools, so turns that share them hit the same prompt cache (cheaper, faster). Turn off for compatible servers that refuse unknown fields.", "x-ui": {"group": "Generation", "order": 28, "advanced": true}},
    "promptCacheRetention": {"type": "string", "default": "", "enum": ["", "in_memory", "24h"], "title": "Prompt cache retention",
      "description": "prompt_cache_retention. Empty: not sent, the model's default. in_memory: minutes, in memory. 24h: kept up to a day, on gpt-5.5, gpt-5.4, gpt-5.1, gpt-5 and gpt-4.1 (other models may refuse it).", "x-ui": {"group": "Generation", "order": 29, "advanced": true}}
  }
}`)

// Spec is ai/openai; legacy aliases reuse it with other defaults.
func Spec() *chat.Spec {
	return &chat.Spec{
		Info: sdk.Info{
			ID: ID, Kind: "ai", Version: "0.2.0", DisplayName: "OpenAI", Icon: "svgl:openai",
			Description: "GPT models through the Responses API, or any OpenAI-compatible server (Ollama, vLLM, LM Studio, LiteLLM) with a custom API URL.",
			DocsURL:     "docs/10-functions-sandboxes-ai.md#model-providers",
			Contracts:   map[string][]string{"ai": {"1.0"}}, InstanceSchema: instanceSchema, ConfigVersion: 2, LiveReload: true,
		},
		Provider: "openai", Name: "OpenAI", BillingURL: "https://platform.openai.com/settings/organization/billing",
		Defaults: chat.Config{BaseURL: "https://api.openai.com/v1", API: chat.Responses, DefaultModel: "gpt-6.3-astra",
			ListModels: ptr(true), ModelCacheMinutes: 60, HideModels: ptr(HideModels), ContextTokens: 128_000, MaxTokens: 32_000,
			MaxTokensField: "max_completion_tokens", ReasoningEffort: ptr(true), EffortLevels: kit.Scale, IncludeUsage: ptr(true),
			IncludeReasoning: ptr(true), RequestTimeoutSecs: 600, ListTimeoutSecs: 15, MaxRetries: ptr(2), RetryBackoffMs: 1000, ShowPricing: ptr(true), PromptCacheKey: ptr(true)},
		Builtin:  Builtin,
		NeedsKey: func(c *chat.Config) bool { return strings.Contains(c.BaseURL, "api.openai.com") },
		Header: func(c *chat.Config, r *http.Request) {
			if c.Organization != "" {
				r.Header.Set("OpenAI-Organization", c.Organization)
			}
			if c.Project != "" {
				r.Header.Set("OpenAI-Project", c.Project)
			}
		},
		PromptCache: true,
		CacheKey:    true,
		WebSearch:   webSearch,
		// Fast mode (developers.openai.com/api/docs/guides/priority-processing);
		// "priority" and "fast" mean the same, the older name is known to more
		// models and to compatible servers.
		Fast:    func(_ *chat.Config, b map[string]any) { b["service_tier"] = "priority" },
		Migrate: Migrate,
	}
}

// webSearch adds the web_search tool, last, on the Responses API (OpenAI and
// the gateways that speak it; a server without the tool refuses the request,
// and ai.web_search.enabled turns it off). max_uses is max_tool_calls, which
// caps built-in tool calls per response.
func webSearch(c *chat.Config, _ string, ws *aiv1.WebSearch, body map[string]any) bool {
	if c.API != chat.Responses {
		return false
	}
	tool := map[string]any{"type": "web_search"}
	if len(ws.AllowedDomains) > 0 {
		tool["filters"] = map[string]any{"allowed_domains": slices.Clone(ws.AllowedDomains)}
	} else if len(ws.BlockedDomains) > 0 {
		tool["filters"] = map[string]any{"blocked_domains": slices.Clone(ws.BlockedDomains)}
	}
	tools, _ := body["tools"].([]map[string]any)
	body["tools"] = append(tools, tool)
	if _, ok := body["tool_choice"]; !ok {
		body["tool_choice"] = "auto"
	}
	if ws.MaxUses > 0 {
		body["max_tool_calls"] = ws.MaxUses
	}
	return true
}

// New is the Factory.
var New = chat.Factory(Spec())

func init() { sdk.Register(ID, New) }
