package assistant_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
)

// provider answers like Claude 5.x: an empty (omitted) thinking block before
// each reply, a tool call on the first turn. silent: it sends only signs of
// life (empty deltas) for that long before answering; hang: never answers.
type provider struct {
	aiv1connect.UnimplementedAIServiceHandler
	mu   sync.Mutex
	reqs [][]*aiv1.Message
	full []*aiv1.StreamRequest // whole requests, for the prompt caching layout (cache_test.go)
	// toolCall replaces the first turn's list-templates call (nil: that call)
	toolCall *aiv1.Block
	calls    []*aiv1.Block // instead: one per turn, until there is none left
	silent   time.Duration
	hang     bool
	say      string // said before hanging
	cut      bool   // the first turn ends at the length limit, inside its tool call
	locked   bool   // refuses every request that holds a PDF, as providers do with a password-protected one
}

func (p *provider) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamResponse]) error {
	p.mu.Lock()
	p.reqs = append(p.reqs, req.Msg.Messages)
	p.full = append(p.full, req.Msg)
	n, silent, hang, tc, say, cut, locked := len(p.reqs), p.silent, p.hang, p.toolCall, p.say, p.cut, p.locked
	if len(p.calls) > 0 {
		n, tc, p.calls = 1, p.calls[0], p.calls[1:]
	}
	p.mu.Unlock()
	for _, m := range req.Msg.Messages {
		for _, b := range m.Content {
			if locked && b.Type == aiv1.BlockType_BLOCK_TYPE_DOCUMENT && len(b.Data) > 0 {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("the PDF specified is password protected"))
			}
		}
	}
	if hang {
		if say != "" {
			if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: say}}}); err != nil {
				return err
			}
		}
		<-ctx.Done()
		return ctx.Err()
	}
	for end := time.Now().Add(silent); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{}}}); err != nil {
			return err
		}
	}
	msg := &aiv1.Message{Role: "assistant", Content: []*aiv1.Block{{Type: aiv1.BlockType_BLOCK_TYPE_OPAQUE, Provider: "test", Raw: []byte(`{"type":"thinking","thinking":"","signature":"s"}`)}}}
	stop := "end_turn"
	if n == 1 {
		if tc == nil {
			tc = &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: "toolu_1", Name: "list-templates", Input: []byte(`{"q":"mastodon"}`)}
		}
		msg.Content = append(msg.Content, tc)
		stop = "tool_use"
		if cut {
			stop = "max_tokens"
		}
	} else {
		msg.Content = append(msg.Content, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: "answer " + string(rune('0'+n))})
		if err := st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Text{Text: &aiv1.TextDelta{Text: "answer"}}}); err != nil {
			return err
		}
	}
	return st.Send(&aiv1.StreamResponse{Event: &aiv1.StreamResponse_Done{Done: &aiv1.Done{Message: msg, StopReason: stop, Model: "test-model", Usage: &aiv1.Usage{InputTokens: 1, OutputTokens: 1}}}})
}

func (p *provider) set(silent time.Duration, hang bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.silent, p.hang = silent, hang
}

type comps struct{ srv *httptest.Server }

func (c comps) Conn(string) (component.Conn, error) {
	return component.Conn{HTTPClient: c.srv.Client(), BaseURL: c.srv.URL}, nil
}

func (comps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: "ai/test", Kind: "ai", Component: "ai/test", Enabled: true}}, nil
}

type tools struct{}

func (tools) List(context.Context) []*aiv1.Tool {
	return []*aiv1.Tool{{Name: "list-templates", InputSchema: []byte(`{"type":"object"}`)}}
}
func (tools) Call(context.Context, string, *aiv1.Block) (string, bool) { return "[]", false }

func setup(t *testing.T) (*assistant.Service, *provider, *config.Resolver, context.Context) {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_test")
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &provider{}
	mux := http.NewServeMux()
	mux.Handle(aiv1connect.NewAIServiceHandler(p))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := config.NewResolver(st.ConfigStore(), nil)
	aiSvc := ai.New(&ai.Service{Config: cfg, Store: st, Components: comps{srv}})
	return assistant.New(&assistant.Service{AI: aiSvc, Store: st, Config: cfg}), p, cfg, ctx
}

