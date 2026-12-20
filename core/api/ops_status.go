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
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/statuspage"
	"github.com/lu2000luk/kild/core/store"
)

// The public status page (core/statuspage): off until an admin turns it on,
// then public. It shows only names and health, never URLs, domains, reasons
// or errors. Off means off for everyone: there is no signed-in preview.

var (
	setStatusEnabled = config.NewBool("statuspage.page.enabled", false,
		config.Desc("Status page", "Serve a public status page at statuspage.page.path that anyone can open without signing in. Off: the page and its JSON answer 404."))
	setStatusPath = config.NewString("statuspage.page.path", "/status",
		config.Desc("Address", "The path the page is served at; ?format=json gives the same data as JSON."))
	setStatusTitle = config.NewString("statuspage.page.title", "Status",
		config.Desc("Title", "The heading of the page and its browser tab."))
	setStatusNewServices = config.NewBool("statuspage.page.new_services", true,
		config.Desc("Enable new services on status page by default", "A service added to a shown environment appears on the page by itself. Off: it stays hidden until you pick it in Choose services. Turning this off keeps every service that is on the page now."))
	setStatusProdNames = config.NewString("statuspage.page.production_names", "production,prod", config.IsAdvanced(),
		config.Desc("Production environment names", "Comma-separated environment names whose services the page shows by default; protected environments count too. Choose services overrides this per environment."))
	setStatusComponents = config.NewBool("statuspage.page.show_components", true,
		config.Desc("Show platform components", "List the instance's running components (sources, builders, storage…) under Platform."))
	setStatusHistory = config.NewInt("statuspage.page.history_days", 14, config.UnitOf("days"), config.Range(0, 365),
		config.Desc("Resolved incidents shown", "How many days a resolved incident stays on the page."))
	setStatusCache = config.NewDuration("statuspage.page.cache_ttl", 15*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.IsAdvanced(),
		config.Desc("Cache", "How long the page reuses what it read, so heavy traffic does not reach the database. Incidents and service choices clear it at once."))
	setStatusRefresh = config.NewInt("statuspage.page.refresh_seconds", 60, config.UnitOf("s"), config.Range(0, 3600), config.IsAdvanced(),
		config.Desc("Auto-refresh", "The open page reloads itself this often. 0: never."))
)

// legacyStatusEnvs is the removed setting the service choices replaced (see statuspage.Legacy).
const legacyStatusEnvs = "statuspage.page.environments"

type statusCache struct {
	mu   sync.Mutex
	at   time.Time
	page *statuspage.Page
	sel  sync.Mutex // serialises read-modify-write of the selection record
	up   uptimeState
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
	p := &statuspage.Page{Schema: 2, Title: setStatusTitle.Get(s.cfg, config.Instance), Timezone: s.statusZone().String(),
		RefreshSeconds: setStatusRefresh.Get(s.cfg, config.Instance), UpdatedAt: time.Now(), Incidents: []statuspage.Incident{}, Items: []statuspage.Item{}}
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
	cat, err := s.statusCatalog(ctx) // four queries plus the selection record, whatever the size
	if err != nil {
		return nil, err
	}
	var shown []string
	for _, e := range cat.Environments {
		if e.Shown {
			shown = append(shown, e.ID)
		}
	}
	latest, err := s.st.LatestDeploymentsIn(ctx, shown) // one query for every environment
	if err != nil {
		return nil, err
	}
	for _, e := range cat.Environments {
		if !e.Shown {
			continue
		}
		for _, sv := range e.Services {
			d := latest[e.ID][sv.ID]
			if !sv.Shown || d == nil {
				continue // hidden, or never deployed
			}
			if h, ok := statuspage.FromDeployment(string(d.State)); ok {
				p.Items = append(p.Items, statuspage.Item{Key: sv.Key, Name: sv.Name, Group: e.ProjectName + " · " + e.Name, Kind: sv.Kind, Health: h})
			}
		}
	}
	// Kild's own components come last, under Platform (the owner, D188).
	if setStatusComponents.Get(s.cfg, config.Instance) && s.host != nil {
		snaps := s.host.List()
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].Name < snaps[j].Name })
		for _, c := range snaps {
			if h, ok := statuspage.FromComponent(string(c.State), c.Enabled); ok && !strings.HasSuffix(c.Component, "/fake") {
				p.Items = append(p.Items, statuspage.Item{Key: statuspage.Key("component", c.Name), Name: c.Name, Group: platformGroup, Kind: "component", Health: h})
			}
		}
	}
	p.Finish()
	s.attachUptime(p)
	return p, nil
}

