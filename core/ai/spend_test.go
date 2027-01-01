package ai_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/config"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

func TestPriceCostInMicroDollars(t *testing.T) {
	p := ai.Price{Input: 3_000_000, Output: 15_000_000, CacheWrite: 3_750_000, CacheRead: 300_000} // $3 / $15 / $3.75 / $0.30 per M
	u := &aiv1.Usage{InputTokens: 1_000_000, OutputTokens: 100_000, CacheReadTokens: 2_000_000, CacheWriteTokens: 400_000}
	// Anthropic: input excludes the cache. 3 + 1.5 + 1.5 + 0.6 = $6.60.
	if got := p.Cost(u, false); got != 6_600_000 {
		t.Fatalf("exclusive cost = %d µ$, want 6600000", got)
	}
	// OpenAI-style: input holds the cache tokens, so 0.6M fresh: 1.8 + 1.5 + 1.5 + 0.6 = $5.40.
	u2 := &aiv1.Usage{InputTokens: 3_000_000, OutputTokens: 100_000, CacheReadTokens: 2_000_000, CacheWriteTokens: 400_000}
	if got := p.Cost(u2, true); got != 5_400_000 {
		t.Fatalf("inclusive cost = %d", got)
	}
	// A single token still costs something: rounded up, never lost.
	if got := p.Cost(&aiv1.Usage{OutputTokens: 1}, false); got != 15 {
		t.Fatalf("one output token = %d µ$, want 15", got)
	}
	if got := (ai.Price{}).Cost(u, false); got != 0 {
		t.Fatalf("free model cost %d", got)
	}
	if ai.Money(6_600_000) != "$6.60" || ai.Money(3100) != "$0.0031" {
		t.Fatalf("money: %s %s", ai.Money(6_600_000), ai.Money(3100))
	}
}

// spendLoop runs one request on the fake provider asking model "fake-1".
func spendLoop(s *ai.Service, ctx context.Context, chain config.Chain, user string) error {
	l := &ai.Loop{Chain: chain, WorkspaceID: "ws_1", UserID: user, System: "test", Model: "fake-1",
		Messages: []*aiv1.Message{ai.UserText("hello")}, Exec: func(context.Context, *aiv1.Block) (string, bool) { return "", false }}
	_, err := s.Run(ctx, l)
	return err
}

func TestSpendLimitsRefuseAndName(t *testing.T) {
	ws := config.Ref{Scope: config.ScopeWorkspace, ID: "ws_1"}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: "ws_1"}}
	price := map[string]ai.Price{"fake-1": {Input: 1_000_000_000, Output: 1_000_000_000}} // $1000/M: every request costs cents
	cases := []struct {
		name  string
		setup func(t *testing.T, s *ai.Service, cfg *config.Resolver, ctx context.Context)
		want  string
	}{
		{"workspace dollars", func(t *testing.T, s *ai.Service, cfg *config.Resolver, ctx context.Context) {
			must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Prices: price}))
			must(t, cfg.Set(ws, "ai.spend.monthly_usd", 0.000001, ""))
		}, "this workspace used $"},
		{"per-user default tokens", func(t *testing.T, _ *ai.Service, cfg *config.Resolver, _ context.Context) {
			must(t, cfg.Set(ws, "ai.spend.user_monthly_tokens", 1, ""))
		}, "ai.spend.user_monthly_tokens"},
		{"per-user override", func(t *testing.T, s *ai.Service, _ *config.Resolver, ctx context.Context) {
			must(t, s.SetUserLimit(ctx, "ws_1", "usr_a", &ai.Limit{Tokens: 1}))
		}, "your personal limit"},
		{"provider", func(t *testing.T, s *ai.Service, _ *config.Resolver, ctx context.Context) {
			must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Limit: ai.Limit{Tokens: 1}}))
		}, "model provider ai/fake used"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, cfg, ctx := newService(t)
			c.setup(t, s, cfg, ctx)
			if err := spendLoop(s, ctx, chain, "usr_a"); err != nil { // under the limit: answered
				t.Fatalf("first request: %v", err)
			}
			err := spendLoop(s, ctx, chain, "usr_a")
			if !errors.Is(err, ai.ErrSpend) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "resets") {
				t.Fatalf("second request: %v, want ErrSpend naming %q and the reset", err, c.want)
			}
			if strings.Contains(c.name, "user") { // another person still has room
				if err := spendLoop(s, ctx, chain, "usr_b"); err != nil {
					t.Fatalf("another person: %v", err)
				}
			}
		})
	}
}

