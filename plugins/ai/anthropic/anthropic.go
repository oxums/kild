// Package anthropic is ai/anthropic: Claude through the Messages API, with
// the official Go SDK (github.com/anthropics/anthropic-sdk-go/v2), per
// docs/10 "Model providers" and D105.
//
// Following the Messages API guidance for current models:
//   - every request streams; the turn is accumulated with the SDK's
//     BetaMessage.Accumulate and returned whole in `done`;
//   - thinking is left to the model (Claude 5 models think adaptively; the
//     parameter is omitted) and depth is set with output_config.effort;
//   - tools are sent in the caller's (stable) order and the system prompt is
//     one block, so the prefix stays byte-stable; explicit cache breakpoints
//     (promptCacheTTL, 1h by default) sit on the last tool and the system
//     block, and top-level automatic caching (5m) covers the conversation;
//   - tool choice stays automatic (forced tool choice is refused by current
//     models);
//   - the stop reason is checked before content is read: a refusal is
//     reported with its explanation, and server-side fallbacks
//     (server-side-fallback-2026-07-01, fallbacks: "default") are on for the
//     models listed in fallbackModels;
//   - assistant blocks are replayed exactly as the API returned them (Block.raw,
//     from the SDK's ToParam), because thinking blocks are bound to the model
//     and the conversation; when something before them changed all the same
//     (instructions, tools, a deleted file) they are left out (kit.Unread);
//   - models are listed live (GET /v1/models: context, max output, effort
//     levels and web search per model), with the built-in list as fallback;
//   - web search is Anthropic's server tool (platform.claude.com/docs/en/
//     agents-and-tools/tool-use/web-search-tool), appended after the client
//     tools so the tool breakpoint and the cached prefix stay put; its
//     server_tool_use and web_search_tool_result blocks become server tool
//     blocks (never run by Kild, replayed raw) and text citations become
//     Markdown links (kit.Cite).
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	sdkai "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const (
	ID       = "ai/anthropic"
	provider = "anthropic"
)

// ModelConf is one model the instance offers.
type ModelConf struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	ContextTokens   uint64   `json:"contextTokens"`
	MaxOutputTokens uint64   `json:"maxOutputTokens"`
	EffortLevels    []string `json:"effortLevels"`
}

// Header is one extra request header.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Config is the instance config.
type Config struct {
	APIKey             string      `json:"apiKey"`
	BaseURL            string      `json:"baseUrl"`
	DefaultModel       string      `json:"defaultModel"`
	Models             []ModelConf `json:"models"`
	MaxTokens          uint32      `json:"maxTokens"`
	Effort             string      `json:"effort"`
	FallbackModels     []string    `json:"fallbackModels"`
	PromptCaching      *bool       `json:"promptCaching"`
	PromptCacheTTL     string      `json:"promptCacheTTL"`
	RequestTimeoutSecs int         `json:"requestTimeoutSeconds"`
	MaxRetries         *int        `json:"maxRetries"`
	Headers            []Header    `json:"headers"`
	ListModels         *bool       `json:"listModels"`
	ModelCacheMinutes  int         `json:"modelCacheMinutes"`
	ListTimeoutSecs    int         `json:"listTimeoutSeconds"`
	ShowPricing        *bool       `json:"showPricing"` // read by Kild, which adds the notes (core/ai/prices.go)
	WebSearchTool      string      `json:"webSearchTool"`
}

// Levels is the effort scale of the Messages API (output_config.effort).
var Levels = []string{"low", "medium", "high", "xhigh", "max"}

