package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/pelletier/go-toml/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/imports"
	"github.com/lu2000luk/kild/core/templates"
)

// Imports from Railway, Heroku and CapRover (core/imports). Preview converts
// and renders, changing nothing; stage puts the (possibly edited) template
// into the caller's draft, the same reviewable changeset a template makes.

var (
	setImportsRailwayURL = config.NewString("imports.api.railway_url", "https://backboard.railway.com/graphql/v2",
		config.Desc("Railway API address", "Railway's public GraphQL API, read when importing a Railway project."))
	setImportsTimeout = config.NewDuration("imports.api.timeout", time.Minute, config.UnitOf("ms"), config.Range(5_000, 600_000),
		config.Desc("Import timeout", "How long reading a project from another platform's API may take."))
)

// importConfigKeys are the service settings an import may set beyond Compose.
var importConfigKeys = map[string]bool{"healthcheckPath": true, "preDeployCommand": true, "cronSchedule": true}

// RailwayImportInput reads a project over Railway's API, or takes a railway.json.
type RailwayImportInput struct {
	Token       string `json:"token,omitempty" doc:"An account, workspace or project token (railway.com/account/tokens). Used for this request only, never stored." writeOnly:"true"`
	ProjectID   string `json:"projectId,omitempty" doc:"The project id (Project Settings › General, or the URL)."`
	Environment string `json:"environment,omitempty" doc:"Environment name or id; default production."`
	Config      string `json:"config,omitempty" maxLength:"262144" doc:"Without a token: railway.json or railway.toml (config as code) for one service."`
	Name        string `json:"name,omitempty" doc:"With config: the service's name."`
	Repository  string `json:"repository,omitempty" doc:"With config: the service's repository (https URL or owner/name)."`
}

// ImportInput is a project on another platform.
type ImportInput struct {
	From     string                 `json:"from" enum:"railway,heroku,caprover"`
	Railway  *RailwayImportInput    `json:"railway,omitempty"`
	Heroku   *imports.HerokuInput   `json:"heroku,omitempty"`
	CapRover *imports.CapRoverInput `json:"caprover,omitempty"`
}

// ImportPreview is the converted template, its report and what staging it would add.
type ImportPreview struct {
	Result *imports.Result `json:"result"`
	Plan   *templates.Plan `json:"plan"`
}

// ImportStageInput is a preview's result, possibly edited.
type ImportStageInput struct {
	Source   string                    `json:"source" maxLength:"1048576" doc:"The template from the preview (edit it if you like)."`
	EnvFiles map[string]string         `json:"envFiles,omitempty" maxProperties:"50"`
	Config   map[string]map[string]any `json:"config,omitempty" doc:"The preview's config: healthcheckPath, preDeployCommand and cronSchedule by service key."`
	Skip     []string                  `json:"skip,omitempty" doc:"Service keys to leave out."`
}

// ImportFailuresInput is the report of an import, as the previews give it.
type ImportFailuresInput struct {
	Report imports.ImportReport `json:"report" doc:"Of a Spin import: its report. Of the others: from, project and notes of the preview's result, and its unmapped as failed. Add what staging refused to failed, and what was skipped to leftOut."`
	Date   string               `json:"date,omitempty" format:"date" doc:"The day in the file and its name, like 2026-12-27; default today on the server."`
}

// ImportFailures is the report as a text file.
type ImportFailures struct {
	FileName string `json:"fileName"`
	Text     string `json:"text"`
}