func TestSpendCombinedOwnKeysAndAlertsOnce(t *testing.T) {
	s, cfg, ctx := newService(t)
	ws := config.Ref{Scope: config.ScopeWorkspace, ID: "ws_1"}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: "ws_1"}}
	var alerts []ai.SpendAlert
	s.OnAlert = func(_ context.Context, a ai.SpendAlert) { alerts = append(alerts, a) }
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Prices: map[string]ai.Price{"fake-1": {Input: 1_000_000, Output: 1_000_000}}}))

	// Own key: recorded for the person, never against the workspace or the provider.
	must(t, s.SetOwnKey(ctx, "usr_own", "ai/fake", "sk-test"))
	must(t, spendLoop(s, ctx, chain, "usr_own"))
	u, err := s.Spend(ctx, "ws_1")
	if err != nil || u.Input != 0 || u.Users["usr_own"] == nil || u.Users["usr_own"].Own.Tokens == 0 || u.Users["usr_own"].Own.CostMicros == 0 {
		t.Fatalf("own-key use: %+v %v", u, err)
	}
	// A personal limit ignores own keys until ai.spend.own_key_counts is on.
	must(t, cfg.Set(ws, "ai.spend.user_monthly_tokens", 1, ""))
	must(t, spendLoop(s, ctx, chain, "usr_own"))
	must(t, cfg.Set(ws, "ai.spend.own_key_counts", true, ""))
	if err := spendLoop(s, ctx, chain, "usr_own"); !errors.Is(err, ai.ErrSpend) {
		t.Fatalf("own key counting: %v", err)
	}
	must(t, cfg.Set(ws, "ai.spend.user_monthly_tokens", 0, ""))

	// All limits together: a generous workspace limit, a tight provider one; the provider's refuses.
	alerts = nil
	must(t, cfg.Set(ws, "ai.spend.monthly_tokens", 1_000_000, ""))
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Limit: ai.Limit{Tokens: 1}, Prices: map[string]ai.Price{"fake-1": {Input: 1_000_000, Output: 1_000_000}}}))
	must(t, spendLoop(s, ctx, chain, "usr_a"))
	err = spendLoop(s, ctx, chain, "usr_a")
	if !errors.Is(err, ai.ErrSpend) || !strings.Contains(err.Error(), "provider") {
		t.Fatalf("combined: %v", err)
	}
	// Reached once: one alert for the provider, and not again on later turns.
	n := 0
	for _, a := range alerts {
		if a.Kind == "provider" && a.Reached {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("provider reached alerts = %d, want 1 (%+v)", n, alerts)
	}
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Limit: ai.Limit{Tokens: 2}}))
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{}))
	before := len(alerts)
	must(t, spendLoop(s, ctx, chain, "usr_a"))
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Limit: ai.Limit{Tokens: 1}}))
	_ = spendLoop(s, ctx, chain, "usr_a")
	for _, a := range alerts[before:] {
		if a.Kind == "provider" {
			t.Fatalf("provider alert repeated in the same month: %+v", a)
		}
	}

	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{}))

	// The warning share (80%): one request takes the workspace from under it
	// to 85% of its tokens; told once, not again on the next request.
	before0, _ := s.Spend(ctx, "ws_1")
	must(t, spendLoop(s, ctx, chain, "usr_c"))
	after0, _ := s.Spend(ctx, "ws_1")
	d := after0.Total().Tokens - before0.Total().Tokens
	must(t, cfg.Set(ws, "ai.spend.monthly_tokens", int((after0.Total().Tokens+d)*100/85), ""))
	alerts = nil
	must(t, spendLoop(s, ctx, chain, "usr_c"))
	must(t, spendLoop(s, ctx, chain, "usr_c"))
	warn := 0
	for _, a := range alerts {
		if a.Kind == "workspace" && !a.Reached {
			warn++
		}
	}
	if warn != 1 {
		t.Fatalf("workspace warnings = %d, want 1 (%+v)", warn, alerts)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A caller's own limit (automations): asked before every turn, told what each cost.
// A turn the fast tier answered costs ai.spend.fast_factor times as much, for
// the caller's budget and in the month's spend.
func TestFastTierCostsMore(t *testing.T) {
	s, cfg, ctx := newService(t)
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Prices: map[string]ai.Price{"fake-1": {Input: 1_000_000, Output: 1_000_000}}}))
	cost := func(fast bool) (n uint64) {
		l := &ai.Loop{Chain: config.Instance, WorkspaceID: "ws_1", System: "test", Fast: fast, Messages: []*aiv1.Message{ai.UserText("hello")},
			Spent: func(_ context.Context, a ai.Amount) { n += a.CostMicros }}
		if _, err := s.Run(ctx, l); err != nil {
			t.Fatal(err)
		}
		return n
	}
	usual := cost(false)
	if fast := cost(true); usual == 0 || fast != 2*usual {
		t.Fatalf("fast costs %d µ$ and usual %d, want twice as much", fast, usual)
	}
	must(t, cfg.Set(config.Ref{Scope: config.ScopeInstance}, "ai.spend.fast_factor", 3.0, ""))
	if fast := cost(true); fast != 3*usual {
		t.Fatalf("with a factor of 3 fast costs %d µ$, usual %d", fast, usual)
	}
	if u, err := s.Spend(ctx, "ws_1"); err != nil || u.CostMicros != 6*usual {
		t.Fatalf("the month's spend is %+v (%v), want 6 times %d", u, err, usual)
	}
}

