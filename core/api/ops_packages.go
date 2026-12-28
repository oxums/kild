package api

// Drop-in component packages (D99, core/component/packages.go): the .kpkg
// files in the drop-in folder, their verification state and tier; rescan,
// upload (the API way of dropping a file in) and removal. Admins only.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/component"
)

// PackageList is the drop-in folder and what was found in it.
type PackageList struct {
	Items         []component.PackageStatus `json:"items"`
	Dir           string                    `json:"dir" doc:"The drop-in folder on the server."`
	Platform      string                    `json:"platform" doc:"This server's os/arch."`
	AllowUnsigned bool                      `json:"allowUnsigned" doc:"component.packages.allow_unsigned."`
	TrustedKeys   int                       `json:"trustedKeys" doc:"Keys in component.packages.trusted_keys."`
	Tiers         []TierInfo                `json:"tiers" doc:"What each support tier promises."`
}

// TierInfo is one support tier and its promise.
type TierInfo struct {
	Tier    component.Tier `json:"tier"`
	Title   string         `json:"title"`
	Promise string         `json:"promise"`
}

func (s *Server) packageList() PackageList {
	out := PackageList{Items: s.host.Packages(), Dir: s.host.PackagesDir(), Platform: component.Platform()}
	out.AllowUnsigned, out.TrustedKeys = s.host.PackagePolicy()
	for _, t := range component.Tiers {
		out.Tiers = append(out.Tiers, TierInfo{t.Tier, t.Title, t.Promise})
	}
	return out
}

func (s *Server) registerPackages() {
	tags := []string{"Components"}
	huma.Register(s.api, huma.Operation{OperationID: "list-component-packages", Method: http.MethodGet, Path: "/v1/component-packages", Tags: tags,
		Summary: "Drop-in component packages", Description: "Every .kpkg in the drop-in folder as last scanned: loaded, rejected (with why and the fix) or missing, with its tier, signer and builds."},
		func(ctx context.Context, _ *empty) (*struct{ Body PackageList }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body PackageList }{s.packageList()}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rescan-component-packages", Method: http.MethodPost, Path: "/v1/component-packages/rescan", Tags: tags,
		Summary: "Rescan the drop-in folder", Description: "New and changed files are verified and loaded; removed ones are unregistered. Instances pick up a new version of their package at their next restart."},
		func(ctx context.Context, _ *empty) (*struct{ Body PackageList }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			s.host.RescanPackages(ctx)
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "component.packages.rescanned", TargetKind: "component_package"})
			return &struct{ Body PackageList }{s.packageList()}, nil
		})

	type fileIn struct {
		File string `path:"file" doc:"File name in the drop-in folder, e.g. hello-1.0.0.kpkg."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-component-package", Method: http.MethodGet, Path: "/v1/component-packages/{file}", Tags: tags,
		Summary: "One drop-in package"},
		func(ctx context.Context, in *fileIn) (*struct{ Body component.PackageStatus }, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			st, err := s.host.Package(in.File)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body component.PackageStatus }{st}, nil
		})

	type delIn struct {
		File    string `path:"file"`
		Confirm bool   `query:"confirm" doc:"Must be true."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-component-package", Method: http.MethodDelete, Path: "/v1/component-packages/{file}", Tags: tags,
		Summary: "Remove a drop-in package", Description: "Deletes the file and unregisters its component. Refused (409) while instances of it exist. Needs ?confirm=true.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *delIn) (*struct{}, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Removing the package "+in.File, "?confirm=true")
			}
			st, err := s.host.Package(in.File)
			if err != nil && !errors.Is(err, component.ErrNotFound) {
				return nil, s.fail(err)
			}
			release, e := s.compIndex.HoldFile(ctx, in.File, st.ID) // no installation from the index meanwhile
			if e != nil {
				return nil, s.fail(e)
			}
			defer release()
			if err != nil { // deleted by hand: what is left of it is the index's record (D362)
				id, e := s.compIndex.Forget(ctx, in.File)
				if e != nil || id == "" {
					return nil, s.fail(cmp.Or(e, err))
				}
				st = component.PackageStatus{ID: id, PackageRef: component.PackageRef{File: in.File}}
			} else {
				if err := s.host.RemovePackage(ctx, in.File); err != nil {
					return nil, s.packageFail(err)
				}
				if _, err := s.compIndex.Forget(ctx, st.File); err != nil {
					return nil, s.fail(err)
				}
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "component.package.removed", TargetKind: "component_package", TargetID: st.File,
				TargetName: st.ID, Before: map[string]any{"id": st.ID, "version": st.Version, "sha256": st.SHA256}})
			return nil, nil
		})

	// Upload streams the body to disk (packages can be large), so it is a plain handler documented here.
	s.mux.HandleFunc("PUT /v1/component-packages/{file}", s.uploadPackage)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "upload-component-package", Method: http.MethodPut, Path: "/v1/component-packages/{file}", Tags: tags,
		Summary: "Upload a drop-in package",
		Description: "The body is the .kpkg file (application/octet-stream). It is written into the drop-in folder and loaded at once; the answer is its status " +
			"(state rejected says why and how to fix it). An existing file of that name needs ?replace=true. Limit: component.packages.max_bytes.",
		Parameters: []*huma.Param{{Name: "file", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "replace", In: "query", Schema: &huma.Schema{Type: "boolean"}}},
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
		Responses: map[string]*huma.Response{"200": {Description: "The package's status (PackageStatus).",
			Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Type: "object"}}}}}})
}

