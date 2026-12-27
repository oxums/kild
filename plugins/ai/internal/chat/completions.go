package chat

// Chat Completions (POST {base}/chat/completions, "stream": true): server-sent
// chat.completion.chunk objects. choices[0].delta.content carries text;
// delta.tool_calls carries tool calls in pieces keyed by index (id and
// function.name first, then function.arguments as JSON fragments);
// finish_reason ends the turn; with stream_options.include_usage the last
// chunk carries usage. Tool results go back as role "tool" messages.
// OpenRouter adds delta.reasoning_details, which must go back unchanged on
// the assistant message (kept as one opaque raw block). Web search
// (Spec.WebSearch) cites its sources as url_citation annotations (on the
// message, or streamed on a delta): they become Markdown links after the text
// (kit.Cite) and one server tool block pair listing them (the API names no
// queries, so the query is empty).
//
// Mistral's API and the chat templates of many local models want an assistant
// message before each one of the person, with words or calls in it. An answer
// that was stopped, cut off or failed leaves none, so Messages puts one there.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
)

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Messages turns contract messages into Chat Completions messages; raw
// blocks tagged tag (reasoning_details) ride on their assistant message.
func Messages(system string, in []*aiv1.Message, tag string) []map[string]any {
	var out []map[string]any
	if system != "" {
		out = append(out, map[string]any{"role": "system", "content": system})
	}
	user := func(content any) {
		if n := len(out); n > 0 && (out[n-1]["role"] == "tool" || out[n-1]["role"] == "user") {
			out = append(out, map[string]any{"role": "assistant", "content": "…"})
		}
		out = append(out, map[string]any{"role": "user", "content": content})
	}
	for _, m := range in {
		var text strings.Builder
		var calls []toolCall
		var reasoning json.RawMessage
		var files []any // image_url and file parts of a user message
		for _, b := range m.Content {
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				text.WriteString(b.Text)
			case aiv1.BlockType_BLOCK_TYPE_IMAGE:
				if len(b.Data) > 0 {
					files = append(files, map[string]any{"type": "image_url", "image_url": map[string]any{"url": DataURL(b)}})
				}
			case aiv1.BlockType_BLOCK_TYPE_DOCUMENT:
				if len(b.Data) > 0 {
					files = append(files, map[string]any{"type": "file", "file": map[string]any{"filename": b.Name, "file_data": DataURL(b)}})
				}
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
			case aiv1.BlockType_BLOCK_TYPE_OPAQUE:
				if b.Provider == tag && len(b.Raw) > 0 {
					reasoning = b.Raw
				}
			}
		}
		if m.Role == "assistant" {
			if text.Len() == 0 && len(calls) == 0 {
				continue
			}
			msg := map[string]any{"role": "assistant", "content": text.String()}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
			}
			if reasoning != nil {
				msg["reasoning_details"] = reasoning
			}
			out = append(out, msg)
		} else if len(files) > 0 {
			parts := []any{}
			if text.Len() > 0 {
				parts = append(parts, map[string]any{"type": "text", "text": text.String()})
			}
			user(append(parts, files...))
		} else if text.Len() > 0 {
			user(text.String())
		}
	}
	return out
}

// DataURL is an image or document block as a data: URL, the form both of
// OpenAI's APIs take inline.
func DataURL(b *aiv1.Block) string {
	return "data:" + b.MediaType + ";base64," + base64.StdEncoding.EncodeToString(b.Data)
}

func chatTools(in []*aiv1.Tool) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, t := range in {
		out = append(out, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": toolSchema(t)}})
	}
	return out
}

// annotation is a url_citation: {"type": "url_citation", "url_citation": {url, title, …}}.
type annotation struct {
	Citation *kit.Link `json:"url_citation"`
}

type chunk struct {
	Model   string `json:"model"`
	Tier    string `json:"service_tier"`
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
			ReasoningDetails []map[string]any `json:"reasoning_details"`
			Annotations      []annotation     `json:"annotations"`
		} `json:"delta"`
		Message *struct {
			Annotations []annotation `json:"annotations"`
		} `json:"message"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     uint64 `json:"prompt_tokens"`
		CompletionTokens uint64 `json:"completion_tokens"`
		Details          *struct {
			Cached     uint64 `json:"cached_tokens"`
			CacheWrite uint64 `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
	} `json:"error"`
}

