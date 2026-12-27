// Package gemini is ai/gemini: Google's Gemini models through the Gemini
// API's generateContent (v1beta, header x-goog-api-key), per ai.google.dev:
//   - every turn streams (models/{m}:streamGenerateContent?alt=sse);
//   - tools are functionDeclarations with parametersJsonSchema (JSON Schema
//     as is); function calls arrive whole, with an id on Gemini 3 and later,
//     and their results go back as functionResponse parts with that id;
//   - effort is generationConfig.thinkingConfig.thinkingLevel (MINIMAL …
//     XHIGH; each model takes a subset, mapped to the nearest);
//   - thought signatures (on function call parts, and on the last text part)
//     must come back exactly: every model part is kept as Block.raw with
//     provider "gemini" and replayed unchanged; calls from other providers
//     carry Google's documented skip signature;
//   - token counts are exact (models/{m}:countTokens);
//   - models are listed live from GET /models (generateContent ones only);
//   - web search is Grounding with Google Search (tools: google_search,
//     aistudio.google.com/docs/google-search?generate-content=true), on
//     Gemini 3 and later (the ones that take it beside function calls), only
//     when googleSearch is on: Google asks apps to show its Search
//     Suggestions, which Kild does not render. groundingMetadata becomes one
//     server tool block pair and Markdown links after the answer.
//
// generateContent rather than the newer Interactions API: Google keeps it
// fully supported and fed with new models, its schema is stable, and it has
// countTokens; Interactions (GA June 2026) changed shape as late as May 2026.
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/estimate"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const (
	ID       = "ai/gemini"
	provider = "gemini"
	// skipSignature is the value Google documents for function calls the
	// model did not make (history from another provider).
	skipSignature = "skip_thought_signature_validator"
	idPrefix      = "kild_gc_" // ids Kild made up for calls that came without one
)

// ModelConf is one model the admin lists.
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
	BaseURL            string      `json:"baseUrl"`
	APIKey             string      `json:"apiKey"`
	DefaultModel       string      `json:"defaultModel"`
	Models             []ModelConf `json:"models"`
	ListModels         *bool       `json:"listModels"`
	ModelCacheMinutes  int         `json:"modelCacheMinutes"`
	ListTimeoutSecs    int         `json:"listTimeoutSeconds"`
	HideModels         *string     `json:"hideModels"`
	ContextTokens      uint64      `json:"contextTokens"`
	MaxTokens          uint32      `json:"maxTokens"`
	Effort             string      `json:"effort"`
	EffortLevels       []string    `json:"effortLevels"`
	SafetyThreshold    string      `json:"safetyThreshold"`
	Headers            []Header    `json:"headers"`
	RequestTimeoutSecs int         `json:"requestTimeoutSeconds"`
	MaxRetries         *int        `json:"maxRetries"`
	RetryBackoffMs     int         `json:"retryBackoffMs"`
	GoogleSearch       *bool       `json:"googleSearch"`
}

const (
	defaultBase  = "https://generativelanguage.googleapis.com/v1beta"
	defaultModel = "gemini-4-hydrogen"
	// HideModels hides what cannot chat with tools from the live list.
	HideModels = `embed|tts|image|imagen|veo|lyria|live|transcri|aqa|robotics|genie|banana|omni|decision|deep-research|antigravity|learnlm|gemma`
)

