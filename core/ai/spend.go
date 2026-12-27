package ai

// Spend limits (D105, D193): a workspace's monthly limit, a monthly limit per
// user in a workspace (a workspace default plus overrides set by its admins),
// and a monthly limit per provider instance (across workspaces). Each can be
// set in tokens, in US dollars or both; all apply together and the first one
// reached refuses the request. Cost is the provider's reported usage times
// the model's price per million tokens: an admin's price for that provider
// instance, else models.dev's (prices.go), else the built-in table below.
// Models with no price count tokens only. Money is integer micro-dollars.
//
// Requests on a user's own key are paid by that user, so they never count
// against the workspace or provider limits (as OpenRouter's BYOK keeps them
// out of credits and LiteLLM budgets track only keys it pays for); they count
// against the user's own limit only when ai.spend.own_key_counts is on.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

var wsScope = config.In(config.ScopeWorkspace)

var (
	SetMonthlyTokens = config.NewInt("ai.spend.monthly_tokens", 0, wsScope, config.Range(0, 1e12), config.UnitOf("tokens"), config.ZeroMeans("No limit"), config.GroupOf("AI"),
		config.Desc("Monthly token limit", "Input plus output tokens a workspace may use per calendar month (UTC) across the assistant, coding tasks and query suggestions, on the workspace's keys (people's own keys never count). Applies together with ai.spend.monthly_usd: whichever is reached first stops requests. 0: no limit."))
	SetMonthlyUSD = config.NewFloat("ai.spend.monthly_usd", 0, wsScope, config.Range(0, 1e9), config.StepOf(1), config.UnitOf("USD"), config.ZeroMeans("No limit"), config.GroupOf("AI"),
		config.Desc("Monthly dollar limit", "US dollars a workspace may spend on AI per calendar month (UTC), priced per model (Settings → AI → Spend → Prices). Models with no price count only towards token limits. 0: no limit."))
	SetUserMonthlyTokens = config.NewInt("ai.spend.user_monthly_tokens", 0, wsScope, config.Range(0, 1e12), config.UnitOf("tokens"), config.ZeroMeans("No limit"), config.GroupOf("AI"),
		config.Desc("Monthly token limit per person", "Input plus output tokens each member may use per calendar month (UTC) in this workspace. A workspace admin can give someone their own limit in Settings → AI → Spend. 0: no limit."))
	SetUserMonthlyUSD = config.NewFloat("ai.spend.user_monthly_usd", 0, wsScope, config.Range(0, 1e9), config.StepOf(1), config.UnitOf("USD"), config.ZeroMeans("No limit"), config.GroupOf("AI"),
		config.Desc("Monthly dollar limit per person", "US dollars each member may spend on AI per calendar month (UTC) in this workspace; overrides per person in Settings → AI → Spend. 0: no limit."))
	SetOwnKeyCounts = config.NewBool("ai.spend.own_key_counts", false, wsScope, config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Own keys count towards personal limits", "Requests someone makes with their own API key count towards their personal limit too. They never count towards the workspace or provider limits, since that person pays for them."))
	SetFastFactor = config.NewFloat("ai.spend.fast_factor", 2, wsScope, config.Range(1, 20), config.StepOf(0.25), config.UnitOf("×"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Price of the fast tier", "How much more a request costs when the provider's fast tier answered it, as a multiple of the model's price, for the spend shown and the dollar limits. Claude and GPT cost 2×, Gemini 1.75× to 2×."))
	SetNotifyPercent = config.NewInt("ai.spend.notify_percent", 80, wsScope, config.Range(0, 100), config.UnitOf("%"), config.ZeroMeans("Only when a limit is reached"), config.GroupOf("AI"),
		config.Desc("Warn at", "Tell workspace admins (and the person, for a personal limit) once a month when usage passes this share of a limit, and again when it is reached. 0: only when it is reached."))
)

// Price is a model's price in micro-dollars (µ$) per million tokens.
type Price struct {
	Input      int64 `json:"input" minimum:"0" doc:"µ$ per million input tokens (3000000: $3)."`
	Output     int64 `json:"output" minimum:"0"`
	CacheWrite int64 `json:"cacheWrite" minimum:"0" doc:"Per million tokens written to the prompt cache."`
	CacheRead  int64 `json:"cacheRead" minimum:"0" doc:"Per million tokens read from the prompt cache."`
}

func micros(usd float64) int64 { return int64(math.Round(usd * 1e6)) }

// usd builds a Price from dollars per million tokens.
func usd(in, out, cacheWrite, cacheRead float64) Price {
	return Price{micros(in), micros(out), micros(cacheWrite), micros(cacheRead)}
}

// Builtin prices (USD per million tokens, checked 2026-12-20), used when
// models.dev has none for a model (no internet, say). Anthropic:
// platform.claude.com/docs/en/about-claude/pricing, cache writes at the
// 5-minute rate (1-hour writes cost 1.6x that, so the tools and system
// prompt on the 1h TTL count slightly low). OpenAI:
// developers.openai.com/api/docs/pricing and its prompt-caching guide
// (30-minute cache writes at 1.25x input). shortcut: the short-context
// rates only (Haiku 5.5 above 100K, OpenAI above 272K prompt tokens cost
// more), so long prompts count low; price per tier if that matters.
var Builtin = map[string]Price{
	"claude-opus-5-5":   usd(4, 20, 5, 0.2),
	"claude-sonnet-5-5": usd(2, 10, 2.5, 0.1),
	"claude-haiku-5-5":  usd(0.1, 0.5, 0.125, 0.01),
	"gpt-6.3-astra":     usd(8, 40, 10, 0.4),
	"gpt-6.2-sol":       usd(2, 10, 2.5, 0.1),
	"gpt-6.1-terra":     usd(1, 5, 1.25, 0.05),
	"gpt-6-luna":        usd(0.1, 0.5, 0.125, 0.01),
}

// Cost of u at p in µ$, rounded up. inclusive: the provider's input count
// already holds the cache tokens (OpenAI, Gemini, OpenRouter); Anthropic's does not.
func (p Price) Cost(u *aiv1.Usage, inclusive bool) uint64 {
	in, cr, cw := u.GetInputTokens(), u.GetCacheReadTokens(), u.GetCacheWriteTokens()
	if inclusive {
		in -= min(in, cr+cw)
	}
	n := func(v int64) uint64 { return uint64(max(v, 0)) }
	sum := in*n(p.Input) + u.GetOutputTokens()*n(p.Output) + cw*n(p.CacheWrite) + cr*n(p.CacheRead)
	return (sum + 999_999) / 1_000_000
}

// Amount is tokens (input plus output) and their cost.
type Amount struct {
	Tokens     uint64 `json:"tokens"`
	CostMicros uint64 `json:"costMicros" doc:"US dollars × 1,000,000, of the priced tokens."`
	Unpriced   uint64 `json:"unpricedTokens" doc:"Tokens on models with no price: they count only towards token limits."`
}

func (a *Amount) add(b Amount) {
	a.Tokens, a.CostMicros, a.Unpriced = a.Tokens+b.Tokens, a.CostMicros+b.CostMicros, a.Unpriced+b.Unpriced
}

// Limit is a monthly limit; a zero field is no limit on it.
type Limit struct {
	Tokens    uint64 `json:"tokens" doc:"0: no token limit."`
	USDMicros uint64 `json:"usdMicros" doc:"US dollars × 1,000,000; 0: no dollar limit."`
}

func (l Limit) none() bool { return l.Tokens == 0 && l.USDMicros == 0 }

// share is how much of l a uses, the larger of tokens and dollars (1: reached).
func (l Limit) share(a Amount) float64 {
	f := 0.0
	if l.Tokens > 0 {
		f = float64(a.Tokens) / float64(l.Tokens)
	}
	if l.USDMicros > 0 {
		f = max(f, float64(a.CostMicros)/float64(l.USDMicros))
	}
	return f
}

func limitOf(tokens int, dollars float64) Limit {
	return Limit{Tokens: uint64(max(tokens, 0)), USDMicros: uint64(max(micros(dollars), 0))}
}

// WorkspaceLimit is ai.spend.monthly_tokens and ai.spend.monthly_usd at chain.
func WorkspaceLimit(cfg *config.Resolver, chain config.Chain) Limit {
	return limitOf(SetMonthlyTokens.Get(cfg, chain), SetMonthlyUSD.Get(cfg, chain))
}

// UserDefaultLimit is ai.spend.user_monthly_* at chain.
func UserDefaultLimit(cfg *config.Resolver, chain config.Chain) Limit {
	return limitOf(SetUserMonthlyTokens.Get(cfg, chain), SetUserMonthlyUSD.Get(cfg, chain))
}

// Money writes µ$ as "$4.02" ("$0.0031" below a cent).
func Money(m uint64) string {
	if m > 0 && m < 10_000 {
		return fmt.Sprintf("$%.4f", float64(m)/1e6)
	}
	return fmt.Sprintf("$%d.%02d", m/1_000_000, m%1_000_000/10_000)
}

// describe writes a against l: "$5.02 of $5.00" or "1,200 of 1,000 tokens", the one reached (or nearest) first.
func describe(a Amount, l Limit) string {
	if l.USDMicros > 0 && (l.Tokens == 0 || float64(a.CostMicros)/float64(l.USDMicros) >= float64(a.Tokens)/float64(l.Tokens)) {
		return Money(a.CostMicros) + " of " + Money(l.USDMicros)
	}
	return fmt.Sprintf("%d of %d tokens", a.Tokens, l.Tokens)
}

// ---- records ----

// RecordUsage is the kind of a workspace's monthly usage (id "<workspace>:<YYYY-MM>").
const RecordUsage = "ai.usage"

// RecordProviderUsage is a provider instance's monthly usage across
// workspaces (id "<instance>:<YYYY-MM>", scope "month" so one query lists a month).
const RecordProviderUsage = "ai.usage.provider"

// RecordProvider holds a provider instance's limit and price overrides (id: the instance).
const RecordProvider = "ai.provider"

// RecordUserLimits holds a workspace's per-user overrides (id: the workspace).
const RecordUserLimits = "ai.spend.users"

// MonthUsage is a workspace's spend in one month. The totals and Providers
// are on the workspace's keys; Users holds own-key use apart (UserUse.Own).
type MonthUsage struct {
	WorkspaceID string              `json:"workspaceId"`
	Month       string              `json:"month"`
	Input       uint64              `json:"inputTokens"`
	Output      uint64              `json:"outputTokens"`
	CacheRead   uint64              `json:"cacheReadTokens"`
	CacheWrite  uint64              `json:"cacheWriteTokens"`
	Turns       uint64              `json:"turns"`
	CostMicros  uint64              `json:"costMicros" doc:"US dollars × 1,000,000."`
	Unpriced    uint64              `json:"unpricedTokens" doc:"Tokens on models with no price."`
	Users       map[string]*UserUse `json:"users,omitempty" doc:"Per person."`
	Providers   map[string]*Amount  `json:"providers,omitempty" doc:"Per provider instance (this workspace only)."`
	Notified    []string            `json:"notified,omitempty" doc:"Warnings sent this month, once each."`
}

// Total is the workspace's priced and unpriced use.
func (u *MonthUsage) Total() Amount {
	return Amount{Tokens: u.Input + u.Output, CostMicros: u.CostMicros, Unpriced: u.Unpriced}
}

// UserUse is one person's use in a workspace: on its keys, and on their own (Own).
type UserUse struct {
	Amount
	Own Amount `json:"own"`
}

// ProviderUsage is a provider instance's use in one month, all workspaces.
type ProviderUsage struct {
	Instance string   `json:"instance"`
	Month    string   `json:"month"`
	Used     Amount   `json:"used"`
	Notified []string `json:"notified,omitempty"`
}

// ProviderBudget is a provider instance's monthly limit and price overrides.
type ProviderBudget struct {
	Limit  Limit            `json:"limit"`
	Prices map[string]Price `json:"prices,omitempty" doc:"Per model id; overrides models.dev and the built-in prices."`
}

// UserLimits are a workspace's per-user overrides.
type UserLimits struct {
	Users map[string]Limit `json:"users"`
}

func (s *Service) month() (string, time.Time) {
	now := s.Now().UTC()
	return now.Format("2006-01"), time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// Month is the current usage month ("2026-12") and when it ends (UTC).
func (s *Service) Month() (string, time.Time) { return s.month() }

func getJSON[T any](ctx context.Context, st store.Ops, kind, id string, v *T) error {
	rec, err := st.GetRecord(ctx, kind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(rec.Data, v); err != nil {
		return fmt.Errorf("the stored %s record %s is unreadable (%w)", kind, id, err)
	}
	return nil
}

// Spend reads a workspace's usage this month.
func (s *Service) Spend(ctx context.Context, ws string) (*MonthUsage, error) {
	m, _ := s.month()
	u := &MonthUsage{}
	if err := getJSON(ctx, s.Store, RecordUsage, ws+":"+m, u); err != nil {
		return nil, err
	}
	u.WorkspaceID, u.Month = ws, m
	return u, nil
}

// ProviderSpend lists every provider instance's usage this month (one query a page).
func (s *Service) ProviderSpend(ctx context.Context) (map[string]*ProviderUsage, error) {
	m, _ := s.month()
	out := map[string]*ProviderUsage{}
	page := store.Page{Limit: 500}
	for {
		l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: RecordProviderUsage, Scope: "month", ScopeIDs: []string{m}}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var u ProviderUsage
			if json.Unmarshal(r.Data, &u) == nil && u.Instance != "" {
				out[u.Instance] = &u
			}
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}

// Budgets lists every provider instance's limit and prices (one query a page).
func (s *Service) Budgets(ctx context.Context) (map[string]ProviderBudget, error) {
	out := map[string]ProviderBudget{}
	page := store.Page{Limit: 500}
	for {
		l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: RecordProvider}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var b ProviderBudget
			if json.Unmarshal(r.Data, &b) == nil {
				out[r.ID] = b
			}
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}

// Budget reads one provider instance's limit and prices.
func (s *Service) Budget(ctx context.Context, instance string) (ProviderBudget, error) {
	var b ProviderBudget
	return b, getJSON(ctx, s.Store, RecordProvider, instance, &b)
}

// SetBudget stores them (a zero budget deletes the record).
func (s *Service) SetBudget(ctx context.Context, instance string, b ProviderBudget) error {
	for m, p := range b.Prices {
		if strings.TrimSpace(m) == "" || p.Input < 0 || p.Output < 0 || p.CacheWrite < 0 || p.CacheRead < 0 {
			return fmt.Errorf("%w: prices need a model id and no negative amounts (model %q)", store.ErrInvalid, m)
		}
	}
	if b.Limit.none() && len(b.Prices) == 0 {
		if err := s.Store.DeleteRecord(ctx, RecordProvider, instance); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	}
	data, _ := json.Marshal(b)
	return s.Store.PutRecord(ctx, &store.Record{Kind: RecordProvider, ID: instance, Scope: "instance", Data: data})
}

// DeleteBudget forgets a deleted provider instance's limit and prices; pass
// the transaction that deletes it.
func DeleteBudget(ctx context.Context, ops store.Ops, instance string) error {
	if err := ops.DeleteRecord(ctx, RecordProvider, instance); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// UserLimits reads a workspace's per-user overrides.
func (s *Service) UserLimits(ctx context.Context, ws string) (map[string]Limit, error) {
	var u UserLimits
	err := getJSON(ctx, s.Store, RecordUserLimits, ws, &u)
	if u.Users == nil {
		u.Users = map[string]Limit{}
	}
	return u.Users, err
}

// SetUserLimit sets user's override in ws (nil removes it).
func (s *Service) SetUserLimit(ctx context.Context, ws, user string, l *Limit) error {
	s.spend.Lock()
	defer s.spend.Unlock()
	users, err := s.UserLimits(ctx, ws)
	if err != nil {
		return err
	}
	if l == nil {
		delete(users, user)
	} else {
		users[user] = *l
	}
	data, _ := json.Marshal(UserLimits{Users: users})
	return s.Store.PutRecord(ctx, &store.Record{Kind: RecordUserLimits, ID: ws, Scope: "workspace", ScopeID: ws, Data: data})
}

// PriceFor is model's price on an instance of component with config cfg
// and override prices: the override, else models.dev, else built-in.
// source: "override", "models.dev", "built-in" or "none".
func (s *Service) PriceFor(component string, cfg json.RawMessage, overrides map[string]Price, model string) (Price, string) {
	if p, ok := overrides[model]; ok {
		return p, "override"
	}
	if p, ok := s.Prices.lookup(component, cfg, model); ok {
		return p, "models.dev"
	}
	if p, ok := Builtin[strings.ToLower(model)]; ok {
		return p, "built-in"
	}
	return Price{}, "none"
}

// Priced reports whether what coding tasks at chain ask has a price: without
// one its cost cannot be held to a budget. model is the one asked.
func (s *Service) Priced(ctx context.Context, chain config.Chain) (instance, model string, priced bool, err error) {
	if instance, err = s.ProviderFor(ctx, chain, true); err != nil {
		return "", "", false, err
	}
	if _, model, _ = Choice(s.Config, chain, true); model == "" {
		caps, err := s.ProviderCaps(ctx, instance, false, "")
		if err != nil {
			return instance, "", false, err
		}
		model = caps.GetDefaultModel()
	}
	m, err := s.newMeter(ctx, &Loop{Chain: chain}, instance, false)
	if err != nil {
		return instance, model, false, err
	}
	_, src := s.PriceFor(m.component, m.cfg, m.budget.Prices, model)
	return instance, model, src != "none", nil
}

// ---- the meter: one request's limits ----

// ErrSpend is the limit's error; its message says which limit, the usage, how to raise it and when it resets.
var ErrSpend = errors.New("spend limit reached")

// SpendAlert is a limit crossing the warning share, or reached; the API
// turns it into a notification (once per limit per month).
type SpendAlert struct {
	Kind        string // workspace, user or provider
	Reached     bool
	WorkspaceID string
	UserID      string
	Instance    string
	Month       string
	Used        Amount
	Limit       Limit
	Percent     int
	Text        string // what, and where to raise it
}

// meter is one request's view of its limits, read once when it starts.
type meter struct {
	s                       *Service
	chain                   config.Chain
	ws, user, instance      string
	own                     bool // the user's own key answers
	component               string
	cfg                     json.RawMessage
	budget                  ProviderBudget
	wsLimit, userLimit      Limit
	userOverride, ownCounts bool
	notifyPct               int
}

func (s *Service) newMeter(ctx context.Context, l *Loop, instance string, own bool) (*meter, error) {
	m := &meter{s: s, chain: l.Chain, ws: l.WorkspaceID, user: l.UserID, instance: instance, own: own,
		wsLimit: WorkspaceLimit(s.Config, l.Chain), userLimit: UserDefaultLimit(s.Config, l.Chain),
		ownCounts: SetOwnKeyCounts.Get(s.Config, l.Chain), notifyPct: SetNotifyPercent.Get(s.Config, l.Chain)}
	list, err := s.Components.Instances(ctx, Kind)
	if err != nil {
		return nil, err
	}
	for _, ci := range list {
		if ci.ID == instance {
			m.component, m.cfg = ci.Component, ci.Config
		}
	}
	if m.budget, err = s.Budget(ctx, instance); err != nil {
		return nil, err
	}
	if m.ws != "" && m.user != "" {
		users, err := s.UserLimits(ctx, m.ws)
		if err != nil {
			return nil, err
		}
		if o, ok := users[m.user]; ok {
			m.userLimit, m.userOverride = o, true
		}
	}
	return m, nil
}

// userUsed is what counts towards the user's limit.
func (m *meter) userUsed(u *UserUse) Amount {
	if u == nil {
		return Amount{}
	}
	a := u.Amount
	if m.ownCounts {
		a.add(u.Own)
	}
	return a
}

// check refuses when a limit that applies is reached: one read of the
// workspace's usage, one of the provider's when it has a limit.
func (m *meter) check(ctx context.Context) error {
	month, resets := m.s.month()
	reset := resets.Format("Jan 2")
	if m.ws != "" && (!m.userLimit.none() && (!m.own || m.ownCounts) || !m.own && !m.wsLimit.none()) {
		u, err := m.s.Spend(ctx, m.ws)
		if err != nil {
			return err
		}
		if !m.userLimit.none() && (!m.own || m.ownCounts) {
			if used := m.userUsed(u.Users[m.user]); m.userLimit.share(used) >= 1 {
				where := "the per-person limit (ai.spend.user_monthly_tokens and ai.spend.user_monthly_usd)"
				if m.userOverride {
					where = "your personal limit in Settings → AI → Spend"
				}
				return fmt.Errorf("%w: you used %s of your monthly AI limit in this workspace (%s). A workspace admin can raise %s; it resets %s (UTC)",
					ErrSpend, describe(used, m.userLimit), month, where, reset)
			}
		}
		if !m.own && !m.wsLimit.none() && m.wsLimit.share(u.Total()) >= 1 {
			return fmt.Errorf("%w: this workspace used %s of its monthly AI limit (%s). A workspace admin can raise ai.spend.monthly_tokens or ai.spend.monthly_usd in Settings → AI, or you can add your own API key in Settings → AI → Providers; it resets %s (UTC)",
				ErrSpend, describe(u.Total(), m.wsLimit), month, reset)
		}
	}
	if !m.own && !m.budget.Limit.none() {
		var p ProviderUsage
		if err := getJSON(ctx, m.s.Store, RecordProviderUsage, m.instance+":"+month, &p); err != nil {
			return err
		}
		if m.budget.Limit.share(p.Used) >= 1 {
			return fmt.Errorf("%w: model provider %s used %s of its monthly limit (%s). An instance admin can raise it in Settings → AI → Spend (the provider's Set monthly limit), you can pick another provider in Settings → AI, or add your own API key for it; it resets %s (UTC)",
				ErrSpend, m.instance, describe(p.Used, m.budget.Limit), month, reset)
		}
	}
	return nil
}

// alerts marks and returns the warnings l crossed at used, once per month each (key in notified).
func (m *meter) alerts(notified *[]string, key string, used Amount, l Limit, a SpendAlert) []SpendAlert {
	if l.none() {
		return nil
	}
	share := l.share(used)
	a.Used, a.Limit, a.Percent = used, l, int(math.Min(share*100, 999))
	var out []SpendAlert
	if m.notifyPct > 0 && share*100 >= float64(m.notifyPct) && !slices.Contains(*notified, key+":warn") {
		*notified = append(*notified, key+":warn")
		if share < 1 {
			out = append(out, a)
		}
	}
	if share >= 1 && !slices.Contains(*notified, key+":reached") {
		*notified = append(*notified, key+":reached")
		a.Reached = true
		out = append(out, a)
	}
	return out
}

// amount is what one model turn used and cost, priced as the model that
// answered, else the one asked (a dated snapshot id may have no price).
func (m *meter) amount(done *aiv1.Done, asked string) Amount {
	us := done.GetUsage()
	amt := Amount{Tokens: us.GetInputTokens() + us.GetOutputTokens(), Unpriced: us.GetInputTokens() + us.GetOutputTokens()}
	for _, model := range []string{done.GetModel(), asked} {
		if p, src := m.s.PriceFor(m.component, m.cfg, m.budget.Prices, model); model != "" && src != "none" {
			amt.CostMicros, amt.Unpriced = p.Cost(us, m.component != "ai/anthropic"), 0
			if done.GetFast() {
				amt.CostMicros = uint64(math.Ceil(float64(amt.CostMicros) * SetFastFactor.Get(m.s.Config, m.chain)))
			}
			break
		}
	}
	return amt
}

// add records one model turn and returns the alerts it set off (asked as for amount).
func (m *meter) add(ctx context.Context, done *aiv1.Done, asked string) []SpendAlert {
	us := done.GetUsage()
	if us == nil {
		return nil
	}
	month, _ := m.s.month()
	amt := m.amount(done, asked)
	// shortcut: one process-wide lock around read-modify-write; several servers sharing a database can undercount slightly. Upgrade to an atomic counter row if exact multi-server accounting matters.
	m.s.spend.Lock()
	defer m.s.spend.Unlock()
	var out []SpendAlert
	if m.ws != "" {
		u, err := m.s.Spend(ctx, m.ws)
		if err != nil {
			m.s.Log.Warn("ai usage", "err", err)
			return nil
		}
		if !m.own {
			u.Input += us.InputTokens
			u.Output += us.OutputTokens
			u.CacheRead += us.CacheReadTokens
			u.CacheWrite += us.CacheWriteTokens
			u.CostMicros += amt.CostMicros
			u.Unpriced += amt.Unpriced
			if u.Providers == nil {
				u.Providers = map[string]*Amount{}
			}
			if u.Providers[m.instance] == nil {
				u.Providers[m.instance] = &Amount{}
			}
			u.Providers[m.instance].add(amt)
		}
		u.Turns++
		if m.user != "" {
			if u.Users == nil {
				u.Users = map[string]*UserUse{}
			}
			uu := u.Users[m.user]
			if uu == nil {
				uu = &UserUse{}
				u.Users[m.user] = uu
			}
			if m.own {
				uu.Own.add(amt)
			} else {
				uu.add(amt)
			}
			out = append(out, m.alerts(&u.Notified, "user:"+m.user, m.userUsed(uu), m.userLimit,
				SpendAlert{Kind: "user", WorkspaceID: m.ws, UserID: m.user, Month: month})...)
		}
		out = append(out, m.alerts(&u.Notified, "workspace", u.Total(), m.wsLimit, SpendAlert{Kind: "workspace", WorkspaceID: m.ws, Month: month})...)
		data, _ := json.Marshal(u)
		if err := m.s.Store.PutRecord(ctx, &store.Record{Kind: RecordUsage, ID: m.ws + ":" + month, Scope: "workspace", ScopeID: m.ws, Data: data}); err != nil {
			m.s.Log.Warn("ai usage", "err", err)
		}
	}
	if !m.own && m.instance != "" {
		p := ProviderUsage{}
		if err := getJSON(ctx, m.s.Store, RecordProviderUsage, m.instance+":"+month, &p); err != nil {
			m.s.Log.Warn("ai usage", "err", err)
			return out
		}
		p.Instance, p.Month = m.instance, month
		p.Used.add(amt)
		out = append(out, m.alerts(&p.Notified, "provider", p.Used, m.budget.Limit, SpendAlert{Kind: "provider", Instance: m.instance, WorkspaceID: m.ws, Month: month})...)
		data, _ := json.Marshal(p)
		if err := m.s.Store.PutRecord(ctx, &store.Record{Kind: RecordProviderUsage, ID: m.instance + ":" + month, Scope: "month", ScopeID: month, Data: data}); err != nil {
			m.s.Log.Warn("ai usage", "err", err)
		}
	}
	return out
}
