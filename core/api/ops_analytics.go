package api

// Router analytics (P3b, D202, D38; engine in core/analytics, files in
// core/projdb). This file wires the engine into the telemetry pipeline, the
// store's commit hook (deleted services, environments and projects), GeoIP,
// notifications and the live bus, and holds the API the Analytics tab,
// `kild analytics` and other apps use.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/analytics"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/store"
)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "analytics.problem", Group: "Insight", Title: "Analytics could not be saved",
		Description: "Hours of analytics were dropped after repeated failed writes, or a project's analytics file was damaged and replaced.", Severity: notify.Warning})
}

var setAnalyticsTop = config.NewInt("analytics.page.top", 10,
	config.Desc("Rows per analytics table", "Rows each table of the Analytics tab shows (paths, referrers, countries, status codes, user agents)."),
	config.Range(3, 100), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Analytics"))

// analyticsState is the per-project data files and the analytics engine.
type analyticsState struct {
	db      *projdb.Manager
	eng     *analytics.Engine
	deletes chan domain.Event // from the commit hook, handled off it
	tmp     string            // a test server's own directory, removed at shutdown
}

// analyticsConfigOf reads a resource's config.analytics (absent: zero, which means the defaults).
func analyticsConfigOf(r *domain.Resource) (analytics.Config, bool) {
	var s struct {
		Config struct {
			Analytics *analytics.Config `json:"analytics"`
		} `json:"config"`
	}
	if r == nil || len(r.Spec) == 0 || json.Unmarshal(r.Spec, &s) != nil || s.Config.Analytics == nil {
		return analytics.Config{}, false
	}
	return *s.Config.Analytics, true
}

func (s *Server) analyticsDefaults(ctx context.Context, projectID string) []string {
	return analytics.ParsePresets(analytics.SetDefaultPresets.Get(s.cfg, s.egressChain(ctx, projectID)))
}

func (s *Server) analyticsLimits(ctx context.Context, projectID string) analytics.Limits {
	c := config.Instance
	if projectID != "" {
		c = s.egressChain(ctx, projectID)
	}
	return analytics.Limits{MaxRules: analytics.SetMaxRules.Get(s.cfg, c), MaxRuleBytes: analytics.SetMaxRuleBytes.Get(s.cfg, config.Instance)}
}

// checkAnalyticsConfig refuses a config.analytics that would not compile (checkConfig).
func (s *Server) checkAnalyticsConfig(cfg map[string]any) error {
	raw, ok := cfg["analytics"]
	if !ok || raw == nil {
		return nil
	}
	var c analytics.Config
	if err := remarshal(raw, &c); err != nil {
		return fmt.Errorf("%w: config.analytics: %v. Write it as {\"exclude\": [{\"kind\": \"ua\", \"value\": \"bot\"}], \"presets\": [{\"id\": \"ai-crawlers\"}]}", store.ErrInvalid, err)
	}
	if errs := c.Validate(s.analyticsLimits(context.Background(), "")); len(errs) > 0 {
		return fmt.Errorf("%w: %s", store.ErrInvalid, strings.Join(errs, "; "))
	}
	return nil
}

// Edited in the Analytics tab, so the settings form does not show it.
var analyticsProp = x{"x-kild-impact": "none", "type": "object", "title": "Analytics",
	"description": "Which requests count in analytics: presets that keep known bots out, an exclude list and an always-count list (D38).",
	"properties": x{
		"count":       x{"type": "string", "enum": []string{"all-except-excluded", "only-allowlisted"}},
		"exclude":     x{"type": "array", "items": x{"type": "object"}},
		"alwaysCount": x{"type": "array", "items": x{"type": "object"}},
		"presets":     x{"type": "array", "items": x{"type": "object"}},
		"off":         x{"type": "boolean"},
	},
	"x-ui": x{"hidden": true, "docs": docs + "#analytics"}}

func init() { serviceSchema = withProps(serviceSchema, map[string]any{"analytics": analyticsProp}) }

func (s *Server) registerAnalytics() {
	a := &analyticsState{deletes: make(chan domain.Event, 1024)}
	dir := filepath.Join(s.dataDir, "appdata")
	if s.dataDir == "" { // tests without a data directory
		d, err := os.MkdirTemp("", "kild-appdata-")
		if err != nil {
			d = filepath.Join(os.TempDir(), "kild-appdata") // a failed write later says what is wrong
		}
		dir, a.tmp = d, d
	}
	a.db = projdb.New(projdb.Options{Dir: dir, Config: s.cfg, Log: s.log,
		OnQuarantine: func(project, name, moved string, cause error) {
			if s.workflowsDamaged(project, name, moved, cause) {
				return
			}
			go s.analyticsAlert(context.Background(), project, "A project data file was damaged and replaced",
				fmt.Sprintf("SQLite reported %s.db of this project corrupt (%v). Kild moved it to %s and started a fresh one, so %s counts again from now. Restore the moved file from a backup if you need its history (with Kild stopped, copy it back over the new one).", name, cause, moved, name))
		}})
	a.eng = analytics.New(analytics.Options{DB: a.db, Config: s.cfg, Log: s.log.With("area", "analytics"),
		Lookup: func(ctx context.Context, project, env, service string) (analytics.Config, []string, bool) {
			doc, _, err := s.index.state(ctx, env)
			if err != nil || doc == nil || doc.Resources[service] == nil {
				return analytics.Config{}, nil, false
			}
			c, _ := analyticsConfigOf(doc.Resources[service])
			return c, s.analyticsDefaults(ctx, project), true
		},
		Geo: s.analyticsGeo,
		Logs: func() (analytics.Logs, bool) {
			c, ok := s.telemetryClient()
			if !ok {
				return nil, false
			}
			return qlStore{c: c}, true
		},
		Alert: s.analyticsAlert,
		Flushed: func(project, env, service string) {
			if env != "" {
				s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicEnv(env), "analytics.updated", service, map[string]string{"service": service}))
			}
		}})
	a.eng.SetRecounted(func(project, env, service string, st *analytics.RecountState) {
		s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicEnv(env), "analytics.recount", service, map[string]any{"service": service, "recount": st}))
	})
	s.an = a
	if s.obs != nil && s.obs.pipe != nil {
		s.obs.pipe.Analytics = a.eng.Offer
	}
	s.st.AfterCommit(func(c store.Commit) { // never blocks: deletes are handled off the hook
		for _, e := range c.Events {
			if e.Kind == "project.deleted" || e.Kind == "resource.deleted" || e.Kind == "environment.deleted" {
				select {
				case a.deletes <- e:
				default:
					s.log.Warn("analytics: delete queue full; the rows of a deleted service stay until retention prunes them", "kind", e.Kind, "id", e.SubjectID)
				}
			}
		}
	})
	s.registerAnalyticsAPI()
}

