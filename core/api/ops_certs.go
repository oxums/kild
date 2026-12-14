package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/store"
)

// Bring your own certificate (core/router/edge, D62). A project keeps
// uploaded certificates; a domain of the project's services covered by one is
// served with it instead of an automatic certificate, as on Fly.io (uploaded
// wins, ACME is the fallback once it is deleted or expired). Keys are sealed
// with the project's data key and never returned. Reading needs project Read;
// uploading, signing requests and deleting need Manage, are audited, and
// deleting needs confirm. Live updates: certificate.updated and
// certificate.deleted on project.<id>.
func (s *Server) registerCerts() {
	tags := []string{"Certificates"}
	project := func(ctx context.Context, act authz.Action, id string) (*domain.Project, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		return s.Authz.Project(ctx, p, act, id)
	}
	inUse := func(ctx context.Context, cs []edge.Certificate) {
		if tables, err := s.deploy.RouteTables(ctx); err == nil {
			edge.InUse(cs, tables)
		}
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-certificates", Method: http.MethodGet, Path: "/v1/projects/{id}/certificates", Tags: tags,
		Summary: "A project's uploaded certificates", Description: "Latest expiry first, with the hosts each one serves now (inUse). Keys are never returned."},
		func(ctx context.Context, in *idPath) (*struct{ Body []edge.Certificate }, error) {
			if _, err := project(ctx, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			cs, err := s.edge.Certificates(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			inUse(ctx, cs)
			return &struct{ Body []edge.Certificate }{cs}, nil
		})

	type uploadBody struct {
		Name        string `json:"name,omitempty" maxLength:"100" doc:"Default: the first host it covers."`
		Certificate string `json:"certificate" doc:"PEM: your certificate first, then the intermediates (full chain)."`
		PrivateKey  string `json:"privateKey,omitempty" doc:"PEM, unencrypted. Leave out when completing a signing request made in Kild, or when replacing a certificate whose key stays the same."`
	}
	record := func(ctx context.Context, tx store.Tx, pr *domain.Project, action string, c *edge.Certificate) error {
		if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: "certificate", TargetID: c.ID, TargetName: c.Name,
			ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID, Meta: map[string]any{"hosts": c.Hosts, "notAfter": c.NotAfter, "fingerprint": c.Fingerprint}}); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicProject(pr.ID), "certificate.updated", c.ID, c))
	}

	type uploadIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body uploadBody
	}
	huma.Register(s.api, huma.Operation{OperationID: "upload-certificate", Method: http.MethodPost, Path: "/v1/projects/{id}/certificates", Tags: tags,
		Summary: "Upload a certificate", DefaultStatus: http.StatusCreated,
		Description: "Checks the chain (leaf first, each signed by the next), that the key belongs to the leaf, that it has not expired and that it names " +
			"hosts in its SANs. Problems you can live with (not publicly trusted, e.g. a Cloudflare origin certificate) come back as warnings. Audited."},
		func(ctx context.Context, in *uploadIn) (*struct{ Body edge.Certificate }, error) {
			pr, err := project(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var c *edge.Certificate
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				if c, err = s.edge.Upload(ctx, tx, s.st.Sealer(), tx, in.ID, "", in.Body.Name, in.Body.Certificate, in.Body.PrivateKey); err != nil {
					return err
				}
				return record(ctx, tx, pr, "certificate.uploaded", c)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes()
			return &struct{ Body edge.Certificate }{*c}, nil
		})

	type replaceIn struct {
		ID   string `path:"id" doc:"Certificate id."`
		Body uploadBody
	}
	huma.Register(s.api, huma.Operation{OperationID: "replace-certificate", Method: http.MethodPut, Path: "/v1/certificates/{id}", Tags: tags,
		Summary: "Complete a signing request, or renew a certificate",
		Description: "Uploads the certificate for a signing request made in Kild (no key needed), or a renewed certificate in place of an old one (same id; " +
			"the key is kept unless you send one). Same checks as an upload. Audited."},
		func(ctx context.Context, in *replaceIn) (*struct{ Body edge.Certificate }, error) {
			cur, err := s.edge.Certificate(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := project(ctx, authz.Manage, cur.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			var c *edge.Certificate
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				if c, err = s.edge.Upload(ctx, tx, s.st.Sealer(), tx, pr.ID, in.ID, in.Body.Name, in.Body.Certificate, in.Body.PrivateKey); err != nil {
					return err
				}
				return record(ctx, tx, pr, "certificate.replaced", c)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes()
			return &struct{ Body edge.Certificate }{*c}, nil
		})

	type csrIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body struct {
			Name    string   `json:"name,omitempty" maxLength:"100"`
			Hosts   []string `json:"hosts" minItems:"1" maxItems:"100" doc:"The names to request, e.g. app.example.com or *.example.com."`
			KeyType string   `json:"keyType,omitempty" enum:"ecdsa,rsa" doc:"Default ecdsa (P-256)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-certificate-request", Method: http.MethodPost, Path: "/v1/projects/{id}/certificates/requests", Tags: tags,
		Summary: "Generate a signing request (CSR)", DefaultStatus: http.StatusCreated,
		Description: "Kild makes and keeps the key (sealed) and returns the CSR to give your certificate authority. Upload the certificate it issues with " +
			"replace-certificate on the returned id. Audited."},
		func(ctx context.Context, in *csrIn) (*struct{ Body edge.Certificate }, error) {
			pr, err := project(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var c *edge.Certificate
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				if c, err = s.edge.CreateCSR(ctx, tx, s.st.Sealer(), tx, in.ID, in.Body.Name, in.Body.Hosts, in.Body.KeyType); err != nil {
					return err
				}
				return record(ctx, tx, pr, "certificate.requested", c)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body edge.Certificate }{*c}, nil
		})

	type deleteIn struct {
		ID      string `path:"id" doc:"Certificate id."`
		Confirm bool   `query:"confirm" doc:"Required: its domains go back to automatic certificates (or none, where they cannot be issued)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-certificate", Method: http.MethodDelete, Path: "/v1/certificates/{id}", Tags: tags,
		Summary: "Delete a certificate", DefaultStatus: http.StatusNoContent,
		Description: "Its key is destroyed. Domains it served get automatic certificates again. Needs confirm=true. Audited."},
		func(ctx context.Context, in *deleteIn) (*struct{}, error) {
			cur, err := s.edge.Certificate(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := project(ctx, authz.Manage, cur.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Deleting certificate "+cur.Name+" (its key is destroyed)", "confirm=true"))
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.edge.Delete(ctx, tx, in.ID); err != nil {
					return err
				}
				if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "certificate.deleted", TargetKind: "certificate", TargetID: cur.ID, TargetName: cur.Name,
					ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID, Before: cur}); err != nil {
					return err
				}
				return tx.Emit(store.NewEvent(ctx, domain.TopicProject(pr.ID), "certificate.deleted", cur.ID, map[string]string{"id": cur.ID}))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes()
			return &struct{}{}, nil
		})
}