func (s *Server) registerImports() {
	tags := []string{"Imports"}
	s.registerSpinImport(tags) // ops_imports_spin.go
	type failuresIn struct {
		Body ImportFailuresInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "import-failures-text", Method: http.MethodPost, Path: "/v1/imports/failures", Tags: tags, MaxBodyBytes: 8 << 20,
		Summary: "Write an import's failures as a text file",
		Description: "Turns the report of an import into a plain text to-do list: what was not carried over, by service, each with the reason and how to do it by hand, then what to check and what was left out. " +
			"Values written in line (KEY=value, logins in addresses) are blanked. Stores nothing."},
		func(ctx context.Context, in *failuresIn) (*struct{ Body ImportFailures }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			day := time.Now()
			if in.Body.Date != "" {
				var err error
				if day, err = time.Parse(time.DateOnly, in.Body.Date); err != nil {
					return nil, s.fail(problem(http.StatusUnprocessableEntity, "import_date", "That is not a date", "date is a day like 2026-12-27. Leave it out for today."))
				}
			}
			name, text := in.Body.Report.Text(day)
			return &struct{ Body ImportFailures }{ImportFailures{name, text}}, nil
		})
	type previewIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body ImportInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-import", Method: http.MethodPost, Path: "/v1/environments/{id}/imports/preview", Tags: tags,
		Summary: "Convert a Railway, Heroku or CapRover project",
		Description: "Returns the Kild template it becomes, what staging it would add, and a report of what could not be mapped and why. Changes nothing. " +
			"Stage it with POST /v1/environments/{id}/imports/stage."},
		func(ctx context.Context, in *previewIn) (*struct{ Body ImportPreview }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			res, err := s.convertImport(ctx, &in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := s.envChain(ctx, e)
			dti := &DeployTemplateInput{Source: res.Source, EnvFiles: res.EnvFiles, Format: "compose"}
			t, err := s.loadTemplate(dti, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.renderWith(ctx, t, dti, doc, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			mergeImportConfig(plan, res.Config)
			return &struct{ Body ImportPreview }{ImportPreview{Result: res, Plan: plan}}, nil
		})

	type stageIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body ImportStageInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "stage-import", Method: http.MethodPost, Path: "/v1/environments/{id}/imports/stage", Tags: tags,
		Summary:     "Stage an import in your draft",
		Description: "Stages every service, database, volume and variable of a preview's template in your draft changeset. Nothing deploys until the changeset is applied."},
		func(ctx context.Context, in *stageIn) (*struct{ Body StagedTemplate }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			for key, c := range in.Body.Config {
				for k := range c {
					if !importConfigKeys[k] {
						return nil, s.fail(problem(http.StatusUnprocessableEntity, "import_config", "That setting can't be imported",
							fmt.Sprintf("config.%s.%s: an import sets only healthcheckPath, preDeployCommand and cronSchedule. Set the others after staging.", key, k)))
					}
				}
			}
			chain := s.envChain(ctx, e)
			dti := &DeployTemplateInput{Source: in.Body.Source, EnvFiles: in.Body.EnvFiles, Skip: in.Body.Skip, Format: "compose"}
			t, err := s.loadTemplate(dti, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.renderWith(ctx, t, dti, doc, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			mergeImportConfig(plan, in.Body.Config)
			for _, r := range plan.Resources {
				if r.Kind == domain.KindDatabase {
					if err := s.dbQuotaFull(ctx, pr, "Importing the database "+r.Name); err != nil {
						return nil, s.fail(err)
					}
					break
				}
			}
			out, err := s.stagePlan(ctx, p, e, plan, dti)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body StagedTemplate }{*out}, nil
		})
}

func mergeImportConfig(plan *templates.Plan, cfg map[string]map[string]any) {
	for i := range plan.Resources {
		for k, v := range cfg[plan.Resources[i].Key] {
			if importConfigKeys[k] {
				if plan.Resources[i].Config == nil {
					plan.Resources[i].Config = map[string]any{}
				}
				plan.Resources[i].Config[k] = v
			}
		}
	}
}

func (s *Server) convertImport(ctx context.Context, in *ImportInput) (*imports.Result, error) {
	bad := func(err error) error {
		return problem(http.StatusUnprocessableEntity, "import_failed", "That project can't be imported", err.Error())
	}
	var res *imports.Result
	var err error
	switch in.From {
	case "railway":
		r := in.Railway
		if r == nil {
			return nil, bad(fmt.Errorf("give railway: {token, projectId} to read a project, or {config} with a railway.json"))
		}
		if r.Token != "" {
			if r.ProjectID == "" {
				return nil, bad(fmt.Errorf("give the Railway projectId (Project Settings › General) with the token"))
			}
			ctx, cancel := context.WithTimeout(ctx, setImportsTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			c := &imports.RailwayClient{URL: setImportsRailwayURL.Get(s.cfg, config.Instance), Token: r.Token, HC: &http.Client{}}
			proj, skipped, ferr := c.Fetch(ctx, r.ProjectID, r.Environment)
			if ferr != nil {
				if ctx.Err() != nil {
					return nil, bad(fmt.Errorf("no answer from Railway within imports.api.timeout (%s); retry, or raise it", setImportsTimeout.Get(s.cfg, config.Instance)))
				}
				return nil, bad(ferr)
			}
			if res, err = imports.FromRailway(proj); err == nil {
				res.Unmapped = append(skipped, res.Unmapped...)
			}
			break
		}
		var rc imports.RailwayConfig
		src := strings.TrimSpace(r.Config)
		switch {
		case src == "":
			return nil, bad(fmt.Errorf("give a Railway token and project id, or paste railway.json"))
		case strings.HasPrefix(src, "{"):
			err = json.Unmarshal([]byte(src), &rc)
		default:
			err = toml.Unmarshal([]byte(src), &rc)
		}
		if err != nil {
			return nil, bad(fmt.Errorf("reading the Railway config: %w", err))
		}
		svc := rc.Service(firstNonEmpty(r.Name, "app"), r.Repository)
		res, err = imports.FromRailway(&imports.RailwayProject{Services: []imports.RailwayService{svc}})
	case "heroku":
		if in.Heroku == nil {
			return nil, bad(fmt.Errorf("give heroku: {appJson, procfile, configVars}"))
		}
		res, err = imports.FromHeroku(*in.Heroku)
	case "caprover":
		if in.CapRover == nil {
			return nil, bad(fmt.Errorf("give caprover: {definition}"))
		}
		res, err = imports.FromCapRover(*in.CapRover)
	default:
		return nil, bad(fmt.Errorf("from must be railway, heroku or caprover"))
	}
	if err != nil {
		return nil, bad(err)
	}
	return res, nil
}