// platformGroup is the group of Kild's own components on the page.
const platformGroup = "Platform"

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
		Description: "Anyone may read it while statuspage.page.enabled is on; while it is off it answers 404 for everyone. The HTML page is at statuspage.page.path.",
		Security:    public},
		func(ctx context.Context, _ *empty) (*struct{ Body *statuspage.Page }, error) {
			if !setStatusEnabled.Get(s.cfg, config.Instance) {
				return nil, problem(http.StatusNotFound, "status_page_off", "The status page is off", "An admin turns it on in Settings › Status page, or with `kild config set statuspage.page.enabled true`.")
			}
			p, err := s.cachedStatusPage(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *statuspage.Page }{p}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-status-page-services", Method: http.MethodGet, Path: "/v1/status-page/services", Tags: tags,
		Summary:     "Which services the status page lists (admins)",
		Description: "Every environment with its services and whether the page shows them: production environments and, while statuspage.page.new_services is on, their new services by default."},
		func(ctx context.Context, _ *empty) (*struct{ Body *statusChoices }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			cat, err := s.statusCatalog(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *statusChoices }{cat}, nil
		})

	type selectionIn struct {
		Body statuspage.Selection
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-status-page-services", Method: http.MethodPut, Path: "/v1/status-page/services", Tags: tags,
		Summary:     "Choose which services the status page lists (admins)",
		Description: "Replaces every choice. Environments missing from the body follow the production rule; services missing are new and follow statuspage.page.new_services, so send every service you showed the user."},
		func(ctx context.Context, in *selectionIn) (*struct{ Body *statusChoices }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if n := len(in.Body.Environments) + len(in.Body.Services); n > 100_000 {
				return nil, problem(http.StatusUnprocessableEntity, "too_many_choices", "Too many choices", fmt.Sprintf("The body names %d environments and services; the limit is 100000. Send only the ones this instance has.", n))
			}
			c := s.statusCache()
			c.sel.Lock()
			err := s.saveStatusSelection(ctx, in.Body)
			c.sel.Unlock()
			if err != nil {
				return nil, s.fail(err)
			}
			cat, err := s.statusCatalog(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *statusChoices }{cat}, nil
		})

	// Turning statuspage.page.new_services off pins every service on the page
	// now, so only services added later stay hidden.
	var newOn atomic.Bool
	newOn.Store(setStatusNewServices.Get(s.cfg, config.Instance))
	s.cfg.OnChange(func(_ config.Ref, key string) {
		if key != setStatusNewServices.Key {
			return
		}
		now := setStatusNewServices.Get(s.cfg, config.Instance)
		if newOn.Swap(now) && !now {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := s.pinStatusServices(ctx); err != nil {
					s.log.Error("status page: keeping the shown services", "err", err)
				}
			}()
		}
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

// statusChoices is every environment the page may list, for Choose services.
type statusChoices struct {
	Environments []statusChoiceEnv `json:"environments" doc:"Production first, then by project and environment name."`
	NewServices  bool              `json:"newServices" doc:"statuspage.page.new_services: whether services not chosen yet are shown."`
}

type statusChoiceEnv struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	ProjectID   string                `json:"projectId"`
	ProjectName string                `json:"projectName"`
	Production  bool                  `json:"production" doc:"Protected, or named in statuspage.page.production_names."`
	Shown       bool                  `json:"shown" doc:"The page lists this environment's shown services."`
	Services    []statusChoiceService `json:"services" doc:"By name. Never their URLs: the page does not show them."`
}

type statusChoiceService struct {
	ID     string `json:"id"`
	Key    string `json:"key" doc:"The item's key on the public page."`
	Name   string `json:"name"`
	Kind   string `json:"kind" enum:"service,database"`
	Shown  bool   `json:"shown" doc:"Listed while its environment is shown."`
	Chosen bool   `json:"chosen" doc:"An admin picked it; false: new, following statuspage.page.new_services."`
}