func TestLoopCheckAndSpent(t *testing.T) {
	s, _, ctx := newService(t)
	if _, model, priced, err := s.Priced(ctx, &ai.Loop{Chain: config.Instance, Coding: true}); err != nil || priced || model != "fake-1" {
		t.Fatalf("a model without a price: %q %v %v", model, priced, err)
	}
	must(t, s.SetBudget(ctx, "ai/fake", ai.ProviderBudget{Prices: map[string]ai.Price{"fake-1": {Input: 1_000_000, Output: 1_000_000}}}))
	if _, _, priced, err := s.Priced(ctx, &ai.Loop{Chain: config.Instance, Coding: true}); err != nil || !priced {
		t.Fatalf("with a price: %v %v", priced, err)
	}
	stop := errors.New("enough")
	var checks int
	var cost, unpriced uint64
	l := &ai.Loop{Chain: config.Instance, System: "test", Tools: []*aiv1.Tool{getTime}, Messages: []*aiv1.Message{ai.UserText("Call get_time.")},
		Exec: func(context.Context, *aiv1.Block) (string, bool) { return "12:00", false },
		Check: func(context.Context) error {
			if checks++; checks > 1 {
				return stop
			}
			return nil
		},
		Spent: func(_ context.Context, a ai.Amount) { cost += a.CostMicros; unpriced += a.Unpriced }}
	if _, err := s.Run(ctx, l); !errors.Is(err, stop) || checks != 2 || cost == 0 || unpriced != 0 {
		t.Fatalf("%v: %d checks, cost %d, unpriced %d", err, checks, cost, unpriced)
	}
	if len(l.Messages) != 3 { // the first turn and its result are kept
		t.Fatalf("%d messages", len(l.Messages))
	}
}
