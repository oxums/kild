package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/statuspage"
	"github.com/lu2000luk/kild/core/store"
)

// The public status page (core/statuspage): off until an admin turns it on.
// It shows only names and health, never reasons, hosts or errors.

var (
	setStatusEnabled = config.NewBool("statuspage.page.enabled", false,
		config.Desc("Public status page", "Serve a status page anyone can open, without signing in, at statuspage.page.path."))
	setStatusPath = config.NewString("statuspage.page.path", "/status",
		config.Desc("Status page address", "The path the public status page is served at; ?format=json gives the same data as JSON."))
	setStatusTitle = config.NewString("statuspage.page.title", "Status",
		config.Desc("Status page title", "The heading of the public status page."))
	setStatusEnvs = config.NewString("statuspage.page.environments", "",
		config.Desc("Services shown", "Comma-separated environment ids whose services and databases are listed. Empty: none (only components and incidents)."))
	setStatusComponents = config.NewBool("statuspage.page.show_components", true,
		config.Desc("Show components", "List the instance's running components (sources, builders, storage…) on the status page."))
	setStatusHistory = config.NewInt("statuspage.page.history_days", 14, config.UnitOf("days"), config.Range(0, 365),
		config.Desc("Resolved incidents shown", "How many days resolved incidents stay on the page."))
	setStatusCache = config.NewDuration("statuspage.page.cache_ttl", 15*time.Second, config.UnitOf("ms"), config.Range(0, 600_000),
		config.Desc("Status page cache", "How long the public page reuses what it read, so heavy traffic does not reach the database."))
	setStatusRefresh = config.NewInt("statuspage.page.refresh_seconds", 60, config.UnitOf("s"), config.Range(0, 3600),
		config.Desc("Status page auto-refresh", "The page reloads itself this often. 0: never."))
)

type statusCache struct {
	mu   sync.Mutex
	at   time.Time
	page *statuspage.Page
}

func (s *Server) statusCache() *statusCache { return &s.statusPage }

// statusPageHandler serves the public page at statuspage.page.path; other paths pass through.
func (s *Server) statusPageHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := "/" + strings.Trim(setStatusPath.Get(s.cfg, config.Instance), "/")
		if r.Method != http.MethodGet && r.Method != http.MethodHead || strings.TrimRight(r.URL.Path, "/") != path || path == "/" ||
			strings.HasPrefix(path, "/v1/") || !setStatusEnabled.Get(s.cfg, config.Instance) {
			next.ServeHTTP(w, r)
			return
		}
		p, err := s.cachedStatusPage(r.Context())
		if err != nil {
			s.log.Error("status page", "err", err)
			writeProblem(w, http.StatusServiceUnavailable, "status_unavailable", "Status unavailable", "The status page could not be read. Try again in a moment.")
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=15")
		if r.URL.Query().Get("format") == "json" || strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(p)
			return
		}
		var buf bytes.Buffer
		if err := statuspage.Render(&buf, p, setStatusRefresh.Get(s.cfg, config.Instance)); err != nil {
			s.log.Error("status page render", "err", err)
			writeProblem(w, http.StatusInternalServerError, "internal", "Internal error", "The status page could not be drawn. It has been logged.")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(buf.Bytes())
	})
}

func (s *Server) cachedStatusPage(ctx context.Context) (*statuspage.Page, error) {
	c := s.statusCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.page != nil && time.Since(c.at) < setStatusCache.Get(s.cfg, config.Instance) {
		return c.page, nil
	}
	p, err := s.buildStatusPage(ctx)
	if err != nil {
		return nil, err
	}
	c.page, c.at = p, time.Now()
	return p, nil
}

func (s *Server) dropStatusCache() {
	c := s.statusCache()
	c.mu.Lock()
	c.page = nil
	c.mu.Unlock()
}

