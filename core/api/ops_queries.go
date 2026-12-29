package api

// Saved queries and log-based metrics (D213, D279 to D282): the API around
// core/queries. A saved query is a query.saved record shared with only its
// owner (scope user), a project or a workspace; every read checks that
// sharing, and a shared query is text that runs with the viewer's own
// permissions. Dashboards' query panels, query monitors and release
// analyses follow one by id (monitors.Service.SavedQuery, ops_release.go):
// editing its text updates the panels and monitors that follow it, renaming
// it breaks nothing, and deleting one in use answers 409 with its users
// unless detach is set (they keep the text). Log-based metrics are
// query.metric records counted by queries.Engine on the telemetry pipeline
// (Pipeline.LogMetrics); a loop here reloads them every interval and sends
// ended intervals every interval/12.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/access"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/queries"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry/ql"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

type queriesState struct {
	eng    *queries.Engine
	reload chan struct{}
	events chan domain.Event
}

var queriesStates sync.Map // *Server → *queriesState (no field on Server: api.go is shared)

func (s *Server) qs() *queriesState {
	v, _ := queriesStates.LoadOrStore(s, &queriesState{reload: make(chan struct{}, 1), events: make(chan domain.Event, 256)})
	return v.(*queriesState)
}

type sysCtxKey struct{}

// asSystem marks follow-ups of a request already checked (updating the
// panels and monitors that follow a query): no principal checks.
func asSystem(ctx context.Context) context.Context { return context.WithValue(ctx, sysCtxKey{}, true) }

func isSystem(ctx context.Context) bool { v, _ := ctx.Value(sysCtxKey{}).(bool); return v }

func (s *Server) registerQueries() {
	st := s.qs()
	var emit func(...*telemetryv1.MetricPoint)
	if s.obs != nil && s.obs.pipe != nil {
		emit = s.obs.pipe.Metrics
	}
	st.eng = queries.NewEngine(queries.SetInterval.Get(s.cfg, config.Instance), nil, emit)
	if emit != nil {
		s.obs.pipe.LogMetrics = st.eng.Offer
	}
	if s.obs2 != nil && s.obs2.monitors != nil {
		s.obs2.monitors.SavedQuery = s.savedQueryText
	}
	s.st.AfterCommit(func(c store.Commit) { // never blocks: the work is done off the hook
		for _, e := range c.Events {
			switch e.Kind {
			case "user.deleted", "project.deleted", "workspace.deleted":
				select {
				case st.events <- e:
				default:
					s.log.Warn("queries: cleanup queue full; saved queries of a deleted owner stay until removed by hand", "kind", e.Kind, "id", e.SubjectID)
				}
			}
		}
	})
	s.registerSavedQueries()
	s.registerLogMetrics()
}

// startQueries runs the log-based metrics loop: reload, send ended intervals, clean up.
func (s *Server) startQueries(ctx context.Context) {
	st := s.qs()
	if st.eng == nil {
		return
	}
	s.reloadLogMetrics(ctx)
	go func() {
		flush := time.NewTicker(time.Second)
		defer flush.Stop()
		last := time.Now()
		for {
			iv := queries.SetInterval.Get(s.cfg, config.Instance)
			flush.Reset(max(iv/12, time.Second))
			select {
			case <-ctx.Done():
				st.eng.Flush() // ended intervals only; the one in progress is lost (D281)
				return
			case <-flush.C:
				st.eng.Flush()
				if time.Since(last) >= iv { // services renamed or removed: names in filters resolve again
					s.reloadLogMetrics(ctx)
					last = time.Now()
				}
			case <-st.reload:
				s.reloadLogMetrics(ctx)
				last = time.Now()
			case e := <-st.events:
				s.queriesCleanup(ctx, e)
			}
		}
	}()
}

func (s *Server) pokeLogMetrics() {
	select {
	case s.qs().reload <- struct{}{}:
	default:
	}
}

// reloadLogMetrics compiles every metric (one store query, then each
// project's service names) and hands them to the engine.
func (s *Server) reloadLogMetrics(ctx context.Context) {
	ms, err := s.allLogMetrics(ctx, "")
	if err != nil {
		s.log.Warn("log-based metrics not reloaded; the last ones keep counting", "err", err)
		return
	}
	byProject := map[string][]*queries.LogMetric{}
	for _, m := range ms {
		byProject[m.ProjectID] = append(byProject[m.ProjectID], m)
	}
	var out []queries.Compiled
	failed := map[string]string{}
	for pid, list := range byProject {
		if !queries.Flag.OnFor(s.cfg, pid) {
			continue
		}
		o, err := s.qlOptions(ctx, pid, "", nil)
		if err != nil {
			for _, m := range list {
				failed[m.ID] = "the project's services could not be read: " + err.Error()
			}
			continue
		}
		ch := flagsChain(pid)
		for _, m := range list {
			line, err := ql.CompileLine(m.Query, m.Field, m.Labels, o)
			if err != nil {
				failed[m.ID] = err.Error()
				continue
			}
			out = append(out, queries.Compiled{Metric: m, Line: line, MaxSeries: queries.SetMaxSeries.Get(s.cfg, ch), LabelMax: queries.SetLabelBytes.Get(s.cfg, ch)})
		}
	}
	s.qs().eng.Set(queries.SetInterval.Get(s.cfg, config.Instance), out, failed)
}

// queriesCleanup drops what a deleted user, project or workspace owned:
// a user's private queries go, the ones they shared stay (TestUserDeleted).
func (s *Server) queriesCleanup(ctx context.Context, e domain.Event) {
	drop := func(kind, scope string) {
		recs, err := s.records(ctx, store.RecordFilter{Kind: kind, Scope: scope, ScopeIDs: []string{e.SubjectID}})
		if err != nil {
			s.log.Warn("queries: cleanup failed", "kind", e.Kind, "id", e.SubjectID, "err", err)
			return
		}
		for _, r := range recs {
			if err := s.st.DeleteRecord(ctx, kind, r.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				s.log.Warn("queries: cleanup failed", "record", r.ID, "err", err)
			}
		}
	}
	switch e.Kind {
	case "user.deleted":
		drop(queries.KindSaved, "user")
	case "workspace.deleted":
		drop(queries.KindSaved, "workspace")
		drop(access.KindDefault, "workspace") // its default access policy (D313)
	case "project.deleted":
		drop(queries.KindSaved, "project")
		drop(queries.KindMetric, "project")
		s.reloadLogMetrics(ctx)
	}
}