func (s *Server) startAnalytics(ctx context.Context) {
	if s.an == nil {
		return
	}
	ran := make(chan struct{})
	go func() { s.an.eng.Run(ctx); close(ran) }()
	go func() {
		for {
			select {
			case <-ctx.Done():
				<-ran             // Run's last flush writes before the files close
				<-s.issues().done // and that of the errors (ops_issues.go)
				<-s.workflows().done
				_ = s.an.db.Close()
				if s.an.tmp != "" {
					_ = os.RemoveAll(s.an.tmp)
				}
				return
			case e := <-s.an.deletes:
				s.analyticsDelete(ctx, e)
			}
		}
	}()
}

// analyticsDelete drops a deleted service's, environment's or project's analytics.
func (s *Server) analyticsDelete(ctx context.Context, e domain.Event) {
	var err error
	switch e.Kind {
	case "project.deleted":
		if !strings.HasPrefix(e.Topic, "project.") {
			return // the workspace topic carries the same event
		}
		err = s.an.eng.DeleteProject(ctx, e.SubjectID)
	case "resource.deleted", "environment.deleted":
		env := strings.TrimPrefix(e.Topic, "env.")
		if env == e.Topic {
			return
		}
		project := s.projectOf(ctx, env)
		if project == "" {
			return // the project is gone too: its file goes with project.deleted
		}
		switch {
		case e.Kind == "environment.deleted":
			err = s.an.eng.DeleteEnvironment(ctx, project, env)
		case !s.mayReturn(ctx, env, e.SubjectID): // D379
			err = s.an.eng.DeleteService(ctx, project, e.SubjectID)
		}
	}
	if err != nil {
		s.log.Warn("analytics: removing a deleted "+strings.TrimSuffix(e.Kind, ".deleted")+"'s rows failed; retention prunes them later", "id", e.SubjectID, "err", err)
	}
}

