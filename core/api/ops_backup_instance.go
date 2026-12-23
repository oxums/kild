package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/dr"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// Instance export and the system database info (docs/08-data-and-storage.md,
// "Backups" › "The Kild instance"; the format is in core/dr/README.md).

// exportAdmin returns the caller if they are an instance owner or admin and exports are available.
func (s *Server) exportAdmin(ctx context.Context, act authz.Action) (*auth.Principal, error) {
	p, err := s.instanceAdmin(ctx, act)
	if err != nil {
		return nil, err
	}
	if s.iex == nil {
		return nil, problem(http.StatusServiceUnavailable, "unavailable", "Instance exports are not available",
			"This server runs without a master keyring or on a store that cannot be exported.")
	}
	return p, nil
}

// drProblem turns a dr.Error into a problem document.
func (s *Server) drProblem(err error) error {
	var e *dr.Error
	if !errors.As(err, &e) {
		return s.fail(err)
	}
	status := http.StatusConflict
	switch e.Code {
	case "volumes_unavailable", "no_master_key":
		status = http.StatusUnprocessableEntity
	case "file_missing":
		status = http.StatusGone
	}
	detail := e.Why
	if e.Fix != "" {
		detail += " " + e.Fix
	}
	return problem(status, e.Code, e.What, detail)
}

func (s *Server) initInstanceExports() {
	st, ok := s.st.(*sqlite.Store)
	if !ok || s.keys == nil {
		return
	}
	s.iex = dr.NewService(dr.ServiceOptions{Store: st, Config: s.cfg, Keys: s.keys, DataDir: s.dataDir, Version: s.version, Logger: s.log})
}

func (s *Server) registerInstanceExports() {
	s.initInstanceExports()
	tags := []string{"Backups"}
	type viewOut struct{ Body *dr.ExportView }
	type createIn struct {
		Body dr.CreateExport
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-instance-export", Method: http.MethodPost, Path: "/v1/instance/exports", Tags: tags,
		Summary: "Export the instance (admin)", DefaultStatus: http.StatusAccepted,
		Description: "Queues an encrypted export of the whole instance: the system database (secrets stay encrypted), instance.yaml (secret settings left out " +
			"unless includeConfigSecrets) and the router's certificates. It is encrypted for the master key, whose recovery key restores it on a fresh host with " +
			"`kild import`. Progress arrives as instance_export.* events on the instance topic. Kept in backup.instance.dir, newest backup.instance.keep."},
		func(ctx context.Context, in *createIn) (*viewOut, error) {
			p, err := s.exportAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.iex.Create(ctx, p.User.ID, "manual", in.Body)
			if err != nil {
				return nil, s.drProblem(err)
			}
			return &viewOut{v}, nil
		})

	type listOut struct {
		Body struct {
			Items []*dr.ExportView `json:"items" doc:"Newest first."`
			Next  string           `json:"next,omitempty"`
			Dir   string           `json:"dir" doc:"Where the files are kept (backup.instance.dir)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-instance-exports", Method: http.MethodGet, Path: "/v1/instance/exports", Tags: tags,
		Summary: "List instance exports (admin)"},
		func(ctx context.Context, in *PageQuery) (*listOut, error) {
			if _, err := s.exportAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			items, next, err := s.iex.List(ctx, store.Page{After: in.After, Limit: store.Limit(s.cfg, in.page())})
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items, out.Body.Next, out.Body.Dir = items, next, s.iex.Dir()
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-instance-export", Method: http.MethodGet, Path: "/v1/instance/exports/{id}", Tags: tags,
		Summary: "One instance export (admin)"},
		func(ctx context.Context, in *idPath) (*viewOut, error) {
			if _, err := s.exportAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.iex.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &viewOut{v}, nil
		})

	type deleteIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Must be true: the file is deleted."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-instance-export", Method: http.MethodDelete, Path: "/v1/instance/exports/{id}", Tags: tags,
		Summary: "Delete an instance export (admin)", DefaultStatus: http.StatusNoContent, Description: "Deletes the file and its record. Needs confirm=true."},
		func(ctx context.Context, in *deleteIn) (*empty, error) {
			if _, err := s.exportAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Deleting an instance export", "?confirm=true")
			}
			if err := s.iex.Delete(ctx, in.ID); err != nil {
				return nil, s.drProblem(err)
			}
			return nil, nil
		})

	s.mux.HandleFunc("GET /v1/instance/exports/{id}/download", s.downloadInstanceExport)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "download-instance-export", Method: http.MethodGet, Path: "/v1/instance/exports/{id}/download", Tags: tags,
		Summary: "Download an instance export (admin)",
		Description: "Streams the .kildx file (application/octet-stream). Supports Range requests, so an interrupted download resumes. " +
			"X-Kild-Sha256 carries the file's SHA-256. Each download is recorded in the audit log.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"200": {Description: "The export file"}, "206": {Description: "Part of it (Range)"},
			"403": {Description: "Not an instance admin"}, "404": {Description: "No such export"}, "409": {Description: "Not finished"}, "410": {Description: "File deleted"}}})

	type storeOut struct{ Body dr.StoreInfo }
	huma.Register(s.api, huma.Operation{OperationID: "get-instance-store", Method: http.MethodGet, Path: "/v1/instance/store", Tags: tags,
		Summary: "The system database (admin)", Description: "Engine, server version, schema version and size of Kild's own database."},
		func(ctx context.Context, _ *empty) (*storeOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			st, ok := s.st.(*sqlite.Store)
			if !ok {
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "Not available", "This store does not report its details.")
			}
			info, err := dr.Info(ctx, st, s.dataDir)
			if err != nil {
				return nil, s.fail(err)
			}
			return &storeOut{info}, nil
		})
}

func (s *Server) downloadInstanceExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, err := s.exportAdmin(ctx, authz.Manage) // the file holds everything, more than a token that reads may have
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	v, path, err := s.iex.File(ctx, r.PathValue("id"))
	if err != nil {
		writeErr(w, s.drProblem(err))
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	defer func() { _ = f.Close() }() // read-only
	fi, err := f.Stat()
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	if r.Header.Get("Range") == "" { // one audit entry per download, not per resumed part
		if err := s.iex.Downloaded(ctx, v); err != nil {
			writeErr(w, s.fail(err))
			return
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(v.FileName)+`"`)
	w.Header().Set("X-Kild-Sha256", v.SHA256)
	w.Header().Set("ETag", etag(v.SHA256))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// writeErr writes a problem returned by fail/problem outside Huma.
func writeErr(w http.ResponseWriter, err error) {
	var p *Problem
	if errors.As(err, &p) {
		writeProblem(w, p.Status, p.Code, p.Title, p.Detail)
		return
	}
	writeProblem(w, http.StatusInternalServerError, "internal", "Internal error", "Something went wrong on the server. It has been logged.")
}