// records lists every record of a filter, page by page.
func (s *Server) records(ctx context.Context, f store.RecordFilter) ([]*store.Record, error) {
	var out []*store.Record
	p := store.Page{Limit: 500}
	for {
		l, err := s.st.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		out = append(out, l.Items...)
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

func (s *Server) queriesOff(projectID string) error {
	if queries.Flag.OnFor(s.cfg, projectID) {
		return nil
	}
	return problem(http.StatusNotFound, "feature_off", "Saved queries are turned off",
		"Saved queries and log-based metrics are off here. Turn them on: kild config set flags.queries true (for the instance, or for this project).")
}

// ---- saved queries ----

func decodeSaved(r *store.Record) (*queries.SavedQuery, error) {
	var q queries.SavedQuery
	if err := json.Unmarshal(r.Data, &q); err != nil {
		return nil, err
	}
	q.ID, q.CreatedAt, q.UpdatedAt = r.ID, r.CreatedAt, r.UpdatedAt
	return &q, nil
}

func (s *Server) loadSaved(ctx context.Context, id string) (*queries.SavedQuery, error) {
	r, err := s.st.GetRecord(ctx, queries.KindSaved, id)
	if err != nil {
		return nil, err
	}
	return decodeSaved(r)
}

func (s *Server) putSaved(ctx context.Context, q *queries.SavedQuery) error {
	data, err := json.Marshal(q)
	if err != nil {
		return err
	}
	scope, sid := q.RecordScope()
	r := &store.Record{Kind: queries.KindSaved, ID: q.ID, Scope: scope, ScopeID: sid, Data: data, CreatedAt: q.CreatedAt}
	if err := s.st.PutRecord(ctx, r); err != nil {
		return err
	}
	q.ID, q.CreatedAt, q.UpdatedAt = r.ID, r.CreatedAt, r.UpdatedAt
	return nil
}

func savedNotFound(id string) error {
	return problem(http.StatusNotFound, "not_found", "Saved query not found",
		"saved query "+id+" does not exist, or it is shared with a project or workspace you cannot see, or it is someone's private query. Ask its owner to share it with you.")
}

// canReadSaved checks the sharing of q for p; every refusal is the same 404.
func (s *Server) canReadSaved(ctx context.Context, p *auth.Principal, q *queries.SavedQuery) error {
	var err error
	switch q.Share {
	case queries.ShareProject:
		_, err = s.Authz.Project(ctx, p, authz.Read, q.ProjectID)
	case queries.ShareWorkspace:
		_, err = s.Authz.Workspace(ctx, p, authz.Read, q.WorkspaceID)
	default:
		if p.UserID() != q.OwnerID {
			err = authz.ErrForbidden
		}
	}
	if err != nil {
		return savedNotFound(q.ID)
	}
	return nil
}

// canShare checks p may share a query that way (Edit on the project or workspace).
func (s *Server) canShare(ctx context.Context, p *auth.Principal, q *queries.SavedQuery) error {
	var err error
	switch q.Share {
	case queries.ShareProject:
		_, err = s.Authz.Project(ctx, p, authz.Edit, q.ProjectID)
	case queries.ShareWorkspace:
		_, err = s.Authz.Workspace(ctx, p, authz.Edit, q.WorkspaceID)
	}
	if err != nil {
		return problem(http.StatusForbidden, "forbidden", "You cannot share it there",
			"sharing a query with the whole "+q.Share+" needs edit permission there. Keep it private, or ask an admin of the "+q.Share+" to share it.")
	}
	return nil
}

// canEditSaved: readable, and its owner or an editor where it is shared.
func (s *Server) canEditSaved(ctx context.Context, p *auth.Principal, q *queries.SavedQuery) error {
	if err := s.canReadSaved(ctx, p, q); err != nil {
		return err
	}
	if q.OwnerID == p.UserID() {
		return nil
	}
	return s.canShare(ctx, p, q)
}

// covers says whether something in projectID owned by ownerID (shared:
// everyone in the project sees it) may follow q.
func (s *Server) covers(ctx context.Context, q *queries.SavedQuery, projectID, ownerID string, shared bool) error {
	switch q.Share {
	case queries.ShareProject:
		if q.ProjectID == projectID {
			return nil
		}
		return problem(http.StatusUnprocessableEntity, "saved_query_elsewhere", "Saved query is in another project",
			fmt.Sprintf("“%s” is shared with another project, so this project cannot follow it. Duplicate it into this project, or share it with the workspace.", q.Name))
	case queries.ShareWorkspace:
		pr, err := s.st.GetProject(ctx, projectID)
		if err == nil && pr.WorkspaceID == q.WorkspaceID {
			return nil
		}
		return problem(http.StatusUnprocessableEntity, "saved_query_elsewhere", "Saved query is in another workspace",
			fmt.Sprintf("“%s” is shared with another workspace. Duplicate it into this project instead.", q.Name))
	}
	if !shared && ownerID != "" && ownerID == q.OwnerID {
		return nil
	}
	return problem(http.StatusUnprocessableEntity, "saved_query_private", "Saved query is private",
		fmt.Sprintf("“%s” is private, so only its owner's private dashboards may follow it; monitors, shared dashboards and releases are seen by everyone in the project. Share it with the project first (Share… in its menu).", q.Name))
}

// savedQueryText is the saved query id's text for something in projectID
// (monitors.Service.SavedQuery, release analysis by id).
func (s *Server) savedQueryText(ctx context.Context, id, projectID, ownerID string, shared bool) (string, error) {
	if err := s.queriesOff(projectID); err != nil {
		return "", err
	}
	q, err := s.loadSaved(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", savedNotFound(id)
	}
	if err != nil {
		return "", err
	}
	if p, perr := me(ctx); perr == nil && !isSystem(ctx) {
		if err := s.canReadSaved(ctx, p, q); err != nil {
			return "", err
		}
	}
	if err := s.covers(ctx, q, projectID, ownerID, shared); err != nil {
		return "", err
	}
	return q.Query, nil
}

// checkSavedText checks the language in a project's context: errors refuse it with where, why and fixes.
func (s *Server) checkSavedText(ctx context.Context, q *queries.SavedQuery) error {
	o, err := s.qlOptions(ctx, q.ProjectID, q.Environment, nil)
	if err != nil {
		return err
	}
	var errs []ql.Diagnostic
	for _, d := range ql.Validate(q.Query, o) {
		if d.Severity == "error" {
			errs = append(errs, d)
		}
	}
	if len(errs) > 0 {
		return queryProblem(&ql.Error{Diags: errs})
	}
	return nil
}

// checkScopeRoom checks the queries shared like q: the limit and unique names.
func (s *Server) checkScopeRoom(ctx context.Context, q *queries.SavedQuery) error {
	scope, sid := q.RecordScope()
	recs, err := s.records(ctx, store.RecordFilter{Kind: queries.KindSaved, Scope: scope, ScopeIDs: []string{sid}})
	if err != nil {
		return err
	}
	n := 0
	for _, r := range recs {
		if r.ID == q.ID {
			continue
		}
		n++
		if o, err := decodeSaved(r); err == nil && strings.EqualFold(o.Name, q.Name) {
			return problem(http.StatusConflict, "conflict", "Name taken",
				fmt.Sprintf("another saved query shared the same way is already called “%s”, so lists and links could not tell them apart. Pick another name, or open the existing one.", o.Name))
		}
	}
	if max := queries.SetSavedMax.Get(s.cfg, config.Instance); n >= max {
		return problem(http.StatusConflict, "limit_reached", "Too many saved queries",
			fmt.Sprintf("there are already %d saved queries shared this way, the limit (setting queries.saved.max). Delete ones you no longer use, or raise queries.saved.max.", max))
	}
	return nil
}

// SavedQueryView is a saved query and what the viewer may do with it.
type SavedQueryView struct {
	queries.SavedQuery
	CanEdit bool `json:"canEdit" doc:"The viewer may rename, change, share or delete it."`
}

// QueryUser is something that follows a saved query by id.
type QueryUser struct {
	Kind          string `json:"kind" enum:"dashboard,monitor,release" doc:"dashboard: a query panel. monitor: a query monitor. release: a service's release analysis."`
	ID            string `json:"id" doc:"The dashboard, monitor or service id."`
	Name          string `json:"name" doc:"Empty when hidden."`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId,omitempty"`
	Hidden        bool   `json:"hidden,omitempty" doc:"In a project you cannot see, or someone's private dashboard: only its kind is shown."`
	Detachable    bool   `json:"detachable" doc:"detach=true stops it following (it keeps the text). Release analyses are service settings: change them in the service's Release settings."`
}

// queryUsers lists what follows q: dashboards and monitors (two record
// scans) and release analyses (the resource index, in memory). p nil: all
// shown.
func (s *Server) queryUsers(ctx context.Context, p *auth.Principal, q *queries.SavedQuery) ([]QueryUser, error) {
	var out []QueryUser
	dash, err := s.records(ctx, store.RecordFilter{Kind: monitors.KindDashboard})
	if err != nil {
		return nil, err
	}
	for _, r := range dash {
		var d monitors.Dashboard
		if json.Unmarshal(r.Data, &d) != nil || !slices.ContainsFunc(d.Panels, func(p monitors.Panel) bool { return p.SavedQuery == q.ID }) {
			continue
		}
		hidden := p != nil && !d.Shared && d.OwnerID != p.UserID()
		out = append(out, QueryUser{Kind: "dashboard", ID: r.ID, Name: d.Name, ProjectID: r.ScopeID, Hidden: hidden, Detachable: true})
	}
	mons, err := s.records(ctx, store.RecordFilter{Kind: monitors.KindMonitor})
	if err != nil {
		return nil, err
	}
	for _, r := range mons {
		var m monitors.Monitor
		if json.Unmarshal(r.Data, &m) != nil || m.SavedQuery != q.ID {
			continue
		}
		out = append(out, QueryUser{Kind: "monitor", ID: r.ID, Name: m.Name, ProjectID: r.ScopeID, EnvironmentID: m.EnvironmentID, Detachable: true})
	}
	if q.Share != queries.SharePrivate { // a release cannot follow a private query
		for _, envID := range s.index.envIDs(ctx) {
			doc, _, err := s.index.state(ctx, envID)
			if err != nil {
				return nil, err
			}
			for rid, res := range doc.Resources {
				if slices.ContainsFunc(deploy.ReleaseOf(res).Analysis, func(a deploy.AnalysisSpec) bool { return a.SavedQuery == q.ID }) {
					u := QueryUser{Kind: "release", ID: rid, Name: res.Name, EnvironmentID: envID}
					if e, err := s.st.GetEnvironment(ctx, envID); err == nil {
						u.ProjectID = e.ProjectID
					}
					out = append(out, u)
				}
			}
		}
	}
	if p != nil {
		readable := map[string]bool{}
		for i := range out {
			u := &out[i]
			ok, seen := readable[u.ProjectID]
			if !seen {
				_, err := s.Authz.Project(ctx, p, authz.Read, u.ProjectID)
				ok = err == nil
				readable[u.ProjectID] = ok
			}
			if !ok {
				u.Hidden = true
			}
			if u.Hidden {
				u.Name, u.EnvironmentID = "", ""
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind+out[i].Name < out[j].Kind+out[j].Name })
	return out, nil
}

// usersText names users for a message: "dashboard Ops, monitor Errors and 2 hidden".
func usersText(us []QueryUser) string {
	var parts []string
	hidden := 0
	for _, u := range us {
		if u.Hidden {
			hidden++
			continue
		}
		parts = append(parts, u.Kind+" “"+u.Name+"”")
	}
	if hidden > 0 {
		parts = append(parts, fmt.Sprintf("%d you cannot see", hidden))
	}
	return strings.Join(parts, ", ")
}

// follow updates (or with detach, releases) the panels and monitors that
// follow q; it returns what could not be updated.
func (s *Server) follow(ctx context.Context, q *queries.SavedQuery, us []QueryUser, detach bool) []string {
	ctx = asSystem(ctx)
	var warns []string
	for _, u := range us {
		var err error
		switch u.Kind {
		case "monitor":
			var m *monitors.Monitor
			if m, err = s.obs2.monitors.Get(ctx, u.ID); err == nil {
				if detach {
					m.SavedQuery = ""
				}
				err = s.obs2.monitors.Update(ctx, m)
			}
		case "dashboard":
			var d *monitors.Dashboard
			if d, err = s.obs2.monitors.Dashboard(ctx, u.ID); err == nil {
				for i := range d.Panels {
					if detach && d.Panels[i].SavedQuery == q.ID {
						d.Panels[i].SavedQuery = ""
					}
				}
				err = s.obs2.monitors.SaveDashboard(ctx, d)
			}
		default:
			continue // releases read the text when they run
		}
		if err != nil {
			name := u.Name
			if u.Hidden {
				name = "one you cannot see"
			}
			warns = append(warns, fmt.Sprintf("%s “%s” was not updated: %s", u.Kind, name, problemText(err)))
			s.log.Warn("queries: a follower was not updated", "query", q.ID, "kind", u.Kind, "id", u.ID, "err", err)
		}
	}
	return warns
}

// SavedQueryInput creates a saved query.
type SavedQueryInput struct {
	Name        string `json:"name" minLength:"1" maxLength:"120"`
	Description string `json:"description,omitempty" maxLength:"1000"`
	Query       string `json:"query" minLength:"1"`
	Share       string `json:"share,omitempty" enum:"private,project,workspace," doc:"Default private."`
	ProjectID   string `json:"projectId" minLength:"1" doc:"The project it is saved in (and shared with, for share project)."`
	Environment string `json:"environment,omitempty"`
	Range       string `json:"range,omitempty" enum:"15m,1h,6h,24h,7d,30d,"`
}

// SavedQueryPatch changes a saved query; absent fields stay.
type SavedQueryPatch struct {
	Name        *string `json:"name,omitempty" maxLength:"120"`
	Description *string `json:"description,omitempty" maxLength:"1000"`
	Query       *string `json:"query,omitempty"`
	Share       *string `json:"share,omitempty" enum:"private,project,workspace"`
	Environment *string `json:"environment,omitempty"`
	Range       *string `json:"range,omitempty" enum:"15m,1h,6h,24h,7d,30d,"`
}

// SavedQueryUpdated is a saved query after a change, with what follows it.
type SavedQueryUpdated struct {
	Query    SavedQueryView `json:"query"`
	Users    []QueryUser    `json:"users" doc:"What follows it by id: a rename breaks none of them; a new text reaches each."`
	Warnings []string       `json:"warnings" doc:"Followers that could not be updated, and why."`
}

// SavedQueryImport brings queries saved in a browser to the server.
type SavedQueryImport struct {
	ProjectID string                 `json:"projectId" minLength:"1"`
	Items     []SavedQueryImportItem `json:"items" maxItems:"500"`
}

// SavedQueryImportItem is one query kept in a browser.
type SavedQueryImportItem struct {
	Title string `json:"title" maxLength:"200"`
	Query string `json:"query"`
}

// SavedQueryList is the saved queries a viewer sees.
type SavedQueryList struct {
	Queries []SavedQueryView `json:"queries"`
}

// QueryUserList is what follows a saved query.
type QueryUserList struct {
	Users []QueryUser `json:"users"`
}

// LogMetricList is a project's log-based metrics.
type LogMetricList struct {
	Metrics []LogMetricView `json:"metrics"`
}

// SavedQueryImported says what an import did.
type SavedQueryImported struct {
	Created []queries.SavedQuery `json:"created"`
	Skipped []SkippedQuery       `json:"skipped"`
}

// SkippedQuery is an imported query left out, and why.
type SkippedQuery struct {
	Query string `json:"query"`
	Why   string `json:"why"`
}

// SavedQueryRun runs a saved query in a project.
type SavedQueryRun struct {
	ProjectID   string `json:"projectId" minLength:"1" doc:"Where it runs: always with your permissions there."`
	Environment string `json:"environment,omitempty"`
	Start       int64  `json:"start,omitempty"`
	End         int64  `json:"end,omitempty"`
	Step        int64  `json:"step,omitempty" minimum:"0"`
	Whole       bool   `json:"whole,omitempty"`
	Rows        int    `json:"rows,omitempty" minimum:"0" maximum:"10000"`
}

func (s *Server) savedView(ctx context.Context, p *auth.Principal, q *queries.SavedQuery) SavedQueryView {
	return SavedQueryView{SavedQuery: *q, CanEdit: s.canEditSaved(ctx, p, q) == nil}
}

// savedFor is what list-saved-queries answers: p's own queries, and with a project the ones shared with it and its workspace.
func (s *Server) savedFor(ctx context.Context, p *auth.Principal, projectID string) ([]SavedQueryView, error) {
	ids := []string{p.UserID()}
	wsOK, wsID := false, ""
	if projectID != "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, projectID)
		if err != nil {
			return nil, err
		}
		if err := s.queriesOff(pr.ID); err != nil {
			return nil, err
		}
		ids = append(ids, pr.ID)
		wsID = pr.WorkspaceID
		if _, err := s.Authz.Workspace(ctx, p, authz.Read, wsID); err == nil {
			wsOK = true
			ids = append(ids, wsID)
		}
	}
	recs, err := s.records(ctx, store.RecordFilter{Kind: queries.KindSaved, ScopeIDs: ids, Newest: true})
	if err != nil {
		return nil, err
	}
	out := []SavedQueryView{}
	editProject, editWS := false, false
	if projectID != "" {
		_, e1 := s.Authz.Project(ctx, p, authz.Edit, projectID)
		_, e2 := s.Authz.Workspace(ctx, p, authz.Edit, wsID)
		editProject, editWS = e1 == nil, e2 == nil
	}
	for _, r := range recs {
		q, err := decodeSaved(r)
		if err != nil {
			continue
		}
		v := SavedQueryView{SavedQuery: *q, CanEdit: q.OwnerID == p.UserID()}
		switch { // the scope must match the id it was found by: sharing is checked on every read
		case r.Scope == "user" && r.ScopeID == p.UserID():
		case r.Scope == "project" && r.ScopeID == projectID && projectID != "":
			v.CanEdit = v.CanEdit || editProject
		case r.Scope == "workspace" && r.ScopeID == wsID && wsOK:
			v.CanEdit = v.CanEdit || editWS
		default:
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// readSaved loads a saved query the caller may see.
func (s *Server) readSaved(ctx context.Context, id string) (*auth.Principal, *queries.SavedQuery, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, err
	}
	q, err := s.loadSaved(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, savedNotFound(id)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := s.canReadSaved(ctx, p, q); err != nil {
		return nil, nil, err
	}
	if err := s.queriesOff(q.ProjectID); err != nil {
		return nil, nil, err
	}
	return p, q, nil
}

func (s *Server) savedEvent(ctx context.Context, q *queries.SavedQuery, kind string) {
	switch q.Share {
	case queries.ShareProject:
		s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicProject(q.ProjectID), kind, q.ID, map[string]string{"id": q.ID}))
	case queries.ShareWorkspace:
		s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicWorkspace(q.WorkspaceID), kind, q.ID, map[string]string{"id": q.ID}))
	}
}

func (s *Server) registerSavedQueries() {
	tags := []string{"Saved queries"}

	type sqListIn struct {
		Project string `query:"project" doc:"Also list the queries shared with this project and its workspace. Without it: only your private ones."`
	}
	type sqListOut struct {
		Body SavedQueryList
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-saved-queries", Method: http.MethodGet, Path: "/v1/queries", Tags: tags,
		Summary: "List saved queries",
		Description: "Your private queries, and with project the ones shared with that project and its workspace, newest first. One store query. " +
			"A shared query is text: running it always uses your own permissions."},
		func(ctx context.Context, in *sqListIn) (*sqListOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &sqListOut{}
			if out.Body.Queries, err = s.savedFor(ctx, p, in.Project); err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})

	type sqCreateIn struct {
		Body SavedQueryInput
	}
	type sqOneOut struct {
		Body SavedQueryView
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-saved-query", Method: http.MethodPost, Path: "/v1/queries", Tags: tags, DefaultStatus: 201,
		Summary: "Save a query",
		Description: "Checked at save time: a query that cannot run answers 422 with diagnostics (what, why, fix and corrected queries), with the project's service names. " +
			"Private by default; sharing with the project or workspace needs edit permission there. Names are unique among the queries shared the same way; at most queries.saved.max per owner, project or workspace."},
		func(ctx context.Context, in *sqCreateIn) (*sqOneOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.queriesOff(pr.ID); err != nil {
				return nil, err
			}
			b := in.Body
			q := &queries.SavedQuery{Name: b.Name, Description: b.Description, Query: b.Query, Share: b.Share, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID,
				Environment: b.Environment, Range: b.Range, OwnerID: p.UserID(), ID: domain.NewID("qry")}
			if err := s.saveNew(ctx, p, q); err != nil {
				return nil, err
			}
			return &sqOneOut{Body: s.savedView(ctx, p, q)}, nil
		})

	type sqOneIn struct {
		QueryID string `path:"queryId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-saved-query", Method: http.MethodGet, Path: "/v1/queries/{queryId}", Tags: tags,
		Summary: "Get a saved query", Description: "404 unless it is yours or shared with a project or workspace you can read."},
		func(ctx context.Context, in *sqOneIn) (*sqOneOut, error) {
			p, q, err := s.readSaved(ctx, in.QueryID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sqOneOut{Body: s.savedView(ctx, p, q)}, nil
		})

	type sqUsersOut struct {
		Body QueryUserList
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-saved-query-users", Method: http.MethodGet, Path: "/v1/queries/{queryId}/users", Tags: tags,
		Summary: "What follows a saved query", Description: "Dashboard panels, query monitors and release analyses that follow it by id. Those in projects you cannot see are counted, not named."},
		func(ctx context.Context, in *sqOneIn) (*sqUsersOut, error) {
			p, q, err := s.readSaved(ctx, in.QueryID)
			if err != nil {
				return nil, s.fail(err)
			}
			us, err := s.queryUsers(ctx, p, q)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &sqUsersOut{}
			out.Body.Users = append([]QueryUser{}, us...)
			return out, nil
		})

	type sqPatchIn struct {
		QueryID string `path:"queryId"`
		Body    SavedQueryPatch
	}
	type sqPatchOut struct {
		Body SavedQueryUpdated
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-saved-query", Method: http.MethodPatch, Path: "/v1/queries/{queryId}", Tags: tags,
		Summary: "Change a saved query",
		Description: "Rename, describe, change the text or the sharing. Followers refer to it by id, so a rename breaks none of them (they are listed in users, to warn); a new text reaches every dashboard panel and monitor that follows it. " +
			"Narrowing the sharing so that a follower could no longer see it answers 409 listing them."},
		func(ctx context.Context, in *sqPatchIn) (*sqPatchOut, error) {
			p, q, err := s.readSaved(ctx, in.QueryID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.canEditSaved(ctx, p, q); err != nil {
				return nil, s.fail(err)
			}
			old := *q
			b := in.Body
			set := func(dst *string, v *string) {
				if v != nil {
					*dst = *v
				}
			}
			set(&q.Name, b.Name)
			set(&q.Description, b.Description)
			set(&q.Query, b.Query)
			set(&q.Share, b.Share)
			set(&q.Environment, b.Environment)
			set(&q.Range, b.Range)
			if err := queries.CheckSaved(q, queries.SetTextMax.Get(s.cfg, config.Instance)); err != nil {
				return nil, savedProblem(err)
			}
			if q.Share != old.Share {
				if err := s.canShare(ctx, p, q); err != nil {
					return nil, err
				}
			}
			if q.Query != old.Query || q.Environment != old.Environment {
				if err := s.checkSavedText(ctx, q); err != nil {
					return nil, s.fail(err)
				}
			}
			if q.Name != old.Name || q.Share != old.Share {
				if err := s.checkScopeRoom(ctx, q); err != nil {
					return nil, s.fail(err)
				}
			}
			us, err := s.queryUsers(ctx, nil, &old)
			if err != nil {
				return nil, s.fail(err)
			}
			if q.Share != old.Share { // every follower must still see it
				var lost []QueryUser
				for _, u := range us {
					shared, owner := true, ""
					if u.Kind == "dashboard" {
						if d, err := s.obs2.monitors.Dashboard(ctx, u.ID); err == nil {
							shared, owner = d.Shared, d.OwnerID
						}
					}
					if s.covers(ctx, q, u.ProjectID, owner, shared) != nil {
						lost = append(lost, u)
					}
				}
				if len(lost) > 0 {
					vis, _ := s.queryUsers(ctx, p, &old)
					pb := problem(http.StatusConflict, "has_dependents", "Followers would lose it",
						fmt.Sprintf("“%s” is followed by %s, which could not see it once shared as %s. Keep the sharing, or stop them following it first (delete with detach=true detaches them all).", old.Name, usersText(hideFrom(vis, lost)), q.Share))
					pb.QueryUsers = hideFrom(vis, lost)
					return nil, pb
				}
			}
			if err := s.putSaved(ctx, q); err != nil {
				return nil, s.fail(err)
			}
			out := &sqPatchOut{}
			out.Body.Warnings = []string{}
			if q.Query != old.Query {
				out.Body.Warnings = append(out.Body.Warnings, s.follow(ctx, q, us, false)...)
			}
			if q.Share != old.Share {
				s.auditObs(ctx, "query.saved.share", "query", q.ID, q.Name, q.ProjectID, map[string]string{"from": old.Share, "to": q.Share})
				s.savedEvent(ctx, &old, "query.saved.deleted")
			}
			s.savedEvent(ctx, q, "query.saved.updated")
			vis, err := s.queryUsers(ctx, p, q)
			if err != nil {
				return nil, s.fail(err)
			}
			out.Body.Query, out.Body.Users = s.savedView(ctx, p, q), append([]QueryUser{}, vis...)
			return out, nil
		})

	type sqDeleteIn struct {
		QueryID string `path:"queryId"`
		Confirm string `query:"confirm" doc:"The saved query's name."`
		Detach  bool   `query:"detach" doc:"Stop dashboards and monitors following it; they keep its text."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-saved-query", Method: http.MethodDelete, Path: "/v1/queries/{queryId}", Tags: tags, DefaultStatus: 204,
		Summary: "Delete a saved query",
		Description: "Pass ?confirm=<name>. A query that dashboards or monitors follow answers 409 has_dependents listing them (queryUsers); with detach=true they stop following and keep the text. " +
			"One a release analysis follows is refused until the service's Release settings stop naming it."},
		func(ctx context.Context, in *sqDeleteIn) (*struct{}, error) {
			p, q, err := s.readSaved(ctx, in.QueryID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.canEditSaved(ctx, p, q); err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != q.Name {
				return nil, confirmRequired("Deleting saved query “"+q.Name+"”", "?confirm="+q.Name+" (the query's name)")
			}
			all, err := s.queryUsers(ctx, nil, q)
			if err != nil {
				return nil, s.fail(err)
			}
			vis, err := s.queryUsers(ctx, p, q)
			if err != nil {
				return nil, s.fail(err)
			}
			var releases []QueryUser
			for _, u := range vis {
				if u.Kind == "release" {
					releases = append(releases, u)
				}
			}
			switch {
			case len(releases) > 0:
				pb := problem(http.StatusConflict, "has_dependents", "A release analysis follows it",
					fmt.Sprintf("“%s” is read by the release analysis of %s each time a release runs. In each service's Release settings, replace the saved query with its text (or another query), then delete it.", q.Name, usersText(releases)))
				pb.QueryUsers = vis
				return nil, pb
			case len(all) > 0 && !in.Detach:
				pb := problem(http.StatusConflict, "has_dependents", "In use",
					fmt.Sprintf("“%s” is followed by %s. Delete with detach=true: they stop following it and keep its text.", q.Name, usersText(vis)))
				pb.QueryUsers = vis
				return nil, pb
			}
			if warns := s.follow(ctx, q, all, true); len(warns) > 0 {
				return nil, problem(http.StatusConflict, "detach_failed", "Some followers could not be detached",
					strings.Join(warns, "; ")+". Nothing was deleted; fix them and try again.")
			}
			if err := s.st.DeleteRecord(ctx, queries.KindSaved, q.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "query.saved.deleted", "query", q.ID, q.Name, q.ProjectID, map[string]any{"share": q.Share, "detached": len(all)})
			s.savedEvent(ctx, q, "query.saved.deleted")
			return nil, nil
		})

	type sqImportIn struct {
		Body SavedQueryImport
	}
	type sqImportOut struct {
		Body SavedQueryImported
	}
	huma.Register(s.api, huma.Operation{OperationID: "import-saved-queries", Method: http.MethodPost, Path: "/v1/queries/import", Tags: tags,
		Summary:     "Import queries saved in a browser",
		Description: "Saves each as a private query. A text you already saved privately, or twice in one import, is skipped, so importing again adds nothing; one that cannot run is skipped with why."},
		func(ctx context.Context, in *sqImportIn) (*sqImportOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.queriesOff(pr.ID); err != nil {
				return nil, err
			}
			recs, err := s.records(ctx, store.RecordFilter{Kind: queries.KindSaved, Scope: "user", ScopeIDs: []string{p.UserID()}})
			if err != nil {
				return nil, s.fail(err)
			}
			have, names := map[string]bool{}, map[string]bool{}
			for _, r := range recs {
				if q, err := decodeSaved(r); err == nil {
					have[strings.TrimSpace(q.Query)], names[strings.ToLower(q.Name)] = true, true
				}
			}
			out := &sqImportOut{}
			out.Body.Created, out.Body.Skipped = []queries.SavedQuery{}, []SkippedQuery{}
			max := queries.SetSavedMax.Get(s.cfg, config.Instance)
			for _, it := range in.Body.Items {
				text := strings.TrimSpace(it.Query)
				if have[text] {
					out.Body.Skipped = append(out.Body.Skipped, SkippedQuery{Query: it.Query, Why: "already saved"})
					continue
				}
				if len(recs)+len(out.Body.Created) >= max {
					out.Body.Skipped = append(out.Body.Skipped, SkippedQuery{Query: it.Query, Why: fmt.Sprintf("you have %d saved queries, the limit (queries.saved.max)", max)})
					continue
				}
				name := strings.TrimSpace(it.Title)
				if name == "" {
					name = text
				}
				name = string([]rune(name)[:min(len([]rune(name)), 110)])
				for i := 2; names[strings.ToLower(name)]; i++ {
					name = fmt.Sprintf("%s (%d)", strings.TrimSuffix(name, fmt.Sprintf(" (%d)", i-1)), i)
				}
				q := &queries.SavedQuery{ID: domain.NewID("qry"), Name: name, Query: text, Share: queries.SharePrivate, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID, OwnerID: p.UserID()}
				if err := queries.CheckSaved(q, queries.SetTextMax.Get(s.cfg, config.Instance)); err != nil {
					out.Body.Skipped = append(out.Body.Skipped, SkippedQuery{Query: it.Query, Why: err.Error()})
					continue
				}
				if err := s.checkSavedText(ctx, q); err != nil {
					out.Body.Skipped = append(out.Body.Skipped, SkippedQuery{Query: it.Query, Why: problemText(err)})
					continue
				}
				if err := s.putSaved(ctx, q); err != nil {
					return nil, s.fail(err)
				}
				have[text], names[strings.ToLower(name)] = true, true
				out.Body.Created = append(out.Body.Created, *q)
			}
			return out, nil
		})

	type sqRunIn struct {
		QueryID string `path:"queryId"`
		Body    SavedQueryRun
	}
	type sqRunOut struct {
		Body *ql.Result
	}
	huma.Register(s.api, huma.Operation{OperationID: "run-saved-query", Method: http.MethodPost, Path: "/v1/queries/{queryId}/run", Tags: tags,
		Summary:     "Run a saved query",
		Description: "Runs its text in a project with your own permissions there, exactly as POST /v1/projects/{id}/telemetry/query: an environment or service it names that you cannot see gives no data."},
		func(ctx context.Context, in *sqRunIn) (*sqRunOut, error) {
			_, q, err := s.readSaved(ctx, in.QueryID)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			if _, _, err := s.projectScope(ctx, authz.Read, b.ProjectID, b.Environment); err != nil {
				return nil, s.fail(err)
			}
			res, err := s.runQuery(ctx, b.ProjectID, "", QueryInput{Query: q.Query, Environment: b.Environment, Start: b.Start, End: b.End, Step: b.Step, Whole: b.Whole, Rows: b.Rows})
			if err != nil {
				return nil, err
			}
			return &sqRunOut{Body: res}, nil
		})
}