func (s *Server) analyticsGeo() (country, asn *geoip.DB) {
	if p := edge.GeoIPPath(s.cfg); p != "" {
		country = geoip.Shared(p, gate.GeoIPReload).DB()
	}
	ap := edge.SetGeoIPASNPath.Get(s.cfg, config.Instance)
	if ap == "" && edge.GeoIPDownloaded != nil {
		ap = edge.GeoIPDownloaded("asn")
	}
	if ap != "" {
		asn = geoip.Shared(ap, gate.GeoIPReload).DB()
	}
	return country, asn
}

func (s *Server) analyticsAlert(ctx context.Context, project, title, body string) {
	_ = lazyNotify{s}.Send(ctx, notify.Notification{Event: "analytics.problem", Severity: notify.Warning, ProjectID: project, Title: title, Body: body,
		DedupKey: "analytics:" + project + ":" + title})
}

// AnalyticsView is the Analytics tab in one answer.
type AnalyticsView struct {
	*analytics.Page
	Status    analytics.Status `json:"status"`
	Config    analytics.Config `json:"config" doc:"The applied config.analytics (empty: the defaults)."`
	Enabled   bool             `json:"enabled" doc:"analytics.enabled for this project."`
	Retention int64            `json:"retentionDays"`
	GeoIPFix  string           `json:"geoipFix,omitempty" doc:"Without a country database: how to get one."`
}

type analyticsIn struct {
	ID       string `path:"id" doc:"Service (resource) id."`
	Range    string `query:"range" enum:"24h,7d,30d,90d,12m," default:"7d" doc:"The period up to now. Ignored when from and to are set."`
	From     string `query:"from" doc:"Start (RFC 3339), rounded down to the hour."`
	To       string `query:"to" doc:"End (RFC 3339, exclusive), rounded up to the hour."`
	TZOffset int    `query:"tz" minimum:"-840" maximum:"840" doc:"Minutes east of UTC: day steps start at your local midnight."`
}

// analyticsPeriod turns the query into hour-aligned bounds and a step (hours up to 7 days, else days).
func analyticsPeriod(in *analyticsIn, now time.Time) (analytics.PageQuery, error) {
	h := now.UTC().Truncate(time.Hour)
	q := analytics.PageQuery{TZOffset: in.TZOffset, To: h.Add(time.Hour)}
	if in.From != "" || in.To != "" {
		f, err1 := time.Parse(time.RFC3339, in.From)
		t, err2 := time.Parse(time.RFC3339, in.To)
		if err1 != nil || err2 != nil || !f.Before(t) {
			return q, problem(http.StatusUnprocessableEntity, "bad_period", "Not a period", "Give from and to as RFC 3339 times with from before to, e.g. from=2026-12-01T00:00:00Z&to=2026-12-08T00:00:00Z, or use range=7d.")
		}
		q.From, q.To = f.UTC().Truncate(time.Hour), t.UTC().Add(time.Hour-time.Nanosecond).Truncate(time.Hour)
		if q.To.Sub(q.From) > 400*24*time.Hour {
			return q, problem(http.StatusUnprocessableEntity, "bad_period", "Period too long", "Ask for at most 400 days at once.")
		}
	} else {
		d := map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour, "12m": 365 * 24 * time.Hour}[in.Range]
		if d == 0 {
			d = 7 * 24 * time.Hour
		}
		q.From = q.To.Add(-d)
	}
	q.Step = "hour"
	if q.To.Sub(q.From) > 7*24*time.Hour {
		q.Step = "day"
		off := time.Duration(in.TZOffset) * time.Minute // whole local days
		q.From = q.From.Add(off).Truncate(24 * time.Hour).Add(-off)
	}
	return q, nil
}