// DefaultModels is the Claude 5.5 family (D105), the fallback when the
// model list cannot be had; the default model is a setting. Prices are not
// here: Kild adds them from models.dev (D120).
var DefaultModels = []ModelConf{
	{ID: "claude-opus-5-5", Name: "Claude Opus 5.5", ContextTokens: 1_000_000, MaxOutputTokens: 128_000, EffortLevels: Levels},
	{ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", ContextTokens: 1_000_000, MaxOutputTokens: 128_000, EffortLevels: Levels},
	{ID: "claude-haiku-5-5", Name: "Claude Haiku 5.5", ContextTokens: 1_000_000, MaxOutputTokens: 128_000, EffortLevels: Levels},
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Anthropic",
  "properties": {
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API key", "x-action": "test",
      "description": "An Anthropic API key (console.anthropic.com → API keys). Stored sealed. People can also bring their own key in Settings → AI.",
      "x-ui": {"group": "Connection", "order": 1, "widget": "password"}},
    "baseUrl": {"type": "string", "default": "https://api.anthropic.com", "pattern": "^https?://", "title": "API URL",
      "description": "Without /v1. Change it for a gateway or proxy that speaks the Messages API.", "x-ui": {"group": "Connection", "order": 2, "widget": "url"}},
    "headers": {"type": "array", "default": [], "title": "Extra headers",
      "items": {"type": "object", "properties": {"name": {"type": "string"}, "value": {"type": "string"}}, "required": ["name"]},
      "description": "Added to every request, e.g. for a gateway.", "x-ui": {"group": "Connection", "order": 3, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 5, "maximum": 3600, "title": "Turn timeout",
      "x-ui": {"group": "Connection", "order": 4, "unit": "s", "advanced": true}},
    "maxRetries": {"type": "integer", "default": 2, "minimum": 0, "maximum": 10, "title": "Retries",
      "description": "Retries of rate-limited or overloaded requests, with the SDK's backoff.", "x-ui": {"group": "Connection", "order": 5, "advanced": true}},
    "defaultModel": {"type": "string", "default": "claude-opus-5-5", "title": "Default model",
      "description": "Used when the assistant or a coding task names no model.",
      "x-options": {"rpc": "models", "dependsOn": ["baseUrl", "apiKey"]}, "x-ui": {"group": "Models", "order": 10}},
    "listModels": {"type": "boolean", "default": true, "title": "List models live",
      "description": "Ask GET /v1/models for the models this key may use, with their sizes and effort levels.", "x-ui": {"group": "Models", "order": 11, "advanced": true}},
    "models": {"type": "array", "title": "Models offered", "default": [], "description": "Empty: the live list (or Claude Opus 5.5, Sonnet 5.5 and Haiku 5.5). Set: exactly these.",
      "items": {"type": "object", "properties": {"id": {"type": "string"}, "name": {"type": "string"},
        "contextTokens": {"type": "integer", "minimum": 1}, "maxOutputTokens": {"type": "integer", "minimum": 1},
        "effortLevels": {"type": "array", "items": {"type": "string"}}}, "required": ["id"]},
      "x-ui": {"group": "Models", "order": 12, "advanced": true}},
    "modelCacheMinutes": {"type": "integer", "default": 60, "minimum": 1, "maximum": 10080, "title": "Model list cache",
      "x-ui": {"group": "Models", "order": 13, "unit": "min", "advanced": true}},
    "listTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 300, "title": "Model list timeout",
      "x-ui": {"group": "Models", "order": 14, "unit": "s", "advanced": true}},
    "showPricing": {"type": "boolean", "default": true, "title": "Show prices",
      "description": "Show each model's price per million tokens in the model picker, from models.dev (Settings → AI → Refresh prices).", "x-ui": {"group": "Models", "order": 15, "advanced": true}},
    "maxTokens": {"type": "integer", "default": 64000, "minimum": 256, "maximum": 128000, "title": "Longest reply",
      "description": "max_tokens of each turn when the caller sets none.", "x-ui": {"group": "Generation", "order": 20, "unit": "tokens"}},
    "effort": {"type": "string", "default": "high", "enum": ["", "low", "medium", "high", "xhigh", "max"], "title": "Effort",
      "description": "How hard the model thinks (output_config.effort) when the caller sets none. Empty: the model's own default. Mapped to the nearest level the model has.", "x-ui": {"group": "Generation", "order": 21}},
    "fallbackModels": {"type": "array", "items": {"type": "string"}, "default": ["claude-opus-5-5", "claude-sonnet-5-5"], "title": "Server-side fallbacks for",
      "description": "Models whose refusals are re-served by Anthropic's default fallback model in the same call. Models without server-side fallbacks must not be listed.",
      "x-ui": {"group": "Generation", "order": 22, "advanced": true}},
    "promptCaching": {"type": "boolean", "default": true, "title": "Prompt caching",
      "description": "Cache the tools, system prompt and conversation prefix between turns (cheaper, faster).", "x-ui": {"group": "Generation", "order": 23, "advanced": true}},
    "promptCacheTTL": {"type": "string", "default": "1h", "enum": ["5m", "1h"], "title": "Tools and system cache lifetime",
      "description": "How long the cached tools and system prompt live (cache_control ttl). 1h costs 2x input to write instead of 1.25x but survives pauses between turns; reads cost 0.1x either way. The conversation itself is cached for 5m.",
      "x-ui": {"group": "Generation", "order": 24, "advanced": true}},
    "webSearchTool": {"type": "string", "default": "web_search_20250305", "enum": ["web_search_20250305", "web_search_20260209", "web_search_20260318"], "title": "Web search tool version",
      "description": "The version of Anthropic's web search tool sent when web search is on (Settings → AI → ai.web_search.enabled). web_search_20250305 works on every model and gateway. The later ones filter results with code first (Claude 4.6 and later, not on Google or Microsoft Foundry, and not covered by zero data retention).",
      "x-ui": {"group": "Generation", "order": 25, "advanced": true}}
  }
}`)

type adapter struct {
	aiv1connect.UnimplementedAIServiceHandler
	cfg    sdk.Config[Config]
	cat    kit.Catalog
	unread kit.Unread
	fast   kit.Fast
}

// New is the Factory.
func New(_ *sdk.Env) (*sdk.Plugin, error) {
	a := &adapter{}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ai", Version: "0.2.0", DisplayName: "Anthropic", Icon: "svgl:anthropic_white",
			Description:    "Claude through the Messages API: streaming, tool use, prompt caching, server-side fallbacks, live model list.",
			DocsURL:        "docs/10-functions-sandboxes-ai.md#model-providers",
			Contracts:      map[string][]string{"ai": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			_, err := a.cfg.Set(raw)
			return err
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(aiv1connect.NewAIServiceHandler(a, opts...))
		},
		Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
			c, _ := sdk.Decode[Config](raw)
			return a.cat.Test(ctx, a.source(fill(c)))
		},
		ResolveOptions: func(ctx context.Context, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
			if req.Rpc != "models" {
				return nil, connect.NewError(connect.CodeNotFound, errors.New("unknown options rpc "+req.Rpc+": this component offers \"models\""))
			}
			c, _ := sdk.Decode[Config](req.Config)
			return a.cat.Options(ctx, a.source(fill(c)), req.Query), nil
		},
	}, nil
}

func init() { sdk.Register(ID, New) }

func (a *adapter) conf() Config { return fill(*a.cfg.Get()) }

func fill(c Config) Config {
	if c.BaseURL == "" {
		c.BaseURL = "https://api.anthropic.com"
	}
	if c.DefaultModel == "" {
		c.DefaultModel = "claude-opus-5-5"
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = 64000
	}
	if c.RequestTimeoutSecs == 0 {
		c.RequestTimeoutSecs = 600
	}
	if c.ListModels == nil {
		t := true
		c.ListModels = &t
	}
	if c.ModelCacheMinutes == 0 {
		c.ModelCacheMinutes = 60
	}
	if c.ListTimeoutSecs == 0 {
		c.ListTimeoutSecs = 15
	}
	if c.PromptCacheTTL == "" {
		c.PromptCacheTTL = "1h"
	}
	if c.WebSearchTool == "" {
		c.WebSearchTool = "web_search_20250305"
	}
	return c
}

func where(c *Config) kit.Where {
	return kit.Where{Kind: ID, Name: "Anthropic", Base: c.BaseURL, DefaultBase: "https://api.anthropic.com",
		BillingURL: "https://console.anthropic.com/settings/billing", TimeoutSecs: c.RequestTimeoutSecs}
}

func (a *adapter) source(c Config) kit.Source {
	s := kit.Source{Where: where(&c), Provider: provider, DefaultModel: c.DefaultModel, DefaultEffort: c.Effort, Levels: Levels,
		NeedsKey: true, NoKey: noKey, NoModel: "no model is set: pick one in Default model on this ai/anthropic instance", Key: c.APIKey,
		TTL: time.Duration(c.ModelCacheMinutes) * time.Minute, ListTimeout: time.Duration(c.ListTimeoutSecs) * time.Second,
		Context: 200_000, MaxOut: 64_000, PromptCaching: true, ExactCount: true, Pinned: len(c.Models) > 0,
		WebSearch: func(m kit.Model) bool { return !m.NoWebSearch }}
	models := c.Models
	if len(models) == 0 {
		models = DefaultModels
	}
	for _, m := range models {
		km := kit.Model{ID: m.ID, Name: m.Name, Context: m.ContextTokens, MaxOut: m.MaxOutputTokens, Effort: m.EffortLevels}
		if len(c.Models) == 0 { // the Claude 5.5 family reads images and PDFs
			km.Inputs = kit.Multimodal
		}
		s.Static = append(s.Static, km)
	}
	if *c.ListModels {
		s.List = func(ctx context.Context, key string) ([]kit.Model, error) {
			if key == "" {
				key = c.APIKey
			}
			cl := a.client(c, key)
			var out []kit.Model
			pager := cl.Models.ListAutoPaging(ctx, sdkai.ModelListParams{Limit: param.NewOpt[int64](1000)})
			for pager.Next() {
				m := pager.Current()
				km := kit.Model{ID: m.ID, Name: m.DisplayName, Context: u64(m.MaxInputTokens), MaxOut: u64(m.MaxTokens)}
				if m.Lifecycle == sdkai.ModelInfoLifecycleDeprecated {
					km.Note = "deprecated"
				}
				if e := m.Capabilities.Effort; e.JSON.Supported.Valid() {
					km.Effort = []string{}
					if e.Supported {
						for _, l := range []struct {
							name string
							ok   bool
						}{{"low", e.Low.Supported}, {"medium", e.Medium.Supported}, {"high", e.High.Supported}, {"xhigh", e.Xhigh.Supported}, {"max", e.Max.Supported}} {
							if l.ok {
								km.Effort = append(km.Effort, l.name)
							}
						}
					}
				}
				km.NoWebSearch = m.Capabilities.JSON.ServerTools.Valid() && !m.Capabilities.ServerTools.WebSearch.Supported
				if caps := m.Capabilities; caps.JSON.ImageInput.Valid() || caps.JSON.PDFInput.Valid() {
					km.Inputs = []string{"text"}
					if caps.ImageInput.Supported {
						km.Inputs = append(km.Inputs, "image")
					}
					if caps.PDFInput.Supported {
						km.Inputs = append(km.Inputs, "pdf")
					}
				}
				out = append(out, km)
			}
			if err := pager.Err(); err != nil {
				return nil, kitError(err, c, "")
			}
			return out, nil
		}
	}
	return s
}

func (a *adapter) client(c Config, key string) sdkai.Client {
	if key == "" {
		key = c.APIKey
	}
	opts := []option.RequestOption{option.WithAPIKey(key), option.WithBaseURL(c.BaseURL),
		option.WithRequestTimeout(time.Duration(c.RequestTimeoutSecs) * time.Second)}
	if c.MaxRetries != nil {
		opts = append(opts, option.WithMaxRetries(*c.MaxRetries))
	}
	for _, h := range c.Headers {
		if h.Name != "" {
			opts = append(opts, option.WithHeader(h.Name, h.Value))
		}
	}
	return sdkai.NewClient(opts...)
}

const noKey = "no Anthropic API key: add one to this ai/anthropic instance (Settings → Components → Anthropic → API key), or bring your own in Settings → AI (ai.user_key)"

func (a *adapter) GetCapabilities(ctx context.Context, req *connect.Request[aiv1.GetCapabilitiesRequest]) (*connect.Response[aiv1.GetCapabilitiesResponse], error) {
	caps := a.cat.Caps(ctx, a.source(a.conf()), req.Msg.Refresh, req.Msg.ApiKey)
	return connect.NewResponse(&aiv1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstNZ(a, b uint64) uint64 {
	if a != 0 {
		return a
	}
	return b
}

// messages turns contract messages into the API's, replaying this
// provider's raw blocks unchanged.
func messages(in []*aiv1.Message) ([]sdkai.BetaMessageParam, error) {
	out := make([]sdkai.BetaMessageParam, 0, len(in))
	unrun := unansweredServerTools(in)
	for i, m := range in {
		blocks := make([]json.RawMessage, 0, len(m.Content))
		for _, b := range m.Content {
			if len(b.Raw) > 0 && b.Provider == provider {
				if b.Type == aiv1.BlockType_BLOCK_TYPE_TEXT && (b.Text == "" || len(m.Content) == 1 && strings.TrimSpace(b.Text) == "") {
					continue // cut off before its first word: the API sends such a block, and refuses it back
				}
				blocks = append(blocks, b.Raw)
				continue
			}
			var v any
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				if strings.TrimSpace(b.Text) == "" {
					continue // the API refuses blank text blocks
				}
				v = map[string]any{"type": "text", "text": b.Text}
			case aiv1.BlockType_BLOCK_TYPE_TOOL_USE:
				input := json.RawMessage(b.Input)
				if len(input) == 0 {
					input = json.RawMessage(`{}`)
				}
				v = map[string]any{"type": "tool_use", "id": b.Id, "name": b.Name, "input": input}
			case aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				v = map[string]any{"type": "tool_result", "tool_use_id": b.ToolUseId, "content": firstOf(b.Text, "(no output)"), "is_error": b.IsError}
			case aiv1.BlockType_BLOCK_TYPE_IMAGE, aiv1.BlockType_BLOCK_TYPE_DOCUMENT:
				if len(b.Data) == 0 {
					continue
				}
				src := map[string]any{"type": "base64", "media_type": b.MediaType, "data": b.Data} // []byte marshals as base64
				if b.Type == aiv1.BlockType_BLOCK_TYPE_IMAGE {
					v = map[string]any{"type": "image", "source": src}
				} else if b.Name != "" {
					v = map[string]any{"type": "document", "source": src, "title": b.Name}
				} else {
					v = map[string]any{"type": "document", "source": src}
				}
			default:
				continue // another provider's private blocks
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, raw)
		}
		if m.Role != "user" && m.Role != "assistant" {
			return nil, fmt.Errorf("message %d: role %q, want user or assistant", i, m.Role)
		}
		if len(unrun[i]) > 0 {
			blocks = answerServerTools(blocks, unrun[i])
		}
		if len(blocks) == 0 {
			continue // a refused or stopped turn without a word: the API refuses empty messages, and joins what is around it
		}
		raw, err := json.Marshal(map[string]any{"role": m.Role, "content": blocks})
		if err != nil {
			return nil, err
		}
		out = append(out, param.Override[sdkai.BetaMessageParam](json.RawMessage(raw)))
	}
	return out, nil
}

// rawBlock is what matching server tools with their results needs of a block.
type rawBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Caller    json.RawMessage `json:"caller"`
}

// isThinking reports a thinking block of Claude's.
func isThinking(b *aiv1.Block) bool {
	var r rawBlock
	return b.Provider == provider && json.Unmarshal(b.Raw, &r) == nil && (r.Type == "thinking" || r.Type == "redacted_thinking")
}

// unansweredServerTools finds, per message, the server tools (web search) that
// never ran and never will. When Claude asks for one next to a tool of Kild's,
// or pauses its turn, the API runs it on the next request, and only if that
// brings nothing but tool results. Once the person stopped the answer and
// wrote something else the turn is over, and the API answers 400 to the whole
// conversation until the call has a result. A turn still open is left alone.
func unansweredServerTools(in []*aiv1.Message) map[int][]rawBlock {
	closed := -1 // the last user message that says something of its own
	for i, m := range in {
		if m.Role == "user" && slices.ContainsFunc(m.Content, func(b *aiv1.Block) bool { return b.Type != aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT }) {
			closed = i
		}
	}
	uses, answered := map[int][]rawBlock{}, map[string]bool{}
	for i, m := range in {
		for _, b := range m.Content {
			if b.Provider != provider || !bytes.Contains(b.Raw, []byte("tool")) {
				continue
			}
			var r rawBlock
			if json.Unmarshal(b.Raw, &r) != nil {
				continue
			}
			if r.Type == "server_tool_use" && i < closed {
				uses[i] = append(uses[i], r)
			} else if r.ToolUseID != "" {
				answered[r.ToolUseID] = true
			}
		}
	}
	for i := range uses {
		uses[i] = slices.DeleteFunc(uses[i], func(r rawBlock) bool { return answered[r.ID] })
	}
	return uses
}

// answerServerTools gives each unrun server tool the error result the API
// itself uses for a tool it could not run. It goes right behind the call, or
// behind the message's last thinking block: those are bound to what came
// before them, so nothing may be put in front of one.
func answerServerTools(blocks []json.RawMessage, unrun []rawBlock) []json.RawMessage {
	at := map[string]int{}
	thought := -1
	for i, raw := range blocks {
		var r rawBlock
		_ = json.Unmarshal(raw, &r)
		switch r.Type {
		case "server_tool_use":
			at[r.ID] = i
		case "thinking", "redacted_thinking":
			thought = i
		}
	}
	behind := map[int][]json.RawMessage{}
	for _, u := range unrun {
		kind := u.Name + "_tool_result"
		if strings.HasPrefix(u.Name, "tool_search_tool") {
			kind = "tool_search_tool_result"
		}
		res := map[string]any{"type": kind, "tool_use_id": u.ID, "content": map[string]any{"type": kind + "_error", "error_code": "unavailable"}}
		if len(u.Caller) > 0 {
			res["caller"] = u.Caller
		}
		raw, _ := json.Marshal(res)
		i := max(at[u.ID], thought)
		behind[i] = append(behind[i], raw)
	}
	out := make([]json.RawMessage, 0, len(blocks)+len(unrun))
	for i, raw := range blocks {
		out = append(append(out, raw), behind[i]...)
	}
	return out
}

// tools builds the tool list; cc, when set, is the cache breakpoint on the
// last tool (tools are raw JSON overrides, so it goes into that JSON).
func tools(in []*aiv1.Tool, cc *sdkai.BetaCacheControlEphemeralParam) []sdkai.BetaToolUnionParam {
	out := make([]sdkai.BetaToolUnionParam, 0, len(in))
	for i, t := range in {
		schema := json.RawMessage(t.InputSchema)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		m := map[string]any{"name": t.Name, "description": t.Description, "input_schema": schema}
		if cc != nil && i == len(in)-1 {
			m["cache_control"] = cc
		}
		raw, _ := json.Marshal(m)
		tp := param.Override[sdkai.BetaToolParam](json.RawMessage(raw))
		out = append(out, sdkai.BetaToolUnionParam{OfTool: &tp})
	}
	return out
}

// webSearchTool is the server tool, its JSON the same for the same settings
// (map keys marshal sorted) so the cached prefix holds.
func webSearchTool(version string, ws *aiv1.WebSearch) sdkai.BetaToolUnionParam {
	m := map[string]any{"type": version, "name": kit.WebSearchTool}
	if ws.MaxUses > 0 {
		m["max_uses"] = ws.MaxUses
	}
	// The API refuses both lists at once; Kild sends blocked ones only without allowed ones.
	if len(ws.AllowedDomains) > 0 {
		m["allowed_domains"] = ws.AllowedDomains
	} else if len(ws.BlockedDomains) > 0 {
		m["blocked_domains"] = ws.BlockedDomains
	}
	raw, _ := json.Marshal(m)
	tp := param.Override[sdkai.BetaToolParam](json.RawMessage(raw))
	return sdkai.BetaToolUnionParam{OfTool: &tp}
}

func (a *adapter) params(c Config, req *aiv1.StreamRequest) (sdkai.BetaMessageNewParams, error) {
	model := firstOf(req.Model, c.DefaultModel)
	msgs, err := messages(a.unread.Without(req.Messages))
	if err != nil {
		return sdkai.BetaMessageNewParams{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// Breakpoints (at most 4, longer TTLs first): the last tool and the system
	// block get promptCacheTTL, the top-level automatic one (5m) the conversation.
	var cc *sdkai.BetaCacheControlEphemeralParam
	caching := c.PromptCaching == nil || *c.PromptCaching
	if caching {
		v := sdkai.NewBetaCacheControlEphemeralParam()
		if c.PromptCacheTTL == "1h" { // 5m is the API default: no ttl sent
			v.TTL = sdkai.BetaCacheControlEphemeralTTLTTL1h
		}
		cc = &v
	}
	p := sdkai.BetaMessageNewParams{Model: sdkai.Model(model), MaxTokens: int64(firstNZ(uint64(req.MaxTokens), uint64(c.MaxTokens))), //nolint:gosec // small
		Messages: msgs, Tools: tools(req.Tools, cc)}
	if kit.Searching(req.WebSearch) && a.cat.CanSearch(a.source(c), model) {
		p.Tools = append(p.Tools, webSearchTool(c.WebSearchTool, req.WebSearch)) // last: the breakpoint stays on the last client tool
	}
	if req.System != "" {
		p.System = []sdkai.BetaTextBlockParam{{Text: req.System}}
		if cc != nil {
			p.System[0].CacheControl = *cc
		}
	}
	// With no messages the automatic breakpoint would land on an explicit one
	// with another TTL, which the API refuses.
	if caching && len(msgs) > 0 {
		p.CacheControl = sdkai.NewBetaCacheControlEphemeralParam()
	}
	if e := a.cat.Effort(a.source(c), model, req.Effort); e != "" {
		p.OutputConfig = sdkai.BetaOutputConfigParam{Effort: sdkai.BetaOutputConfigEffort(e)}
	}
	if req.User != "" {
		p.Metadata = sdkai.BetaMetadataParam{UserID: param.NewOpt(req.User)}
	}
	if slices.Contains(c.FallbackModels, model) {
		p.Fallbacks = sdkai.BetaFallbacksParamOfDefault()
		p.Betas = append(p.Betas, sdkai.AnthropicBetaServerSideFallback2026_07_01)
	}
	return p, nil
}

func (a *adapter) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamResponse]) error {
	c := a.conf()
	if c.APIKey == "" && req.Msg.ApiKey == "" {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(noKey))
	}
	p, err := a.params(c, req.Msg)
	if err != nil {
		return err
	}
	cl := a.client(c, req.Msg.ApiKey)
	// Fast mode (platform.claude.com/docs/en/build-with-claude/fast-mode) has
	// a rate limit of its own and refuses models without it.
	stream, _ := kit.TryFast(&a.fast, req.Msg.Fast, c.BaseURL, firstOf(req.Msg.ApiKey, c.APIKey), string(p.Model), func(fast bool) (*ssestream.Stream[sdkai.BetaRawMessageStreamEventUnion], error) {
		q, opts := p, []option.RequestOption(nil)
		if fast {
			q.Speed = sdkai.BetaMessageNewParamsSpeedFast
			opts = append(opts, option.WithMaxRetries(0))
		}
		st := cl.Beta.Messages.NewStreaming(ctx, q, opts...)
		if err := st.Err(); err != nil {
			return st, kitError(err, c, string(p.Model))
		}
		return st, nil
	})
	// The one 400 the API asks to tell by its text, and to answer by leaving the
	// thinking out (docs: preserved-thinking/fix-bound-to-a-different-conversation).
	if err := stream.Err(); err != nil && strings.Contains(err.Error(), "bound to a different conversation") && a.unread.Refused(req.Msg.Messages, isThinking) {
		if p, err = a.params(c, req.Msg); err != nil {
			return err
		}
		stream = cl.Beta.Messages.NewStreaming(ctx, p)
	}
	defer func() { _ = stream.Close() }()
	var acc sdkai.BetaMessage
	sentTools := 0
	queries := map[string]string{} // server tool id → its search query
	for stream.Next() {
		ev := stream.Current()
		if err := acc.Accumulate(ev); err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("anthropic stream: %w", err))
		}
		// Thinking (empty by default on Claude 5.x), tool arguments and pings show
		// nothing: each still sends an empty text delta, Kild's sign of life
		// (ai.turn.idle_timeout), so a long silent turn is not taken for a stall.
		text := ""
		if ev.Type == "content_block_delta" && ev.Delta.Type == "text_delta" {
			text = ev.Delta.Text
		}
		if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: text}}}); err != nil {
			return err
		}
		if ev.Type != "content_block_stop" {
			continue
		}
		if i := int(ev.Index); i < len(acc.Content) {
			switch b := block(acc.Content[i], queries); b.Type {
			case aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE, aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT:
				if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ServerTool{ServerTool: b}}); err != nil {
					return err
				}
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				if cite := strings.TrimPrefix(b.Text, acc.Content[i].Text); cite != "" { // the citations, as links after the span
					if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: cite}}}); err != nil {
						return err
					}
				}
			}
		}
		// A tool call is complete once its block stops.
		for ; sentTools < len(acc.Content); sentTools++ {
			b := acc.Content[sentTools]
			if b.Type != "tool_use" {
				continue
			}
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ToolUse{ToolUse: block(b, queries)}}); err != nil {
				return err
			}
		}
	}
	if err := stream.Err(); err != nil {
		return kit.Connect(kitError(err, c, string(p.Model)))
	}
	done := &aiv1.Done{Message: &aiv1.Message{Role: "assistant"}, StopReason: string(acc.StopReason), Model: string(acc.Model), Fast: acc.Usage.Speed == sdkai.BetaUsageSpeedFast,
		Usage: &aiv1.Usage{InputTokens: u64(acc.Usage.InputTokens), OutputTokens: u64(acc.Usage.OutputTokens),
			CacheReadTokens: u64(acc.Usage.CacheReadInputTokens), CacheWriteTokens: u64(acc.Usage.CacheCreationInputTokens)}}
	if acc.StopReason == "refusal" {
		done.Refusal = firstOf(acc.StopDetails.Explanation, "The model declined this request ("+string(acc.StopDetails.Category)+").")
	}
	for _, b := range acc.Content {
		done.Message.Content = append(done.Message.Content, block(b, queries))
	}
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: done}})
}

func u64(n int64) uint64 { return uint64(max(n, 0)) }

// block keeps the API's own JSON (via ToParam, the SDK's round-trip) so the
// next turn replays it unchanged. queries remembers each web search's query
// for its result block.
func block(b sdkai.BetaContentBlockUnion, queries map[string]string) *aiv1.Block {
	raw, _ := json.Marshal(b.ToParam())
	out := &aiv1.Block{Raw: raw, Provider: provider}
	// The streamed arguments are accumulated into b.Input only: b.JSON (and so
	// ToParam, which re-reads it) may still hold content_block_start's "{}".
	input := func() []byte {
		in := []byte(b.Input)
		if len(in) == 0 || !json.Valid(in) {
			in = []byte(`{}`)
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil {
			m["input"] = in
			if fixed, err := json.Marshal(m); err == nil {
				out.Raw = fixed
			}
		}
		return in
	}
	switch {
	case b.Type == "text":
		var v struct {
			Citations []kit.Link `json:"citations"`
		}
		_ = json.Unmarshal(raw, &v)
		out.Type, out.Text = aiv1.BlockType_BLOCK_TYPE_TEXT, b.Text+kit.Cite(v.Citations)
	case b.Type == "tool_use":
		out.Type, out.Id, out.Name = aiv1.BlockType_BLOCK_TYPE_TOOL_USE, b.ID, b.Name
		out.Input = input()
	case b.Type == "server_tool_use" && b.Name == kit.WebSearchTool:
		var q struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(input(), &q)
		queries[b.ID] = q.Query
		s := kit.SearchUse(b.ID, q.Query)
		s.Raw, s.Provider = out.Raw, provider
		return s
	case b.Type == "web_search_tool_result":
		var v struct {
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(raw, &v)
		var links []kit.Link
		failure := ""
		if json.Unmarshal(v.Content, &links) != nil {
			var e struct {
				Code string `json:"error_code"`
			}
			_ = json.Unmarshal(v.Content, &e)
			failure = searchFailure(e.Code)
		}
		s := kit.SearchResult(b.ToolUseID, queries[b.ToolUseID], links, failure)
		s.Raw, s.Provider = raw, provider
		return s
	default:
		out.Type = aiv1.BlockType_BLOCK_TYPE_OPAQUE
	}
	return out
}

// searchFailure explains a web_search_tool_result_error code.
func searchFailure(code string) string {
	switch code {
	case "max_uses_exceeded":
		return "the search limit for this reply was reached (max_uses_exceeded): raise ai.web_search.max_uses in Settings → AI, or set it to 0 for no limit"
	case "too_many_requests":
		return "Anthropic's web search is rate limited right now (too_many_requests): try again in a minute"
	case "query_too_long":
		return "the search query was too long (query_too_long): ask for a shorter search"
	case "request_too_large":
		return "the search request was too large (request_too_large): shorten ai.web_search.allowed_domains or ai.web_search.blocked_domains in Settings → AI"
	case "invalid_tool_input":
		return "the search was malformed (invalid_tool_input): ask again in other words"
	case "unavailable":
		return "Anthropic's web search is unavailable right now (unavailable): try again later"
	}
	return "the search failed (" + firstOf(code, "unknown error") + "): try again, or turn web search off with ai.web_search.enabled in Settings → AI"
}

// kitError explains an SDK error (what, why, the fix) the way every provider does.
func kitError(err error, c Config, model string) error {
	w := where(&c)
	var ae *sdkai.Error
	if !errors.As(err, &ae) {
		return w.Transport(err)
	}
	body := ae.Message
	if body == "" {
		body = ae.Error()
		if strings.Contains(strings.ToLower(body), "<html") {
			body = "<html>"
		}
	} else {
		b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": body + " (" + string(ae.Type()) + ")"}})
		body = string(b)
	}
	var after time.Duration
	if ae.Response != nil {
		after = kit.RetryAfter(ae.Response.Header)
	}
	if ae.StatusCode == http.StatusBadRequest && strings.Contains(body, "credit") {
		return w.HTTP(http.StatusPaymentRequired, body, model, after)
	}
	return w.HTTP(ae.StatusCode, body, model, after)
}

func (a *adapter) CountTokens(ctx context.Context, req *connect.Request[aiv1.CountTokensRequest]) (*connect.Response[aiv1.CountTokensResponse], error) {
	c := a.conf()
	if c.APIKey == "" && req.Msg.ApiKey == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(noKey))
	}
	msgs, err := messages(req.Msg.Messages)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	model := firstOf(req.Msg.Model, c.DefaultModel)
	p := sdkai.BetaMessageCountTokensParams{Model: sdkai.Model(model), Messages: msgs}
	if req.Msg.System != "" {
		p.System = sdkai.BetaMessageCountTokensParamsSystemUnion{OfString: param.NewOpt(req.Msg.System)}
	}
	for _, t := range tools(req.Msg.Tools, nil) {
		p.Tools = append(p.Tools, sdkai.BetaMessageCountTokensParamsToolUnion{OfTool: t.OfTool})
	}
	cl := a.client(c, req.Msg.ApiKey)
	res, err := cl.Beta.Messages.CountTokens(ctx, p)
	if err != nil {
		return nil, kit.Connect(kitError(err, c, model))
	}
	return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: u64(res.InputTokens), Exact: true}), nil
}
