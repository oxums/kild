package chat

// The Responses API (POST {base}/responses, "stream": true), stateless
// (store false): Kild keeps the history and replays every output item the
// API returned (reasoning items with their encrypted_content, messages,
// function calls) exactly, as OpenAI's reasoning guide asks. Events used:
// response.output_text.delta (text), response.refusal.delta,
// response.output_item.done (each finished item, function calls whole),
// response.completed / response.incomplete (usage, status), response.failed
// and error. Web search (Spec.WebSearch) comes back as web_search_call items,
// shown as server tool blocks and replayed whole, and as url_citation
// annotations, rendered as Markdown links (kit.Cite).

import (
	"context"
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

// input turns contract messages into Responses input items.
func input(in []*aiv1.Message, tag string, store bool) []any {
	var out []any
	for _, m := range in {
		for _, b := range m.Content {
			if len(b.Raw) > 0 && b.Provider == tag {
				out = append(out, replay(b.Raw, store))
				continue
			}
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_TEXT:
				if b.Text != "" {
					out = append(out, map[string]any{"role": m.Role, "content": b.Text})
				}
			case aiv1.BlockType_BLOCK_TYPE_IMAGE:
				if len(b.Data) > 0 {
					out = append(out, map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": DataURL(b)}}})
				}
			case aiv1.BlockType_BLOCK_TYPE_DOCUMENT:
				if len(b.Data) > 0 {
					out = append(out, map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_file", "filename": b.Name, "file_data": DataURL(b)}}})
				}
			case aiv1.BlockType_BLOCK_TYPE_TOOL_USE:
				args := string(b.Input)
				if args == "" {
					args = "{}"
				}
				out = append(out, map[string]any{"type": "function_call", "call_id": b.Id, "name": b.Name, "arguments": args})
			case aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
				content := b.Text
				if b.IsError {
					content = "Error: " + content
				}
				out = append(out, map[string]any{"type": "function_call_output", "call_id": b.ToolUseId, "output": content})
			}
		}
	}
	return out
}

// replay sends an item back as returned; without storage its id would point
// at nothing, so it goes (the encrypted reasoning carries the state).
func replay(raw []byte, store bool) any {
	if store {
		return json.RawMessage(raw)
	}
	var item map[string]any
	if json.Unmarshal(raw, &item) != nil || item["type"] == "web_search_call" { // id and status are required on this one
		return json.RawMessage(raw)
	}
	delete(item, "id")
	delete(item, "status")
	return item
}

func respTools(in []*aiv1.Tool) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, t := range in {
		out = append(out, map[string]any{"type": "function", "name": t.Name, "description": t.Description, "parameters": toolSchema(t), "strict": false})
	}
	return out
}

func (a *adapter) respBody(t *turn, system string, msgs []*aiv1.Message, tools []*aiv1.Tool) map[string]any {
	c := &t.c
	body := map[string]any{"model": t.model, "input": input(a.unread.Without(msgs), t.tag, c.Store), "store": c.Store}
	if system != "" {
		body["instructions"] = system
	}
	if len(tools) > 0 {
		body["tools"], body["tool_choice"] = respTools(tools), "auto"
	}
	if t.effort != "" {
		body["reasoning"] = map[string]any{"effort": t.effort}
	}
	if !c.Store && *c.IncludeReasoning {
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	return body
}

type respEvent struct {
	Type        string          `json:"type"`
	Delta       string          `json:"delta"`
	OutputIndex int             `json:"output_index"`
	Item        json.RawMessage `json:"item"`
	Code        string          `json:"code"`
	Message     string          `json:"message"`
	Response    *struct {
		Model             string `json:"model"`
		Tier              string `json:"service_tier"`
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Usage *struct {
			InputTokens  uint64 `json:"input_tokens"`
			OutputTokens uint64 `json:"output_tokens"`
			InputDetails *struct {
				Cached     uint64 `json:"cached_tokens"`
				CacheWrite uint64 `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	} `json:"response"`
}

type outItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Status    string `json:"status"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type        string     `json:"type"`
		Text        string     `json:"text"`
		Refusal     string     `json:"refusal"`
		Annotations []kit.Link `json:"annotations"` // url_citation: url and title
	} `json:"content"`
	Action *struct { // web_search_call
		Type    string     `json:"type"`
		Query   string     `json:"query"`
		Queries []string   `json:"queries"`
		Sources []kit.Link `json:"sources"`
	} `json:"action"`
}

// search is a web_search_call item that searched, as server tool blocks
// (the call carries the raw item); nil for other actions (open_page…).
func (it outItem) search(raw json.RawMessage, tag string) []*aiv1.Block {
	if it.Type != "web_search_call" || it.Action == nil || (it.Action.Type != "search" && it.Action.Type != "") {
		return nil
	}
	q := it.Action.Query
	if q == "" && len(it.Action.Queries) > 0 {
		q = strings.Join(it.Action.Queries, "; ")
	}
	failure := ""
	if it.Status == "failed" || it.Status == "incomplete" {
		failure = "OpenAI's web search did not finish (" + it.Status + "): ask again, or turn web search off with ai.web_search.enabled in Settings → AI"
	}
	use := kit.SearchUse(it.ID, q)
	use.Raw, use.Provider = raw, tag
	return []*aiv1.Block{use, kit.SearchResult(it.ID, q, it.Action.Sources, failure)}
}

// text is a message item's visible text, its citations as links after it.
func (it outItem) text() string {
	var text strings.Builder
	var links []kit.Link
	for _, p := range it.Content {
		if p.Type == "output_text" {
			text.WriteString(p.Text)
			links = append(links, p.Annotations...)
		}
	}
	return text.String() + kit.Cite(links)
}

func (a *adapter) streamResponses(ctx context.Context, t *turn, req *aiv1.StreamRequest, st streamer) error {
	c := &t.c
	body := a.respBody(t, req.System, req.Messages, req.Tools)
	body["stream"] = true
	maxTok := req.MaxTokens
	if maxTok == 0 {
		maxTok = c.MaxTokens
	}
	body["max_output_tokens"] = maxTok
	if req.User != "" {
		body["safety_identifier"] = req.User
	}
	if a.webSearch(t, req.WebSearch, body) {
		inc, _ := body["include"].([]string)
		body["include"] = append(inc, "web_search_call.action.sources")
	}
	a.cacheParams(c, req.System, body)
	res, err := a.post(ctx, t, req, "/responses", body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	items := map[int]json.RawMessage{}
	var streamed, refusal strings.Builder
	usage := &aiv1.Usage{}
	answered, status, reason, fast := t.model, "", "", false
	calls := 0
	err = kit.SSE(res.Body, func(_, data string) error {
		var ev respEvent
		if json.Unmarshal([]byte(data), &ev) != nil {
			return nil
		}
		if ev.Type != "response.output_text.delta" { // reasoning, tool arguments…: an empty delta is Kild's sign of life (ai.turn.idle_timeout)
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{}}}); err != nil {
				return err
			}
		}
		switch ev.Type {
		case "response.output_text.delta":
			streamed.WriteString(ev.Delta)
			return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: ev.Delta}}})
		case "response.refusal.delta":
			refusal.WriteString(ev.Delta)
		case "response.output_item.done":
			items[ev.OutputIndex] = ev.Item
			var it outItem
			if json.Unmarshal(ev.Item, &it) != nil {
				return nil
			}
			switch it.Type {
			case "function_call":
				b, err := a.callBlock(t, it, ev.Item)
				if err != nil {
					return err
				}
				calls++
				return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ToolUse{ToolUse: b}})
			case "web_search_call":
				for _, b := range it.search(ev.Item, t.tag) {
					if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ServerTool{ServerTool: b}}); err != nil {
						return err
					}
				}
			case "message": // the citations, as links after the text
				var plain strings.Builder
				for _, p := range it.Content {
					if p.Type == "output_text" {
						plain.WriteString(p.Text)
					}
				}
				if cite := strings.TrimPrefix(it.text(), plain.String()); cite != "" {
					return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: cite}}})
				}
			}
		case "response.completed", "response.incomplete", "response.failed":
			r := ev.Response
			if r == nil {
				return nil
			}
			if r.Model != "" {
				answered = r.Model
			}
			fast = kit.IsFast(r.Tier)
			status = r.Status
			if r.IncompleteDetails != nil {
				reason = r.IncompleteDetails.Reason
			}
			if r.Usage != nil {
				usage.InputTokens, usage.OutputTokens = r.Usage.InputTokens, r.Usage.OutputTokens
				if r.Usage.InputDetails != nil {
					usage.CacheReadTokens, usage.CacheWriteTokens = r.Usage.InputDetails.Cached, r.Usage.InputDetails.CacheWrite
				}
			}
			if ev.Type == "response.failed" && r.Error != nil {
				return failed(t, r.Error.Code, r.Error.Message)
			}
			return io.EOF
		case "error":
			return failed(t, ev.Code, ev.Message)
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
	if status == "" {
		return &kit.Error{Code: connect.CodeUnavailable, Msg: fmt.Sprintf("the stream from %s ended before the response completed (model %s): retry", t.cl.Base, t.model)}
	}
	idx := make([]int, 0, len(items))
	for i := range items {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	msg := &aiv1.Message{Role: "assistant"}
	for _, i := range idx {
		raw := items[i]
		var it outItem
		_ = json.Unmarshal(raw, &it)
		switch it.Type {
		case "message":
			for _, p := range it.Content {
				if p.Refusal != "" && refusal.Len() == 0 {
					refusal.WriteString(p.Refusal)
				}
			}
			msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: it.text(), Raw: raw, Provider: t.tag})
		case "function_call":
			b, err := a.callBlock(t, it, raw)
			if err != nil {
				return err
			}
			msg.Content = append(msg.Content, b)
		case "web_search_call":
			if bs := it.search(raw, t.tag); bs != nil {
				msg.Content = append(msg.Content, bs...)
				continue
			}
			msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_OPAQUE, Raw: raw, Provider: t.tag})
		default: // reasoning and anything else: replayed, shown to nobody
			msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_OPAQUE, Raw: raw, Provider: t.tag})
		}
	}
	done := &aiv1.Done{Message: msg, Usage: usage, Model: answered, Fast: fast, StopReason: "end_turn"}
	switch {
	case calls > 0:
		done.StopReason = "tool_use"
	case refusal.Len() > 0 || reason == "content_filter":
		done.StopReason, done.Refusal = "refusal", strings.TrimSpace(refusal.String())
		if done.Refusal == "" {
			done.Refusal = "OpenAI's content filter stopped the reply. Rephrase the request."
		}
	case reason == "max_output_tokens":
		done.StopReason = "max_tokens"
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = uint64(streamed.Len()/4 + 1) //nolint:gosec // non-negative
	}
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: done}})
}

