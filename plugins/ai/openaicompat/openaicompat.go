// Package openaicompat is ai/openai-compat: any endpoint that speaks the
// OpenAI Chat Completions API (POST {baseUrl}/chat/completions with
// "stream": true), which covers OpenAI itself and most local servers
// (Ollama, vLLM, LM Studio, llama.cpp's server, LiteLLM, OpenRouter).
//
// The streamed shape (server-sent events of chat.completion.chunk objects):
// choices[0].delta.content carries text; choices[0].delta.tool_calls carries
// tool calls in pieces keyed by index (id and function.name first, then
// function.arguments as JSON fragments); finish_reason ends the turn
// ("stop", "tool_calls", "length", "content_filter"); with
// stream_options.include_usage the last chunk carries usage. Tool results go
// back as role "tool" messages with tool_call_id. No SDK: one request shape
// and one SSE reader, so any compatible server works.
package openaicompat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	"github.com/lu2000luk/kild/plugins/ai/internal/estimate"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "ai/openai-compat"

// ModelConf is one model the endpoint offers.
type ModelConf struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ContextTokens   uint64 `json:"contextTokens"`
	MaxOutputTokens uint64 `json:"maxOutputTokens"`
}

// Header is one extra request header (a list, so the settings form can render it).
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
	MaxTokens          uint32      `json:"maxTokens"`
	Headers            []Header    `json:"headers"`
	RequestTimeoutSecs int         `json:"requestTimeoutSeconds"`
	IncludeUsage       *bool       `json:"includeUsage"`
	ReasoningEffort    bool        `json:"reasoningEffort"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "OpenAI-compatible",
  "properties": {
    "baseUrl": {"type": "string", "default": "http://localhost:11434/v1", "pattern": "^https?://", "title": "API URL",
      "description": "Up to and including /v1. OpenAI: https://api.openai.com/v1; Ollama: http://localhost:11434/v1; vLLM: http://HOST:8000/v1.",
      "x-ui": {"group": "Endpoint", "order": 1, "widget": "url"}},
    "apiKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API key",
      "description": "Sent as a Bearer token. Local servers usually need none.", "x-ui": {"group": "Endpoint", "order": 2, "widget": "password"}},
    "defaultModel": {"type": "string", "default": "", "title": "Default model",
      "description": "The model name the endpoint knows, e.g. gpt-5.1 or qwen3-coder.", "x-ui": {"group": "Models", "order": 10}},
    "models": {"type": "array", "title": "Models offered", "default": [],
      "items": {"type": "object", "properties": {"id": {"type": "string"}, "name": {"type": "string"},
        "contextTokens": {"type": "integer", "minimum": 1}, "maxOutputTokens": {"type": "integer", "minimum": 1}}, "required": ["id"]},
      "description": "Empty: just the default model, with a 128k context.", "x-ui": {"group": "Models", "order": 11}},
    "maxTokens": {"type": "integer", "default": 16000, "minimum": 64, "maximum": 1000000, "title": "Longest reply",
      "x-ui": {"group": "Models", "order": 12, "unit": "tokens"}},
    "reasoningEffort": {"type": "boolean", "default": false, "title": "Send reasoning effort",
      "description": "Pass the caller's effort as reasoning_effort (reasoning models only; others refuse it).", "x-ui": {"group": "Models", "order": 13, "advanced": true}},
    "includeUsage": {"type": "boolean", "default": true, "title": "Ask for usage",
      "description": "stream_options.include_usage, for token accounting. Turn off for servers that refuse it.", "x-ui": {"group": "Endpoint", "order": 3, "advanced": true}},
    "headers": {"type": "array", "default": [], "title": "Extra headers",
      "items": {"type": "object", "properties": {"name": {"type": "string"}, "value": {"type": "string"}}, "required": ["name"]},
      "x-ui": {"group": "Endpoint", "order": 4, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 5, "maximum": 3600, "title": "Turn timeout",
      "x-ui": {"group": "Endpoint", "order": 5, "unit": "s", "advanced": true}}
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
			ID: ID, Kind: "ai", Version: "0.1.0", DisplayName: "OpenAI-compatible", Icon: "sparkles",
			Description:    "Any Chat Completions endpoint: OpenAI, Ollama, vLLM, LM Studio, LiteLLM, OpenRouter.",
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
		c.BaseURL = "http://localhost:11434/v1"
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = 16000
	}
	if c.RequestTimeoutSecs == 0 {
		c.RequestTimeoutSecs = 600
	}
	if len(c.Models) == 0 && c.DefaultModel != "" {
		c.Models = []ModelConf{{ID: c.DefaultModel}}
	}
	if c.DefaultModel == "" && len(c.Models) > 0 {
		c.DefaultModel = c.Models[0].ID
	}
	return c
}

const noModel = "no model is set: put the model's name in Default model on this ai/openai-compat instance (Settings → Components), e.g. gpt-5.1 or qwen3-coder"

func (a *adapter) GetCapabilities(context.Context, *connect.Request[aiv1.GetCapabilitiesRequest]) (*connect.Response[aiv1.GetCapabilitiesResponse], error) {
	c := a.conf()
	caps := &aiv1.Capabilities{Provider: "openai-compat", DefaultModel: c.DefaultModel, Available: c.DefaultModel != ""}
	if !caps.Available {
		caps.UnavailableReason = noModel
	}
	for _, m := range c.Models {
		name := m.Name
		if name == "" {
			name = m.ID
		}
		caps.Models = append(caps.Models, &aiv1.Model{Id: m.ID, DisplayName: name, ContextTokens: nz(m.ContextTokens, 128_000),
			MaxOutputTokens: nz(m.MaxOutputTokens, uint64(c.MaxTokens)), Tools: true, IsDefault: m.ID == c.DefaultModel})
	}
	return connect.NewResponse(&aiv1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

func nz(a, b uint64) uint64 {
	if a != 0 {
		return a
	}
	return b
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Messages turns contract messages into Chat Completions messages.
func Messages(system string, in []*aiv1.Message) []map[string]any {
	var out []map[string]any
	if system != "" {
		out = append(out, map[string]any{"role": "system", "content": system})
	}
	for _, m := range in {
		var text strings.Builder
		var calls []toolCall
		for _, b := range m.Content {
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				text.WriteString(b.Text)
			case aiv1.BlockType_BLOCK_TYPE_TOOL_USE:
				tc := toolCall{ID: b.Id, Type: "function"}
				tc.Function.Name, tc.Function.Arguments = b.Name, string(b.Input)
				if tc.Function.Arguments == "" {
					tc.Function.Arguments = "{}"
				}
				calls = append(calls, tc)
			case aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				content := b.Text
				if b.IsError {
					content = "Error: " + content
				}
				out = append(out, map[string]any{"role": "tool", "tool_call_id": b.ToolUseId, "content": content})
			}
		}
		if m.Role == "assistant" {
			msg := map[string]any{"role": "assistant", "content": text.String()}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
			}
			out = append(out, msg)
		} else if text.Len() > 0 {
			out = append(out, map[string]any{"role": "user", "content": text.String()})
		}
	}
	return out
}

func toolDefs(in []*aiv1.Tool) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, t := range in {
		schema := json.RawMessage(t.InputSchema)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": schema}})
	}
	return out
}

type chunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     uint64 `json:"prompt_tokens"`
		CompletionTokens uint64 `json:"completion_tokens"`
		Details          *struct {
			Cached uint64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (a *adapter) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamEvent]) error {
	c := a.conf()
	model := req.Msg.Model
	if model == "" {
		model = c.DefaultModel
	}
	if model == "" {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(noModel))
	}
	maxTok := req.Msg.MaxTokens
	if maxTok == 0 {
		maxTok = c.MaxTokens
	}
	body := map[string]any{"model": model, "stream": true, "messages": Messages(req.Msg.System, req.Msg.Messages), "max_tokens": maxTok}
	if c.IncludeUsage == nil || *c.IncludeUsage {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(req.Msg.Tools) > 0 {
		body["tools"], body["tool_choice"] = toolDefs(req.Msg.Tools), "auto"
	}
	if c.ReasoningEffort && req.Msg.Effort != "" {
		body["reasoning_effort"] = req.Msg.Effort
	}
	if req.Msg.User != "" {
		body["user"] = req.Msg.User
	}
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.RequestTimeoutSecs)*time.Second)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("API URL %q: %w", c.BaseURL, err))
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "text/event-stream")
	key := req.Msg.ApiKey
	if key == "" {
		key = c.APIKey
	}
	if key != "" {
		hr.Header.Set("Authorization", "Bearer "+key)
	}
	for _, h := range c.Headers {
		hr.Header.Set(h.Name, h.Value)
	}
	res, err := http.DefaultClient.Do(hr)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("could not reach %s (%v): check the instance's API URL and that the server is running", c.BaseURL, err))
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return httpError(res.StatusCode, strings.TrimSpace(string(b)), model, c.BaseURL)
	}
	msg := &aiv1.Message{Role: "assistant"}
	var text strings.Builder
	calls := map[int]*aiv1.Block{}
	stop, answered := "", model
	usage := &aiv1.Usage{}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var ch chunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			continue // a keep-alive or a server's private event
		}
		if ch.Error != nil {
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s stopped the turn: %s", c.BaseURL, ch.Error.Message))
		}
		if ch.Model != "" {
			answered = ch.Model
		}
		if ch.Usage != nil {
			usage.InputTokens, usage.OutputTokens = ch.Usage.PromptTokens, ch.Usage.CompletionTokens
			if ch.Usage.Details != nil {
				usage.CacheReadTokens = ch.Usage.Details.Cached
			}
		}
		for _, choice := range ch.Choices {
			if d := choice.Delta.Content; d != "" {
				text.WriteString(d)
				if err := st.Send(&aiv1.StreamEvent{Event: &aiv1.StreamEvent_Text{Text: &aiv1.TextDelta{Text: d}}}); err != nil {
					return err
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				b := calls[tc.Index]
				if b == nil {
					b = &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE}
					calls[tc.Index] = b
				}
				if tc.ID != "" {
					b.Id = tc.ID
				}
				b.Name += tc.Function.Name
				b.Input = append(b.Input, tc.Function.Arguments...)
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				stop = *choice.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("the stream from %s broke off: %w", c.BaseURL, err))
	}
	if text.Len() > 0 {
		msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text.String()})
	}
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		b := calls[i]
		if len(bytes.TrimSpace(b.Input)) == 0 {
			b.Input = []byte(`{}`)
		}
		if !json.Valid(b.Input) {
			return connect.NewError(connect.CodeDataLoss, fmt.Errorf("%s sent tool call %s with arguments that are not JSON (%q): the model may need a larger max tokens, or does not support tools well", c.BaseURL, b.Name, b.Input))
		}
		if b.Id == "" {
			b.Id = fmt.Sprintf("call_%d", i)
		}
		if err := st.Send(&aiv1.StreamEvent{Event: &aiv1.StreamEvent_ToolUse{ToolUse: b}}); err != nil {
			return err
		}
		msg.Content = append(msg.Content, b)
	}
	done := &aiv1.Done{Message: msg, Usage: usage, Model: answered, StopReason: map[string]string{
		"stop": "end_turn", "tool_calls": "tool_use", "function_call": "tool_use", "length": "max_tokens", "content_filter": "refusal", "": "end_turn"}[stop]}
	if done.StopReason == "" {
		done.StopReason = stop
	}
	if len(calls) > 0 {
		done.StopReason = "tool_use" // some servers say "stop" after tool calls
	}
	if done.StopReason == "refusal" {
		done.Refusal = "The endpoint's content filter stopped the reply."
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = uint64(text.Len()/4 + 1) //nolint:gosec // non-negative
	}
	return st.Send(&aiv1.StreamEvent{Event: &aiv1.StreamEvent_Done{Done: done}})
}

func httpError(code int, body, model, base string) error {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s refused the API key (%d %s): check the key on the ai/openai-compat instance or in Settings → AI", base, code, body))
	case http.StatusNotFound:
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s has no model %q, or the API URL is wrong (%d %s): check the model name and that the URL ends in /v1", base, model, code, body))
	case http.StatusTooManyRequests:
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s is rate limiting (%s): wait and retry", base, body))
	case http.StatusBadRequest:
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s refused the request for %s (%s)", base, model, body))
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s answered %d (%s): retry later", base, code, body))
}

// CountTokens estimates: the Chat Completions API has no counting endpoint.
func (a *adapter) CountTokens(_ context.Context, req *connect.Request[aiv1.CountTokensRequest]) (*connect.Response[aiv1.CountTokensResponse], error) {
	return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: estimate.Tokens(req.Msg.System, req.Msg.Messages, req.Msg.Tools)}), nil
}