func (s *Server) registerAnalyticsAPI() {
	tags := []string{"Analytics"}
	fail := func(err error) error {
		switch {
		case errors.Is(err, analytics.ErrNoLogs):
			return problem(http.StatusConflict, "no_logs", "No HTTP logs to read", err.Error())
		case errors.Is(err, analytics.ErrRecountRunning):
			return problem(http.StatusConflict, "recount_running", "Already recounting", "A recount of this service is running; its progress shows in the Analytics tab. Wait for it to finish.")
		case errors.Is(err, projdb.ErrFull), errors.Is(err, projdb.ErrCorrupt):
			return problem(http.StatusInsufficientStorage, "analytics_storage", "Analytics storage problem", err.Error())
		}
		return s.fail(err)
	}
	service := func(ctx context.Context, act authz.Action, id string) (*domain.Environment, *domain.Project, *domain.Resource, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		e, pr, _, r, err := s.resource(ctx, p, act, id)
		return e, pr, r, err
	}

	huma.Register(s.api, huma.Operation{OperationID: "get-service-analytics", Method: http.MethodGet, Path: "/v1/services/{id}/analytics", Tags: tags,
		Summary: "A service's analytics",
		Description: "Every panel of the Analytics tab in one call: totals and the period before, the chart, the top paths, referrers, countries, status codes and user agents, " +
			"filtered traffic by preset or rule, the filters' setup and the last recount. Hours up to 7 days, days beyond. Live: analytics.updated and analytics.recount on env.<id>."},
		func(ctx context.Context, in *analyticsIn) (*struct{ Body *AnalyticsView }, error) {
			_, pr, r, err := service(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pq, err := analyticsPeriod(in, time.Now())
			if err != nil {
				return nil, err
			}
			pq.Top = setAnalyticsTop.Get(s.cfg, config.Instance)
			pg, err := s.an.eng.Page(ctx, pr.ID, in.ID, pq)
			if err != nil {
				return nil, fail(err)
			}
			c, _ := analyticsConfigOf(r)
			v := &AnalyticsView{Page: pg, Config: c, Status: s.an.eng.StatusOf(c, s.analyticsDefaults(ctx, pr.ID)),
				Enabled: analytics.SetEnabled.Get(s.cfg, s.egressChain(ctx, pr.ID)), Retention: int64(analytics.SetRetention.Get(s.cfg, config.Instance) / (24 * time.Hour))}
			if !v.Status.CountryDB {
				_, v.GeoIPFix = edge.GeoIPReady(s.cfg)
				if v.GeoIPFix == "" {
					v.GeoIPFix = "The country database could not be opened; check Settings › GeoIP."
				}
			}
			return &struct{ Body *AnalyticsView }{v}, nil
		})

	type analyticsPresetsOut struct {
		Presets  []analytics.Preset `json:"presets"`
		Defaults []string           `json:"defaults" doc:"analytics.filters.default_presets, for the project when one is given."`
		Address  string             `json:"yourAddress,omitempty" doc:"The caller's address as Kild sees it (for \"Exclude my visits\")."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-analytics-presets", Method: http.MethodGet, Path: "/v1/analytics/presets", Tags: tags,
		Summary: "Counting filter presets", Description: "The preset bundles shipped with this Kild (D38), at today's versions, and the default ones."},
		func(ctx context.Context, in *struct {
			Project string `query:"project" doc:"A project id: its defaults."`
		}) (*struct{ Body analyticsPresetsOut }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := analyticsPresetsOut{Presets: analytics.Presets(), Address: s.clientIP(requestFrom(ctx))}
			if in.Project != "" {
				if _, err := s.Authz.Project(ctx, p, authz.Read, in.Project); err != nil {
					return nil, s.fail(err)
				}
			}
			out.Defaults = s.analyticsDefaults(ctx, in.Project)
			return &struct{ Body analyticsPresetsOut }{out}, nil
		})

	type analyticsTestIn struct {
		ID   string `path:"id"`
		Body struct {
			UserAgent string            `json:"userAgent,omitempty"`
			Address   string            `json:"address,omitempty"`
			Config    *analytics.Config `json:"config,omitempty" doc:"Filters to try (the editor's draft). Absent: the applied ones."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-service-analytics", Method: http.MethodPost, Path: "/v1/services/{id}/analytics/test", Tags: tags,
		Summary: "Test the counting filters", Description: "Says whether a request with this user agent and address would count, and which preset or rule decides."},
		func(ctx context.Context, in *analyticsTestIn) (*struct{ Body analytics.TestResult }, error) {
			_, pr, r, err := service(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			c, _ := analyticsConfigOf(r)
			if in.Body.Config != nil {
				c = *in.Body.Config
			}
			return &struct{ Body analytics.TestResult }{s.an.eng.Test(c, s.analyticsDefaults(ctx, pr.ID), in.Body.UserAgent, in.Body.Address)}, nil
		})

	type analyticsPreviewIn struct {
		ID   string `path:"id"`
		Body struct {
			Config analytics.Config `json:"config" doc:"The filters to preview."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-service-analytics", Method: http.MethodPost, Path: "/v1/services/{id}/analytics/preview", Tags: tags,
		Summary:     "Preview a filter change",
		Description: "Runs the applied filters and the given ones on the newest raw HTTP lines of analytics.preview.window (at most analytics.preview.max_lines) and says what share each keeps out."},
		func(ctx context.Context, in *analyticsPreviewIn) (*struct{ Body *analytics.Preview }, error) {
			_, pr, r, err := service(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if errs := in.Body.Config.Validate(s.analyticsLimits(ctx, pr.ID)); len(errs) > 0 {
				return nil, problem(http.StatusUnprocessableEntity, "invalid_filters", "Filters not valid", strings.Join(errs, "; "))
			}
			c, _ := analyticsConfigOf(r)
			pv, err := s.an.eng.Preview(ctx, in.ID, c, in.Body.Config, s.analyticsDefaults(ctx, pr.ID))
			if err != nil {
				return nil, fail(err)
			}
			return &struct{ Body *analytics.Preview }{pv}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "recount-service-analytics", Method: http.MethodPost, Path: "/v1/services/{id}/analytics/recount", Tags: tags,
		Summary: "Recount from the raw logs",
		Description: "Rebuilds the service's hours with its applied filters, from the oldest whole hour the raw HTTP logs still hold up to the current hour (which keeps counting live). " +
			"Hours older than the logs keep their counts. Runs in the background; an interrupted recount resumes where it stopped. Live: analytics.recount on env.<id>."},
		func(ctx context.Context, in *idPath) (*struct{ Body *analytics.RecountState }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, err := service(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			st, err := s.an.eng.Recount(ctx, pr.ID, e.ID, in.ID, p.UserID())
			if err != nil {
				return nil, fail(err)
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "analytics.recount", TargetKind: "resource", TargetID: in.ID})
			return &struct{ Body *analytics.RecountState }{st}, nil
		})
}