func chat(text, conv string, events *[]ai.LoopEvent) assistant.Chat {
	return assistant.Chat{UserID: "usr_test", ConversationID: conv, Text: text, Chain: config.Instance, Tools: tools{},
		Emit: func(e ai.LoopEvent) { *events = append(*events, e) }}
}

// The owner's case: a finished answer (thinking + tool round trip + text),
// then a follow-up in the same conversation. The stored history must replay
// as valid Messages API input, and the follow-up must be answered.
func TestFollowUpAfterFinishedTurn(t *testing.T) {
	s, p, cfg, ctx := setup(t)
	var ev []ai.LoopEvent
	c, err := s.Send(ctx, chat("deploy a mastodon instance", "", &ev))
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if len(c.Messages) != 4 {
		t.Fatalf("first exchange: %d messages", len(c.Messages))
	}
	// Thinks silently for longer than the idle timeout, sending only signs of life, as Claude 5.x does by default.
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "ai.turn.idle_timeout", 1000, ""); err != nil {
		t.Fatal(err)
	}
	p.set(1500*time.Millisecond, false)
	ev = nil
	c, err = s.Send(ctx, chat("generate one domain and use no smtp", c.ID, &ev))
	if err != nil {
		t.Fatalf("follow-up: %v (events %+v)", err, ev)
	}
	msgs, err := assistant.Decode(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 6 || msgs[5].Role != "assistant" || ai.Text(msgs[5]) != "answer 3" {
		t.Fatalf("follow-up not answered: %d messages, last %v", len(msgs), msgs[len(msgs)-1])
	}
	// What the provider got for the follow-up: alternating roles, every tool_use answered, the thinking block replayed unchanged.
	p.mu.Lock()
	hist := p.reqs[2]
	p.mu.Unlock()
	results := map[string]bool{}
	for i, m := range hist {
		if want := []string{"user", "assistant"}[i%2]; m.Role != want {
			t.Fatalf("message %d: role %s, want %s", i, m.Role, want)
		}
		for _, b := range m.Content {
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TOOL_RESULT {
				results[b.ToolUseId] = true
			}
			if b.Type == aiv1.BlockType_BLOCK_TYPE_TEXT && b.Text == "" {
				t.Fatalf("message %d: empty text block", i)
			}
		}
	}
	if !results["toolu_1"] || string(hist[1].Content[0].Raw) != `{"type":"thinking","thinking":"","signature":"s"}` {
		t.Fatalf("history %v", hist)
	}
	for _, e := range ev {
		if e.Type == "text" && e.Text == "" {
			t.Fatal("a sign of life reached the client as an empty text event")
		}
	}
	if v := assistant.ViewOf(c); len(v.Items) != 4 || v.Items[3].Text != "answer 3" || v.Items[3].Model != "test-model" {
		t.Fatalf("view %+v", v.Items)
	}
}

// A provider that goes quiet is stopped after ai.turn.idle_timeout with an
// error that says what to do; the question is kept and the conversation is
// free for the next message.
func TestFollowUpStallFailsWithAnError(t *testing.T) {
	s, p, cfg, ctx := setup(t)
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "ai.turn.idle_timeout", 200, ""); err != nil {
		t.Fatal(err)
	}
	var ev []ai.LoopEvent
	c, err := s.Send(ctx, chat("deploy a mastodon instance", "", &ev))
	if err != nil {
		t.Fatal(err)
	}
	p.set(0, true)
	ev = nil
	began := time.Now()
	c, err = s.Send(ctx, chat("generate one domain", c.ID, &ev))
	if err == nil || !strings.Contains(err.Error(), "ai.turn.idle_timeout") {
		t.Fatalf("want the stall error, got %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
	if len(ev) == 0 || ev[len(ev)-1].Type != "error" || !strings.Contains(ev[len(ev)-1].Text, "Settings → AI") {
		t.Fatalf("events %+v", ev)
	}
	if c == nil || len(c.Messages) != 5 {
		t.Fatalf("the question should be stored: %+v", c)
	}
	p.set(0, false)
	if _, err := s.Send(ctx, chat("again", c.ID, &ev)); err != nil {
		t.Fatalf("the conversation should not stay busy: %v", err)
	}
}