// Builtin is the fallback list (ai.google.dev models and thinking pages,
// December 2026) with each model's thinking levels.
var Builtin = []kit.Model{
	{ID: "gemini-4-hydrogen", Name: "Gemini 4 Hydrogen", Context: 1_048_576, MaxOut: 65_536, Effort: []string{"low", "medium", "high", "xhigh"}, Inputs: kit.Multimodal},
	{ID: "gemini-4-carbon", Name: "Gemini 4 Carbon", Context: 1_048_576, MaxOut: 65_536, Effort: []string{"low", "medium", "high"}, Inputs: kit.Multimodal},
	{ID: "gemini-4-neon", Name: "Gemini 4 Neon", Context: 1_048_576, MaxOut: 65_536, Effort: []string{"low", "medium", "high", "xhigh"}, Inputs: kit.Multimodal},
	{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Context: 1_048_576, MaxOut: 65_536, Effort: []string{"low", "medium", "high"}, Inputs: kit.Multimodal},
	{ID: "gemini-3.6-flash", Name: "Gemini 3.6 Flash", Context: 1_048_576, MaxOut: 65_536, Effort: []string{"minimal", "low", "medium", "high"}, Inputs: kit.Multimodal},
	{ID: "gemini-3.5-flash-lite", Name: "Gemini 3.5 Flash-Lite", Context: 1_048_576, MaxOut: 65_536, Effort: []string{"minimal", "low", "medium", "high"}, Inputs: kit.Multimodal},
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Gemini",
  "properties": {
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API key", "x-action": "test",
      "description": "A Gemini API key (aistudio.google.com → Get API key). Sent as x-goog-api-key. Stored sealed. People can also bring their own key in Settings → AI.",
      "x-ui": {"group": "Connection", "order": 1, "widget": "password"}},
    "baseUrl": {"type": "string", "default": "https://generativelanguage.googleapis.com/v1beta", "pattern": "^https?://", "title": "API URL",
      "description": "Up to and including the API version (/v1beta).", "x-ui": {"group": "Connection", "order": 2, "widget": "url"}},
    "headers": {"type": "array", "default": [], "title": "Extra headers",
      "items": {"type": "object", "properties": {"name": {"type": "string"}, "value": {"type": "string"}}, "required": ["name"]},
      "x-ui": {"group": "Connection", "order": 3, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 5, "maximum": 3600, "title": "Turn timeout",
      "x-ui": {"group": "Connection", "order": 4, "unit": "s", "advanced": true}},
    "maxRetries": {"type": "integer", "default": 2, "minimum": 0, "maximum": 10, "title": "Retries",
      "description": "Retries of rate-limited (429) or failing (5xx) requests, waiting Retry-After or backing off.", "x-ui": {"group": "Connection", "order": 5, "advanced": true}},
    "retryBackoffMs": {"type": "integer", "default": 1000, "minimum": 50, "maximum": 60000, "title": "First retry wait",
      "description": "Doubled on each retry.", "x-ui": {"group": "Connection", "order": 6, "unit": "ms", "advanced": true}},
    "defaultModel": {"type": "string", "default": "gemini-4-hydrogen", "title": "Default model",
      "description": "Used when the assistant or a coding task names no model.",
      "x-options": {"rpc": "models", "dependsOn": ["baseUrl", "apiKey"]}, "x-ui": {"group": "Models", "order": 10}},
    "listModels": {"type": "boolean", "default": true, "title": "List models live",
      "description": "Ask GET /models for the models this key may use.", "x-ui": {"group": "Models", "order": 11, "advanced": true}},
    "models": {"type": "array", "title": "Models offered", "default": [],
      "items": {"type": "object", "properties": {"id": {"type": "string"}, "name": {"type": "string"},
        "contextTokens": {"type": "integer", "minimum": 1}, "maxOutputTokens": {"type": "integer", "minimum": 1},
        "effortLevels": {"type": "array", "items": {"type": "string"}}}, "required": ["id"]},
      "description": "Empty: the live list (or Gemini 4 Hydrogen, Carbon, Neon, 3.8 Flash, 3.6 Flash, 3.5 Flash-Lite). Set: exactly these.", "x-ui": {"group": "Models", "order": 12, "advanced": true}},
    "hideModels": {"type": "string", "default": "embed|tts|image|imagen|veo|lyria|live|transcri|aqa|robotics|genie|banana|omni|decision|deep-research|antigravity|learnlm|gemma", "title": "Hide models matching",
      "description": "A regular expression: live-listed models whose id matches are not offered.", "x-ui": {"group": "Models", "order": 13, "advanced": true}},
    "modelCacheMinutes": {"type": "integer", "default": 60, "minimum": 1, "maximum": 10080, "title": "Model list cache",
      "x-ui": {"group": "Models", "order": 14, "unit": "min", "advanced": true}},
    "listTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 300, "title": "Model list timeout",
      "x-ui": {"group": "Models", "order": 15, "unit": "s", "advanced": true}},
    "contextTokens": {"type": "integer", "default": 1048576, "minimum": 1024, "maximum": 100000000, "title": "Context of unknown models",
      "x-ui": {"group": "Models", "order": 16, "unit": "tokens", "advanced": true}},
    "maxTokens": {"type": "integer", "default": 32000, "minimum": 64, "maximum": 1000000, "title": "Longest reply",
      "description": "maxOutputTokens of each turn (thinking included) when the caller sets none.", "x-ui": {"group": "Generation", "order": 20, "unit": "tokens"}},
    "effort": {"type": "string", "default": "", "enum": ["", "minimal", "low", "medium", "high", "xhigh", "max"], "title": "Thinking level",
      "description": "thinkingLevel when the caller sets none. Empty: the model's default. Mapped to the nearest level the model has (max → xhigh).", "x-ui": {"group": "Generation", "order": 21}},
    "effortLevels": {"type": "array", "items": {"type": "string"}, "default": ["minimal", "low", "medium", "high", "xhigh"], "title": "Thinking levels of unknown models",
      "x-ui": {"group": "Generation", "order": 22, "widget": "tags", "advanced": true}},
    "safetyThreshold": {"type": "string", "default": "", "enum": ["", "OFF", "BLOCK_NONE", "BLOCK_ONLY_HIGH", "BLOCK_MEDIUM_AND_ABOVE", "BLOCK_LOW_AND_ABOVE"], "title": "Safety filter",
      "description": "Applied to harassment, hate speech, sexually explicit and dangerous content. Empty: Google's defaults.", "x-ui": {"group": "Generation", "order": 23, "advanced": true}},
    "googleSearch": {"type": "boolean", "default": false, "title": "Grounding with Google Search",
      "description": "Let Gemini 3 and later models search Google when web search is on (Settings → AI → ai.web_search.enabled). Off by default: Google's terms ask apps to show its Search Suggestions with grounded answers, and Kild shows the sources as links instead. Billed by Google per search query. Domain lists and the search limit do not apply.",
      "x-ui": {"group": "Generation", "order": 24, "advanced": true}}
  }
}`)

func ptr[T any](v T) *T { return &v }

type adapter struct {
	aiv1connect.UnimplementedAIServiceHandler
	cfg  sdk.Config[Config]
	cat  kit.Catalog
	fast kit.Fast
}

// New is the Factory.
func New(_ *sdk.Env) (*sdk.Plugin, error) {
	a := &adapter{}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ai", Version: "0.1.0", DisplayName: "Gemini", Icon: "svgl:gemini",
			Description: "Google's Gemini models through the Gemini API: streaming, tool calling with thought signatures, thinking levels, exact token counts.",
			DocsURL:     "docs/10-functions-sandboxes-ai.md#model-providers",
			Contracts:   map[string][]string{"ai": {"1.0"}}, InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return err
			}
			if c.HideModels != nil && *c.HideModels != "" {
				if _, err := regexp.Compile(*c.HideModels); err != nil {
					return errors.New("hideModels is not a valid regular expression (" + err.Error() + "): fix it on this ai/gemini instance, or empty it")
				}
			}
			_, err = a.cfg.Set(raw)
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

func fill(c Config) Config {
	if c.BaseURL == "" {
		c.BaseURL = defaultBase
	}
	if c.DefaultModel == "" {
		c.DefaultModel = defaultModel
	}
	if c.ListModels == nil {
		c.ListModels = ptr(true)
	}
	if c.HideModels == nil {
		c.HideModels = ptr(HideModels)
	}
	if c.ModelCacheMinutes == 0 {
		c.ModelCacheMinutes = 60
	}
	if c.ListTimeoutSecs == 0 {
		c.ListTimeoutSecs = 15
	}
	if c.ContextTokens == 0 {
		c.ContextTokens = 1_048_576
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = 32_000
	}
	if c.EffortLevels == nil {
		c.EffortLevels = []string{"minimal", "low", "medium", "high", "xhigh"}
	}
	if c.RequestTimeoutSecs == 0 {
		c.RequestTimeoutSecs = 600
	}
	if c.MaxRetries == nil {
		c.MaxRetries = ptr(2)
	}
	if c.RetryBackoffMs == 0 {
		c.RetryBackoffMs = 1000
	}
	if c.GoogleSearch == nil {
		c.GoogleSearch = ptr(false)
	}
	return c
}

func (a *adapter) conf() Config { return fill(*a.cfg.Get()) }

const noKey = "no Gemini API key: add one to this ai/gemini instance (Settings → Components → Gemini → API key; get one at aistudio.google.com), or bring your own in Settings → AI"

func where(c *Config) kit.Where {
	return kit.Where{Kind: ID, Name: "Gemini", Base: c.BaseURL, DefaultBase: defaultBase, BillingURL: "https://aistudio.google.com/usage", TimeoutSecs: c.RequestTimeoutSecs}
}

func (a *adapter) client(c *Config, key string) *kit.Client {
	if key == "" {
		key = c.APIKey
	}
	return &kit.Client{Where: where(c), Retries: max(*c.MaxRetries, 0), Backoff: time.Duration(c.RetryBackoffMs) * time.Millisecond,
		Header: func(r *http.Request) {
			r.Header.Set("x-goog-api-key", key)
			for _, h := range c.Headers {
				if h.Name != "" {
					r.Header.Set(h.Name, h.Value)
				}
			}
		}}
}

func (a *adapter) source(c Config) kit.Source {
	s := kit.Source{Where: where(&c), Provider: provider, DefaultModel: c.DefaultModel, DefaultEffort: c.Effort, Levels: c.EffortLevels,
		NeedsKey: true, NoKey: noKey, NoModel: "no model is set: pick one in Default model on this ai/gemini instance", Key: c.APIKey,
		TTL: time.Duration(c.ModelCacheMinutes) * time.Minute, ListTimeout: time.Duration(c.ListTimeoutSecs) * time.Second,
		Context: c.ContextTokens, MaxOut: uint64(c.MaxTokens), ExactCount: true}
	if len(c.Models) > 0 {
		s.Pinned = true
		for _, m := range c.Models {
			s.Static = append(s.Static, kit.Model{ID: m.ID, Name: m.Name, Context: m.ContextTokens, MaxOut: m.MaxOutputTokens, Effort: m.EffortLevels})
		}
	} else {
		s.Static = Builtin
	}
	if *c.ListModels {
		s.List = func(ctx context.Context, key string) ([]kit.Model, error) { return a.list(ctx, &c, key) }
	}
	if *c.GoogleSearch {
		s.WebSearch = func(m kit.Model) bool { return searchModels.MatchString(m.ID) }
	}
	return s
}

// searchModels take google_search beside function declarations (Gemini 3 and later).
var searchModels = regexp.MustCompile(`^gemini-([3-9]|[1-9][0-9])`)

// list asks GET /models, page by page, for models that generate content.
func (a *adapter) list(ctx context.Context, c *Config, key string) ([]kit.Model, error) {
	var hide *regexp.Regexp
	if c.HideModels != nil && *c.HideModels != "" {
		hide, _ = regexp.Compile(*c.HideModels)
	}
	known := map[string]kit.Model{}
	for _, m := range Builtin {
		known[m.ID] = m
	}
	var out, rest []kit.Model
	token := ""
	for page := 0; page < 10; page++ {
		var res struct {
			Models []struct {
				Name             string   `json:"name"`
				DisplayName      string   `json:"displayName"`
				InputTokenLimit  uint64   `json:"inputTokenLimit"`
				OutputTokenLimit uint64   `json:"outputTokenLimit"`
				Methods          []string `json:"supportedGenerationMethods"`
				Thinking         *bool    `json:"thinking"`
			} `json:"models"`
			Next string `json:"nextPageToken"`
		}
		q := "/models?pageSize=1000"
		if token != "" {
			q += "&pageToken=" + url.QueryEscape(token)
		}
		if err := a.client(c, key).GetJSON(ctx, q, &res); err != nil {
			return nil, err
		}
		for _, m := range res.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			if id == "" || !slices.Contains(m.Methods, "generateContent") || (hide != nil && hide.MatchString(id)) {
				continue
			}
			km := kit.Model{ID: id, Name: m.DisplayName, Context: m.InputTokenLimit, MaxOut: m.OutputTokenLimit}
			if m.Thinking != nil && !*m.Thinking {
				km.Effort = []string{}
			}
			km.Note = stage(id)
			if b, ok := known[id]; ok {
				km.Effort = b.Effort
				km.Inputs = b.Inputs
				km.Name = firstOf(km.Name, b.Name)
				out = append(out, km)
				continue
			}
			rest = append(rest, km)
		}
		if token = res.Next; token == "" {
			break
		}
	}
	// the built-in (current) models first, in their order, then the rest as listed
	slices.SortStableFunc(out, func(x, y kit.Model) int {
		return slices.IndexFunc(Builtin, func(m kit.Model) bool { return m.ID == x.ID }) - slices.IndexFunc(Builtin, func(m kit.Model) bool { return m.ID == y.ID })
	})
	return append(out, rest...), nil
}

// stage notes what models.list only says in the id: preview and experimental models.
func stage(id string) string {
	switch {
	case strings.Contains(id, "preview"):
		return "preview"
	case strings.Contains(id, "-exp"):
		return "experimental"
	}
	return ""
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (a *adapter) GetCapabilities(ctx context.Context, req *connect.Request[aiv1.GetCapabilitiesRequest]) (*connect.Response[aiv1.GetCapabilitiesResponse], error) {
	caps := a.cat.Caps(ctx, a.source(a.conf()), req.Msg.Refresh, req.Msg.ApiKey)
	return connect.NewResponse(&aiv1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

// contents turns contract messages into Gemini contents, replaying this
// provider's raw parts unchanged.
func contents(in []*aiv1.Message) []map[string]any {
	names := map[string]string{} // tool_use id → name, for functionResponse
	for _, m := range in {
		for _, b := range m.Content {
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_USE {
				names[b.Id] = b.Name
			}
		}
	}
	var out []map[string]any
	for _, m := range in {
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		var parts []any
		signed := false // Google validates the first function call of a step
		for _, b := range m.Content {
			if len(b.Raw) > 0 && b.Provider == provider {
				parts = append(parts, json.RawMessage(b.Raw))
				continue
			}
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				if b.Text != "" {
					parts = append(parts, map[string]any{"text": b.Text})
				}
			case aiv1.BlockType_BLOCK_TYPE_IMAGE, aiv1.BlockType_BLOCK_TYPE_DOCUMENT:
				if len(b.Data) > 0 {
					parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": b.MediaType, "data": b.Data}}) // []byte marshals as base64
				}
			case aiv1.BlockType_BLOCK_TYPE_TOOL_USE:
				args := json.RawMessage(b.Input)
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				fc := map[string]any{"name": b.Name, "args": args}
				if !strings.HasPrefix(b.Id, idPrefix) {
					fc["id"] = b.Id
				}
				p := map[string]any{"functionCall": fc}
				if !signed {
					p["thoughtSignature"], signed = skipSignature, true
				}
				parts = append(parts, p)
			case aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				resp := map[string]any{"result": firstOf(b.Text, "(no output)")}
				if b.IsError {
					resp = map[string]any{"error": firstOf(b.Text, "(failed)")}
				}
				fr := map[string]any{"name": firstOf(names[b.ToolUseId], "tool"), "response": resp}
				if !strings.HasPrefix(b.ToolUseId, idPrefix) {
					fr["id"] = b.ToolUseId
				}
				parts = append(parts, map[string]any{"functionResponse": fr})
			}
		}
		if len(parts) > 0 {
			out = append(out, map[string]any{"role": role, "parts": parts})
		}
	}
	return out
}

func tools(in []*aiv1.Tool) []map[string]any {
	if len(in) == 0 {
		return nil
	}
	decls := make([]map[string]any, 0, len(in))
	for _, t := range in {
		schema := json.RawMessage(t.InputSchema)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		decls = append(decls, map[string]any{"name": t.Name, "description": t.Description, "parametersJsonSchema": schema})
	}
	return []map[string]any{{"functionDeclarations": decls}}
}

func request(system string, msgs []*aiv1.Message, ts []*aiv1.Tool) map[string]any {
	body := map[string]any{"contents": contents(msgs)}
	if system != "" {
		body["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": system}}}
	}
	if t := tools(ts); t != nil {
		body["tools"] = t
	}
	return body
}

type part struct {
	Text         string          `json:"text"`
	Thought      bool            `json:"thought"`
	Signature    string          `json:"thoughtSignature"`
	FunctionCall json.RawMessage `json:"functionCall"`
}

type chunk struct {
	Candidates []struct {
		Content struct {
			Parts []json.RawMessage `json:"parts"`
		} `json:"content"`
		Grounding *struct {
			Queries []string `json:"webSearchQueries"`
			Chunks  []struct {
				Web *struct {
					URI   string `json:"uri"`
					Title string `json:"title"`
				} `json:"web"`
			} `json:"groundingChunks"`
		} `json:"groundingMetadata"`
		FinishReason  string `json:"finishReason"`
		FinishMessage string `json:"finishMessage"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage *struct {
		Prompt     uint64 `json:"promptTokenCount"`
		Candidates uint64 `json:"candidatesTokenCount"`
		Thoughts   uint64 `json:"thoughtsTokenCount"`
		Cached     uint64 `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	ModelVersion string `json:"modelVersion"`
	Tier         string `json:"serviceTier"`
	Error        *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

var safetyCategories = []string{"HARM_CATEGORY_HARASSMENT", "HARM_CATEGORY_HATE_SPEECH", "HARM_CATEGORY_SEXUALLY_EXPLICIT", "HARM_CATEGORY_DANGEROUS_CONTENT"}

func (a *adapter) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamResponse]) error {
	c := a.conf()
	if c.APIKey == "" && req.Msg.ApiKey == "" {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(noKey))
	}
	model := firstOf(req.Msg.Model, c.DefaultModel)
	body := request(req.Msg.System, req.Msg.Messages, req.Msg.Tools)
	searching := kit.Searching(req.Msg.WebSearch) && a.cat.CanSearch(a.source(c), model)
	if searching {
		ts, _ := body["tools"].([]map[string]any)
		body["tools"] = append(ts, map[string]any{"google_search": map[string]any{}})
	}
	maxTok := req.Msg.MaxTokens
	if maxTok == 0 {
		maxTok = c.MaxTokens
	}
	gen := map[string]any{"maxOutputTokens": maxTok}
	if e := a.cat.Effort(a.source(c), model, req.Msg.Effort); e != "" {
		gen["thinkingConfig"] = map[string]any{"thinkingLevel": strings.ToUpper(e)}
	}
	body["generationConfig"] = gen
	if c.SafetyThreshold != "" {
		var ss []map[string]string
		for _, cat := range safetyCategories {
			ss = append(ss, map[string]string{"category": cat, "threshold": c.SafetyThreshold})
		}
		body["safetySettings"] = ss
	}
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.RequestTimeoutSecs)*time.Second)
	defer cancel()
	cl := a.client(&c, req.Msg.ApiKey)
	// Priority inference (ai.google.dev/gemini-api/docs/priority-inference):
	// Google runs what is over its limit at standard speed and price.
	res, err := kit.TryFast(&a.fast, req.Msg.Fast, c.BaseURL, firstOf(req.Msg.ApiKey, c.APIKey), model, func(fast bool) (*http.Response, error) {
		send, once := raw, *cl
		if fast {
			body["serviceTier"] = "priority"
			send, _ = json.Marshal(body)
			once.Retries = 0
		}
		return once.Do(ctx, http.MethodPost, "/models/"+url.PathEscape(model)+":streamGenerateContent?alt=sse", send, model)
	})
	if err != nil {
		return kit.Connect(err)
	}
	defer func() { _ = res.Body.Close() }()

	var blocks []*aiv1.Block
	var text strings.Builder // the open text part
	sig := ""
	streamed := 0
	flushText := func() {
		if text.Len() == 0 && sig == "" {
			return
		}
		p := map[string]any{"text": text.String()}
		if sig != "" {
			p["thoughtSignature"] = sig
		}
		rawp, _ := json.Marshal(p)
		blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text.String(), Raw: rawp, Provider: provider})
		text.Reset()
		sig = ""
	}
	usage, tier := &aiv1.Usage{}, res.Header.Get("x-gemini-service-tier")
	finish, finishMsg, blocked, answered := "", "", "", model
	calls := 0
	var queries []string
	var links []kit.Link
	err = kit.SSE(res.Body, func(_, data string) error {
		var ch chunk
		if json.Unmarshal([]byte(data), &ch) != nil {
			return nil
		}
		if ch.Error != nil {
			eb, _ := json.Marshal(map[string]any{"error": ch.Error})
			return cl.HTTP(nzInt(ch.Error.Code, 500), string(eb), model, 0)
		}
		if ch.ModelVersion != "" {
			answered = ch.ModelVersion
		}
		if ch.Tier != "" {
			tier = ch.Tier
		}
		if ch.Usage != nil {
			usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens = ch.Usage.Prompt, ch.Usage.Candidates+ch.Usage.Thoughts, ch.Usage.Cached
		}
		if ch.PromptFeedback != nil && ch.PromptFeedback.BlockReason != "" {
			blocked = ch.PromptFeedback.BlockReason
		}
		for _, cand := range ch.Candidates {
			for _, rp := range cand.Content.Parts {
				var p part
				if json.Unmarshal(rp, &p) != nil {
					continue
				}
				switch {
				case len(p.FunctionCall) > 0:
					flushText()
					b, err := callBlock(rp, p.FunctionCall, len(req.Msg.Messages), calls)
					if err != nil {
						return err
					}
					calls++
					blocks = append(blocks, b)
					if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ToolUse{ToolUse: b}}); err != nil {
						return err
					}
				case p.Thought:
					flushText()
					blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_OPAQUE, Raw: rp, Provider: provider})
				case p.Text != "" || p.Signature != "":
					if sig != "" && p.Text != "" { // a signed part is complete: start the next one
						flushText()
					}
					text.WriteString(p.Text)
					streamed += len(p.Text)
					if p.Signature != "" {
						sig = p.Signature
					}
					if p.Text != "" {
						if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: p.Text}}}); err != nil {
							return err
						}
					}
				default:
					flushText()
					blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_OPAQUE, Raw: rp, Provider: provider})
				}
			}
			if g := cand.Grounding; g != nil {
				queries = append(queries, g.Queries...)
				for _, ch := range g.Chunks {
					if ch.Web != nil {
						links = append(links, kit.Link{Title: ch.Web.Title, URL: ch.Web.URI})
					}
				}
			}
			if cand.FinishReason != "" {
				finish, finishMsg = cand.FinishReason, cand.FinishMessage
			}
		}
		return nil
	})
	if err != nil {
		var ke *kit.Error
		if errors.As(err, &ke) {
			return kit.Connect(err)
		}
		var ce *connect.Error
		if errors.As(err, &ce) {
			return err
		}
		if ctx.Err() != nil {
			return kit.Connect(cl.Transport(ctx.Err()))
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the stream from Gemini at %s broke off (%v): retry", c.BaseURL, err))
	}
	flushText()
	if links = kit.Dedup(links); searching && (len(links) > 0 || len(queries) > 0) {
		// Google gives the queries and sources of the whole turn, not per search: one pair.
		id := fmt.Sprintf("%sws_%d", idPrefix, len(req.Msg.Messages))
		var qs []string
		for _, q := range queries { // later chunks may repeat earlier ones
			if q != "" && !slices.Contains(qs, q) {
				qs = append(qs, q)
			}
		}
		q := strings.Join(qs, "; ")
		for _, b := range []*aiv1.Block{kit.SearchUse(id, q), kit.SearchResult(id, q, links, "")} {
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ServerTool{ServerTool: b}}); err != nil {
				return err
			}
			blocks = append(blocks, b)
		}
		for i := len(blocks) - 1; i >= 0; i-- { // the links after the answer; the raw part stays as Google sent it
			if b := blocks[i]; b.Type == aiv1.BlockType_BLOCK_TYPE_TEXT && b.Text != "" {
				cite := kit.Cite(links)
				b.Text += cite
				if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: cite}}}); err != nil {
					return err
				}
				break
			}
		}
	}
	done := &aiv1.Done{Message: &aiv1.Message{Role: "assistant", Content: blocks}, Usage: usage, Model: answered, Fast: kit.IsFast(tier), StopReason: "end_turn"}
	switch {
	case blocked != "":
		done.StopReason, done.Refusal = "refusal", fmt.Sprintf("Gemini blocked the prompt (%s). Rephrase it, or loosen Safety filter on this ai/gemini instance.", blocked)
	case finish == "MALFORMED_FUNCTION_CALL" || finish == "UNEXPECTED_TOOL_CALL":
		return connect.NewError(connect.CodeDataLoss, fmt.Errorf("the Gemini model %s produced a tool call it could not finish (%s %s): retry, or pick another model", model, finish, finishMsg))
	case finish == "MISSING_THOUGHT_SIGNATURE":
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the Gemini API refused the history: a tool call lost its thought signature (%s): start a new conversation", finishMsg))
	case calls > 0:
		done.StopReason = "tool_use"
	case finish == "MAX_TOKENS":
		done.StopReason = "max_tokens"
	case slices.Contains([]string{"SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "LANGUAGE", "IMAGE_SAFETY"}, finish):
		done.StopReason = "refusal"
		done.Refusal = fmt.Sprintf("Gemini stopped the reply (%s). %s", finish, firstOf(finishMsg, "Rephrase the request, or loosen Safety filter on this ai/gemini instance."))
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = uint64(streamed/4 + 1) //nolint:gosec // non-negative
	}
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: done}})
}

func nzInt(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

// callBlock keeps the whole part (with its thought signature) as raw; a call
// without an id gets one of Kild's, left out again on the way back.
func callBlock(rp, fc json.RawMessage, turn, i int) (*aiv1.Block, error) {
	var call struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(fc, &call); err != nil {
		return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("the Gemini API sent a tool call that is not JSON (%v): retry", err))
	}
	if len(call.Args) == 0 || string(call.Args) == "null" {
		call.Args = json.RawMessage(`{}`)
	}
	if call.ID == "" {
		call.ID = fmt.Sprintf("%s%d_%d", idPrefix, turn, i)
	}
	return &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: call.ID, Name: call.Name, Input: call.Args, Raw: rp, Provider: provider}, nil
}

// CountTokens asks models/{m}:countTokens (exact).
func (a *adapter) CountTokens(ctx context.Context, req *connect.Request[aiv1.CountTokensRequest]) (*connect.Response[aiv1.CountTokensResponse], error) {
	c := a.conf()
	if c.APIKey == "" && req.Msg.ApiKey == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(noKey))
	}
	model := firstOf(req.Msg.Model, c.DefaultModel)
	inner := request(req.Msg.System, req.Msg.Messages, req.Msg.Tools)
	inner["model"] = "models/" + model
	if cs, _ := inner["contents"].([]map[string]any); len(cs) == 0 { // the API wants at least one content
		inner["contents"] = []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": " "}}}}
	}
	raw, _ := json.Marshal(map[string]any{"generateContentRequest": inner})
	res, err := a.client(&c, req.Msg.ApiKey).Do(ctx, http.MethodPost, "/models/"+url.PathEscape(model)+":countTokens", raw, model)
	if err != nil {
		return nil, kit.Connect(err)
	}
	defer func() { _ = res.Body.Close() }()
	var v struct {
		Total uint64 `json:"totalTokens"`
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil || v.Total == 0 {
		return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: estimate.Tokens(req.Msg.System, req.Msg.Messages, req.Msg.Tools)}), nil //nolint:nilerr // an estimate still answers
	}
	return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: v.Total, Exact: true}), nil
}
