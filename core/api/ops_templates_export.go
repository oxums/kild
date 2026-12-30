package api

// Save as template (D215, D289): an environment's head revision as a
// template file, previewed with its warnings, what was left out and every
// secret it found. Nothing is saved here: the caller copies, downloads or
// saves the file to the workspace (ops_templates_hub.go).

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/templates"
)

var setExportPin = config.NewEnum("templates.export.pin", "tag", []string{"tag", "digest"},
	config.Desc("Pin exported images", "How Save as template writes images: tag keeps them as written (postgres:17), digest pins the deployed image (postgres:17@sha256:…) so the template always gets the same bytes."),
	config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.IsAdvanced())

type tplExportIn struct {
	ID   string `path:"id" doc:"Environment id: its head revision is exported."`
	Body struct {
		Services    []string          `json:"services" doc:"Resource ids to put in the template; volumes attached to them come along without data. At least one."`
		Secrets     map[string]string `json:"secrets,omitempty" doc:"Per secret (its key from a first export): generate, input or keep. keep writes a plain value into the file; sealed values are never written."`
		Pin         string            `json:"pin,omitempty" enum:"tag,digest," doc:"Images by tag or by the deployed digest; default templates.export.pin."`
		Slug        string            `json:"id,omitempty" maxLength:"63" doc:"x-kild.id; default a slug of the title."`
		Title       string            `json:"title,omitempty" maxLength:"100" doc:"Default: the first service's name."`
		Description string            `json:"description,omitempty" maxLength:"500"`
		Category    string            `json:"category,omitempty" maxLength:"40" doc:"Default starter."`
	}
}

func (s *Server) registerTemplateExport() {
	huma.Register(s.api, huma.Operation{OperationID: "export-template", Method: http.MethodPost, Path: "/v1/environments/{id}/template/export", Tags: []string{"Templates"},
		Summary: "Export an environment as a template",
		Description: "The selected services and databases of the head revision as a template file (Compose with x-kild): their volumes and buckets without data, references between them kept, " +
			"custom domains and environment ids left out. Sealed values become inputs (or are generated), generated passwords are generated again, secret-looking plain values become inputs unless kept. " +
			"Changes nothing; the answer lists warnings, what was left out and why, and every secret with its choice."},
		func(ctx context.Context, in *tplExportIn) (*struct{ Body *templates.Exported }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := s.envChain(ctx, e)
			if err := s.templatesOff(chain); err != nil {
				return nil, err
			}
			rev, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			o := templates.ExportOptions{ID: b.Slug, Title: b.Title, Description: b.Description, Category: b.Category, Services: b.Services, Secrets: b.Secrets,
				Pin: firstNonEmpty(b.Pin, setExportPin.Get(s.cfg, chain)), Defaults: defaultConfig}
			for _, w := range strings.Split(config.UITemplatesSecretNames.Get(s.cfg, chain), ",") {
				if w = strings.TrimSpace(w); w != "" {
					o.SecretWords = append(o.SecretWords, w)
				}
			}
			if c, err := bundledCatalog(); err == nil {
				o.Catalog = c
			}
			if o.Pin == "digest" {
				latest, err := s.st.LatestDeployments(ctx, e.ID) // one query for every resource
				if err != nil {
					return nil, s.fail(err)
				}
				o.Digests = map[string]string{}
				for id, d := range latest {
					if d != nil && d.ImageDigest != "" {
						o.Digests[id] = d.ImageDigest
					}
				}
			}
			doc := rev.Document
			if doc == nil {
				doc = domain.NewDocument()
			}
			out, err := templates.Export(doc, o)
			switch {
			case errors.Is(err, templates.ErrEmptySelection):
				return nil, problem(http.StatusUnprocessableEntity, "empty_selection", "Nothing selected", "A template needs at least one service or database. Pick them in the first step (or pass their ids in services).")
			case err != nil:
				return nil, problem(http.StatusUnprocessableEntity, "export_failed", "The environment can't be exported", err.Error())
			}
			kept := []string{}
			for _, f := range out.Secrets {
				if f.Choice == templates.ChoiceKeep {
					kept = append(kept, f.Key)
				}
			}
			if len(kept) > 0 { // a plain secret left the server in a file: who and which
				s.auditQuiet(ctx, audit.Entry{Action: "template.exported", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID,
					Meta: map[string]any{"services": len(b.Services), "keptSecrets": kept}})
			}
			return &struct{ Body *templates.Exported }{out}, nil
		})
}