func (a *adapter) streamChat(ctx context.Context, t *turn, req *aiv1.StreamRequest, st streamer) error {
	c := &t.c
	maxTok := req.MaxTokens
	if maxTok == 0 {
		maxTok = c.MaxTokens
	}
	body := map[string]any{"model": t.model, "stream": true, "messages": Messages(req.System, a.unread.Without(req.Messages), t.tag), c.MaxTokensField: maxTok}
	if *c.IncludeUsage {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(req.Tools) > 0 {
		body["tools"], body["tool_choice"] = chatTools(req.Tools), "auto"
	}
	if t.effort != "" {
		body["reasoning_effort"] = t.effort
	}
	if req.User != "" {
		body["user"] = req.User
	}
	searching := a.webSearch(t, req.WebSearch, body)
	a.cacheParams(c, req.System, body)
	if a.spec.Body != nil {
		a.spec.Body(c, t.model, body)
	}
	res, err := a.post(ctx, t, req, "/chat/completions", body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	msg := &aiv1.Message{Role: "assistant"}
	var text strings.Builder
	calls := map[int]*aiv1.Block{}
	var reasoning []map[string]any
	var links []kit.Link
	stop, answered, fast := "", t.model, false
	usage := &aiv1.Usage{}
	err = kit.SSE(res.Body, func(_, data string) error {
		if data == "[DONE]" {
			return io.EOF
		}
		var ch chunk
		if json.Unmarshal([]byte(data), &ch) != nil {
			return nil // a keep-alive or a server's private event
		}
		if ch.Error != nil {
			return &kit.Error{Status: 200, Code: connect.CodeUnavailable, Msg: fmt.Sprintf("%s stopped the turn with model %s: %s (%v); retry, or pick another model", t.cl.Base, t.model, ch.Error.Message, ch.Error.Code)}
		}
		if ch.Model != "" {
			answered = ch.Model
		}
		fast = fast || kit.IsFast(ch.Tier)
		if ch.Usage != nil {
			usage.InputTokens, usage.OutputTokens = ch.Usage.PromptTokens, ch.Usage.CompletionTokens
			if ch.Usage.Details != nil {
				usage.CacheReadTokens, usage.CacheWriteTokens = ch.Usage.Details.Cached, ch.Usage.Details.CacheWrite
			}
		}
		for _, choice := range ch.Choices {
			// Sent even when empty (reasoning, tool arguments): Kild's sign of life (ai.turn.idle_timeout).
			text.WriteString(choice.Delta.Content)
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: choice.Delta.Content}}}); err != nil {
				return err
			}
			reasoning = mergeDetails(reasoning, choice.Delta.ReasoningDetails)
			anns := choice.Delta.Annotations
			if choice.Message != nil {
				anns = append(anns, choice.Message.Annotations...)
			}
			for _, an := range anns {
				if an.Citation != nil {
					links = append(links, *an.Citation)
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
		return nil
	})
	if err != nil {
		if _, ok := err.(*kit.Error); ok {
			return err
		}
		if ctx.Err() != nil {
			return t.cl.Transport(ctx.Err())
		}
		return &kit.Error{Code: connect.CodeUnavailable, Msg: fmt.Sprintf("the stream from %s broke off (%v): retry; if it keeps happening, a proxy between Kild and the server may cut long responses", t.cl.Base, err)}
	}
	if len(reasoning) > 0 {
		raw, _ := json.Marshal(reasoning)
		msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_OPAQUE, Raw: raw, Provider: t.tag})
	}
	if links = kit.Dedup(links); searching && len(links) > 0 {
		id := fmt.Sprintf("ws_%d", len(req.Messages))
		for _, b := range []*aiv1.Block{kit.SearchUse(id, ""), kit.SearchResult(id, "", links, "")} {
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ServerTool{ServerTool: b}}); err != nil {
				return err
			}
			msg.Content = append(msg.Content, b)
		}
		if text.Len() > 0 {
			cite := kit.Cite(links)
			text.WriteString(cite)
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: cite}}}); err != nil {
				return err
			}
		}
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
		if strings.HasPrefix(b.Name, "openrouter:") { // a server tool OpenRouter ran itself: never Kild's to run
			delete(calls, i)
			continue
		}
		if len(bytes.TrimSpace(b.Input)) == 0 {
			b.Input = []byte(`{}`)
		}
		if !json.Valid(b.Input) {
			return &kit.Error{Code: connect.CodeDataLoss, Msg: fmt.Sprintf("%s sent tool call %s with arguments that are not JSON (%q): the reply was probably cut short (raise maxTokens on this %s instance), or model %s does not handle tools well", t.cl.Base, b.Name, b.Input, a.spec.Info.ID, t.model)}
		}
		if b.Id == "" {
			b.Id = fmt.Sprintf("call_%d_%d", len(req.Messages), i)
		}
		if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ToolUse{ToolUse: b}}); err != nil {
			return err
		}
		msg.Content = append(msg.Content, b)
	}
	done := &aiv1.Done{Message: msg, Usage: usage, Model: answered, Fast: fast, StopReason: map[string]string{
		"stop": "end_turn", "tool_calls": "tool_use", "function_call": "tool_use", "length": "max_tokens", "content_filter": "refusal", "": "end_turn"}[stop]}
	if done.StopReason == "" {
		done.StopReason = stop
	}
	if len(calls) > 0 {
		done.StopReason = "tool_use" // some servers say "stop" after tool calls
	}
	if done.StopReason == "refusal" {
		done.Refusal = "The provider's content filter stopped the reply. Rephrase the request, or pick another model."
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = uint64(text.Len()/4 + 1) //nolint:gosec // non-negative
	}
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: done}})
}

// mergeDetails appends streamed reasoning_details, joining pieces of the
// same detail (same index and type) the way OpenRouter's clients do.
func mergeDetails(acc, in []map[string]any) []map[string]any {
	for _, d := range in {
		if n := len(acc); n > 0 {
			last := acc[n-1]
			if fmt.Sprint(last["index"]) == fmt.Sprint(d["index"]) && last["type"] == d["type"] {
				for _, k := range []string{"text", "summary", "data"} {
					if s, ok := d[k].(string); ok {
						prev, _ := last[k].(string)
						last[k] = prev + s
					}
				}
				for k, v := range d {
					if _, joined := map[string]bool{"text": true, "summary": true, "data": true}[k]; !joined && v != nil {
						last[k] = v
					}
				}
				continue
			}
		}
		acc = append(acc, d)
	}
	return acc
}

// streamer is the server stream (an interface so tests can fake it).
type streamer interface {
	Send(*aiv1.StreamResponse) error
}
