package api

// The query writer (D166): the spark button beside a query bar asks the
// model once for a query, from a request in plain words and the query now in
// the bar. core/assistant/query.go runs the loop; this file binds its tools
// to the caller's project and documents the operation.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry/ql"
)

// queryReferencePage is the docs page sent along as the language reference.
const queryReferencePage = "reference/query-language.mdx"

var setQueryWriterSeries = config.NewInt("assistant.query.sample_series", 8,
	config.Desc("Query writer sample", "Series or rows of a test run the query writer's model is shown (the rest are counted)."), config.Range(1, 100), config.GroupOf("AI"), config.IsAdvanced())

// QueryWriteInput is one spark request.
type QueryWriteInput struct {
	Request     string `json:"request" minLength:"1" maxLength:"20000" doc:"What the query should show, or how to change the current one, in plain words: \"p95 latency by service\", \"make it a heatmap\", \"only 5xx\". Longest: assistant.query.max_request_length."`
	Query       string `json:"query,omitempty" maxLength:"100000" doc:"The query now in the bar, so a request can refer to it. Empty: write one from scratch."`
	Viz         string `json:"viz,omitempty" pattern:"^[a-z,]*$" maxLength:"1000" doc:"The view the current query is drawn in: line, bar, stacked, step, indexed, pie, table, number, heatmap, histogram or rows. For a query with several graphs one each, in their order: line,heatmap."`
	Environment string `json:"environment,omitempty" doc:"Only this environment (its settings apply). Default: every environment of the project."`
}

