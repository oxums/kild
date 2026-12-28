package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// The audit log (core/audit, docs/25-teams.md): list, export, verify.
// Instance admins read everything; a workspace admin reads their workspace's
// entries (the workspaceId filter is then required).

// AuditQuery is exported, and carries its own paging: huma skips unexported embedded structs.
type AuditQuery struct {
	ID          string    `query:"id" doc:"One entry, by id (shared links)."`
	ActorID     string    `query:"actor" doc:"A user id."`
	ActorKind   string    `query:"actorKind" enum:"user,token,main,system," doc:"main: somebody who came through the main instance, and the tokens made in such a session."`
	Action      string    `query:"action" doc:"Exact action, or a prefix ending in . or * (member.*)."`
	TargetKind  string    `query:"targetKind"`
	TargetID    string    `query:"target"`
	WorkspaceID string    `query:"workspaceId"`
	ProjectID   string    `query:"projectId"`
	Since       time.Time `query:"since" doc:"RFC 3339."`
	Until       time.Time `query:"until" doc:"RFC 3339."`
	Q           string    `query:"q" maxLength:"200" doc:"Text in the action, target name, actor email or address."`
	After       string    `query:"after" doc:"Cursor: the next value of the previous page."`
	Limit       int       `query:"limit" minimum:"0" maximum:"1000" doc:"Page size (0 = server default)."`
}

func (q AuditQuery) filter() audit.Filter {
	return audit.Filter{ID: q.ID, ActorID: q.ActorID, ActorKind: q.ActorKind, Action: q.Action, TargetKind: q.TargetKind, TargetID: q.TargetID, WorkspaceID: q.WorkspaceID,
		ProjectID: q.ProjectID, Since: q.Since, Until: q.Until, Query: q.Q}
}

// auditScope checks the caller may read entries matching f.
func (s *Server) auditScope(ctx context.Context, p *auth.Principal, f audit.Filter) error {
	if ok, err := s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil || ok {
		return err
	}
	if f.WorkspaceID == "" {
		return problem(403, "forbidden", "Not allowed", "Only instance admins read the whole audit log. Workspace admins add workspaceId=<their workspace>.")
	}
	_, err := s.Authz.Workspace(ctx, p, authz.Manage, f.WorkspaceID)
	return err
}

func (s *Server) auditStore() (audit.Store, error) {
	as, ok := s.st.(audit.Store)
	if !ok {
		return nil, audit.ErrUnsupported
	}
	return as, nil
}

