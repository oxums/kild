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
	"time"

	"connectrpc.com/connect"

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

// What the user says while tools run is read with their results, and the turns are counted from there.
func TestLoopHearsTheUser(t *testing.T) {
	s, _, ctx := newService(t)
	asked := 0
	l := &ai.Loop{Chain: config.Instance, System: "test", Tools: []*aiv1.Tool{getTime}, MaxTurns: 1,
		Messages: []*aiv1.Message{ai.UserText("Call get_time please.")},
		Exec:     func(context.Context, *aiv1.Block) (string, bool) { return "12:00", false },
		Said:     func() []string { asked++; return []string{"and the date", "please"} }}
	if _, err := s.Run(ctx, l); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range l.Messages {
		got = append(got, m.Role+" "+ai.Text(m))
	}
	if want := "user Call get_time please., assistant Checking the time., user , user and the date, user please, assistant It is the time the tool said."; strings.Join(got, ", ") != want || asked != 1 {
		t.Errorf("asked %d times: %q", asked, got)
	}
}

// The provider's clock may be the first to say that the time is up. The caller's says so too then, and which limit it was.
func TestTimeIsUp(t *testing.T) {
	s, _, ctx := newService(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = connect.NewErrorWriter().Write(w, r, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded))
	}))
	t.Cleanup(srv.Close)
	s.Components = comps{srv}
	for left, over := range map[time.Duration]bool{300 * time.Millisecond: true, time.Minute: false} { // false: a limit of its own
		ctx, cancel := context.WithTimeout(ctx, left)
		defer cancel()
		if _, err := s.Run(ctx, &ai.Loop{Chain: config.Instance, Messages: []*aiv1.Message{ai.UserText("hello")}}); connect.CodeOf(err) != connect.CodeDeadlineExceeded || (ctx.Err() != nil) != over {
			t.Errorf("%s before the end: %v, and the caller's clock says %v", left, err, ctx.Err())
		}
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

// The provider's own web search: shown as tool_call and tool_result events
// with the documented JSON, never run by the loop; off, no search happens.
func TestLoopShowsWebSearchesWithoutRunningThem(t *testing.T) {
	s, cfg, ctx := newService(t)
	var events []ai.LoopEvent
	ran := 0
	l := &ai.Loop{Chain: config.Instance, System: "test", Tools: []*aiv1.Tool{getTime},
		Messages: []*aiv1.Message{ai.UserText("Search the web for kild.")},
		Exec:     func(context.Context, *aiv1.Block) (string, bool) { ran++; return "", false },
		Emit:     func(e ai.LoopEvent) { events = append(events, e) }}
	if stop, err := s.Run(ctx, l); err != nil || stop != "end_turn" {
		t.Fatalf("Run: %q %v", stop, err)
	}
	if ran != 0 {
		t.Errorf("the loop ran %d server tool calls", ran)
	}
	var call, result *ai.LoopEvent
	for i := range events {
		switch events[i].Type {
		case "tool_call":
			call = &events[i]
		case "tool_result":
			result = &events[i]
		}
	}
	if call == nil || call.Tool != "web_search" || call.ToolID == "" || string(call.Input) != `{"query":"kild self-hosted platform"}` {
		t.Fatalf("tool_call %+v (events %+v)", call, events)
	}
	want := `{"query":"kild self-hosted platform","sources":[{"title":"Kild on GitHub","url":"https://github.com/oxums/kild"}]}`
	if result == nil || result.Tool != "web_search" || result.ToolID != call.ToolID || result.Result != want || result.IsError {
		t.Fatalf("tool_result %+v", result)
	}
	if got := ai.Text(l.Messages[1]); !strings.Contains(got, "([Kild on GitHub](https://github.com/oxums/kild))") {
		t.Errorf("answer %q", got)
	}

	// Coding tasks and ai.web_search.enabled off: no search.
	for _, l2 := range []*ai.Loop{
		{Chain: config.Instance, Coding: true, Messages: []*aiv1.Message{ai.UserText("Search the web for kild.")}},
		{Chain: config.Instance, Messages: []*aiv1.Message{ai.UserText("Search the web for kild.")}},
	} {
		if !l2.Coding {
			if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "ai.web_search.enabled", false, ""); err != nil {
				t.Fatal(err)
			}
		}
		events = nil
		l2.Emit = func(e ai.LoopEvent) { events = append(events, e) }
		if _, err := s.Run(ctx, l2); err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Type == "tool_call" {
				t.Errorf("coding %v: searched anyway: %+v", l2.Coding, e)
			}
		}
	}
}

func TestWebSearchSettings(t *testing.T) {
	_, cfg, _ := newService(t)
	if ws := ai.WebSearch(cfg, config.Instance); !ws.GetEnabled() || ws.MaxUses != 0 || ws.AllowedDomains != nil || ws.BlockedDomains != nil {
		t.Fatalf("defaults %v", ws)
	}
	ref := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"ai.web_search.max_uses": 4, "ai.web_search.blocked_domains": " https://spam.example/ , ,ads.example"} {
		if err := cfg.Set(ref, k, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	ws := ai.WebSearch(cfg, config.Instance)
	if ws.MaxUses != 4 || strings.Join(ws.BlockedDomains, ",") != "spam.example,ads.example" {
		t.Errorf("blocked %v", ws)
	}
	if err := cfg.Set(ref, "ai.web_search.allowed_domains", "go.dev", ""); err != nil {
		t.Fatal(err)
	}
	if ws = ai.WebSearch(cfg, config.Instance); strings.Join(ws.AllowedDomains, ",") != "go.dev" || ws.BlockedDomains != nil {
		t.Errorf("allowed wins: %v", ws)
	}
}
