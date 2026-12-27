// Package fake is ai/fake: a model provider that replays scripted turns, for
// dev mode, UI work, the parity harness and the conformance suite. It never
// calls a real model.
//
// A script is a list of scenarios. The first scenario whose `when` text
// appears in the conversation's first user message (case-insensitive) plays;
// the turn it plays is the number of assistant messages already in the
// conversation, so a conversation walks through its scenario one turn per
// request, and replaying the same history replays the same turn. Each turn
// streams its text word by word and then its tool calls. In tool inputs,
// {{key}} is replaced by the value of a "key: value" line found in the
// conversation's user messages (the assistant's context block carries
// environmentId, projectId and so on). Configured scenarios come first, then
// the built-in ones (an assistant that adds a database, a coding task, a web
// search, the conformance prompts); with none matching, it echoes the prompt.
// A turn's searches play as server tool blocks (like a provider's own web
// search) when the request turns web search on.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	"github.com/lu2000luk/kild/plugins/ai/internal/estimate"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "ai/fake"

func init() { sdk.Register(ID, New) }

// ToolCall is one scripted tool call.
type ToolCall struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Search is one scripted web search.
type Search struct {
	Query   string     `json:"query"`
	Sources []kit.Link `json:"sources"`
}

// Turn is one scripted assistant turn.
type Turn struct {
	Text      string     `json:"text"`
	ToolCalls []ToolCall `json:"toolCalls"`
	Searches  []Search   `json:"searches"` // before the text, when web search is on
}

// Scenario is a scripted conversation.
type Scenario struct {
	When  string `json:"when"`
	Turns []Turn `json:"turns"`
}

// Scenarios reads the settings form's JSON text, or a JSON array (tests).
type Scenarios []Scenario

func (l *Scenarios) UnmarshalJSON(b []byte) error {
	var text string
	if json.Unmarshal(b, &text) == nil {
		if strings.TrimSpace(text) == "" {
			*l = nil
			return nil
		}
		b = []byte(text)
	}
	var v []Scenario
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("scenarios: not a JSON list of {when, turns} (%v); fix the Scripted scenarios setting", err)
	}
	*l = v
	return nil
}

