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
//     one block, with top-level automatic prompt caching, so the prefix stays
//     byte-stable and caches across turns;
//   - tool choice stays automatic (forced tool choice is refused by current
//     models);
//   - the stop reason is checked before content is read: a refusal is
//     reported with its explanation, and server-side fallbacks
//     (server-side-fallback-2026-07-01, fallbacks: "default") are on for the
//     models listed in fallbackModels;
//   - assistant blocks are replayed exactly as the API returned them (Block.raw,
//     from the SDK's ToParam), because thinking blocks are bound to the model
//     and the conversation.
package anthropic

import (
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

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const (
	ID       = "ai/anthropic"
	provider = "anthropic"
)

// ModelConf is one model the instance offers.
type ModelConf struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ContextTokens   uint64 `json:"contextTokens"`
	MaxOutputTokens uint64 `json:"maxOutputTokens"`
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
	RequestTimeoutSecs int         `json:"requestTimeoutSeconds"`
	MaxRetries         *int        `json:"maxRetries"`
}

// DefaultModels is the Claude 5.5 family (D105); the default model is a setting.
var DefaultModels = []ModelConf{
	{ID: "claude-opus-5-5", Name: "Claude Opus 5.5", ContextTokens: 1_000_000, MaxOutputTokens: 128_000},
	{ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", ContextTokens: 1_000_000, MaxOutputTokens: 128_000},
	{ID: "claude-haiku-5-5", Name: "Claude Haiku 5.5", ContextTokens: 1_000_000, MaxOutputTokens: 128_000},
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Anthropic",
  "properties": {
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API key",
      "description": "An Anthropic API key (console.anthropic.com → API keys). Stored sealed. People can also bring their own key in Settings → AI.",
      "x-ui": {"group": "Anthropic", "order": 1, "widget": "password"}},
    "defaultModel": {"type": "string", "default": "claude-opus-5-5", "title": "Default model",
      "description": "Used when the assistant or a coding task names no model.", "x-ui": {"group": "Models", "order": 10}},
    "models": {"type": "array", "title": "Models offered", "description": "Empty: Claude Opus 5.5, Sonnet 5.5 and Haiku 5.5.",
      "items": {"type": "object", "properties": {"id": {"type": "string"}, "name": {"type": "string"},
        "contextTokens": {"type": "integer", "minimum": 1}, "maxOutputTokens": {"type": "integer", "minimum": 1}}, "required": ["id"]},
      "x-ui": {"group": "Models", "order": 11, "advanced": true}},
    "maxTokens": {"type": "integer", "default": 64000, "minimum": 256, "maximum": 128000, "title": "Longest reply",
      "description": "max_tokens of each turn when the caller sets none.", "x-ui": {"group": "Models", "order": 12, "unit": "tokens"}},
    "effort": {"type": "string", "default": "high", "enum": ["", "low", "medium", "high", "xhigh", "max"], "title": "Effort",
      "description": "How hard the model thinks (output_config.effort) when the caller sets none. Empty: the model's own default.", "x-ui": {"group": "Models", "order": 13}},
    "fallbackModels": {"type": "array", "items": {"type": "string"}, "default": ["claude-opus-5-5", "claude-sonnet-5-5"], "title": "Server-side fallbacks for",
      "description": "Models whose refusals are re-served by Anthropic's default fallback model in the same call. Models without server-side fallbacks must not be listed.",
      "x-ui": {"group": "Models", "order": 14, "advanced": true}},
    "promptCaching": {"type": "boolean", "default": true, "title": "Prompt caching",
      "description": "Cache the tools, system prompt and conversation prefix between turns (cheaper, faster).", "x-ui": {"group": "Models", "order": 15, "advanced": true}},
    "baseUrl": {"type": "string", "default": "https://api.anthropic.com", "pattern": "^https?://", "title": "API URL",
      "x-ui": {"group": "Connection", "order": 20, "widget": "url", "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 5, "maximum": 3600, "title": "Turn timeout",
      "x-ui": {"group": "Connection", "order": 21, "unit": "s", "advanced": true}},
    "maxRetries": {"type": "integer", "default": 2, "minimum": 0, "maximum": 10, "title": "Retries",
      "description": "Retries of rate-limited or overloaded requests, with the SDK's backoff.", "x-ui": {"group": "Connection", "order": 22, "advanced": true}}
  }
}`)

type adapter struct {
	aiv1connect.UnimplementedAIServiceHandler
	cfg sdk.Config[Config]
}

// New is the Factory.
func New(_ *sdk.Env) (*sdk.Plugin, error) {
	a := &adapter{}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ai", Version: "0.1.0", DisplayName: "Anthropic", Icon: "sparkles",
			Description:    "Claude through the Messages API: streaming, tool use, prompt caching, server-side fallbacks.",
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
	}, nil
}

func (a *adapter) conf() Config {
	c := *a.cfg.Get()
	if c.BaseURL == "" {
		c.BaseURL = "https://api.anthropic.com"
	}
	if len(c.Models) == 0 {
		c.Models = DefaultModels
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
	return c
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
	return sdkai.NewClient(opts...)
}

const noKey = "no Anthropic API key: add one to this ai/anthropic instance (Settings → Components → Anthropic → API key), or bring your own in Settings → AI (ai.user_key)"

func (a *adapter) GetCapabilities(context.Context, *connect.Request[aiv1.GetCapabilitiesRequest]) (*connect.Response[aiv1.GetCapabilitiesResponse], error) {
	c := a.conf()
	caps := &aiv1.Capabilities{Provider: provider, DefaultModel: c.DefaultModel, Available: c.APIKey != "", PromptCaching: true, ExactTokenCount: true}
	if !caps.Available {
		caps.UnavailableReason = noKey
	}
	for _, m := range c.Models {
		caps.Models = append(caps.Models, &aiv1.Model{Id: m.ID, DisplayName: firstOf(m.Name, m.ID), ContextTokens: firstNZ(m.ContextTokens, 200_000),
			MaxOutputTokens: firstNZ(m.MaxOutputTokens, 64_000), Tools: true, IsDefault: m.ID == c.DefaultModel})
	}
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
	for i, m := range in {
		blocks := make([]json.RawMessage, 0, len(m.Content))
		for _, b := range m.Content {
			if len(b.Raw) > 0 && b.Provider == provider {
				blocks = append(blocks, b.Raw)
				continue
			}
			var v any
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				if b.Text == "" {
					continue // the API refuses empty text blocks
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
		raw, err := json.Marshal(map[string]any{"role": m.Role, "content": blocks})
		if err != nil {
			return nil, err
		}
		out = append(out, param.Override[sdkai.BetaMessageParam](json.RawMessage(raw)))
	}
	return out, nil
}

func tools(in []*aiv1.Tool) []sdkai.BetaToolUnionParam {
	out := make([]sdkai.BetaToolUnionParam, 0, len(in))
	for _, t := range in {
		schema := json.RawMessage(t.InputSchema)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		raw, _ := json.Marshal(map[string]any{"name": t.Name, "description": t.Description, "input_schema": schema})
		tp := param.Override[sdkai.BetaToolParam](json.RawMessage(raw))
		out = append(out, sdkai.BetaToolUnionParam{OfTool: &tp})
	}
	return out
}

func (a *adapter) params(c Config, req *aiv1.StreamRequest) (sdkai.BetaMessageNewParams, error) {
	model := firstOf(req.Model, c.DefaultModel)
	msgs, err := messages(req.Messages)
	if err != nil {
		return sdkai.BetaMessageNewParams{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	p := sdkai.BetaMessageNewParams{Model: sdkai.Model(model), MaxTokens: int64(firstNZ(uint64(req.MaxTokens), uint64(c.MaxTokens))), //nolint:gosec // small
		Messages: msgs, Tools: tools(req.Tools)}
	if req.System != "" {
		p.System = []sdkai.BetaTextBlockParam{{Text: req.System}}
	}
	if c.PromptCaching == nil || *c.PromptCaching {
		p.CacheControl = sdkai.NewBetaCacheControlEphemeralParam()
	}
	if e := firstOf(req.Effort, c.Effort); e != "" {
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

func (a *adapter) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamEvent]) error {
	c := a.conf()
	if c.APIKey == "" && req.Msg.ApiKey == "" {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(noKey))
	}
	p, err := a.params(c, req.Msg)
	if err != nil {
		return err
	}
	cl := a.client(c, req.Msg.ApiKey)
	stream := cl.Beta.Messages.NewStreaming(ctx, p)
	defer func() { _ = stream.Close() }()
	var acc sdkai.BetaMessage
	sentTools := 0
	for stream.Next() {
		ev := stream.Current()
		if err := acc.Accumulate(ev); err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("anthropic stream: %w", err))
		}
		switch ev.Type {
		case "content_block_delta":
			if ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
				if err := st.Send(&aiv1.StreamEvent{Event: &aiv1.StreamEvent_Text{Text: &aiv1.TextDelta{Text: ev.Delta.Text}}}); err != nil {
					return err
				}
			}
		case "content_block_stop":
			// A tool call is complete once its block stops.
			for ; sentTools < len(acc.Content); sentTools++ {
				b := acc.Content[sentTools]
				if b.Type != "tool_use" {
					continue
				}
				if err := st.Send(&aiv1.StreamEvent{Event: &aiv1.StreamEvent_ToolUse{ToolUse: block(b)}}); err != nil {
					return err
				}
			}
		}
	}
	if err := stream.Err(); err != nil {
		return apiError(err, string(p.Model))
	}
	done := &aiv1.Done{Message: &aiv1.Message{Role: "assistant"}, StopReason: string(acc.StopReason), Model: string(acc.Model),
		Usage: &aiv1.Usage{InputTokens: u64(acc.Usage.InputTokens), OutputTokens: u64(acc.Usage.OutputTokens),
			CacheReadTokens: u64(acc.Usage.CacheReadInputTokens), CacheWriteTokens: u64(acc.Usage.CacheCreationInputTokens)}}
	if acc.StopReason == "refusal" {
		done.Refusal = firstOf(acc.StopDetails.Explanation, "The model declined this request ("+string(acc.StopDetails.Category)+").")
	}
	for _, b := range acc.Content {
		done.Message.Content = append(done.Message.Content, block(b))
	}
	return st.Send(&aiv1.StreamEvent{Event: &aiv1.StreamEvent_Done{Done: done}})
}

func u64(n int64) uint64 { return uint64(max(n, 0)) }

// block keeps the API's own JSON (via ToParam, the SDK's round-trip) so the
// next turn replays it unchanged.
func block(b sdkai.BetaContentBlockUnion) *aiv1.Block {
	raw, _ := json.Marshal(b.ToParam())
	out := &aiv1.Block{Raw: raw, Provider: provider}
	switch b.Type {
	case "text":
		out.Type, out.Text = aiv1.BlockType_BLOCK_TYPE_TEXT, b.Text
	case "tool_use":
		out.Type, out.Id, out.Name = aiv1.BlockType_BLOCK_TYPE_TOOL_USE, b.ID, b.Name
		out.Input = []byte(b.JSON.Input.Raw())
		if len(out.Input) == 0 {
			out.Input = []byte(`{}`)
		}
	default:
		out.Type = aiv1.BlockType_BLOCK_TYPE_OPAQUE
	}
	return out
}

// apiError says what the API answered, why and the fix.
func apiError(err error, model string) error {
	var ae *sdkai.Error
	if !errors.As(err, &ae) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("the turn was stopped before Anthropic finished (%v): raise requestTimeoutSeconds on the ai/anthropic instance if turns are long", err))
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach Anthropic (%v): check the server's internet access and the instance's API URL", err))
	}
	msg := ae.Error()
	switch ae.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("the Anthropic API refused the API key (%s): check the key on the ai/anthropic instance or in Settings → AI", msg))
	case http.StatusNotFound:
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("the Anthropic API has no model %q (%s): pick one of the instance's models, or fix its model list", model, msg))
	case http.StatusTooManyRequests, 529:
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the Anthropic API is rate limiting or overloaded (%s): wait a moment and retry, or raise your organization's limits", msg))
	case http.StatusBadRequest:
		if strings.Contains(msg, "credit") {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the Anthropic API refused the request for billing (%s): add credits to the organization", msg))
		}
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the Anthropic API refused the request for %s (%s)", model, msg))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the Anthropic API answered %d (%s): retry later", ae.StatusCode, msg))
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
	for _, t := range tools(req.Msg.Tools) {
		p.Tools = append(p.Tools, sdkai.BetaMessageCountTokensParamsToolUnion{OfTool: t.OfTool})
	}
	cl := a.client(c, req.Msg.ApiKey)
	res, err := cl.Beta.Messages.CountTokens(ctx, p)
	if err != nil {
		return nil, apiError(err, model)
	}
	return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: u64(res.InputTokens), Exact: true}), nil
}