func (a *adapter) callBlock(t *turn, it outItem, raw json.RawMessage) (*aiv1.Block, error) {
	args := strings.TrimSpace(it.Arguments)
	if args == "" {
		args = "{}"
	}
	if !json.Valid([]byte(args)) {
		return nil, &kit.Error{Code: connect.CodeDataLoss, Msg: fmt.Sprintf("%s sent tool call %s with arguments that are not JSON (%q): the reply was probably cut short; raise maxTokens on this %s instance", t.cl.Base, it.Name, args, a.spec.Info.ID)}
	}
	return &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: it.CallID, Name: it.Name, Input: []byte(args), Raw: raw, Provider: t.tag}, nil
}

// failed explains an error the API sent inside the stream.
func failed(t *turn, code, message string) error {
	status := 500
	switch {
	case strings.Contains(code, "rate_limit"), strings.Contains(code, "quota"), strings.Contains(code, "billing"):
		status = 429 // the code in the body tells quota from speed
	case strings.Contains(code, "model_not_found"):
		status = 404
	case strings.Contains(code, "invalid"), strings.Contains(code, "context_length"):
		status = 400
	}
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": message + " (" + code + ")"}})
	return t.cl.HTTP(status, string(b), t.model, 0)
}

// countResponses asks POST {base}/responses/input_tokens for an exact count.
func (a *adapter) countResponses(ctx context.Context, t *turn, req *aiv1.CountTokensRequest) (uint64, error) {
	raw, _ := json.Marshal(a.respBody(t, req.System, req.Messages, req.Tools))
	res, err := t.cl.Do(ctx, http.MethodPost, "/responses/input_tokens", raw, t.model)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	var v struct {
		InputTokens uint64 `json:"input_tokens"`
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil || v.InputTokens == 0 {
		return 0, fmt.Errorf("no count")
	}
	return v.InputTokens, nil
}
