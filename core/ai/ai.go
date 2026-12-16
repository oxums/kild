// Package ai is Kild's side of the model providers (ai/*, D105): it picks the
// provider instance, passes a user's own key, enforces the per-workspace
// spend limit, and runs the tool loop the assistant and coding tasks share.
//
// The loop is hand-written here, not in a provider (docs/10 "The loop runs
// inside Kild"): Kild owns the tools, so it decides what runs, records it and
// stops at its own limits. Each model turn is one Stream call; tool calls are
// executed in order and all their results go back in one user message, as
// the Messages API asks for parallel tool use.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
)

// Kind is the component kind of model providers.
const Kind = "ai"

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject)

var (
	SetInstance = config.NewString("ai.instance", "", scoped, config.GroupOf("AI"),
		config.Desc("Model provider", "The ai/* instance (Anthropic, an OpenAI-compatible endpoint) the assistant and coding tasks use. Empty: the instance marked default, or the only one."))
	SetModel = config.NewString("ai.model", "", scoped, config.GroupOf("AI"),
		config.Desc("Model", "The model to ask, e.g. claude-opus-5-5. Empty: the provider's default model (its Default model setting)."))
	SetEffort = config.NewEnum("ai.effort", "", []string{"", "low", "medium", "high", "xhigh", "max"}, scoped, config.GroupOf("AI"),
		config.Desc("Effort", "How hard the model thinks. Empty: the provider's setting."))
	SetUserKey = config.NewString("ai.user_key", "", config.In(config.ScopeUser), config.IsSecret(), config.GroupOf("AI"),
		config.Desc("Your own API key", "Bring your own key: your requests use it instead of the instance's key. Stored sealed, never shown again or logged."))
	SetMonthlyTokens = config.NewInt("ai.spend.monthly_tokens", 0, config.In(config.ScopeWorkspace), config.Range(0, 1e12), config.UnitOf("tokens"), config.GroupOf("AI"),
		config.Desc("Monthly token limit", "Input plus output tokens a workspace may use per calendar month (UTC) across the assistant and coding tasks. 0: no limit."))
	SetMaxTurns = config.NewInt("ai.loop.max_turns", 40, scoped, config.Range(1, 1000), config.GroupOf("AI"),
		config.Desc("Model turns per request", "A request stops after this many model turns (each tool round trip is one), so a confused model cannot loop forever."))
	SetMaxTokens = config.NewInt("ai.turn.max_tokens", 0, scoped, config.Range(0, 1_000_000), config.UnitOf("tokens"), config.GroupOf("AI"),
		config.Desc("Longest reply", "max_tokens of each model turn. 0: the provider's setting."))
	SetToolResultMax = config.NewInt("ai.tool_result.max_bytes", 48<<10, config.Range(1024, 10<<20), config.UnitOf("B"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Tool result size", "Longer tool results are cut (the model is told so), to keep turns inside the context window."))
)

// ErrNoProvider says how to set one up.
var ErrNoProvider = errors.New("no model provider is set up: add ai/anthropic (Claude) or ai/openai-compat in Settings → Components, then pick it in Settings → AI (ai.instance)")

// Components reaches component instances (deploy.Components satisfies it).
type Components interface {
	Conn(id string) (component.Conn, error)
	Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error)
}

// Service runs model turns.
type Service struct {
	Config     *config.Resolver
	Store      store.Store
	Components Components
	Log        *slog.Logger
	Now        func() time.Time

	mu      sync.Mutex
	clients map[string]aiv1connect.AIServiceClient
	spend   sync.Mutex // one usage update at a time
}

// New fills defaults.
func New(s *Service) *Service {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	s.clients = map[string]aiv1connect.AIServiceClient{}
	return s
}

// Provider resolves the provider instance for chain: ai.instance, the
// default instance, or the only enabled one.
func (s *Service) Provider(ctx context.Context, chain config.Chain) (string, error) {
	if chain == nil {
		chain = config.Instance
	}
	if id := SetInstance.Get(s.Config, chain); id != "" {
		return id, nil
	}
	list, err := s.Components.Instances(ctx, Kind)
	if err != nil {
		return "", err
	}
	var enabled []*domain.ComponentInstance
	for _, ci := range list {
		if ci.IsDefault && ci.Enabled {
			return ci.ID, nil
		}
		if ci.Enabled {
			enabled = append(enabled, ci)
		}
	}
	switch len(enabled) {
	case 0:
		return "", fmt.Errorf("%w: %v", store.ErrInvalid, ErrNoProvider)
	case 1:
		return enabled[0].ID, nil
	}
	return "", fmt.Errorf("%w: several model providers and none is the default: mark one default in Settings → Components, or set ai.instance in Settings → AI", store.ErrInvalid)
}

// Client reaches a provider instance.
func (s *Service) Client(id string) (aiv1connect.AIServiceClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[id]; c != nil {
		return c, nil
	}
	conn, err := s.Components.Conn(id)
	if err != nil {
		return nil, fmt.Errorf("model provider %s is not running (%v): start it in Settings → Components", id, err)
	}
	c := aiv1connect.NewAIServiceClient(conn.HTTPClient, conn.BaseURL)
	s.clients[id] = c
	return c, nil
}

// Capabilities asks the provider of chain what it offers.
func (s *Service) Capabilities(ctx context.Context, chain config.Chain) (string, *aiv1.Capabilities, error) {
	id, err := s.Provider(ctx, chain)
	if err != nil {
		return "", nil, err
	}
	c, err := s.Client(id)
	if err != nil {
		return id, nil, err
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&aiv1.GetCapabilitiesRequest{}))
	if err != nil {
		return id, nil, fmt.Errorf("model provider %s: %w", id, err)
	}
	return id, res.Msg.Capabilities, nil
}