func (s *Server) buildStatusPage(ctx context.Context) (*statuspage.Page, error) {
	p := &statuspage.Page{Title: setStatusTitle.Get(s.cfg, config.Instance), UpdatedAt: time.Now(), Incidents: []statuspage.Incident{}, Items: []statuspage.Item{}}
	all, err := s.incidents(ctx)
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().AddDate(0, 0, -setStatusHistory.Get(s.cfg, config.Instance))
	for _, in := range all {
		if in.Status != statuspage.Resolved || in.ResolvedAt != nil && in.ResolvedAt.After(cutoff) {
			p.Incidents = append(p.Incidents, in)
		}
	}
	if setStatusComponents.Get(s.cfg, config.Instance) && s.host != nil {
		snaps := s.host.List()
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].Name < snaps[j].Name })
		for _, c := range snaps {
			if h, ok := statuspage.FromComponent(string(c.State), c.Enabled); ok && !strings.HasSuffix(c.Component, "/fake") {
				p.Items = append(p.Items, statuspage.Item{Name: c.Name, Group: "Platform", Health: h})
			}
		}
	}
	var envIDs []string
	for _, id := range strings.Split(setStatusEnvs.Get(s.cfg, config.Instance), ",") {
		if id = strings.TrimSpace(id); id != "" {
			envIDs = append(envIDs, id)
		}
	}
	if len(envIDs) > 0 {
		heads, err := s.st.HeadDocuments(ctx, envIDs) // one query for every environment
		if err != nil {
			return nil, err
		}
		for _, envID := range envIDs {
			head := heads[envID]
			if head == nil || head.Document == nil {
				continue // deleted since it was listed
			}
			group := envID
			if e, err := s.st.GetEnvironment(ctx, envID); err == nil {
				group = e.Name
				if pr, err := s.st.GetProject(ctx, e.ProjectID); err == nil {
					group = pr.Name + " · " + e.Name
				}
			}
			latest, err := s.st.LatestDeployments(ctx, envID)
			if err != nil {
				return nil, err
			}
			var rows []statuspage.Item
			for id, r := range head.Document.Resources {
				if r == nil || r.Kind != domain.KindService && r.Kind != domain.KindDatabase {
					continue
				}
				d := latest[id]
				if d == nil {
					continue // never deployed
				}
				if h, ok := statuspage.FromDeployment(string(d.State)); ok {
					rows = append(rows, statuspage.Item{Name: r.Name, Group: group, Health: h})
				}
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
			p.Items = append(p.Items, rows...)
		}
	}
	p.Finish()
	return p, nil
}

