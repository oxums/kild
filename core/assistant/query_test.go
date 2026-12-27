package assistant_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry/ql"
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

// A query with problems, or a view the result cannot take, goes back to the
// model as an error; a model that then answers in words gives no query.
func TestWriteQueryRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		input, kind, problems, want string
	}{
		"problems":              {`{"query":"htp rollup count","explanation":"x"}`, "", "E_UNKNOWN_SOURCE: there is no source htp. Use http.", "E_UNKNOWN_SOURCE"},
		"wrong view":            {`{"query":"http rollup count","viz":"heatmap","explanation":"x"}`, "counter", "", "not as heatmap"},
		"wrong view of a graph": {`{"query":"metric cpu ; http","viz":"line,bar","explanation":"x"}`, "updown,rows", "", "Graph 2 returns rows"},
		"too many views":        {`{"query":"metric cpu","viz":"line,bar","explanation":"x"}`, "updown", "", "one view for each graph"},
		"empty":                 {`{"query":"  ","explanation":"x"}`, "counter", "", "query is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			s, p, _, ctx := setup(t)
			p.toolCall = setQuery(tc.input)
			a, err := s.WriteQuery(ctx, ask(func(string) ([]string, string) { return strings.Split(tc.kind, ","), tc.problems }))
			if err != nil {
				t.Fatal(err)
			}
			if a.Query != "" || a.Explanation != "answer" {
				t.Fatalf("no query, the model's words as the explanation: %+v", a)
			}
			res := p.reqs[1][len(p.reqs[1])-1].Content[0]
			if !res.IsError || !strings.Contains(res.Text, tc.want) {
				t.Fatalf("the model was told what is wrong: %+v", res)
			}
		})
	}
}

// The owner's case: "cpu and ram in one graph" is one query with two graphs,
// and the prompt says so, never that it cannot be done.
func TestWriteQueryCPUAndRAM(t *testing.T) {
	s, p, _, ctx := setup(t)
	q := `metric cpu | sum as "CPU" ; metric memory | sum as "Memory"`
	p.toolCall = setQuery(`{"query":"metric cpu | sum as \"CPU\" ; metric memory | sum as \"Memory\"","viz":"line, line","explanation":"CPU and memory on one time axis."}`)
	in := ask(func(q string) ([]string, string) { // the real checker, as the API binds it
		ks, err := ql.Kinds(q, ql.Options{})
		if err != nil {
			return nil, err.Error()
		}
		return ks, ""
	})
	in.Request = "i want a graph with both ram and cpu"
	a, err := s.WriteQuery(ctx, in)
	if err != nil || a.Query != q || a.Viz != "line,line" || a.Kind != "updown,updown" {
		t.Fatalf("%v %+v", err, a)
	}
	sys := p.full[0].System
	for _, want := range []string{"kQL", "never refuse it", q, "Never use & for different units", "| compare 1d"} {
		if !strings.Contains(sys, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
}

// The query writer asks quickly by default: fast tier, little thinking, no web
// search. Its model and provider are the assistant's until it has its own.
func TestWriteQueryChoice(t *testing.T) {
	s, p, cfg, ctx := setup(t)
	turn := func(set ...string) *aiv1.StreamRequest {
		t.Helper()
		for i := 0; i < len(set); i += 2 {
			var v any = set[i+1]
			if v == "false" {
				v = false
			}
			if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, set[i], v, ""); err != nil {
				t.Fatal(err)
			}
		}
		p.full, p.toolCall = nil, setQuery(`{"query":"http","explanation":"x"}`)
		if _, err := s.WriteQuery(ctx, ask(func(string) ([]string, string) { return []string{"rows"}, "" })); err != nil {
			t.Fatal(err)
		}
		return p.full[0]
	}
	if r := turn("ai.model", "big", "ai.effort", "high"); r.Model != "big" || r.Effort != "low" || !r.Fast || r.WebSearch != nil {
		t.Fatalf("by default: model %q, effort %q, fast %v, web search %v", r.Model, r.Effort, r.Fast, r.WebSearch)
	}
	if r := turn("assistant.query.model", "small", "assistant.query.effort", "", "assistant.query.fast", "false"); r.Model != "small" || r.Effort != "high" || r.Fast {
		t.Fatalf("its own model, the assistant's effort, not fast: %q %q %v", r.Model, r.Effort, r.Fast)
	}
	if r := turn("assistant.query.model", "", "assistant.query.instance", "cmp_other"); r.Model != "" || r.Effort != "" {
		t.Fatalf("another provider has its own default model and effort: %q %q", r.Model, r.Effort)
	}
}

func TestWriteQueryLimits(t *testing.T) {
	s, _, _, ctx := setup(t)
	in := ask(nil)
	in.Request = "  "
	if _, err := s.WriteQuery(ctx, in); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("an empty request: %v", err)
	}
	in.Request = strings.Repeat("x", 2001)
	if _, err := s.WriteQuery(ctx, in); err == nil || !strings.Contains(err.Error(), "assistant.query.max_request_length") {
		t.Fatalf("a long request names the setting: %v", err)
	}
}

func TestVizFor(t *testing.T) {
	for kind, first := range map[string]string{"histogram": "heatmap", "rows": "rows", "spans": "rows", "counter": "line", "gauge": "line"} {
		if got := assistant.VizFor(kind)[0]; got != first {
			t.Fatalf("%s draws as %s first, got %s", kind, first, got)
		}
	}
}