// ---- spend ----

// RecordUsage is the kind of monthly usage records (id "<workspace>:<YYYY-MM>").
const RecordUsage = "ai.usage"

// MonthUsage is a workspace's spend in one month.
type MonthUsage struct {
	WorkspaceID string `json:"workspaceId"`
	Month       string `json:"month"`
	Input       uint64 `json:"inputTokens"`
	Output      uint64 `json:"outputTokens"`
	CacheRead   uint64 `json:"cacheReadTokens"`
	Turns       uint64 `json:"turns"`
}

func (s *Service) usageID(ws string) (string, string) {
	m := s.Now().UTC().Format("2006-01")
	return ws + ":" + m, m
}

// Spend reads a workspace's usage this month.
func (s *Service) Spend(ctx context.Context, ws string) (*MonthUsage, error) {
	id, month := s.usageID(ws)
	u := &MonthUsage{WorkspaceID: ws, Month: month}
	rec, err := s.Store.GetRecord(ctx, RecordUsage, id)
	if errors.Is(err, store.ErrNotFound) {
		return u, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(rec.Data, u)
	return u, nil
}

// ErrSpend is the limit's error; its message says what to do.
var ErrSpend = errors.New("spend limit reached")

func (s *Service) checkSpend(ctx context.Context, chain config.Chain, ws string) error {
	if ws == "" {
		return nil
	}
	limit := SetMonthlyTokens.Get(s.Config, chain)
	if limit <= 0 {
		return nil
	}
	u, err := s.Spend(ctx, ws)
	if err != nil {
		return err
	}
	if used := u.Input + u.Output; used >= uint64(limit) { //nolint:gosec // positive
		return fmt.Errorf("%w: this workspace used %d of its %d tokens for %s. A workspace admin can raise ai.spend.monthly_tokens in Settings → AI; it resets on the 1st (UTC)", ErrSpend, used, limit, u.Month)
	}
	return nil
}

func (s *Service) addSpend(ctx context.Context, ws string, us *aiv1.Usage) {
	if ws == "" || us == nil {
		return
	}
	// shortcut: one process-wide lock around read-modify-write; several servers sharing a database can undercount slightly. Upgrade to an atomic counter row if exact multi-server accounting matters.
	s.spend.Lock()
	defer s.spend.Unlock()
	u, err := s.Spend(ctx, ws)
	if err != nil {
		s.Log.Warn("ai usage", "err", err)
		return
	}
	u.Input += us.InputTokens
	u.Output += us.OutputTokens
	u.CacheRead += us.CacheReadTokens
	u.Turns++
	id, _ := s.usageID(ws)
	data, _ := json.Marshal(u)
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: RecordUsage, ID: id, Scope: "workspace", ScopeID: ws, Data: data}); err != nil {
		s.Log.Warn("ai usage", "err", err)
	}
}