// statusCatalog reads every environment and its services with the choices
// applied: five queries whatever the number of projects (no N+1).
func (s *Server) statusCatalog(ctx context.Context) (*statusChoices, error) {
	projects, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(projects.Items))
	names := map[string]string{}
	for i, p := range projects.Items {
		ids[i], names[p.ID] = p.ID, p.Name
	}
	envs, err := s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	sel, err := s.statusSelection(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	newOn := setStatusNewServices.Get(s.cfg, config.Instance)
	prod := setStatusProdNames.Get(s.cfg, config.Instance)
	out := &statusChoices{Environments: []statusChoiceEnv{}, NewServices: newOn}
	for _, e := range envs {
		head := heads[e.ID]
		if head == nil || head.Document == nil {
			continue // deleted since it was listed
		}
		isProd := statuspage.IsProduction(e.Name, e.Protected, prod)
		ce := statusChoiceEnv{ID: e.ID, Name: e.Name, ProjectID: e.ProjectID, ProjectName: names[e.ProjectID], Production: isProd, Shown: sel.EnvShown(e.ID, isProd), Services: []statusChoiceService{}}
		for id, r := range head.Document.Resources {
			if r == nil || r.Kind != domain.KindService && r.Kind != domain.KindDatabase {
				continue
			}
			ce.Services = append(ce.Services, statusChoiceService{ID: id, Key: statuspage.Key("service", statuspage.ServiceKey(e.ID, id)), Name: r.Name, Kind: string(r.Kind), Shown: sel.ServiceShown(e.ID, id, newOn), Chosen: sel.Chosen(e.ID, id)})
		}
		sort.Slice(ce.Services, func(i, j int) bool { return ce.Services[i].Name < ce.Services[j].Name })
		out.Environments = append(out.Environments, ce)
	}
	sort.SliceStable(out.Environments, func(i, j int) bool {
		a, b := out.Environments[i], out.Environments[j]
		if a.Production != b.Production {
			return a.Production
		}
		if a.ProjectName != b.ProjectName {
			return a.ProjectName < b.ProjectName
		}
		return a.Name < b.Name
	})
	return out, nil
}

// statusSelection reads the stored choices; before any were saved, the removed
// statuspage.page.environments list (if one was set) stands in for them.
func (s *Server) statusSelection(ctx context.Context, envIDs []string) (statuspage.Selection, error) {
	var sel statuspage.Selection
	rec, err := s.st.GetRecord(ctx, statuspage.SelectionKind, statuspage.SelectionID)
	if err == nil {
		if err := json.Unmarshal(rec.Data, &sel); err != nil {
			return sel, fmt.Errorf("reading the status page's service choices: %w", err)
		}
		return sel, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return sel, err
	}
	rows, err := s.st.ListOverrides(ctx, []config.Ref{{Scope: config.ScopeInstance}})
	if err != nil {
		return sel, err
	}
	for _, o := range rows {
		var list string
		if o.Key == legacyStatusEnvs && json.Unmarshal(o.Value, &list) == nil {
			if legacy, ok := statuspage.Legacy(list, envIDs); ok {
				return legacy, nil
			}
		}
	}
	return sel, nil
}

func (s *Server) saveStatusSelection(ctx context.Context, sel statuspage.Selection) error {
	data, err := json.Marshal(sel)
	if err != nil {
		return err
	}
	if err := s.st.PutRecord(ctx, &store.Record{Kind: statuspage.SelectionKind, ID: statuspage.SelectionID, Scope: "instance", Data: data}); err != nil {
		return fmt.Errorf("saving the status page's service choices: %w", err)
	}
	s.dropStatusCache()
	return nil
}

// pinStatusServices records every service not chosen yet as shown, as it was
// while statuspage.page.new_services was on.
func (s *Server) pinStatusServices(ctx context.Context) error {
	c := s.statusCache()
	c.sel.Lock()
	defer c.sel.Unlock()
	cat, err := s.statusCatalog(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, len(cat.Environments))
	for i, e := range cat.Environments {
		ids[i] = e.ID
	}
	sel, err := s.statusSelection(ctx, ids)
	if err != nil {
		return err
	}
	if sel.Services == nil {
		sel.Services = map[string]bool{}
	}
	pinned := 0
	for _, e := range cat.Environments {
		for _, sv := range e.Services {
			if !sv.Chosen {
				sel.Services[statuspage.ServiceKey(e.ID, sv.ID)] = true
				pinned++
			}
		}
	}
	if pinned == 0 {
		return nil
	}
	return s.saveStatusSelection(ctx, sel)
}