// Config is the instance config.
type Config struct {
	LatencyMs int       `json:"latencyMs"`
	Scenarios Scenarios `json:"scenarios"`
	Model     string    `json:"model"`
	Chaos     sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake model",
  "properties": {
    "model": {"type": "string", "default": "fake-1", "title": "Model name", "x-ui": {"group": "Simulation", "order": 1}},
    "latencyMs": {"type": "integer", "default": 15, "minimum": 0, "maximum": 60000, "title": "Delay between words",
      "description": "How long each streamed word takes.", "x-ui": {"group": "Simulation", "order": 2, "unit": "ms"}},
    "scenarios": {"type": "string", "title": "Scripted scenarios", "default": "",
      "description": "JSON: [{\"when\": \"text in the first user message\", \"turns\": [{\"text\": \"…\", \"toolCalls\": [{\"name\": \"…\", \"input\": {}}]}]}]. Tried before the built-in ones; the turns play in order.",
      "x-ui": {"group": "Simulation", "order": 3, "widget": "code"}}
  }
}`)

// Builtin are the scenarios every instance knows.
var Builtin = []Scenario{
	{When: "database", Turns: []Turn{
		{Text: "I'll add a Postgres database to this environment.", ToolCalls: []ToolCall{{Name: "deploy-template",
			Input: json.RawMessage(`{"id":"{{environmentId}}","body":{"templateId":"postgres"}}`)}}},
		{Text: "Postgres is staged. Let me try to apply it.", ToolCalls: []ToolCall{{Name: "apply-changeset",
			Input: json.RawMessage(`{"id":"{{environmentId}}","body":{"deploy":true}}`)}}},
		{Text: "I can't apply changes myself. Postgres is staged in your draft: review it in Changes and apply it when you're happy."},
	}},
	{When: "health endpoint", Turns: []Turn{
		{Text: "I'll look at the repository first.", ToolCalls: []ToolCall{{Name: "run", Input: json.RawMessage(`{"command":"ls"}`)}}},
		{Text: "Adding the endpoint.", ToolCalls: []ToolCall{{Name: "write_file",
			Input: json.RawMessage(`{"path":"health.js","content":"export default function health(req, res) {\n  res.end('ok');\n}\n"}`)}}},
		{Text: "Added health.js, which answers ok. Ready for review."},
	}},
	{When: "search the web", Turns: []Turn{
		{Searches: []Search{{Query: "kild self-hosted platform", Sources: []kit.Link{{Title: "Kild on GitHub", URL: "https://github.com/oxums/kild"}}}},
			Text: "Kild is a self-hosted platform" + kit.Cite([]kit.Link{{Title: "Kild on GitHub", URL: "https://github.com/oxums/kild"}}) + "."},
	}},
	{When: "get_time", Turns: []Turn{
		{Text: "Checking the time.", ToolCalls: []ToolCall{{Name: "get_time", Input: json.RawMessage(`{}`)}}},
		{Text: "It is the time the tool said."},
	}},
}

type provider struct {
	aiv1connect.UnimplementedAIServiceHandler
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	p := &provider{chaos: sim.NewChaotic(env)}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "ai", Version: "0.1.0", DisplayName: "Fake model", Icon: "sparkles",
			Description:    "Replays scripted replies and tool calls. For dev mode, UI work and tests; never calls a real model.",
			Contracts:      map[string][]string{"ai": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			cfg, err := p.cfg.Set(raw)
			if err != nil {
				return err
			}
			p.chaos.Apply(cfg.Chaos)
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(aiv1connect.NewAIServiceHandler(p, opts...))
		},
		Health: p.chaos.Health,
		Close:  p.chaos.Stop,
	}, nil
}

func (p *provider) conf() *Config {
	c := *p.cfg.Get()
	if c.Model == "" {
		c.Model = "fake-1"
	}
	return &c
}

func (p *provider) GetCapabilities(context.Context, *connect.Request[aiv1.GetCapabilitiesRequest]) (*connect.Response[aiv1.GetCapabilitiesResponse], error) {
	c := p.conf()
	return connect.NewResponse(&aiv1.GetCapabilitiesResponse{Capabilities: &aiv1.Capabilities{Provider: "fake", Available: true, DefaultModel: c.Model,
		Models: []*aiv1.Model{{Id: c.Model, DisplayName: "Fake model", ContextTokens: 200_000, MaxOutputTokens: 64_000, Tools: true, IsDefault: true,
			Inputs: []string{"text", "image", "pdf"}, WebSearch: true}}, WebSearch: true}}), nil
}

func (p *provider) CountTokens(_ context.Context, req *connect.Request[aiv1.CountTokensRequest]) (*connect.Response[aiv1.CountTokensResponse], error) {
	return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: estimate.Tokens(req.Msg.System, req.Msg.Messages, req.Msg.Tools)}), nil
}

var kv = regexp.MustCompile(`(?m)^\s*([A-Za-z][A-Za-z0-9_]*):\s*(\S+)\s*$`)

func userText(msgs []*aiv1.Message, first bool) string {
	var sb strings.Builder
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		for _, b := range m.Content {
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TEXT {
				sb.WriteString(b.Text + "\n")
			}
		}
		if first {
			break
		}
	}
	return sb.String()
}

// pick finds the turn to play, nil to echo.
func pick(scenarios []Scenario, msgs []*aiv1.Message) (*Turn, bool) {
	first := strings.ToLower(userText(msgs, true))
	n := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			n++
		}
	}
	for _, s := range scenarios {
		if s.When != "" && strings.Contains(first, strings.ToLower(s.When)) {
			if n < len(s.Turns) {
				return &s.Turns[n], true
			}
			return &Turn{Text: "That's everything I was scripted to do."}, true
		}
	}
	return nil, false
}

func (p *provider) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamResponse]) error {
	c := p.conf()
	if req.Msg.Model != "" && req.Msg.Model != c.Model {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("model %q is not one of this provider's models (%s): pick it in Settings → AI, or leave the model empty for the default", req.Msg.Model, c.Model))
	}
	if len(req.Msg.Messages) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("no messages"))
	}
	turn, ok := pick(append(append([]Scenario(nil), c.Scenarios...), Builtin...), req.Msg.Messages)
	if !ok {
		last := userText(req.Msg.Messages[len(req.Msg.Messages)-1:], false)
		turn = &Turn{Text: "Hello! You said: " + strings.TrimSpace(last)}
	}
	vars := map[string]string{}
	for _, m := range kv.FindAllStringSubmatch(userText(req.Msg.Messages, false), -1) {
		if _, seen := vars[m[1]]; !seen {
			vars[m[1]] = m[2]
		}
	}
	delay := time.Duration(c.LatencyMs) * time.Millisecond
	msg := &aiv1.Message{Role: "assistant"}
	if kit.Searching(req.Msg.WebSearch) {
		for i, s := range turn.Searches {
			id := fmt.Sprintf("srvtoolu_fake_%d_%d", len(req.Msg.Messages), i)
			for _, b := range []*aiv1.Block{kit.SearchUse(id, s.Query), kit.SearchResult(id, s.Query, s.Sources, "")} {
				if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ServerTool{ServerTool: b}}); err != nil {
					return err
				}
				msg.Content = append(msg.Content, b)
			}
		}
	}
	if turn.Text != "" {
		words := strings.SplitAfter(turn.Text, " ")
		for _, w := range words {
			if delay > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(delay):
				}
			}
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: w}}}); err != nil {
				return err
			}
		}
		msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: turn.Text})
	}
	for i, tc := range turn.ToolCalls {
		in := string(tc.Input)
		if in == "" {
			in = "{}"
		}
		for k, v := range vars {
			in = strings.ReplaceAll(in, "{{"+k+"}}", v)
		}
		// A scripted call to a tool the request does not offer is still made:
		// the caller must refuse it (that is what the assistant's tests check).
		b := &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: fmt.Sprintf("toolu_fake_%d_%d", len(req.Msg.Messages), i), Name: tc.Name, Input: []byte(in)}
		if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_ToolUse{ToolUse: b}}); err != nil {
			return err
		}
		msg.Content = append(msg.Content, b)
	}
	stop := "end_turn"
	if len(turn.ToolCalls) > 0 {
		stop = "tool_use"
	}
	usage := &aiv1.Usage{InputTokens: estimate.Tokens(req.Msg.System, req.Msg.Messages, req.Msg.Tools), OutputTokens: uint64(len(turn.Text)/4 + 1)} //nolint:gosec // non-negative
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: &aiv1.Done{Message: msg, StopReason: stop, Usage: usage, Model: c.Model, Fast: req.Msg.Fast}}})
}