// ---- the loop ----

// LoopEvent is one thing that happened in a loop, streamed to the caller (NDJSON).
type LoopEvent struct {
	Type       string          `json:"type" enum:"text,tool_call,tool_result,turn,error,done,user"` // user: a follow-up message (coding workspaces)
	Text       string          `json:"text,omitempty"`
	ToolID     string          `json:"toolId,omitempty"`
	Tool       string          `json:"tool,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	Result     string          `json:"result,omitempty"`
	IsError    bool            `json:"isError,omitempty"`
	StopReason string          `json:"stopReason,omitempty"`
	Model      string          `json:"model,omitempty"`
	Usage      *TokenUsage     `json:"usage,omitempty"`
	At         time.Time       `json:"at"`
}

// TokenUsage is what one or more model turns used.
type TokenUsage struct {
	Input      uint64 `json:"inputTokens"`
	Output     uint64 `json:"outputTokens"`
	CacheRead  uint64 `json:"cacheReadTokens,omitempty"`
	CacheWrite uint64 `json:"cacheWriteTokens,omitempty"`
}

// Tokens converts a provider's usage (nil stays nil).
func Tokens(u *aiv1.Usage) *TokenUsage {
	if u == nil {
		return nil
	}
	return &TokenUsage{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens}
}

// Add adds o to u.
func (u *TokenUsage) Add(o *TokenUsage) {
	if o != nil {
		u.Input, u.Output, u.CacheRead, u.CacheWrite = u.Input+o.Input, u.Output+o.Output, u.CacheRead+o.CacheRead, u.CacheWrite+o.CacheWrite
	}
}

// Loop is one request's tool loop.
type Loop struct {
	Chain       config.Chain // settings: provider, model, limits
	WorkspaceID string       // spend
	UserID      string       // their own key, abuse tracking
	System      string
	Tools       []*aiv1.Tool
	Messages    []*aiv1.Message // in: the conversation; out: with this request's turns appended
	// Exec runs one tool call; the result is data for the model.
	Exec func(ctx context.Context, call *aiv1.Block) (result string, isError bool)
	Emit func(LoopEvent)
	// MaxTurns overrides ai.loop.max_turns when > 0.
	MaxTurns int
}

// Run turns until the model stops asking for tools, a limit, or an error
// (also emitted). Returns the last stop reason.
func (s *Service) Run(ctx context.Context, l *Loop) (string, error) {
	emit := func(e LoopEvent) {
		e.At = s.Now().UTC()
		if l.Emit != nil {
			l.Emit(e)
		}
	}
	fail := func(err error) (string, error) {
		emit(LoopEvent{Type: "error", Text: err.Error()})
		return "error", err
	}
	id, err := s.Provider(ctx, l.Chain)
	if err != nil {
		return fail(err)
	}
	c, err := s.Client(id)
	if err != nil {
		return fail(err)
	}
	maxTurns := l.MaxTurns
	if maxTurns <= 0 {
		maxTurns = SetMaxTurns.Get(s.Config, l.Chain)
	}
	key := ""
	if l.UserID != "" {
		key = SetUserKey.Reveal(s.Config, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeUser, ID: l.UserID}})
	}
	limit := SetToolResultMax.Get(s.Config, l.Chain)
	stop := ""
	for turn := 0; turn < maxTurns; turn++ {
		if err := s.checkSpend(ctx, l.Chain, l.WorkspaceID); err != nil {
			return fail(err)
		}
		req := &aiv1.StreamRequest{Model: SetModel.Get(s.Config, l.Chain), System: l.System, Messages: l.Messages, Tools: l.Tools,
			MaxTokens: uint32(max(SetMaxTokens.Get(s.Config, l.Chain), 0)), Effort: SetEffort.Get(s.Config, l.Chain), ApiKey: key, User: l.UserID} //nolint:gosec // ranged
		done, err := s.turn(ctx, c, req, emit)
		if err != nil {
			return fail(fmt.Errorf("model provider %s: %w", id, err))
		}
		s.addSpend(context.WithoutCancel(ctx), l.WorkspaceID, done.Usage)
		l.Messages = append(l.Messages, done.Message)
		stop = done.StopReason
		emit(LoopEvent{Type: "turn", StopReason: stop, Model: done.Model, Usage: Tokens(done.Usage), Text: done.Refusal})
		if stop == "pause_turn" { // a server-side tool paused the turn: continue it
			continue
		}
		var calls []*aiv1.Block
		for _, b := range done.Message.Content {
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_USE {
				calls = append(calls, b)
			}
		}
		if stop != "tool_use" || len(calls) == 0 {
			return stop, nil
		}
		results := &aiv1.Message{Role: "user"}
		for _, call := range calls {
			res, isErr := "", true
			if ctx.Err() != nil {
				res = "Cancelled before it ran."
			} else {
				res, isErr = l.Exec(ctx, call)
			}
			if len(res) > limit {
				res = res[:limit] + fmt.Sprintf("\n… cut at %d bytes (ai.tool_result.max_bytes); ask for less, e.g. with a filter or a limit.", limit)
			}
			emit(LoopEvent{Type: "tool_result", ToolID: call.Id, Tool: call.Name, Result: res, IsError: isErr})
			results.Content = append(results.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: call.Id, Text: res, IsError: isErr})
		}
		l.Messages = append(l.Messages, results)
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
	}
	return fail(fmt.Errorf("stopped after %d model turns (ai.loop.max_turns): ask for a smaller step, or raise the limit in Settings → AI", maxTurns))
}

func (s *Service) turn(ctx context.Context, c aiv1connect.AIServiceClient, req *aiv1.StreamRequest, emit func(LoopEvent)) (*aiv1.Done, error) {
	st, err := c.Stream(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var done *aiv1.Done
	for st.Receive() {
		switch ev := st.Msg().Event.(type) {
		case *aiv1.StreamEvent_Text:
			emit(LoopEvent{Type: "text", Text: ev.Text.Text})
		case *aiv1.StreamEvent_ToolUse:
			emit(LoopEvent{Type: "tool_call", ToolID: ev.ToolUse.Id, Tool: ev.ToolUse.Name, Input: json.RawMessage(ev.ToolUse.Input)})
		case *aiv1.StreamEvent_Done:
			done = ev.Done
		}
	}
	if err := st.Err(); err != nil {
		return nil, errors.New(connectMessage(err))
	}
	if done == nil || done.Message == nil {
		return nil, errors.New("the provider ended the turn without a reply: retry, and check its component logs if it keeps happening")
	}
	return done, nil
}

func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return strings.TrimPrefix(err.Error(), "unknown: ")
}

// Text is the visible text of a message.
func Text(m *aiv1.Message) string {
	var sb strings.Builder
	for _, b := range m.GetContent() {
		if b.Type == aiv1.BlockType_BLOCK_TYPE_TEXT {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// UserText is a user message of plain text.
func UserText(text string) *aiv1.Message {
	return &aiv1.Message{Role: "user", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}}
}
