package assistant_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/config"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

func ask(check func(q string) ([]string, string)) assistant.QueryAsk {
	return assistant.QueryAsk{Chain: config.Instance, UserID: "usr_test", Request: "draw the spread of latency", Current: "http rollup histogram(total_duration) | p95", Viz: "line",
		Reference: "REFERENCE-PAGE", Schema: `{"sources":[]}`,
		Check:      func(_ context.Context, q string) ([]string, string) { return check(q) },
		Run:        func(context.Context, string) (string, bool) { return "histogram, 1 series", false },
		SearchDocs: func(context.Context, string) (string, bool) { return "no hits", false }}
}

func setQuery(input string) *aiv1.Block {
	return &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TOOL_USE, Id: "toolu_1", Name: "set_query", Input: []byte(input)}
}

// The spark button's happy path: one model turn, the checked query comes
// back with its view, and the model saw the bar's query, the view, the
// reference and the schema.
func TestWriteQueryAccepts(t *testing.T) {
	s, p, _, ctx := setup(t)
	p.toolCall = setQuery(`{"query":" http rollup histogram(total_duration) ","viz":"heatmap","explanation":"Dropped p95 so the histogram draws as a heatmap."}`)
	a, err := s.WriteQuery(ctx, ask(func(string) ([]string, string) { return []string{"histogram"}, "" }))
	if err != nil {
		t.Fatal(err)
	}
	if a.Query != "http rollup histogram(total_duration)" || a.Viz != "heatmap" || a.Kind != "histogram" || !strings.HasPrefix(a.Explanation, "Dropped p95") {
		t.Fatalf("answer: %+v", a)
	}
	if len(p.full) != 1 {
		t.Fatalf("an accepted query ends the loop without another model turn: %d turns", len(p.full))
	}
	r := p.full[0]
	if !strings.Contains(r.System, "REFERENCE-PAGE") || !strings.Contains(r.System, `{"sources":[]}`) {
		t.Fatal("the reference and the schema belong in the system prompt")
	}
	user := r.Messages[0].Content[0].Text
	for _, want := range []string{"| p95", "<current_view>line</current_view>", "draw the spread of latency"} {
		if !strings.Contains(user, want) {
			t.Fatalf("the user message lacks %q: %s", want, user)
		}
	}
	if strings.Contains(r.System, "draw the spread of latency") {
		t.Fatal("the request is in the system prompt: it would break the cache on every ask")
	}
}