// saveNew checks and stores a new saved query.
func (s *Server) saveNew(ctx context.Context, p *auth.Principal, q *queries.SavedQuery) error {
	if err := queries.CheckSaved(q, queries.SetTextMax.Get(s.cfg, config.Instance)); err != nil {
		return savedProblem(err)
	}
	if err := s.canShare(ctx, p, q); err != nil {
		return err
	}
	if err := s.checkSavedText(ctx, q); err != nil {
		return s.fail(err)
	}
	if err := s.checkScopeRoom(ctx, q); err != nil {
		return s.fail(err)
	}
	if err := s.putSaved(ctx, q); err != nil {
		return s.fail(err)
	}
	if q.Share != queries.SharePrivate {
		s.auditObs(ctx, "query.saved.share", "query", q.ID, q.Name, q.ProjectID, map[string]string{"to": q.Share})
	}
	s.savedEvent(ctx, q, "query.saved.created")
	return nil
}

// hideFrom keeps the visible form (names hidden as the viewer must see them) of the users in want.
func hideFrom(vis, want []QueryUser) []QueryUser {
	out := []QueryUser{}
	for _, v := range vis {
		if slices.ContainsFunc(want, func(w QueryUser) bool { return w.Kind == v.Kind && w.ID == v.ID }) {
			out = append(out, v)
		}
	}
	return out
}