// diagText is a query's problems as the model reads them.
func diagText(ds []ql.Diagnostic) string {
	var sb strings.Builder
	for _, d := range ds {
		fmt.Fprintf(&sb, "%s at %d-%d: %s.", d.Code, d.Start, d.End, d.Message)
		for _, part := range []string{d.Why, d.Fix} {
			if part != "" {
				sb.WriteString(" " + part)
			}
		}
		for _, f := range d.Fixes {
			fmt.Fprintf(&sb, " %s: %s", f.Label, f.Query)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func labelsText(l map[string]string) string {
	if len(l) == 0 {
		return "all"
	}
	parts := make([]string, 0, len(l))
	for k, v := range l {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// resultSummary is a test run as the model reads it: the kind, how much came
// back, and the first few series or rows.
func resultSummary(r *ql.Result, sample int) string {
	var sb strings.Builder
	if len(r.Graphs) > 0 {
		fmt.Fprintf(&sb, "%d graphs, under each other on one time axis", len(r.Graphs))
		for i, g := range r.Graphs {
			fmt.Fprintf(&sb, "\n\ngraph %d %s: %s", i+1, g.Name, g.Query)
			if len(g.Errors) > 0 {
				sb.WriteString("\nerror " + strings.TrimSpace(diagText(g.Errors)))
			}
			if g.Result != nil {
				sb.WriteString("\n" + resultSummary(g.Result, sample))
			}
		}
		return sb.String()
	}
	fmt.Fprintf(&sb, "kind %s", r.Kind)
	if r.Unit != "" {
		sb.WriteString(", unit " + r.Unit)
	}
	switch {
	case r.Kind == ql.KindHistogram:
		fmt.Fprintf(&sb, ", %d histogram series, %d buckets", len(r.Heat), len(r.Buckets))
		if r.Stats != nil {
			fmt.Fprintf(&sb, ", %g events over the range", r.Stats.Count)
		}
		for i, h := range r.Heat {
			if i == sample {
				break
			}
			sb.WriteString("\n" + labelsText(h.Labels))
		}
	case len(r.Rows)+len(r.Traces)+len(r.Spans) > 0 || r.Kind == ql.KindRows || r.Kind == "traces" || r.Kind == "spans":
		fmt.Fprintf(&sb, ", %d rows", len(r.Rows)+len(r.Traces)+len(r.Spans))
		for i, row := range r.Rows {
			if i == sample {
				break
			}
			sb.WriteString("\n" + row.Message)
		}
	default:
		fmt.Fprintf(&sb, ", %d series", len(r.Series))
		for i, se := range r.Series {
			if i == sample {
				break
			}
			sb.WriteString("\n" + strings.TrimSpace(se.Name+" "+labelsText(se.Labels)))
			if se.CompareMs > 0 {
				fmt.Fprintf(&sb, " (%s earlier)", time.Duration(se.CompareMs)*time.Millisecond)
			}
			if n := len(se.Points); n > 0 {
				fmt.Fprintf(&sb, ": %d points, last %g", n, se.Points[n-1][1])
			} else {
				sb.WriteString(": no points")
			}
		}
	}
	if len(r.Series)+len(r.Heat)+len(r.Rows)+len(r.Traces)+len(r.Spans) == 0 {
		sb.WriteString("\nNothing came back for the last hour: the query is valid, there may just be no such data yet.")
	}
	for _, w := range r.Warnings {
		sb.WriteString("\nwarning " + w.Code + ": " + w.Message + ". " + w.Fix)
	}
	return sb.String()
}

func (s *Server) registerQueryWriter() {
	type writeIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body QueryWriteInput
	}
	type writeOut struct {
		Body *assistant.QueryAnswer
	}
	huma.Register(s.api, huma.Operation{OperationID: "write-telemetry-query", Method: http.MethodPost, Path: "/v1/projects/{id}/telemetry/query/write", Tags: []string{"Observability"},
		Summary: "Write a telemetry query from plain words",
		Description: "Asks the model once for a query in kQL, Kild's query language: what the query bar's spark button does. Send the request in plain words and the query now in the bar, so \"make it a heatmap\" or \"only 5xx\" changes that query. " +
			"The model gets the kQL reference (assistant.query.docs_bytes), the schema, and tools that test-run a query over the last hour of this project, and search the docs. " +
			"The answer is a query that passed the check, the view to draw it in when the request asked for one, and a one-line explanation; or no query and the reason, when the request cannot be one. " +
			"No conversation is stored. It needs the assistant (assistant.enabled) and a model provider (Settings → AI → Providers), counts toward the workspace's token limit, " +
			"and takes assistant.query.instance and assistant.query.model (empty: the assistant's), assistant.query.effort, assistant.query.fast (the provider's fast tier), assistant.query.timeout and assistant.query.max_turns."},
		func(ctx context.Context, in *writeIn) (*writeOut, error) {
			p, _, err := s.projectScope(ctx, authz.Read, in.ID, in.Body.Environment)
			if err != nil {
				return nil, s.fail(err)
			}
			chain, pr, _, err := s.aiScope(ctx, p, in.Body.Environment, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !assistant.Enabled(s.cfg, chain) {
				return nil, problem(http.StatusUnprocessableEntity, "assistant_off", "The assistant is off here",
					"Writing a query with AI is part of the assistant, which is turned off for this project. Turn on assistant.enabled in Settings → AI, or write the query yourself: Ctrl+Space lists what fits at the caret.")
			}
			o, err := s.qlOptions(ctx, in.ID, in.Body.Environment, nil)
			if err != nil {
				return nil, s.fail(err)
			}
			ask := assistant.QueryAsk{Chain: chain, UserID: p.User.ID, Request: in.Body.Request, Current: in.Body.Query, Viz: in.Body.Viz,
				Check: func(_ context.Context, q string) ([]string, string) {
					kinds, err := ql.Kinds(q, o)
					var qe *ql.Error
					switch {
					case errors.As(err, &qe):
						return nil, diagText(qe.Diags)
					case err != nil:
						return nil, err.Error()
					}
					return kinds, ""
				},
				Run: func(ctx context.Context, q string) (string, bool) {
					res, err := s.runQuery(ctx, in.ID, "", QueryInput{Query: q, Environment: in.Body.Environment})
					var pb *Problem
					switch {
					case errors.As(err, &pb) && len(pb.Diagnostics) > 0:
						return diagText(pb.Diagnostics), true
					case errors.As(err, &pb):
						return pb.Title + ": " + pb.Detail, true
					case err != nil:
						return err.Error(), true
					}
					return resultSummary(res, setQueryWriterSeries.Get(s.cfg, config.Instance)), false
				},
				SearchDocs: func(_ context.Context, q string) (string, bool) {
					if strings.TrimSpace(q) == "" {
						return "q is empty: pass the words to look for.", true
					}
					hits, err := docsIndex.Search(q, setDocsMaxResults.Get(s.cfg, config.Instance))
					if err != nil {
						return "The docs index could not be read: " + err.Error(), true
					}
					if len(hits) == 0 {
						return "No page matches. Try other words; the reference in your instructions covers kQL.", false
					}
					var sb strings.Builder
					for _, h := range hits {
						fmt.Fprintf(&sb, "%s · %s (%s)\n%s\n\n", h.Title, h.Section, h.Path, h.Snippet)
					}
					return sb.String(), false
				}}
			if pr != nil {
				ask.WorkspaceID = pr.WorkspaceID
			}
			if n := assistant.SetQueryDocs.Get(s.cfg, chain); n > 0 {
				if pg, err := docsIndex.Page(queryReferencePage, 0, 0, n); err == nil {
					ask.Reference = pg.Text
				} else {
					s.log.Warn("query writer: reference page", "page", queryReferencePage, "err", err)
				}
			}
			if b, err := json.Marshal(ql.Schema()); err == nil {
				ask.Schema = string(b)
			}
			ans, err := s.aiState().assistant.WriteQuery(ctx, ask)
			switch {
			case err == nil:
				return &writeOut{Body: ans}, nil
			case errors.Is(err, ai.ErrNoProvider):
				return nil, problem(http.StatusUnprocessableEntity, "no_provider", "No model provider", "Writing a query with AI needs a model, and "+ai.ErrNoProvider.Error()+".")
			case ctx.Err() != nil:
				return nil, s.fail(ctx.Err())
			}
			// What the limit, the provider or the loop said is the explanation the user needs.
			return nil, problem(http.StatusUnprocessableEntity, "query_not_written", "The model could not write the query", strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": "))
		})
}