func (s *Server) registerAudit() {
	tags := []string{"Audit"}
	huma.Register(s.api, huma.Operation{OperationID: "list-audit", Method: http.MethodGet, Path: "/v1/audit", Tags: tags,
		Summary: "Audit log", Description: "Newest first; `next` pages back. Live: the audit topic (instance admins). Retention: audit.retention.age."},
		func(ctx context.Context, in *AuditQuery) (*struct {
			Body store.List[*domain.AuditEntry]
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f := in.filter()
			if err := s.auditScope(ctx, p, f); err != nil {
				return nil, s.fail(err)
			}
			as, err := s.auditStore()
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := as.ListAudit(ctx, f, store.Page{After: in.After, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct {
				Body store.List[*domain.AuditEntry]
			}{list}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "verify-audit", Method: http.MethodGet, Path: "/v1/audit/verify", Tags: tags,
		Summary:     "Check the audit log's hash chain (admins)",
		Description: "Walks every kept entry and reports the first whose content or link to the previous entry does not match, which means a row was edited or deleted outside Kild."},
		func(ctx context.Context, _ *empty) (*struct{ Body audit.VerifyResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			as, err := s.auditStore()
			if err != nil {
				return nil, s.fail(err)
			}
			res, err := audit.Verify(ctx, as, 1000)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body audit.VerifyResult }{res}, nil
		})

	s.mux.HandleFunc("GET /v1/audit/export", s.auditExport)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "export-audit", Method: http.MethodGet, Path: "/v1/audit/export", Tags: tags,
		Summary: "Export the audit log",
		Description: "Streams entries matching the same filters as GET /v1/audit, newest first, as CSV (format=csv) or JSON Lines (format=jsonl, the default). " +
			"At most audit.export.max_rows rows. The export itself is audited (audit.exported).",
		Parameters: []*huma.Param{{Name: "format", In: "query", Schema: &huma.Schema{Type: "string", Enum: []any{"jsonl", "csv"}}},
			{Name: "actor", In: "query", Schema: &huma.Schema{Type: "string"}}, {Name: "action", In: "query", Schema: &huma.Schema{Type: "string"}},
			{Name: "targetKind", In: "query", Schema: &huma.Schema{Type: "string"}}, {Name: "target", In: "query", Schema: &huma.Schema{Type: "string"}},
			{Name: "workspaceId", In: "query", Schema: &huma.Schema{Type: "string"}}, {Name: "projectId", In: "query", Schema: &huma.Schema{Type: "string"}},
			{Name: "since", In: "query", Schema: &huma.Schema{Type: "string", Format: "date-time"}}, {Name: "until", In: "query", Schema: &huma.Schema{Type: "string", Format: "date-time"}},
			{Name: "q", In: "query", Schema: &huma.Schema{Type: "string"}}, {Name: "actorKind", In: "query", Schema: &huma.Schema{Type: "string", Enum: []any{"user", "token", "main", "system"}}}},
		Responses: map[string]*huma.Response{"200": {Description: "The entries", Content: map[string]*huma.MediaType{
			"application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}, "text/csv": {Schema: &huma.Schema{Type: "string"}}}}}})
}

func (s *Server) auditExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principalFrom(ctx)
	if p == nil {
		writeProblem(w, 401, "unauthenticated", "Not signed in", "Sign in, or send a token as Authorization: Bearer kild_pat_….")
		return
	}
	q := r.URL.Query()
	t := func(k string) (time.Time, bool) {
		if v := q.Get(k); v != "" {
			tm, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeProblem(w, 422, "invalid", "Not valid", k+" must be an RFC 3339 time, e.g. 2026-12-01T00:00:00Z.")
				return tm, false
			}
			return tm, true
		}
		return time.Time{}, true
	}
	since, ok1 := t("since")
	if !ok1 {
		return
	}
	until, ok2 := t("until")
	if !ok2 {
		return
	}
	f := audit.Filter{ActorID: q.Get("actor"), ActorKind: q.Get("actorKind"), Action: q.Get("action"), TargetKind: q.Get("targetKind"), TargetID: q.Get("target"),
		WorkspaceID: q.Get("workspaceId"), ProjectID: q.Get("projectId"), Since: since, Until: until, Query: q.Get("q")}
	if err := s.auditScope(ctx, p, f); err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	as, err := s.auditStore()
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	format := q.Get("format")
	if format != "csv" {
		format = "jsonl"
	}
	if err := audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "audit.exported", TargetKind: "audit", WorkspaceID: f.WorkspaceID,
		Meta: map[string]any{"format": format, "filter": f}}); err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	name := "kild-audit-" + time.Now().UTC().Format("20060102-150405")
	var write func(e *domain.AuditEntry) error
	var cw *csv.Writer
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
		cw = csv.NewWriter(w)
		_ = cw.Write([]string{"seq", "id", "time", "actor_id", "actor_kind", "actor_name", "token_id", "ip", "user_agent", "action", "target_kind", "target_id", "target_name",
			"workspace_id", "project_id", "before", "after", "meta", "hash"})
		write = func(e *domain.AuditEntry) error {
			return cw.Write([]string{strconv.FormatInt(e.Seq, 10), e.ID, e.Time.Format(time.RFC3339Nano), e.ActorID, e.ActorKind, csvSafe(e.ActorName), e.TokenID, e.IP,
				csvSafe(e.UserAgent), e.Action, e.TargetKind, e.TargetID, csvSafe(e.TargetName), e.WorkspaceID, e.ProjectID, string(e.Before), string(e.After), string(e.Meta), e.Hash})
		}
	} else {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.jsonl"`)
		enc := json.NewEncoder(w)
		write = func(e *domain.AuditEntry) error { return enc.Encode(e) }
	}
	maxRows, rows, after := audit.ExportMax(s.cfg), 0, ""
	for rows < maxRows {
		list, err := as.ListAudit(ctx, f, store.Page{After: after, Limit: min(500, maxRows-rows)})
		if err != nil {
			s.log.Error("audit export", "err", err) // headers are sent; the file ends early
			break
		}
		for _, e := range list.Items {
			if write(e) != nil {
				return
			}
			rows++
		}
		if cw != nil {
			cw.Flush()
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		if list.Next == "" {
			break
		}
		after = list.Next
	}
	if cw != nil {
		cw.Flush()
	}
}

// csvSafe stops spreadsheet formula injection (OWASP "CSV Injection").
func csvSafe(v string) string {
	if v != "" && (v[0] == '=' || v[0] == '+' || v[0] == '-' || v[0] == '@' || v[0] == '\t' || v[0] == '\r') {
		return "'" + v
	}
	return v
}

// writeHumaError writes a problem returned by s.fail outside Huma.
func writeHumaError(w http.ResponseWriter, err error) {
	if p, ok := err.(*Problem); ok {
		writeProblem(w, p.Status, p.Code, p.Title, p.Detail)
		return
	}
	writeProblem(w, 500, "internal", "Internal error", "Something went wrong on the server. It has been logged.")
}
