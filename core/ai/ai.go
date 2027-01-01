// Package ai is Kild's side of the model providers (ai/*, D105): it picks the
// provider instance, passes a user's own key, enforces the spend limits
// (spend.go), and runs the tool loop the assistant and coding tasks share.
//
// The loop is hand-written here, not in a provider (docs/10 "The loop runs
// inside Kild"): Kild owns the tools, so it decides what runs, records it and
// stops at its own limits. Each model turn is one Stream call; tool calls are
// executed in order and all their results go back in one user message, as
// the Messages API asks for parallel tool use.
package ai

import (
	"cmp"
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
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
)

// Kind is the component kind of model providers.
const Kind = "ai"

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject)

var (
	SetInstance = config.NewString("ai.instance", "", scoped, config.GroupOf("AI"), config.WidgetOf("ai-provider"),
		config.Desc("Model provider", "The provider the assistant (and coding tasks, unless ai.coding.instance says otherwise) asks: an ai/* instance from Settings → AI → Providers. Empty: the provider marked default, or the only one turned on."))
	SetModel = config.NewString("ai.model", "", scoped, config.GroupOf("AI"), config.WidgetOf("ai-model"),
		config.Desc("Model", "The model to ask, from the provider's list or typed by name, e.g. claude-opus-5-5. Empty: the provider's default model."))
	SetEffort = config.NewString("ai.effort", "", scoped, config.GroupOf("AI"), config.WidgetOf("ai-effort"),
		config.Desc("Effort", "How hard the model thinks, in the provider's own levels (low, medium, high…). Empty: the provider's setting."))
	SetCodingInstance = config.NewString("ai.coding.instance", "", scoped, config.GroupOf("AI"), config.WidgetOf("ai-provider"),
		config.Desc("Coding tasks: provider", "The provider coding tasks ask. Empty: the same as the assistant (ai.instance)."))
	SetCodingModel = config.NewString("ai.coding.model", "", scoped, config.GroupOf("AI"), config.WidgetOf("ai-model"),
		config.Desc("Coding tasks: model", "The model coding tasks ask. Empty: ai.model when coding tasks use the assistant's provider, else that provider's default model."))
	SetCodingEffort = config.NewString("ai.coding.effort", "", scoped, config.GroupOf("AI"), config.WidgetOf("ai-effort"),
		config.Desc("Coding tasks: effort", "How hard the model thinks in coding tasks. Empty: ai.effort when coding tasks use the assistant's provider, else the provider's setting."))
	SetUserKey = config.NewString("ai.user_key", "", config.In(config.ScopeUser), config.IsSecret(), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Your own API key (any provider)", "Deprecated: set your own key per provider in Settings → AI → Providers instead. This one is sent to whichever provider answers when you have no key of your own for it. Stored sealed, never shown again or logged."))
	SetMaxTurns = config.NewInt("ai.loop.max_turns", 40, scoped, config.Range(1, 1000), config.GroupOf("AI"),
		config.Desc("Model turns per request", "A request stops after this many model turns (each tool round trip is one), so a confused model cannot loop forever."))
	SetMaxTokens = config.NewInt("ai.turn.max_tokens", 0, scoped, config.Range(0, 1_000_000), config.UnitOf("tokens"), config.ZeroMeans("Provider default"), config.GroupOf("AI"),
		config.Desc("Longest reply", "max_tokens of each model turn. 0: the provider's setting."))
	SetToolResultMax = config.NewInt("ai.tool_result.max_bytes", 48<<10, config.Range(1024, 10<<20), config.UnitOf("B"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Tool result size", "Longer tool results are cut (the model is told so), to keep turns inside the context window."))
	SetIdleTimeout = config.NewDuration("ai.turn.idle_timeout", 5*time.Minute, scoped, config.UnitOf("ms"), config.Range(0, 3_600_000), config.StepOf(10_000),
		config.ZeroMeans("Wait as long as the provider allows"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Stalled reply timeout", "A model turn is stopped with an error when the provider sends nothing for this long (providers send a sign of life while the model thinks or writes a tool call). 0: wait as long as the provider's own request timeout."))
	SetWebSearch = config.NewBool("ai.web_search.enabled", true, scoped, config.GroupOf("AI"),
		config.Desc("Web search", "Let the assistant search the web with the model provider's own search, where the provider and model have one: Anthropic, OpenAI (Responses API), OpenRouter, and Gemini when its instance turns on Grounding with Google Search. The provider bills each search. Coding tasks never search."))
	SetWebSearchMaxUses = config.NewInt("ai.web_search.max_uses", 0, scoped, config.Range(0, 100), config.ZeroMeans("Provider default"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Searches per model turn", "The most web searches the model may run in one model turn (Anthropic max_uses, OpenAI max_tool_calls, OpenRouter max_uses on Claude models; Gemini has no limit). 0: the provider's default."))
	SetWebSearchAllowed = config.NewString("ai.web_search.allowed_domains", "", scoped, config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Only search these sites", "Comma-separated domains without https://, e.g. go.dev, docs.example.com/api (subdomains included). Empty: any site. When set, ai.web_search.blocked_domains is ignored, since providers refuse both lists at once. Gemini ignores it."))
	SetWebSearchBlocked = config.NewString("ai.web_search.blocked_domains", "", scoped, config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Never search these sites", "Comma-separated domains without https://, e.g. pinterest.com. Empty: none. Ignored while ai.web_search.allowed_domains is set; Gemini ignores it."))
	SetTestTimeout = config.NewDuration("ai.providers.test_timeout", 20*time.Second, config.UnitOf("ms"), config.Range(1000, 300_000), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Provider check timeout", "How long Test connection (and checking a key you add) waits for a provider's API before saying it did not answer."))
)

// Choice is what a scope picks for the assistant or for coding tasks: the
// provider setting (empty: the default instance), model and effort.
func Choice(cfg *config.Resolver, chain config.Chain, coding bool) (instance, model, effort string) {
	instance, model, effort = SetInstance.Get(cfg, chain), SetModel.Get(cfg, chain), SetEffort.Get(cfg, chain)
	if !coding {
		return instance, model, effort
	}
	if ci := SetCodingInstance.Get(cfg, chain); ci != "" && ci != instance {
		// Another provider: the assistant's model and effort may not exist there.
		instance, model, effort = ci, "", ""
	}
	if m := SetCodingModel.Get(cfg, chain); m != "" {
		model = m
	}
	if e := SetCodingEffort.Get(cfg, chain); e != "" {
		effort = e
	}
	return instance, model, effort
}

// ErrNoProvider says how to set one up.
var ErrNoProvider = errors.New("no model provider is set up: add one (OpenAI, OpenRouter, Anthropic or Gemini) in Settings → AI → Providers, or turn on one that is off")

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
	// Prices are the models.dev price notes (prices.go); New makes one.
	Prices *Prices
	// OnAlert hears a spend limit pass its warning share or be reached
	// (spend.go), once per limit per month; nil: no one is told.
	OnAlert func(ctx context.Context, a SpendAlert)

	mu      sync.Mutex
	clients map[string]aiv1connect.AIServiceClient
	spend   sync.Mutex // one usage or override update at a time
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
	if s.Prices == nil {
		s.Prices = &Prices{Config: s.Config, Store: s.Store, Log: s.Log.With("part", "prices"), Now: s.Now}
	}
	return s
}

// Provider resolves the assistant's provider instance for chain: ai.instance,
// the default instance, or the only enabled one.
func (s *Service) Provider(ctx context.Context, chain config.Chain) (string, error) {
	return s.ProviderFor(ctx, chain, false)
}

// ProviderFor resolves the provider instance of the assistant or (coding) of
// coding tasks.
func (s *Service) ProviderFor(ctx context.Context, chain config.Chain, coding bool) (string, error) {
	if chain == nil {
		chain = config.Instance
	}
	if id, _, _ := Choice(s.Config, chain, coding); id != "" {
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
		return "", fmt.Errorf("%w: %w", store.ErrInvalid, ErrNoProvider)
	case 1:
		return enabled[0].ID, nil
	}
	return "", fmt.Errorf("%w: several model providers are on and none is the default: mark one default in Settings → AI → Providers, or pick one in Settings → AI (ai.instance)", store.ErrInvalid)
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

// Capabilities asks the assistant's provider of chain what it offers.
func (s *Service) Capabilities(ctx context.Context, chain config.Chain) (string, *aiv1.Capabilities, error) {
	id, err := s.Provider(ctx, chain)
	if err != nil {
		return "", nil, err
	}
	caps, err := s.ProviderCaps(ctx, id, false, "")
	return id, caps, err
}

// ProviderCaps asks one provider instance what it offers; refresh asks its
// API now (the connection test), key checks a user's own key.
func (s *Service) ProviderCaps(ctx context.Context, id string, refresh bool, key string) (*aiv1.Capabilities, error) {
	c, err := s.Client(id)
	if err != nil {
		return nil, err
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&aiv1.GetCapabilitiesRequest{Refresh: refresh, ApiKey: key}))
	if err != nil {
		return nil, fmt.Errorf("model provider %s: %s", id, connectMessage(err))
	}
	return res.Msg.Capabilities, nil
}

// ---- users' own keys, one per provider instance ----

// RecordUserKey is the kind of a user's own key for one provider instance
// (id "<user>:<instance>", the key sealed in data.key).
const RecordUserKey = "ai.user_key"

type userKey struct {
	Instance string    `json:"instance"`
	Key      string    `json:"key"` // sealed
	SetAt    time.Time `json:"setAt"`
}

func userKeyID(user, instance string) string { return user + ":" + instance }

// SetOwnKey stores user's own key for a provider instance, sealed.
func (s *Service) SetOwnKey(ctx context.Context, user, instance, key string) error {
	id := userKeyID(user, instance)
	sealed, err := s.Store.Sealer().Seal(ctx, s.Store, secrets.Instance, RecordUserKey+":"+id, []byte(key))
	if err != nil {
		return err
	}
	data, _ := json.Marshal(userKey{Instance: instance, Key: sealed, SetAt: s.Now().UTC()})
	return s.Store.PutRecord(ctx, &store.Record{Kind: RecordUserKey, ID: id, Scope: "user", ScopeID: user, Data: data})
}

// DeleteOwnKey forgets it (no error when there was none).
func (s *Service) DeleteOwnKey(ctx context.Context, user, instance string) error {
	err := s.Store.DeleteRecord(ctx, RecordUserKey, userKeyID(user, instance))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// eachUserKey calls fn for every stored own key (users nil: everyone's), a
// page of 500 per query.
func eachUserKey(ctx context.Context, ops store.Ops, users []string, fn func(id string, k userKey) error) error {
	f := store.RecordFilter{Kind: RecordUserKey}
	if users != nil {
		f.Scope, f.ScopeIDs = "user", users
	}
	page := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, f, page)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			var k userKey
			if json.Unmarshal(r.Data, &k) == nil && k.Instance != "" {
				if err := fn(r.ID, k); err != nil {
					return err
				}
			}
		}
		if l.Next == "" {
			return nil
		}
		page.After = l.Next
	}
}

// OwnKeys lists the provider instances user has a key of their own for (one query).
func (s *Service) OwnKeys(ctx context.Context, user string) (map[string]bool, error) {
	out := map[string]bool{}
	err := eachUserKey(ctx, s.Store, []string{user}, func(_ string, k userKey) error { out[k.Instance] = true; return nil })
	return out, err
}

// OwnKeyCounts is how many people stored their own key, per provider instance.
func OwnKeyCounts(ctx context.Context, ops store.Ops) (map[string]int, error) {
	out := map[string]int{}
	err := eachUserKey(ctx, ops, nil, func(_ string, k userKey) error { out[k.Instance]++; return nil })
	return out, err
}

// DeleteInstanceKeys deletes everyone's own key for a provider instance that
// is being deleted; pass the transaction that deletes it. It returns how many.
func DeleteInstanceKeys(ctx context.Context, ops store.Ops, instance string) (int, error) {
	var ids []string
	if err := eachUserKey(ctx, ops, nil, func(id string, k userKey) error {
		if k.Instance == instance {
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := ops.DeleteRecord(ctx, RecordUserKey, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return 0, err
		}
	}
	return len(ids), nil
}

// OwnKey is user's key for instance: theirs for it, else the deprecated
// ai.user_key, else "".
func (s *Service) OwnKey(ctx context.Context, user, instance string) (string, error) {
	if user == "" {
		return "", nil
	}
	rec, err := s.Store.GetRecord(ctx, RecordUserKey, userKeyID(user, instance))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return SetUserKey.Reveal(s.Config, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeUser, ID: user}}), nil
	case err != nil:
		return "", err
	}
	var k userKey
	if err := json.Unmarshal(rec.Data, &k); err != nil {
		return "", err
	}
	plain, err := s.Store.Sealer().Open(ctx, s.Store, RecordUserKey+":"+rec.ID, k.Key)
	if err != nil {
		return "", fmt.Errorf("your own key for %s could not be unsealed (%v): set it again in Settings → AI → Providers", instance, err)
	}
	return string(plain), nil
}

// ---- the loop ----

// LoopEvent is one thing that happened in a loop, streamed to the caller (NDJSON).
type LoopEvent struct {
	Type       string          `json:"type" enum:"text,tool_call,tool_output,tool_result,turn,error,done,user,note,access"` // user: a follow-up message (coding workspaces); tool_output: a running tool's output so far (commands); note: Kild's own words about a coding task; access: its sandbox asked for a host
	Text       string          `json:"text,omitempty"`
	Code       string          `json:"code,omitempty" doc:"On error: a stable code the UI can act on (no_provider: none is set up; spend_limit: a spend limit is reached, the text says which; pull_request: the pull request of a coding workspace did not open, and its agent was not asked). On note: stopped, when somebody stopped the answer."`
	ToolID     string          `json:"toolId,omitempty"`
	Tool       string          `json:"tool,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	Result     string          `json:"result,omitempty"`
	IsError    bool            `json:"isError,omitempty"`
	Access     string          `json:"access,omitempty" doc:"On access: the group of the questions that were asked here (list-coding-access)."`
	StopReason string          `json:"stopReason,omitempty"`
	Model      string          `json:"model,omitempty"`
	Fast       bool            `json:"fast,omitempty" doc:"The provider's fast tier answered."`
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
	// Said is asked after each round of tools for what the user said meanwhile:
	// the model reads it next. nil: nobody says anything.
	Said func() []string
	// MaxTurns overrides ai.loop.max_turns when > 0.
	MaxTurns int
	// Coding: use the coding tasks' provider, model and effort (ai.coding.*).
	Coding bool
	// Instance, Model and Effort override the scope's (ai.instance, ai.model,
	// ai.effort) when set. On another provider than the scope's, an empty Model
	// or Effort is that provider's own.
	Instance, Model, Effort string
	// Fast asks for the provider's fast tier, where the model has one: sooner, at a higher price.
	Fast bool
	// MaxTokens overrides ai.turn.max_tokens when > 0. NoWebSearch: this request reads text of strangers, so it may not look up what they name.
	MaxTokens   int
	NoWebSearch bool
	// Check is asked before every model turn, like the spend limits: an error
	// ends the loop. Spent hears what each turn cost (an automation's budget, core/automations).
	Check func(ctx context.Context) error
	Spent func(ctx context.Context, a Amount)
}

// notRun answers a tool call that was never run; every provider refuses a
// conversation in which one has no result.
func notRun(call *aiv1.Block) *aiv1.Block {
	return noResult(call, "Not run: the answer ended before this call was made.")
}

func noResult(call *aiv1.Block, why string) *aiv1.Block {
	return &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT, ToolUseId: call.Id, IsError: true, Text: why}
}

// Mend answers the tool calls of msgs that have no result, so a conversation
// an answer broke off in can go on. The results go into the next user message,
// ahead of its text as providers want it: callers key what they know about a
// message by its index, so none may move.
func Mend(msgs []*aiv1.Message) []*aiv1.Message {
	answered := map[string]bool{}
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT {
				answered[b.ToolUseId] = true
			}
		}
	}
	var open []*aiv1.Block
	for _, m := range msgs {
		if m.Role == "user" && len(open) > 0 {
			m.Content = append(open, m.Content...)
			open = nil
		}
		for _, b := range m.Content {
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_USE && !answered[b.Id] {
				open = append(open, noResult(b, "No result: the answer broke off here. This may have run, so look before you do it again."))
			}
		}
	}
	if len(open) > 0 {
		msgs = append(msgs, &aiv1.Message{Role: "user", Content: open})
	}
	return msgs
}

// ErrorEvent says why a loop ended.
func ErrorEvent(err error) LoopEvent {
	e := LoopEvent{Type: "error", Text: err.Error()}
	switch {
	case errors.Is(err, ErrNoProvider):
		e.Code = "no_provider"
	case errors.Is(err, ErrSpend):
		e.Code = "spend_limit"
	}
	return e
}

// Run turns until the model stops asking for tools, a limit, or an error
// (also emitted). Returns the last stop reason. However it ends, l.Messages
// can be continued: every tool call has a result, and what the model said
// before it was stopped or failed is kept.
func (s *Service) Run(ctx context.Context, l *Loop) (string, error) {
	emit := func(e LoopEvent) {
		e.At = s.Now().UTC()
		if l.Emit != nil {
			l.Emit(e)
		}
	}
	fail := func(err error) (string, error) {
		emit(ErrorEvent(err))
		return "error", err
	}
	line, err := s.Open(ctx, l)
	if err != nil {
		return fail(err)
	}
	maxTurns := l.MaxTurns
	if maxTurns <= 0 {
		maxTurns = SetMaxTurns.Get(s.Config, l.Chain)
	}
	limit := SetToolResultMax.Get(s.Config, l.Chain)
	stop := ""
	l.Messages = Mend(l.Messages)
	for turn := 0; turn < maxTurns; turn++ {
		var said strings.Builder
		done, err := line.Turn(ctx, Request{System: l.System, Messages: l.Messages, Tools: l.Tools}, func(e LoopEvent) {
			if e.Type == "text" {
				said.WriteString(e.Text)
			}
			emit(e)
		})
		if err != nil {
			if text := strings.TrimSpace(said.String()); text != "" {
				l.Messages = append(l.Messages, &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: text}}})
			}
			return fail(err)
		}
		l.Messages = append(l.Messages, done.Message)
		stop = done.StopReason
		emit(TurnEvent(done))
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
			for _, call := range calls { // cut off at the length limit: its arguments may be incomplete
				r := notRun(call)
				emit(LoopEvent{Type: "tool_result", ToolID: call.Id, Tool: call.Name, Result: r.Text, IsError: true})
			}
			l.Messages = Mend(l.Messages)
			return stop, nil
		}
		results := &aiv1.Message{Role: "user"}
		for _, call := range calls {
			res, isErr := "", true
			if ctx.Err() != nil {
				res = "Cancelled before it ran."
			} else {
				id, name := call.Id, call.Name
				res, isErr = l.Exec(WithToolOutput(ctx, func(text string) {
					emit(LoopEvent{Type: "tool_output", ToolID: id, Tool: name, Text: text})
				}), call)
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
		if l.Said != nil {
			for _, text := range l.Said() {
				l.Messages = append(l.Messages, UserText(text))
				turn = -1 // the limit is for going on alone
			}
		}
	}
	return fail(ErrTurns(maxTurns))
}

// ErrTurns ends a request that asked the model limit times (ai.loop.max_turns).
func ErrTurns(limit int) error {
	return fmt.Errorf("stopped after %d model turns (ai.loop.max_turns): ask for a smaller step, or raise the limit in Settings → AI", limit)
}

// Line is the way to the model of one Loop: what answers, whose key pays and
// which limits hold are picked once, and every turn is checked and counted the
// same way. Run asks on one, and so does an agent that is not Kild's own
// (core/ai/gateway), from several requests at a time.
type Line struct {
	Instance string // the provider instance
	Model    string // as asked for; empty: the provider's default model

	s         *Service
	l         *Loop
	c         aiv1connect.AIServiceClient
	meter     *meter
	effort    string
	key       string
	maxTokens int
	search    *aiv1.WebSearch // the same on every turn, so the cached prefix holds
}

// picks is what answers l.
func (s *Service) picks(ctx context.Context, l *Loop) (id, model, effort string, err error) {
	id, err = s.ProviderFor(ctx, l.Chain, l.Coding)
	_, model, effort = Choice(s.Config, l.Chain, l.Coding)
	if l.Instance != "" && l.Instance != id {
		id, model, effort, err = l.Instance, "", "", nil
	}
	return id, cmp.Or(l.Model, model), cmp.Or(l.Effort, effort), err
}

// Open picks what answers l.
func (s *Service) Open(ctx context.Context, l *Loop) (*Line, error) {
	id, model, effort, err := s.picks(ctx, l)
	if err != nil {
		return nil, err
	}
	line := &Line{Instance: id, Model: model, s: s, l: l, effort: effort, maxTokens: l.MaxTokens}
	if line.c, err = s.Client(id); err != nil {
		return nil, err
	}
	if line.key, err = s.OwnKey(ctx, l.UserID, id); err != nil {
		return nil, err
	}
	if line.meter, err = s.newMeter(ctx, l, id, line.key != ""); err != nil {
		return nil, err
	}
	if line.maxTokens <= 0 {
		line.maxTokens = SetMaxTokens.Get(s.Config, l.Chain)
	}
	if !l.Coding && !l.NoWebSearch {
		line.search = WebSearch(s.Config, l.Chain)
	}
	return line, nil
}

// Request is one model turn's.
type Request struct {
	System   string
	Messages []*aiv1.Message
	Tools    []*aiv1.Tool
	// MaxTokens shortens the reply; it never makes it longer than the settings allow.
	MaxTokens int
}

// Turn asks the model once: the spend limits and Loop.Check come first, and
// what it cost is counted. An error of a limit comes back as it is
// (ErrSpend), one of the provider with its name.
func (t *Line) Turn(ctx context.Context, r Request, emit func(LoopEvent)) (*aiv1.Done, error) {
	if err := t.meter.check(ctx); err != nil {
		return nil, err
	}
	if t.l.Check != nil {
		if err := t.l.Check(ctx); err != nil {
			return nil, err
		}
	}
	maxTokens := max(t.maxTokens, 0)
	if r.MaxTokens > 0 && (maxTokens == 0 || r.MaxTokens < maxTokens) {
		maxTokens = r.MaxTokens
	}
	done, err := t.s.turn(ctx, t.c, &aiv1.StreamRequest{Model: t.Model, System: r.System, Messages: r.Messages, Tools: r.Tools,
		MaxTokens: uint32(min(maxTokens, 1<<30)), Effort: t.effort, ApiKey: t.key, User: t.l.UserID, WebSearch: t.search, Fast: t.l.Fast}, //nolint:gosec // ranged
		SetIdleTimeout.Get(t.s.Config, t.l.Chain), emit)
	if err != nil {
		return nil, fmt.Errorf("model provider %s: %w", t.Instance, err)
	}
	if alerts := t.meter.add(context.WithoutCancel(ctx), done, t.Model); t.s.OnAlert != nil {
		for _, a := range alerts {
			t.s.OnAlert(context.WithoutCancel(ctx), a)
		}
	}
	if t.l.Spent != nil {
		a := t.meter.amount(done, t.Model)
		if u := done.Usage; u.GetInputTokens()+u.GetCacheReadTokens()+u.GetCacheWriteTokens() == 0 { // no turn reads nothing: the provider did not say, so the cost is not known
			a.Unpriced = max(a.Unpriced, 1)
		}
		t.l.Spent(context.WithoutCancel(ctx), a)
	}
	return done, nil
}

// PromptTokens is all that a turn read, what came from a cache included.
func (t *Line) PromptTokens(u *aiv1.Usage) uint64 {
	if t.meter.component == "ai/anthropic" { // counts what came from a cache apart, unlike the others
		return u.GetInputTokens() + u.GetCacheReadTokens() + u.GetCacheWriteTokens()
	}
	return u.GetInputTokens()
}

// TurnEvent is the event of a finished turn.
func TurnEvent(done *aiv1.Done) LoopEvent {
	return LoopEvent{Type: "turn", StopReason: done.StopReason, Model: done.Model, Fast: done.Fast, Usage: Tokens(done.Usage), Text: done.Refusal}
}

// WebSearch is the provider web search the settings of chain ask for (nil: off).
func WebSearch(cfg *config.Resolver, chain config.Chain) *aiv1.WebSearch {
	if !SetWebSearch.Get(cfg, chain) {
		return nil
	}
	ws := &aiv1.WebSearch{Enabled: true, MaxUses: uint32(max(SetWebSearchMaxUses.Get(cfg, chain), 0)), //nolint:gosec // ranged
		AllowedDomains: domains(SetWebSearchAllowed.Get(cfg, chain))}
	if len(ws.AllowedDomains) == 0 {
		ws.BlockedDomains = domains(SetWebSearchBlocked.Get(cfg, chain))
	}
	return ws
}

// domains splits a comma-separated list, without schemes or trailing slashes.
func domains(list string) []string {
	var out []string
	for _, d := range strings.Split(list, ",") {
		d = strings.TrimSpace(d)
		d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
		if d = strings.TrimSuffix(d, "/"); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// errStalled cancels a turn whose provider went quiet for ai.turn.idle_timeout.
var errStalled = errors.New("stalled")

// turn runs one model turn. An empty text delta is a provider's sign of life
// (the model thinks or writes a tool call): it only resets the idle timer.
func (s *Service) turn(ctx context.Context, c aiv1connect.AIServiceClient, req *aiv1.StreamRequest, idle time.Duration, emit func(LoopEvent)) (*aiv1.Done, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	alive := func() {}
	if idle > 0 {
		t := time.AfterFunc(idle, func() { cancel(errStalled) })
		defer t.Stop()
		alive = func() { t.Reset(idle) }
	}
	stalled := func(err error) error {
		if errors.Is(context.Cause(ctx), errStalled) {
			return fmt.Errorf("the model sent nothing for %s, so Kild stopped waiting (ai.turn.idle_timeout): the provider may be overloaded or the connection stuck. "+
				"Send your message again; if it keeps happening, check the provider's status page and its logs in Settings → Components, or raise ai.turn.idle_timeout in Settings → AI", idle)
		}
		// The provider is told our deadline, and may say that it passed a moment before our own clock does. Who asked looks at ctx.
		if end, ok := ctx.Deadline(); ok && connect.CodeOf(err) == connect.CodeDeadlineExceeded && time.Until(end) < time.Second {
			<-ctx.Done()
		}
		return err
	}
	st, err := c.Stream(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, stalled(err)
	}
	defer func() { _ = st.Close() }()
	var done *aiv1.Done
	for st.Receive() {
		alive()
		switch ev := st.Msg().Event.(type) {
		case *aiv1.StreamResponse_Text:
			if ev.Text.Text != "" {
				emit(LoopEvent{Type: "text", Text: ev.Text.Text})
			}
		case *aiv1.StreamResponse_ToolUse:
			emit(LoopEvent{Type: "tool_call", ToolID: ev.ToolUse.Id, Tool: ev.ToolUse.Name, Input: json.RawMessage(ev.ToolUse.Input)})
		case *aiv1.StreamResponse_ServerTool: // the provider ran it (web search): shown, never run here
			b := ev.ServerTool
			switch b.Type {
			case aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE:
				emit(LoopEvent{Type: "tool_call", ToolID: b.Id, Tool: b.Name, Input: json.RawMessage(b.Input)})
			case aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT:
				emit(LoopEvent{Type: "tool_result", ToolID: b.ToolUseId, Tool: b.Name, Result: b.Text, IsError: b.IsError})
			}
		case *aiv1.StreamResponse_Done:
			done = ev.Done
		}
	}
	if err := st.Err(); err != nil {
		return nil, stalled(turnError{err})
	}
	if done == nil || done.Message == nil {
		return nil, errors.New("the provider ended the turn without a reply: retry, and check its component logs if it keeps happening")
	}
	return done, nil
}

// turnError reads as the provider's own words; the connect code stays inside (Refused).
type turnError struct{ err error }

func (e turnError) Error() string { return connectMessage(e.err) }
func (e turnError) Unwrap() error { return e.err }

// Refused reports that the provider does not take a request as it is: sent
// again, it is refused again.
func Refused(err error) bool { return connect.CodeOf(err) == connect.CodeInvalidArgument }

func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return strings.TrimPrefix(err.Error(), "unknown: ")
}

type toolOutputKey struct{}

// WithToolOutput gives a tool call a way to stream its output as it runs
// (a command's stdout and stderr): the loop emits each piece as a
// tool_output event, the result still comes back whole.
func WithToolOutput(ctx context.Context, fn func(text string)) context.Context {
	return context.WithValue(ctx, toolOutputKey{}, fn)
}

// ToolOutput is the running tool call's output sink, or nil.
func ToolOutput(ctx context.Context) func(text string) {
	fn, _ := ctx.Value(toolOutputKey{}).(func(string))
	return fn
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
