package api

// Known failures and their fixes (D146, core/fixes): the catalog, so the
// dashboard and apps can explain any message they show (live events carry raw
// text), and the explanation of one text. Problem documents carry the hint
// themselves (api.go newProblem).

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/fixes"
)

// FixCatalog is every known failure, in the order patterns are tried.
type FixCatalog struct {
	Patterns []fixes.Pattern `json:"patterns" doc:"Tried in order; the first whose match fits the raw error text wins. Replace {1}…{9} in a hint with the match's groups."`
}

func (s *Server) registerFixes() {
	huma.Register(s.api, huma.Operation{OperationID: "list-fixes", Method: http.MethodGet, Path: "/v1/fixes", Tags: []string{"Errors"},
		Summary: "Known failures and their fixes",
		Description: "The catalog Kild explains errors with: each pattern is a regular expression (in the syntax RE2 and JavaScript share, matched " +
			"case-insensitively) on a raw error text, and what it means, why it happens and the steps that fix it, with exact commands. " +
			"Match deployment, build, sandbox and component messages against it, or ask POST /v1/fixes/explain."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body FixCatalog }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body FixCatalog }{FixCatalog{Patterns: fixes.Catalog()}}, nil
		})

	type explainIn struct {
		Body struct {
			Text string `json:"text" maxLength:"65536" doc:"A raw error text, such as a deployment's message."`
		}
	}
	type explainOut struct {
		Body struct {
			Hint *fixes.Hint `json:"hint" doc:"The fix, or null when the text is not a known failure."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "explain-error", Method: http.MethodPost, Path: "/v1/fixes/explain", Tags: []string{"Errors"},
		Summary: "Explain an error", Description: "What a raw error text means and how to fix it, from the same catalog as GET /v1/fixes."},
		func(ctx context.Context, in *explainIn) (*explainOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := &explainOut{}
			out.Body.Hint = fixes.Explain(in.Body.Text)
			return out, nil
		})
}