func (s *Server) uploadPackage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if principalFrom(ctx) == nil {
		writeProblem(w, 401, "unauthenticated", "Not signed in", "Sign in, or send a token as Authorization: Bearer kild_pat_….")
		return
	}
	if err := s.admin(ctx); err != nil {
		status := http.StatusForbidden
		var se huma.StatusError
		if errors.As(s.fail(err), &se) {
			status = se.GetStatus()
		}
		writeProblem(w, status, "forbidden", "Not allowed", "Only admins can add component packages.")
		return
	}
	if !s.mayLast(ctx, w) { // it runs with Kild's rights (lasting.go)
		return
	}
	file := r.PathValue("file")
	have, _ := s.host.Package(file)
	release, err := s.compIndex.HoldFile(ctx, file, have.ID) // no installation from the index meanwhile
	if err != nil {
		writeProblem(w, http.StatusConflict, "already_running", "Being installed right now", err.Error())
		return
	}
	defer release()
	st, err := s.host.AddPackage(ctx, file, r.Body, r.URL.Query().Get("replace") == "true")
	if err != nil {
		var se huma.StatusError
		if errors.As(s.packageFail(err), &se) {
			writeProblem(w, se.GetStatus(), "package_refused", "Package not added", err.Error())
			return
		}
		writeProblem(w, 500, "internal", "Internal error", "Something went wrong on the server. It has been logged.")
		return
	}
	_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "component.package.added", TargetKind: "component_package", TargetID: st.File, TargetName: st.ID,
		After: map[string]any{"id": st.ID, "version": st.Version, "sha256": st.SHA256, "state": st.State, "tier": st.Tier, "signer": st.Signer}})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}

func (s *Server) packageFail(err error) error {
	switch {
	case errors.Is(err, component.ErrInvalidPackage):
		return problem(http.StatusUnprocessableEntity, "invalid_package", "Not a package", err.Error())
	case errors.Is(err, component.ErrPackageExists):
		return problem(http.StatusConflict, "package_exists", "Already there", err.Error()+": repeat with ?replace=true.")
	case errors.Is(err, component.ErrPackageInUse):
		return problem(http.StatusConflict, "package_in_use", "In use", err.Error())
	case strings.Contains(fmt.Sprint(err), "http: request body too large"):
		return problem(http.StatusRequestEntityTooLarge, "too_large", "Too large", err.Error())
	}
	return s.fail(err)
}
