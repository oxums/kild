package ai_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/plugins/ai/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

type comps struct{ srv *httptest.Server }

func (c comps) Conn(string) (component.Conn, error) {
	return component.Conn{HTTPClient: c.srv.Client(), BaseURL: c.srv.URL}, nil
}

func (c comps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: "ai/fake", Kind: "ai", Component: "ai/fake", Enabled: true}}, nil
}

func newService(t *testing.T) (*ai.Service, *config.Resolver, context.Context) {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_test")
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pl, err := fake.New(&sdk.Env{InstanceID: "ai/fake", Logger: sdk.NewLogger(io.Discard, "error")})
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.Configure(ctx, []byte(`{"latencyMs":0}`)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	pl.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	return ai.New(&ai.Service{Config: cfg, Store: st, Components: comps{srv}}), cfg, ctx
}

var getTime = &aiv1.Tool{Name: "get_time", Description: "The time.", InputSchema: []byte(`{"type":"object","properties":{}}`)}

func TestLoopRunsToolsAndCountsSpend(t *testing.T) {
	s, cfg, ctx := newService(t)
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: "ws_1"}}
	var events []string
	l := &ai.Loop{Chain: chain, WorkspaceID: "ws_1", System: "test", Tools: []*aiv1.Tool{getTime},
		Messages: []*aiv1.Message{ai.UserText("What time is it? Call get_time.")},
		Exec: func(_ context.Context, call *aiv1.Block) (string, bool) {
			if call.Name != "get_time" {
				return "no such tool", true
			}
			return "12:00", false
		},
		Emit: func(e ai.LoopEvent) { events = append(events, e.Type) }}
	stop, err := s.Run(ctx, l)
	if err != nil || stop != "end_turn" {
		t.Fatalf("Run: %q %v (events %v)", stop, err, events)
	}
	if len(l.Messages) != 4 || l.Messages[2].Content[0].Type != aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT || l.Messages[2].Content[0].Text != "12:00" {
		t.Fatalf("conversation: %v", l.Messages)
	}
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "tool_call") || !strings.Contains(joined, "tool_result") || strings.Count(joined, "turn") != 2 {
		t.Fatalf("events %v", events)
	}
	u, err := s.Spend(ctx, "ws_1")
	if err != nil || u.Input == 0 || u.Output == 0 {
		t.Fatalf("spend %+v %v", u, err)
	}

	// Over the workspace's monthly limit, the next request is refused before the model is asked.
	if err := cfg.Set(config.Ref{Scope: config.ScopeWorkspace, ID: "ws_1"}, "ai.spend.monthly_tokens", 1, ""); err != nil {
		t.Fatal(err)
	}
	l.Messages = []*aiv1.Message{ai.UserText("hello")}
	if _, err := s.Run(ctx, l); !errors.Is(err, ai.ErrSpend) {
		t.Fatalf("over the limit: %v", err)
	}
}

func TestLoopStopsAtMaxTurns(t *testing.T) {
	s, _, ctx := newService(t)
	l := &ai.Loop{Chain: config.Instance, System: "test", Tools: []*aiv1.Tool{getTime}, MaxTurns: 1,
		Messages: []*aiv1.Message{ai.UserText("Call get_time please.")},
		Exec:     func(context.Context, *aiv1.Block) (string, bool) { return "12:00", false }}
	if _, err := s.Run(ctx, l); err == nil || !strings.Contains(err.Error(), "ai.loop.max_turns") {
		t.Fatalf("want the max turns error, got %v", err)
	}
}

func TestChoiceCodingOverrides(t *testing.T) {
	_, cfg, _ := newService(t)
	ws := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: "ws1"}}
	set := func(key string, v any) {
		t.Helper()
		if err := cfg.Set(config.Ref{Scope: config.ScopeWorkspace, ID: "ws1"}, key, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	set("ai.instance", "cmp_a")
	set("ai.model", "m-a")
	set("ai.effort", "high")
	if i, m, e := ai.Choice(cfg, ws, true); i != "cmp_a" || m != "m-a" || e != "high" {
		t.Fatalf("coding without overrides = %q %q %q, want the assistant's", i, m, e)
	}
	set("ai.coding.instance", "cmp_b")
	if i, m, e := ai.Choice(cfg, ws, true); i != "cmp_b" || m != "" || e != "" {
		t.Fatalf("coding on another provider = %q %q %q, want its defaults", i, m, e)
	}
	set("ai.coding.model", "m-b")
	if _, m, _ := ai.Choice(cfg, ws, true); m != "m-b" {
		t.Fatalf("coding model = %q, want m-b", m)
	}
	if i, m, _ := ai.Choice(cfg, ws, false); i != "cmp_a" || m != "m-a" {
		t.Fatalf("assistant = %q %q, want unchanged", i, m)
	}
}

func TestOwnKeysPerProvider(t *testing.T) {
	s, _, ctx := newService(t)
	if err := s.SetOwnKey(ctx, "usr_1", "cmp_a", "sk-test-a"); err != nil {
		t.Fatal(err)
	}
	if k, err := s.OwnKey(ctx, "usr_1", "cmp_a"); err != nil || k != "sk-test-a" {
		t.Fatalf("own key = %q, %v", k, err)
	}
	if k, _ := s.OwnKey(ctx, "usr_1", "cmp_b"); k != "" {
		t.Fatalf("key for another provider = %q, want none", k)
	}
	if k, _ := s.OwnKey(ctx, "usr_2", "cmp_a"); k != "" {
		t.Fatalf("another user's key leaked: %q", k)
	}
	own, err := s.OwnKeys(ctx, "usr_1")
	if err != nil || !own["cmp_a"] || len(own) != 1 {
		t.Fatalf("own keys = %v, %v", own, err)
	}
	if err := s.DeleteOwnKey(ctx, "usr_1", "cmp_a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOwnKey(ctx, "usr_1", "cmp_a"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if k, _ := s.OwnKey(ctx, "usr_1", "cmp_a"); k != "" {
		t.Fatalf("deleted key still used: %q", k)
	}
}