func savedProblem(err error) error {
	var pb *queries.Problem
	if errors.As(err, &pb) {
		return problem(http.StatusUnprocessableEntity, "invalid", pb.What, pb.Why+". "+pb.Fix)
	}
	return err
}

// ---- log-based metrics ----

// LogMetricView is a metric and how it is counting.
type LogMetricView struct {
	queries.LogMetric
	Stored string                  `json:"stored" doc:"The name in the metrics store: query it with metric <stored>."`
	Status queries.LogMetricStatus `json:"status"`
}

// LogMetricInput creates or changes a log-based metric.
type LogMetricInput struct {
	Name        string   `json:"name,omitempty" doc:"Required to create; cannot change (series are stored by name)."`
	Description string   `json:"description,omitempty" maxLength:"1000"`
	Query       string   `json:"query" minLength:"1" doc:"logs{…} or http{…}: a source and a filter only."`
	Field       string   `json:"field,omitempty" doc:"Empty: count lines. Otherwise sum this numeric field."`
	Labels      []string `json:"labels,omitempty" doc:"Up to queries.metrics.max_labels fields to split by (environment is always a label)."`
	SavedQuery  string   `json:"savedQuery,omitempty" doc:"The saved query it was made from, if any."`
}

// LogMetricPreviewInput is a metric to preview.
type LogMetricPreviewInput struct {
	Query       string   `json:"query" minLength:"1"`
	Field       string   `json:"field,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Environment string   `json:"environment,omitempty"`
}

// LogMetricPreview is what a metric would have counted, read from the logs.
type LogMetricPreview struct {
	Query     string     `json:"query" doc:"The query the preview ran over the logs."`
	Series    int        `json:"series" doc:"Label combinations in the range (environment included)."`
	MaxSeries int        `json:"maxSeries" doc:"queries.metrics.max_series: past it, new combinations go to (other)."`
	RangeMs   int64      `json:"rangeMs" doc:"How far back it read (queries.metrics.preview_range)."`
	Result    *ql.Result `json:"result"`
}

func decodeMetric(r *store.Record) (*queries.LogMetric, error) {
	var m queries.LogMetric
	if err := json.Unmarshal(r.Data, &m); err != nil {
		return nil, err
	}
	m.ID, m.ProjectID, m.CreatedAt, m.UpdatedAt = r.ID, r.ScopeID, r.CreatedAt, r.UpdatedAt
	if m.Labels == nil {
		m.Labels = []string{}
	}
	if m.Changes == nil {
		m.Changes = []queries.LogMetricChange{}
	}
	return &m, nil
}

// allLogMetrics lists one project's metrics, or every project's ("").
func (s *Server) allLogMetrics(ctx context.Context, projectID string) ([]*queries.LogMetric, error) {
	f := store.RecordFilter{Kind: queries.KindMetric, Scope: "project"}
	if projectID != "" {
		f.ScopeIDs = []string{projectID}
	}
	recs, err := s.records(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]*queries.LogMetric, 0, len(recs))
	for _, r := range recs {
		if m, err := decodeMetric(r); err == nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *Server) metricView(m *queries.LogMetric) LogMetricView {
	v := LogMetricView{LogMetric: *m, Stored: m.Stored()}
	if st, ok := s.qs().eng.Status(m.ID); ok {
		v.Status = st
	}
	return v
}

// checkMetric checks a definition in its project: the filter, field and labels.
func (s *Server) checkMetric(ctx context.Context, m *queries.LogMetric) error {
	ch := flagsChain(m.ProjectID)
	if max := queries.SetMaxLabels.Get(s.cfg, ch); len(m.Labels) > max {
		return problem(http.StatusUnprocessableEntity, "invalid", "Too many labels",
			fmt.Sprintf("%d labels; a log-based metric has at most %d (setting queries.metrics.max_labels), because each label multiplies its series. Keep the ones you chart by, or raise queries.metrics.max_labels.", len(m.Labels), max))
	}
	seen := map[string]bool{"project": true, "environment": true}
	for i, l := range m.Labels {
		l = strings.TrimSpace(l)
		m.Labels[i] = l
		n := ql.LabelName(l)
		if seen[n] {
			why := "it is already a label of this metric"
			if n == "project" || n == "environment" {
				why = "every log-based metric is already split by environment (and project)"
			}
			return problem(http.StatusUnprocessableEntity, "invalid", "Label "+l+" repeats", why+". Remove it from the labels.")
		}
		seen[n] = true
	}
	m.Field = strings.TrimSpace(m.Field)
	o, err := s.qlOptions(ctx, m.ProjectID, "", nil)
	if err != nil {
		return err
	}
	if _, err := ql.CompileLine(m.Query, m.Field, m.Labels, o); err != nil {
		var qe *ql.Error
		if errors.As(err, &qe) {
			return queryProblem(qe)
		}
		return err
	}
	return nil
}

func (s *Server) putMetric(ctx context.Context, m *queries.LogMetric) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	r := &store.Record{Kind: queries.KindMetric, ID: m.ID, Scope: "project", ScopeID: m.ProjectID, Data: data, CreatedAt: m.CreatedAt}
	if err := s.st.PutRecord(ctx, r); err != nil {
		return err
	}
	m.CreatedAt, m.UpdatedAt = r.CreatedAt, r.UpdatedAt
	return nil
}

func (s *Server) metricIn(ctx context.Context, projectID, id string) (*queries.LogMetric, error) {
	r, err := s.st.GetRecord(ctx, queries.KindMetric, id)
	if err == nil && r.ScopeID != projectID {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(http.StatusNotFound, "not_found", "Log-based metric not found", "metric "+id+" is not in this project. List them with GET /v1/projects/"+projectID+"/log-metrics.")
	}
	if err != nil {
		return nil, err
	}
	return decodeMetric(r)
}

func (s *Server) metricScope(ctx context.Context, act authz.Action, projectID string) error {
	if _, _, err := s.projectScope(ctx, act, projectID, ""); err != nil {
		return s.fail(err)
	}
	return s.queriesOff(projectID)
}

func (s *Server) registerLogMetrics() {
	tags := []string{"Saved queries"}
	type lmProjectIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	type lmListOut struct {
		Body LogMetricList
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-log-metrics", Method: http.MethodGet, Path: "/v1/projects/{id}/log-metrics", Tags: tags,
		Summary: "List log-based metrics", Description: "Each with how it is counting since Kild started: lines, invalid values, lines not counted again after a restart, series and whether it is capped."},
		func(ctx context.Context, in *lmProjectIn) (*lmListOut, error) {
			if err := s.metricScope(ctx, authz.Read, in.ID); err != nil {
				return nil, err
			}
			ms, err := s.allLogMetrics(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			sort.Slice(ms, func(i, j int) bool { return ms[i].Name < ms[j].Name })
			out := &lmListOut{}
			out.Body.Metrics = []LogMetricView{}
			for _, m := range ms {
				out.Body.Metrics = append(out.Body.Metrics, s.metricView(m))
			}
			return out, nil
		})

	type lmCreateIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body LogMetricInput
	}
	type lmOneOut struct {
		Body LogMetricView
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-log-metric", Method: http.MethodPost, Path: "/v1/projects/{id}/log-metrics", Tags: tags, DefaultStatus: 201,
		Summary: "Create a log-based metric",
		Description: "Counts matching lines (or sums a numeric field) per queries.metrics.interval into kild_log_<name>, split by environment and up to queries.metrics.max_labels labels, from now on: nothing is backfilled (POST …/log-metrics/preview reads the past without storing). " +
			"The query is a source and a filter; a rollup, stage or arithmetic answers 422 naming the part. Names of built-in metrics are refused. Needs edit permission."},
		func(ctx context.Context, in *lmCreateIn) (*lmOneOut, error) {
			if err := s.metricScope(ctx, authz.Edit, in.ID); err != nil {
				return nil, err
			}
			b := in.Body
			if err := queries.CheckMetricName(b.Name); err != nil {
				return nil, savedProblem(err)
			}
			existing, err := s.allLogMetrics(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, x := range existing {
				if x.Name == b.Name {
					return nil, problem(http.StatusConflict, "conflict", "Name taken",
						"this project already has a log-based metric called "+b.Name+". Pick another name, or edit that one.")
				}
			}
			if max := queries.SetMetricsMax.Get(s.cfg, flagsChain(in.ID)); len(existing) >= max {
				return nil, problem(http.StatusConflict, "limit_reached", "Too many log-based metrics",
					fmt.Sprintf("this project has %d log-based metrics, the limit (setting queries.metrics.max): each one is checked against every line. Delete one, or raise queries.metrics.max.", max))
			}
			m := &queries.LogMetric{ID: domain.NewID("lgm"), ProjectID: in.ID, Name: b.Name, Description: b.Description, Query: strings.TrimSpace(b.Query),
				Field: b.Field, Labels: append([]string{}, b.Labels...), SavedQuery: b.SavedQuery, Changes: []queries.LogMetricChange{}, CreatedBy: store.Actor(ctx)}
			if p, err := me(ctx); err == nil {
				m.CreatedBy = p.UserID()
			}
			if err := s.checkMetric(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			if err := s.putMetric(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "query.metric.created", "log_metric", m.ID, m.Name, in.ID, map[string]any{"query": m.Query, "field": m.Field, "labels": m.Labels})
			s.pokeLogMetrics()
			return &lmOneOut{Body: s.metricView(m)}, nil
		})

	type lmPatchIn struct {
		ID       string `path:"id" doc:"Project id."`
		MetricID string `path:"metricId"`
		Body     LogMetricInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-log-metric", Method: http.MethodPatch, Path: "/v1/projects/{id}/log-metrics/{metricId}", Tags: tags,
		Summary:     "Change a log-based metric",
		Description: "Replaces the filter, field, labels and description. The series continue under the same name; the change is recorded in changes, so charts mark it. The name cannot change. Needs edit permission."},
		func(ctx context.Context, in *lmPatchIn) (*lmOneOut, error) {
			if err := s.metricScope(ctx, authz.Edit, in.ID); err != nil {
				return nil, err
			}
			m, err := s.metricIn(ctx, in.ID, in.MetricID)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			if b.Name != "" && b.Name != m.Name {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "The name cannot change",
					"series are stored under kild_log_"+m.Name+", so a new name would start new series and break charts and alerts on the old one. Create a new metric instead, then delete this one.")
			}
			old := *m
			m.Description, m.Query, m.Field, m.Labels = b.Description, strings.TrimSpace(b.Query), b.Field, append([]string{}, b.Labels...)
			if b.SavedQuery != "" {
				m.SavedQuery = b.SavedQuery
			}
			if err := s.checkMetric(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			if what := queries.Diff(&old, m); what != "" {
				by := store.Actor(ctx)
				if p, err := me(ctx); err == nil {
					by = p.UserID()
				}
				m.Changes = append(m.Changes, queries.LogMetricChange{At: time.Now().UTC(), By: by, What: what})
				if keep := queries.SetChangesKept.Get(s.cfg, config.Instance); len(m.Changes) > keep {
					m.Changes = m.Changes[len(m.Changes)-keep:]
				}
			}
			if err := s.putMetric(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "query.metric.updated", "log_metric", m.ID, m.Name, in.ID, map[string]any{"query": m.Query, "field": m.Field, "labels": m.Labels})
			s.pokeLogMetrics()
			return &lmOneOut{Body: s.metricView(m)}, nil
		})

	type lmDeleteIn struct {
		ID       string `path:"id" doc:"Project id."`
		MetricID string `path:"metricId"`
		Confirm  string `query:"confirm" doc:"The metric's name."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-log-metric", Method: http.MethodDelete, Path: "/v1/projects/{id}/log-metrics/{metricId}", Tags: tags, DefaultStatus: 204,
		Summary: "Delete a log-based metric", Description: "Pass ?confirm=<name>. Counting stops; points already stored stay until metrics retention removes them. Needs edit permission."},
		func(ctx context.Context, in *lmDeleteIn) (*struct{}, error) {
			if err := s.metricScope(ctx, authz.Edit, in.ID); err != nil {
				return nil, err
			}
			m, err := s.metricIn(ctx, in.ID, in.MetricID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != m.Name {
				return nil, confirmRequired("Deleting log-based metric “"+m.Name+"”", "?confirm="+m.Name+" (the metric's name)")
			}
			if err := s.st.DeleteRecord(ctx, queries.KindMetric, m.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "query.metric.deleted", "log_metric", m.ID, m.Name, in.ID, nil)
			s.pokeLogMetrics()
			return nil, nil
		})

	type lmPreviewIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body LogMetricPreviewInput
	}
	type lmPreviewOut struct {
		Body LogMetricPreview
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-log-metric", Method: http.MethodPost, Path: "/v1/projects/{id}/log-metrics/preview", Tags: tags,
		Summary:     "Preview a log-based metric",
		Description: "Reads the last queries.metrics.preview_range of logs as the metric would have counted them, grouped by its labels: the chart and how many series it makes. Stores nothing."},
		func(ctx context.Context, in *lmPreviewIn) (*lmPreviewOut, error) {
			if err := s.metricScope(ctx, authz.Read, in.ID); err != nil {
				return nil, err
			}
			b := in.Body
			m := &queries.LogMetric{ProjectID: in.ID, Query: strings.TrimSpace(b.Query), Field: b.Field, Labels: append([]string{}, b.Labels...)}
			if err := s.checkMetric(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			if line, err := ql.CompileLine(m.Query, "", nil, ql.Options{}); err == nil {
				m.Query = line.Query // without what a rollup cannot follow: a name, a comment, a ; at the end
			}
			q := previewQuery(m)
			rng := queries.SetPreviewRange.Get(s.cfg, config.Instance)
			now := time.Now()
			res, err := s.runQuery(ctx, in.ID, "", QueryInput{Query: q, Environment: b.Environment, Start: now.Add(-rng).UnixMilli(), End: now.UnixMilli()})
			if err != nil {
				return nil, err
			}
			out := &lmPreviewOut{}
			out.Body = LogMetricPreview{Query: q, Series: len(res.Series), MaxSeries: queries.SetMaxSeries.Get(s.cfg, flagsChain(in.ID)), RangeMs: rng.Milliseconds(), Result: res}
			return out, nil
		})
}

// previewQuery is the rollup a metric's definition stands for.
func previewQuery(m *queries.LogMetric) string {
	fn := "count"
	if m.Field != "" {
		fn = "sum(" + m.Field + ")"
	}
	return m.Query + " rollup " + fn + " by " + strings.Join(append([]string{"environment"}, m.Labels...), ", ")
}