// incidents reads every incident, open ones first, then newest first.
func (s *Server) incidents(ctx context.Context) ([]statuspage.Incident, error) {
	var out []statuspage.Incident
	page := store.Page{Limit: 500}
	for {
		list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: statuspage.RecordKind, Newest: true}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			var in statuspage.Incident
			if json.Unmarshal(r.Data, &in) == nil {
				in.ID = r.ID
				out = append(out, in)
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	sort.SliceStable(out, func(i, j int) bool {
		oi, oj := out[i].Status != statuspage.Resolved, out[j].Status != statuspage.Resolved
		if oi != oj {
			return oi
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (s *Server) registerStatusPage() {
	tags := []string{"Status page"}
	admin := func(ctx context.Context) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	}

	huma.Register(s.api, huma.Operation{OperationID: "get-status-page", Method: http.MethodGet, Path: "/v1/status-page", Tags: tags,
		Summary:     "The public status page as JSON",
		Description: "Anyone may read it while statuspage.page.enabled is on; admins may always (a preview). The HTML page is at statuspage.page.path.",
		Security:    public},
		func(ctx context.Context, _ *empty) (*struct{ Body *statuspage.Page }, error) {
			if !setStatusEnabled.Get(s.cfg, config.Instance) && admin(ctx) != nil {
				return nil, problem(http.StatusNotFound, "status_page_off", "The status page is off", "An admin turns it on with statuspage.page.enabled (Settings › Status page).")
			}
			p, err := s.cachedStatusPage(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *statuspage.Page }{p}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-incidents", Method: http.MethodGet, Path: "/v1/status-page/incidents", Tags: tags,
		Summary: "Every incident (admins)"},
		func(ctx context.Context, _ *empty) (*struct{ Body []statuspage.Incident }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			all, err := s.incidents(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if all == nil {
				all = []statuspage.Incident{}
			}
			return &struct{ Body []statuspage.Incident }{all}, nil
		})

	type createIn struct {
		Body struct {
			Title  string `json:"title" minLength:"1" maxLength:"200"`
			Impact string `json:"impact" enum:"none,minor,major,critical" default:"minor"`
			Status string `json:"status,omitempty" enum:"investigating,identified,monitoring,resolved," doc:"Default investigating."`
			Body   string `json:"body" minLength:"1" maxLength:"5000" doc:"The first update: what is happening, in plain words."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-incident", Method: http.MethodPost, Path: "/v1/status-page/incidents", Tags: tags,
		Summary: "Open an incident (admins)"},
		func(ctx context.Context, in *createIn) (*struct{ Body statuspage.Incident }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			now := time.Now().UTC()
			inc := statuspage.Incident{Title: in.Body.Title, Impact: in.Body.Impact, Status: firstNonEmpty(in.Body.Status, statuspage.Investigating), CreatedAt: now}
			inc.Updates = []statuspage.Update{{At: now, Status: inc.Status, Body: in.Body.Body}}
			if inc.Status == statuspage.Resolved {
				inc.ResolvedAt = &now
			}
			if err := s.saveIncident(ctx, &inc); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body statuspage.Incident }{inc}, nil
		})

	type updateIn struct {
		ID   string `path:"id"`
		Body struct {
			Status string `json:"status" enum:"investigating,identified,monitoring,resolved"`
			Body   string `json:"body" minLength:"1" maxLength:"5000"`
			Impact string `json:"impact,omitempty" enum:"none,minor,major,critical," doc:"Change the impact; empty keeps it."`
			Title  string `json:"title,omitempty" maxLength:"200" doc:"Rename; empty keeps it."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-incident", Method: http.MethodPost, Path: "/v1/status-page/incidents/{id}/updates", Tags: tags,
		Summary: "Post an update on an incident (admins)", Description: "Status resolved closes it; it stays on the page for statuspage.page.history_days."},
		func(ctx context.Context, in *updateIn) (*struct{ Body statuspage.Incident }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			rec, err := s.st.GetRecord(ctx, statuspage.RecordKind, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var inc statuspage.Incident
			if err := json.Unmarshal(rec.Data, &inc); err != nil {
				return nil, s.fail(err)
			}
			inc.ID = rec.ID
			now := time.Now().UTC()
			inc.Status = in.Body.Status
			inc.Impact = firstNonEmpty(in.Body.Impact, inc.Impact)
			inc.Title = firstNonEmpty(in.Body.Title, inc.Title)
			inc.Updates = append([]statuspage.Update{{At: now, Status: in.Body.Status, Body: in.Body.Body}}, inc.Updates...)
			inc.ResolvedAt = nil
			if inc.Status == statuspage.Resolved {
				inc.ResolvedAt = &now
			}
			if err := s.saveIncident(ctx, &inc); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body statuspage.Incident }{inc}, nil
		})

	type idIn struct {
		ID string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-incident", Method: http.MethodDelete, Path: "/v1/status-page/incidents/{id}", Tags: tags,
		Summary: "Delete an incident (admins)", Description: "Removes it from the page and its history. To close one, post a resolved update instead."},
		func(ctx context.Context, in *idIn) (*struct{}, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.st.DeleteRecord(ctx, statuspage.RecordKind, in.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			s.dropStatusCache()
			return nil, nil
		})
}

func (s *Server) saveIncident(ctx context.Context, inc *statuspage.Incident) error {
	data, err := json.Marshal(inc)
	if err != nil {
		return err
	}
	r := &store.Record{Kind: statuspage.RecordKind, ID: inc.ID, Scope: "instance", Data: data}
	if err := s.st.PutRecord(ctx, r); err != nil {
		return fmt.Errorf("saving the incident: %w", err)
	}
	inc.ID = r.ID
	s.dropStatusCache()
	return nil
}
