// Package edge is the core's side of router rules, custom pages, maintenance
// mode and uploaded certificates (D62): it keeps the project-level state in
// records, adds everything to the route tables the deploy engine computes
// (deploy.DecorateRoutes) and warns before uploaded certificates expire.
//
// Where things live:
//   - rules and a service's own pages: the service's config (routerRules,
//     errorPages), so they are staged, diffed, rolled back, copied into PR
//     environments and written to the IaC file. They take effect when the
//     change is applied, without a redeploy (the router reads the head
//     revision, not the deployment snapshot);
//   - project default pages (record router.pages), maintenance (record
//     router.maintenance, by resource id: an instant switch, audited) and
//     certificates (record router.cert, the key sealed with the project's key).
package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/tracectx"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

var (
	scopes    = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)
	envScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

	SetMaxRules = config.NewInt("router.rules.max_per_service", 50,
		config.Desc("Router rules per service", "How many router rules one service may have."), config.Range(1, 500), scopes)
	SetMaxConditions = config.NewInt("router.rules.max_conditions", 20,
		config.Desc("Conditions per rule", "How many tests (groups included) one router rule may have."), config.Range(1, 200), scopes, config.IsAdvanced())
	SetMaxValues = config.NewInt("router.rules.max_values", 100,
		config.Desc("Values per list", "How many values an \"in list\" or address-range condition may have."), config.Range(1, 10_000), scopes, config.IsAdvanced())
	SetMaxBody = config.NewInt("router.rules.max_body_bytes", 64*1024,
		config.Desc("Rule response body size", "The largest body a block or respond rule may answer with."), config.UnitOf("B"), config.Range(0, 1<<20), scopes, config.IsAdvanced())
	SetMaxPattern = config.NewInt("router.rules.max_pattern", 512,
		config.Desc("Regular expression length", "The longest regular expression a rule may use."), config.Range(16, 8192), scopes, config.IsAdvanced())
	SetPagesMax = config.NewInt("router.pages.max_bytes", 64*1024,
		config.Desc("Custom page size", "The largest custom error or maintenance page (HTML). Larger assets belong at a URL."), config.UnitOf("B"), config.Range(1024, 1<<20), scopes)
	SetRetryAfter = config.NewInt("router.maintenance.retry_after", 300,
		config.Desc("Maintenance Retry-After", "Seconds sent in Retry-After (and shown on the page) while maintenance is on, unless the service sets its own."), config.UnitOf("s"), config.Range(0, 86400), scopes)
	SetMaxBypass = config.NewInt("router.maintenance.max_bypass", 50,
		config.Desc("Maintenance bypass entries", "How many addresses or ranges may skip a service's maintenance page."), config.Range(0, 1000), scopes, config.IsAdvanced())
	// Team bypass (D66). Also per environment: a staging environment can let the team through while production does not.
	SetAllowTeam = config.NewBool("router.maintenance.allow_team", false,
		config.Desc("Team members get through maintenance", "Whether people with access to a service can get past its maintenance page with a link from Kild (Open as team member), unless the service sets its own. Anyone holding a link gets through until maintenance is switched off."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	SetBypassTTL = config.NewDuration("router.maintenance.bypass_ttl", 12*time.Hour,
		config.Desc("Team link lifetime", "How long a browser that opened a team link keeps getting through maintenance (its cookie's Max-Age). Switching maintenance off and on again ends every link at once."),
		config.UnitOf("ms"), config.Range(60_000, 30*86_400_000), config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	SetDeployingRetry = config.NewInt("router.pages.deploying_retry", 5,
		config.Desc("Building and starting pages: retry every", "Seconds the building and starting pages ask clients to wait (Retry-After); the building page counts down from it and checks again at 0."), config.UnitOf("s"), config.Range(1, 3600), envScopes)
	// The building page (D86). Per environment too: a preview environment can turn it off while production keeps it.
	SetBuildingPage = config.NewBool("router.pages.building", true,
		config.Desc("Building page", "While a service has nothing serving and a deployment is on its way (queued, building, deploying), visitors of its domains get a page saying so that retries by itself, instead of an error. API clients get a 503 with Retry-After. A service can turn it on or off for itself in its Router tab."), envScopes)
	SetPagesAccent = config.NewColor("router.pages.accent", router.DefaultAccent,
		config.Desc("Router pages accent", "The colour of the countdown on Kild's router pages ({{accent}} in custom pages)."), envScopes, config.IsAdvanced())
	SetAutoRetry = config.NewBool("router.pages.auto_retry", true,
		config.Desc("Error pages retry by themselves", "Kild's not responding, starting, waking and maintenance pages count down and check again, and show the app as soon as it answers. Off: they stay until the visitor reloads. The building page always retries."), envScopes)
	SetErrorRetry = config.NewInt("router.pages.error_retry", 10,
		config.Desc("Not responding page: retry every", "Seconds the not responding page (502, 504) counts down before it checks again."), config.UnitOf("s"), config.Range(1, 3600), envScopes, config.IsAdvanced())
	SetFailedRetry = config.NewInt("router.pages.failed_retry", 0,
		config.Desc("Deploy failed page: retry every", "Seconds the deploy failed page counts down before it checks again (a new deploy then shows the building page). 0: no countdown; a failed deploy needs someone to deploy again."), config.UnitOf("s"), config.Range(0, 86400), envScopes, config.IsAdvanced())
	SetCrashedRetry = config.NewInt("router.pages.crashed_retry", 30,
		config.Desc("Crashed page: retry every", "Seconds the crashed page counts down before it checks again (a new deploy then shows the building page, a fixed service its app). 0: no countdown."), config.UnitOf("s"), config.Range(0, 86400), envScopes, config.IsAdvanced())
	SetPausedRetry = config.NewInt("router.pages.paused_retry", 30,
		config.Desc("Paused page: retry every", "Seconds the paused page counts down before it checks again, so it shows the app soon after someone resumes it. 0: no countdown."), config.UnitOf("s"), config.Range(0, 86400), envScopes, config.IsAdvanced())
	SetBrowsersOnly = config.NewBool("router.pages.browsers_only", true,
		config.Desc("Pages for browsers only", "Kild's pages (built-in or custom) go only to browsers loading a page: a browser User-Agent that is no bot, crawler or HTTP library, and Accept naming text/html. Every other request gets what it would get with no page: the proxy's own error, or a plain 503 with Retry-After (JSON when it accepts JSON). Off: any request whose Accept names text/html gets the page."), envScopes)
	// Request tracing (D462).
	SetTracing = config.NewBool("router.tracing.enabled", false,
		config.Desc("Request tracing", "The router records a trace for every request to a service, with no change to its code. A service can turn it on or off for itself in its Router tab. Isolate functions trace themselves."), envScopes)
	SetTraceRatio = config.NewFloat("router.tracing.sample_ratio", 1, config.Range(0, 1), config.StepOf(0.01),
		config.Desc("Share of requests traced", "Chosen by trace id, so a trace is kept or dropped whole: 1 keeps all, 0.1 one in ten."), envScopes)
	SetCertWarnDays = config.NewString("router.certs.warn_days", "30,14,7,1",
		config.Desc("Certificate expiry warnings", "Days before an uploaded certificate expires at which its project is notified, comma-separated."), scopes)
	SetCertCheck = config.NewDuration("router.certs.check_interval", 6*time.Hour,
		config.Desc("Certificate expiry check", "How often uploaded certificates are checked for expiry."), config.UnitOf("ms"), config.Range(60_000, 86_400_000), config.In(config.ScopeInstance), config.IsAdvanced())
	SetMaxCerts = config.NewInt("router.certs.max_per_project", 100,
		config.Desc("Certificates per project", "How many uploaded certificates (and pending signing requests) a project may keep."), config.Range(1, 10_000), scopes)
	SetCertMaxBytes = config.NewInt("router.certs.max_bytes", 64*1024,
		config.Desc("Certificate upload size", "The largest certificate chain or key accepted (PEM)."), config.UnitOf("B"), config.Range(4096, 1<<20), config.In(config.ScopeInstance), config.IsAdvanced())
)

// Record kinds.
const (
	KindPages       = "router.pages"       // id = project id
	KindMaintenance = "router.maintenance" // id = resource id, scope project
	KindCert        = "router.cert"        // scope project
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "certificate.expiring", Group: "Networking", Title: "Uploaded certificate expiring", Description: "An uploaded certificate expires within router.certs.warn_days.", Severity: notify.Warning},
		{Name: "certificate.expired", Group: "Networking", Title: "Uploaded certificate expired", Description: "An uploaded certificate expired; its domains fall back to automatic certificates.", Severity: notify.Critical},
		{Name: "maintenance.changed", Group: "Networking", Title: "Maintenance mode changed", Description: "A service's maintenance mode was switched on, scheduled or off.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// Service is the core's router-edge state.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	notify *notify.Service
	log    *slog.Logger
	now    func() time.Time
}

// New builds the service. notify may be nil (no expiry warnings).
func New(st store.Store, cfg *config.Resolver, n *notify.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, notify: n, log: log.With("area", "router"), now: time.Now}
}

// ChainEnv is the settings chain instance → workspace → project →
// environment; empty ids are left out. Every router.* setting resolves
// through it, so a workspace value applies wherever the project and the
// environment leave the setting unset.
func ChainEnv(workspaceID, projectID, envID string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	for _, r := range []config.Ref{{Scope: config.ScopeWorkspace, ID: workspaceID}, {Scope: config.ScopeProject, ID: projectID}, {Scope: config.ScopeEnvironment, ID: envID}} {
		if r.ID != "" {
			c = append(c, r)
		}
	}
	return c
}

// chains returns a resolver of settings chains that reads each project's
// workspace once (one GetProject per project, for the caller's lifetime).
func (s *Service) chains(ctx context.Context) func(projectID, envID string) config.Chain {
	ws := map[string]string{}
	return func(projectID, envID string) config.Chain {
		w, ok := ws[projectID]
		if !ok && projectID != "" {
			if pr, err := s.st.GetProject(ctx, projectID); err == nil {
				w = pr.WorkspaceID
			} else {
				s.log.Warn("router settings: read project, workspace settings left out", "project", projectID, "err", err)
			}
			ws[projectID] = w
		}
		return ChainEnv(w, projectID, envID)
	}
}

// Chain is the settings chain of a project (and environment; either may be "").
func (s *Service) Chain(ctx context.Context, projectID, envID string) config.Chain {
	return s.chains(ctx)(projectID, envID)
}

// Limits are the rule limits for a project.
func (s *Service) Limits(c config.Chain) router.Limits {
	return router.Limits{MaxRules: SetMaxRules.Get(s.cfg, c), MaxConditions: SetMaxConditions.Get(s.cfg, c), MaxValues: SetMaxValues.Get(s.cfg, c),
		MaxBodyBytes: SetMaxBody.Get(s.cfg, c), MaxPattern: SetMaxPattern.Get(s.cfg, c)}
}

// ServiceConfig is the part of a service's config this package reads.
type ServiceConfig struct {
	Rules []router.Rule `json:"routerRules"`
	Pages router.Pages  `json:"errorPages"`
	// BuildingPage overrides router.pages.building for this service; absent: the setting.
	BuildingPage *bool `json:"buildingPage"`
	// Tracing overrides router.tracing.enabled for this service; absent: the setting.
	Tracing *bool `json:"tracing"`
	// MaxBodyBytes overrides router.body.max_bytes for this service (0: no limit of Kild's own); absent: the setting.
	MaxBodyBytes *int64 `json:"maxBodyBytes"`
}

// BuildingOn reports whether a service shows the building page: its own
// choice, else router.pages.building along c.
func (s *Service) BuildingOn(sc ServiceConfig, c config.Chain) bool {
	if sc.BuildingPage != nil {
		return *sc.BuildingPage
	}
	return SetBuildingPage.Get(s.cfg, c)
}

// tracing is how a route's requests are traced; nil: not at all. Streams of
// Kild's own are no requests, and an isolate function traces itself.
func (s *Service) tracing(rt *ingressv1.HttpRoute, sc ServiceConfig, c config.Chain) *ingressv1.Tracing {
	on := SetTracing.Get(s.cfg, c)
	if sc.Tracing != nil {
		on = *sc.Tracing
	}
	if !on || rt.CoreStream || rt.RequestHeaders[deploy.FunctionHeader] != "" {
		return nil
	}
	return &ingressv1.Tracing{SampleRatio: SetTraceRatio.Get(s.cfg, c),
		RequestHeaders:  tracectx.Names(telemetry.SetTraceRequestHeaders.Get(s.cfg, c)),
		ResponseHeaders: tracectx.Names(telemetry.SetTraceResponseHeaders.Get(s.cfg, c))}
}

// ConfigOf reads a resource's router config (empty on malformed specs, which
// staging refuses).
func ConfigOf(r *domain.Resource) ServiceConfig {
	var s struct {
		Config ServiceConfig `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s)
	}
	return s.Config
}

// ---- project pages ----

// ProjectPages are a project's default pages.
func (s *Service) ProjectPages(ctx context.Context, ops store.Ops, projectID string) (router.Pages, error) {
	var p router.Pages
	rec, err := ops.GetRecord(ctx, KindPages, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(rec.Data, &p)
}

// OfflinePages are the pages of a paused sandbox's exposed port (D126): the
// route keeps its host with no endpoints, and the router answers the
// project's offline page, else Kild's, with Retry-After so the browser
// checks again by itself. name fills {{service}}. cut: it runs, on a machine the
// router cannot reach, so the project's page about a paused one does not fit.
func (s *Service) OfflinePages(ctx context.Context, projectID, envID, name string, cut bool) *ingressv1.RoutePages {
	c := s.Chain(ctx, projectID, envID)
	p, err := s.ProjectPages(ctx, s.st, projectID)
	if err != nil {
		s.log.Warn("router: read project pages for an offline port", "project", projectID, "err", err)
	}
	p = p.Merge(router.BuiltinPages(SetAutoRetry.Get(s.cfg, c)))
	if cut {
		p.Offline = router.UnreachablePage(SetAutoRetry.Get(s.cfg, c))
	}
	retry := max(1, SetDeployingRetry.Get(s.cfg, c))
	return &ingressv1.RoutePages{DeployingHtml: router.Fill(p.Offline, name, retry, "offline", SetPagesAccent.Get(s.cfg, c)),
		RetryAfterSeconds: uint32(retry), AllClients: !SetBrowsersOnly.Get(s.cfg, c)}
}

// WakePage is the page the core itself gives a sleeping service's visitor
// (deploy.WakePage, D373), and the seconds until it loads again. While it wakes:
// the service's Waking page, else the project's, else Kild's with p.Text. Why a
// wake failed is always on Kild's page: theirs cannot say it.
func (s *Service) WakePage(ctx context.Context, projectID, envID, resID, name string, p activator.Page) (string, int) {
	c := s.Chain(ctx, projectID, envID)
	retry := max(1, SetDeployingRetry.Get(s.cfg, c))
	page := activator.KildPage(p, SetAutoRetry.Get(s.cfg, c))
	if p.Kind == activator.PageWaking {
		var own router.Pages
		if rev, err := s.st.GetRevision(ctx, envID, 0); err == nil {
			own = ConfigOf(rev.Document.Resources[resID]).Pages
		}
		project, err := s.ProjectPages(ctx, s.st, projectID)
		if err != nil {
			s.log.Warn("router: read project pages for a waking service", "project", projectID, "err", err)
		}
		if w := own.Merge(project).Waking; strings.TrimSpace(w) != "" {
			page = w
			if SetAutoRetry.Get(s.cfg, c) {
				page = router.Refreshing(page)
			}
		}
	}
	return router.Fill(page, name, retry, "starting", SetPagesAccent.Get(s.cfg, c)), retry
}

// SetProjectPages validates and saves a project's default pages.
func (s *Service) SetProjectPages(ctx context.Context, ops store.Ops, projectID string, p router.Pages) error {
	if err := router.ValidatePages(p, SetPagesMax.Get(s.cfg, s.Chain(ctx, projectID, ""))); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	data, _ := json.Marshal(p)
	return ops.PutRecord(ctx, &store.Record{Kind: KindPages, ID: projectID, Scope: "project", ScopeID: projectID, Data: data})
}

// ---- maintenance ----

// maintRecord is the stored maintenance setting: the API's fields plus the
// team-bypass secret, sealed with the project's key and never shown by the API
// (it would let anyone past the page; links are minted one at a time, audited).
type maintRecord struct {
	router.Maintenance
	Secret string `json:"secret,omitempty"`
}

func secretAD(resourceID string) string { return "router.maintenance:" + resourceID }

// TeamBypass is whether team members get through m: its own choice, else
// router.maintenance.allow_team under c.
func (s *Service) TeamBypass(m router.Maintenance, c config.Chain) bool {
	if m.AllowTeam != nil {
		return *m.AllowTeam
	}
	return SetAllowTeam.Get(s.cfg, c)
}

// BypassSecret opens a service's team-bypass secret ("" when maintenance is
// off or was switched on before team bypass existed: switch it off and on).
func (s *Service) BypassSecret(ctx context.Context, ops store.Ops, resourceID string) (string, error) {
	rec, err := ops.GetRecord(ctx, KindMaintenance, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var m maintRecord
	if err := json.Unmarshal(rec.Data, &m); err != nil || m.Secret == "" {
		return "", err
	}
	b, err := s.st.Sealer().Open(ctx, ops, secretAD(resourceID), m.Secret)
	if err != nil {
		return "", fmt.Errorf("open the team-bypass secret: %w", err)
	}
	return string(b), nil
}

// MaintenanceOf is a service's maintenance setting (off when never set).
func (s *Service) MaintenanceOf(ctx context.Context, ops store.Ops, resourceID string) (router.Maintenance, time.Time, error) {
	var m router.Maintenance
	rec, err := ops.GetRecord(ctx, KindMaintenance, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		return m, time.Time{}, nil
	}
	if err != nil {
		return m, time.Time{}, err
	}
	return m, rec.UpdatedAt, json.Unmarshal(rec.Data, &m)
}

// SetMaintenance validates and saves a service's maintenance setting.
func (s *Service) SetMaintenance(ctx context.Context, ops store.Ops, projectID, resourceID string, m router.Maintenance) error {
	if err := router.ValidateMaintenance(m, SetMaxBypass.Get(s.cfg, s.Chain(ctx, projectID, ""))); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	for i, b := range m.Bypass {
		m.Bypass[i] = router.NormalizeCIDR(b)
	}
	rec := maintRecord{Maintenance: m}
	if m.Enabled {
		// Kept while maintenance stays on (editing the message keeps links
		// working); a new one each time it is switched on (or on again after
		// its window ended), so old links die.
		var before maintRecord
		if old, err := ops.GetRecord(ctx, KindMaintenance, resourceID); err == nil {
			_ = json.Unmarshal(old.Data, &before)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rec.Secret = before.Secret
		if !before.Enabled || before.Secret == "" || before.EndsAt != nil && !s.now().Before(*before.EndsAt) {
			sealed, err := s.st.Sealer().Seal(ctx, ops, secrets.Project(projectID), secretAD(resourceID), []byte(router.NewBypassSecret()))
			if err != nil {
				return fmt.Errorf("seal the team-bypass secret: %w", err)
			}
			rec.Secret = sealed
		}
	}
	data, _ := json.Marshal(rec)
	return ops.PutRecord(ctx, &store.Record{Kind: KindMaintenance, ID: resourceID, Scope: "project", ScopeID: projectID, Data: data})
}

// ---- certificates ----

// Certificate is an uploaded certificate (or a pending signing request) as
// the API shows it: never the key.
type Certificate struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	router.CertInfo
	Pending  bool      `json:"pending,omitempty" doc:"A signing request waiting for its certificate."`
	CSR      string    `json:"csr,omitempty" doc:"The signing request (PEM), while pending."`
	Warnings []string  `json:"warnings,omitempty" doc:"What to know about it (not publicly trusted, root included)."`
	Created  time.Time `json:"createdAt"`
	Updated  time.Time `json:"updatedAt"`
	InUse    []string  `json:"inUse,omitempty" doc:"Hosts of this project's services it serves now."`
}

type certRecord struct {
	Certificate
	CertPEM string `json:"certPem,omitempty"`
	Key     string `json:"key"`              // sealed
	Warned  int    `json:"warned,omitempty"` // the smallest warn_days threshold already notified (0: none)
}

func keyAD(id string) string { return "router.cert:" + id }

func certOf(rec *store.Record) (*certRecord, error) {
	var c certRecord
	if err := json.Unmarshal(rec.Data, &c); err != nil {
		return nil, err
	}
	c.ID, c.ProjectID, c.Created, c.Updated = rec.ID, rec.ScopeID, rec.CreatedAt, rec.UpdatedAt
	return &c, nil
}

func (s *Service) listCerts(ctx context.Context, ops store.Ops, projectIDs []string) ([]*certRecord, error) {
	var out []*certRecord
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindCert, Scope: "project", ScopeIDs: projectIDs}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			c, err := certOf(r)
			if err != nil {
				s.log.Warn("unreadable certificate record", "id", r.ID, "err", err)
				continue
			}
			out = append(out, c)
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// Certificates lists a project's certificates, newest expiry first.
func (s *Service) Certificates(ctx context.Context, ops store.Ops, projectID string) ([]Certificate, error) {
	recs, err := s.listCerts(ctx, ops, []string{projectID})
	if err != nil {
		return nil, err
	}
	out := make([]Certificate, 0, len(recs))
	for _, c := range recs {
		out = append(out, c.Certificate)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].NotAfter.After(out[j].NotAfter) })
	return out, nil
}

// Certificate reads one certificate.
func (s *Service) Certificate(ctx context.Context, ops store.Ops, id string) (*Certificate, error) {
	rec, err := ops.GetRecord(ctx, KindCert, id)
	if err != nil {
		return nil, err
	}
	c, err := certOf(rec)
	if err != nil {
		return nil, err
	}
	return &c.Certificate, nil
}

func (s *Service) room(ctx context.Context, ops store.Ops, projectID string) error {
	recs, err := s.listCerts(ctx, ops, []string{projectID})
	if err != nil {
		return err
	}
	if max := SetMaxCerts.Get(s.cfg, s.Chain(ctx, projectID, "")); len(recs) >= max {
		return fmt.Errorf("%w: the project already keeps %d certificates (router.certs.max_per_project); delete expired or unused ones first", store.ErrInvalid, len(recs))
	}
	return nil
}

func (s *Service) checkSize(projectID string, vals ...string) error {
	max := SetCertMaxBytes.Get(s.cfg, config.Instance)
	for _, v := range vals {
		if len(v) > max {
			return fmt.Errorf("%w: the upload is %d bytes; at most %d (router.certs.max_bytes). Paste only the PEM text", store.ErrInvalid, len(v), max)
		}
	}
	return nil
}

// Upload validates and stores a certificate. With id it completes a pending
// signing request (keyPEM empty: the request's own key) or replaces a
// certificate (renewal) keeping its id.
func (s *Service) Upload(ctx context.Context, ops store.Ops, sealer secrets.Sealer, ks secrets.KeyStore, projectID, id, name, certPEM, keyPEM string) (*Certificate, error) {
	if err := s.checkSize(projectID, certPEM, keyPEM); err != nil {
		return nil, err
	}
	var prev *certRecord
	if id != "" {
		rec, err := ops.GetRecord(ctx, KindCert, id)
		if err != nil {
			return nil, err
		}
		if rec.ScopeID != projectID {
			return nil, store.ErrNotFound
		}
		if prev, err = certOf(rec); err != nil {
			return nil, err
		}
		if keyPEM == "" {
			k, err := sealer.Open(ctx, ks, keyAD(id), prev.Key)
			if err != nil {
				return nil, fmt.Errorf("open the stored key: %w", err)
			}
			keyPEM = string(k)
		}
	} else if err := s.room(ctx, ops, projectID); err != nil {
		return nil, err
	}
	info, warns, err := router.ParseBundle(certPEM, keyPEM, nil, s.now())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	rec := &store.Record{Kind: KindCert, ID: id, Scope: "project", ScopeID: projectID}
	c := certRecord{Certificate: Certificate{Name: strings.TrimSpace(name), CertInfo: *info, Warnings: warns}, CertPEM: strings.TrimSpace(certPEM) + "\n"}
	if c.Name == "" && prev != nil {
		c.Name = prev.Name
	}
	if c.Name == "" {
		c.Name = info.Hosts[0]
	}
	if rec.ID == "" {
		rec.ID = domain.NewID("cert")
	}
	if c.Key, err = sealer.Seal(ctx, ks, secrets.Project(projectID), keyAD(rec.ID), []byte(keyPEM)); err != nil {
		return nil, fmt.Errorf("seal the key: %w", err)
	}
	if rec.Data, err = json.Marshal(c); err != nil {
		return nil, err
	}
	if err := ops.PutRecord(ctx, rec); err != nil {
		return nil, err
	}
	c.ID, c.ProjectID = rec.ID, projectID
	return &c.Certificate, nil
}

// CreateCSR makes a key and signing request; the certificate is uploaded
// against it later.
func (s *Service) CreateCSR(ctx context.Context, ops store.Ops, sealer secrets.Sealer, ks secrets.KeyStore, projectID, name string, hosts []string, keyType string) (*Certificate, error) {
	if err := s.room(ctx, ops, projectID); err != nil {
		return nil, err
	}
	for _, h := range hosts {
		if !validName(h) {
			return nil, fmt.Errorf("%w: %q is not a host name; write it like app.example.com or *.example.com", store.ErrInvalid, h)
		}
	}
	keyPEM, csr, err := router.NewCSR(hosts, keyType)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	id := domain.NewID("cert")
	c := certRecord{Certificate: Certificate{Name: strings.TrimSpace(name), Pending: true, CSR: csr, CertInfo: router.CertInfo{Hosts: hosts}}}
	if c.Name == "" {
		c.Name = hosts[0]
	}
	if c.Key, err = sealer.Seal(ctx, ks, secrets.Project(projectID), keyAD(id), []byte(keyPEM)); err != nil {
		return nil, fmt.Errorf("seal the key: %w", err)
	}
	data, _ := json.Marshal(c)
	if err := ops.PutRecord(ctx, &store.Record{Kind: KindCert, ID: id, Scope: "project", ScopeID: projectID, Data: data}); err != nil {
		return nil, err
	}
	c.ID, c.ProjectID = id, projectID
	return &c.Certificate, nil
}

func validName(h string) bool {
	h = strings.TrimPrefix(h, "*.")
	if h == "" || len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" || len(l) > 63 || strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") {
			return false
		}
		for _, r := range l {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// Delete removes a certificate; its hosts fall back to automatic ones.
func (s *Service) Delete(ctx context.Context, ops store.Ops, id string) error {
	return ops.DeleteRecord(ctx, KindCert, id)
}

// ---- route tables ----

// ShareRoutes adds a route per live share link (set by the API from
// core/share), before Decorate fills rules, pages and gates.
var ShareRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, ups map[string][]*ingressv1.Endpoint)

// PreviewRoutes adds a route per static site deployment preview (set by the
// API from core/static, D308), filled like any route of the site.
var PreviewRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, ups map[string][]*ingressv1.Endpoint)

// TCPRoutes adds a route per TCP address on a host of its own (set by the
// API from core/tcphttp, D324). Such a route carries raw TCP to the core
// (HttpRoute.core_stream), so of the service's rules only the ones about who
// may connect apply (tcpRules), and pages, maintenance, captures and the
// router's own access and WAF checks do not: the core checks access.
var TCPRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta)

// tcpRules keeps the rules that decide who may connect: blocks, rate limits
// and challenges. The rest change HTTP requests and answers.
func tcpRules(rs []router.Rule) []router.Rule {
	return slices.DeleteFunc(slices.Clone(rs), func(r router.Rule) bool {
		return r.Then.Type != "block" && !slices.Contains(router.GateActions, r.Then.Type)
	})
}

// UpgradeGate is the rules and gate config an upgrade to a TCP address is
// checked with when no router did (the path form, on Kild's own address).
func (s *Service) UpgradeGate(ctx context.Context, routeID string, m deploy.RouteMeta, res *domain.Resource) ([]router.Rule, string) {
	c := s.Chain(ctx, m.ProjectID, m.EnvironmentID)
	sc := ConfigOf(res)
	sc.Rules = tcpRules(sc.Rules)
	if len(sc.Rules) == 0 {
		return nil, ""
	}
	var err error
	if sc.Rules, err = router.Usable(sc.Rules, nil); err != nil {
		s.log.Warn("router rules left out", "resource", m.ResourceID, "err", err)
	}
	raw, _ := json.Marshal(sc.Rules)
	rt := &ingressv1.HttpRoute{Id: routeID, ResourceId: m.ResourceID, RulesJson: string(raw), CoreStream: true}
	if g := s.gateRoute(ctx, rt, m, res, sc, c); g != nil {
		s.fillGates(ctx, []*gated{g})
	}
	rules, err := router.Parse([]byte(rt.RulesJson)) // gateRoute drops gate actions when the gate flag is off
	if err != nil {
		return nil, ""
	}
	return rules, rt.GateJson
}

// ManagedRules are rules Kild adds before a resource's own (a static site's
// proxies, core/static, D208); set at start, nil: none.
var ManagedRules func(r *domain.Resource) []router.Rule

// CaptureTarget is the rule target id the webhook inspector's managed rules route to.
const CaptureTarget = "kild-capture"

// Captures gives a route's webhook inspector rules (core/inspector, D210,
// D275): rules put before the service's own that route matching paths to
// CaptureTarget, and that target (the recording listener, with the
// service's endpoints behind it as backups). Set at start; nil: none.
var Captures func(ctx context.Context, rt *ingressv1.HttpRoute, m deploy.RouteMeta, r *domain.Resource) ([]router.Rule, *ingressv1.RuleTarget)

// Decorate adds rules, pages, maintenance and certificates to the tables
// (deploy.DecorateRoutes). It reads one head revision per environment and
// three record lists for all projects, whatever the number of routes.
func (s *Service) Decorate(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, ups map[string][]*ingressv1.Endpoint) {
	if ShareRoutes != nil { // share links' hosts, which then get rules, pages and gates like any route (core/share, D199)
		ShareRoutes(ctx, tables, meta, ups)
	}
	if PreviewRoutes != nil { // static sites' deployment previews: the site's rules, pages and gates (D308)
		PreviewRoutes(ctx, tables, meta, ups)
	}
	if TCPRoutes != nil {
		TCPRoutes(ctx, tables, meta)
	}
	envs, projects := map[string]*domain.Document{}, map[string]bool{}
	for _, m := range meta {
		envs[m.EnvironmentID] = nil
		projects[m.ProjectID] = true
	}
	for id := range envs {
		rev, err := s.st.GetRevision(ctx, id, 0)
		if err != nil {
			s.log.Warn("router rules: read environment", "environment", id, "err", err)
			continue
		}
		envs[id] = rev.Document
	}
	pids := make([]string, 0, len(projects))
	for id := range projects {
		pids = append(pids, id)
	}
	pages := map[string]router.Pages{}
	maint := map[string]maintRecord{}
	for _, kind := range []string{KindPages, KindMaintenance} {
		for page := (store.Page{Limit: 500}); len(pids) > 0; {
			list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "project", ScopeIDs: pids}, page)
			if err != nil {
				s.log.Warn("router: read "+kind, "err", err)
				break
			}
			for _, r := range list.Items {
				if kind == KindPages {
					var p router.Pages
					if json.Unmarshal(r.Data, &p) == nil {
						pages[r.ID] = p
					}
				} else {
					var m maintRecord
					if json.Unmarshal(r.Data, &m) == nil {
						maint[r.ID] = m
					}
				}
			}
			if list.Next == "" {
				break
			}
			page.After = list.Next
		}
	}
	var certs []*certRecord
	if len(pids) > 0 {
		var err error
		if certs, err = s.listCerts(ctx, s.st, pids); err != nil {
			s.log.Warn("router: read certificates", "err", err)
		}
	}
	now := s.now()
	builtin := map[bool]router.Pages{true: router.BuiltinPages(true), false: router.BuiltinPages(false)}
	chain := s.chains(ctx)
	var gates []*gated
	for _, t := range tables {
		for _, rt := range t.HttpRoutes {
			m, ok := meta[rt.ResourceId]
			if !ok {
				continue
			}
			c := chain(m.ProjectID, m.EnvironmentID)
			rt.NoServerTiming = !deploy.SetServerTiming.Get(s.cfg, c)
			var res *domain.Resource
			if doc := envs[m.EnvironmentID]; doc != nil {
				res = doc.Resources[rt.ResourceId]
			}
			sc := ConfigOf(res)
			rt.Tracing = s.tracing(rt, sc, c)
			if rt.CoreStream {
				sc.Rules = tcpRules(sc.Rules)
			} else if ManagedRules != nil {
				sc.Rules = append(ManagedRules(res), sc.Rules...)
			}
			var capture *ingressv1.RuleTarget
			if Captures != nil && !rt.CoreStream {
				var rs []router.Rule
				if rs, capture = Captures(ctx, rt, m, res); capture != nil {
					sc.Rules = append(rs, sc.Rules...)
				}
			}
			name := m.Name
			if res != nil {
				name = res.Name
			}
			// Rules: only targets in the same environment. One that does not run
			// now stays a target without endpoints, which the router answers with 502.
			services := map[string]bool{}
			if doc := envs[m.EnvironmentID]; doc != nil {
				for id := range doc.Resources {
					services[id] = id != rt.ResourceId
				}
			}
			for id, mm := range meta { // sandboxes and previews are not in the document
				if mm.EnvironmentID == m.EnvironmentID && id != rt.ResourceId && len(ups[id]) > 0 {
					services[id] = true
				}
			}
			if capture != nil {
				services[CaptureTarget] = true
			}
			if len(sc.Rules) > 0 {
				var err error
				if sc.Rules, err = router.Usable(sc.Rules, services); err != nil {
					s.log.Warn("router rules left out", "resource", rt.ResourceId, "err", err)
				}
				if len(sc.Rules) > 0 {
					raw, _ := json.Marshal(sc.Rules)
					rt.RulesJson = string(raw)
					for _, r := range sc.Rules {
						if r.Then.Type == "route" && !r.Disabled {
							if rt.RuleTargets == nil {
								rt.RuleTargets = map[string]*ingressv1.RuleTarget{}
							}
							rt.RuleTargets[r.Then.Service] = &ingressv1.RuleTarget{Endpoints: ups[r.Then.Service]}
						}
					}
					if capture != nil {
						rt.RuleTargets[CaptureTarget] = capture
					}
				}
			}
			if g := s.gateRoute(ctx, rt, m, res, sc, c); g != nil {
				gates = append(gates, g)
			}
			// Pages: the service's, else the project's, else Kild's.
			mt := maint[rt.ResourceId]
			retry := mt.RetryAfter
			if retry == 0 {
				retry = SetRetryAfter.Get(s.cfg, c)
			}
			auto := SetAutoRetry.Get(s.cfg, c)
			def := builtin[auto]
			failedRetry := SetFailedRetry.Get(s.cfg, c)
			def.Failed = builtin[auto && failedRetry > 0].Failed
			crashedRetry := SetCrashedRetry.Get(s.cfg, c)
			def.Crashed = builtin[auto && crashedRetry > 0].Crashed
			pausedRetry := SetPausedRetry.Get(s.cfg, c)
			def.Paused = builtin[auto && pausedRetry > 0].Paused
			p := sc.Pages.Merge(pages[m.ProjectID]).Merge(def)
			startRetry := max(1, SetDeployingRetry.Get(s.cfg, c))
			accent := SetPagesAccent.Get(s.cfg, c)
			fill := func(page string, retry int) string { return router.Fill(page, name, retry, string(m.Pending), accent) }
			// Each built-in page is ~15 KB (inline font and logo): a route
			// carries only the pages it can serve now, so tables stay small.
			// The not responding page can happen any time; the others follow
			// the state that is synced with the table anyway.
			rt.Pages = &ingressv1.RoutePages{UpstreamErrorHtml: fill(p.UpstreamError, max(1, SetErrorRetry.Get(s.cfg, c))), RetryAfterSeconds: uint32(startRetry),
				AllClients: !SetBrowsersOnly.Get(s.cfg, c)}
			if len(rt.Endpoints) == 0 || len(rt.RuleTargets) > 0 { // no endpoints here, or maybe at a rule's target
				rt.Pages.DeployingHtml = router.Fill(p.Deploying, name, startRetry, "starting", accent)
			}
			switch {
			case len(rt.Endpoints) > 0:
			case m.Paused:
				rt.Pages.FailedHtml, rt.Pages.FailedState = router.Fill(p.Paused, name, pausedRetry, "paused", accent), "paused"
			case m.Crashed:
				rt.Pages.FailedHtml, rt.Pages.FailedState = router.Fill(p.Crashed, name, crashedRetry, "crashed", accent), "crashed"
			case m.Failed:
				rt.Pages.FailedHtml = router.Fill(p.Failed, name, failedRetry, "failed", accent)
			}
			for _, e := range rt.Endpoints {
				if e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR {
					rt.Pages.WakingHtml = fill(p.Waking, startRetry)
					break
				}
			}
			if mt.Active(now) {
				rt.Pages.MaintenanceHtml = fill(p.Maintenance, retry)
			}
			// Building page: nothing serves and a deployment is on its way.
			if m.Pending != "" && len(rt.Endpoints) == 0 && !m.Paused && s.BuildingOn(sc, c) { // paused: a new deploy stays paused too
				rt.Pages.BuildingHtml = fill(p.Building, startRetry)
				rt.Pages.BuildingState = string(m.Pending)
			}
			if mt.Active(now) && !rt.CoreStream { // maintenance answers HTTP visitors; TCP ports stay as they are
				rt.Maintenance = &ingressv1.Maintenance{Active: true, BypassCidrs: mt.Bypass, RetryAfterSeconds: uint32(retry)}
				if mt.Secret != "" && s.TeamBypass(mt.Maintenance, c) {
					if sec, err := s.st.Sealer().Open(ctx, s.st, secretAD(rt.ResourceId), mt.Secret); err != nil {
						s.log.Warn("maintenance team bypass left out: open secret", "resource", rt.ResourceId, "err", err)
					} else {
						rt.Maintenance.BypassSecret = string(sec)
						rt.Maintenance.BypassCookieMaxAgeSeconds = uint32(SetBypassTTL.Get(s.cfg, c) / time.Second)
					}
				}
			}
			// Certificate: the project's uploaded one that covers most of the
			// route's hosts, the later expiry on a tie.
			if rt.GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_OFF {
				if best := pickCert(certs, m.ProjectID, rt.Hosts, now); best != nil {
					key, err := s.st.Sealer().Open(ctx, s.st, keyAD(best.ID), best.Key)
					if err != nil {
						s.log.Warn("uploaded certificate: open key", "certificate", best.ID, "err", err)
					} else {
						rt.Tls = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED, CertificateRef: best.ID, CertificatePem: best.CertPEM, PrivateKeyPem: string(key)}
					}
				}
			}
		}
	}
	s.fillGates(ctx, gates)
}

// pickCert chooses the certificate for a route's hosts. shortcut: one
// certificate per route (routers take one per route); hosts it does not cover
// keep automatic certificates in n/caddy. Upgrade when a route needs two.
func pickCert(certs []*certRecord, projectID string, hosts []string, now time.Time) *certRecord {
	var best *certRecord
	bestN := 0
	for _, c := range certs {
		if c.ProjectID != projectID || c.Pending || c.CertPEM == "" || !now.Before(c.NotAfter) {
			continue
		}
		n := 0
		for _, h := range hosts {
			if router.Covers(c.Hosts, h) {
				n++
			}
		}
		if n > bestN || n == bestN && n > 0 && c.NotAfter.After(best.NotAfter) {
			best, bestN = c, n
		}
	}
	return best
}

// InUse fills each certificate's hosts in use from the current tables.
func InUse(cs []Certificate, tables map[string]*ingressv1.RouteSnapshot) {
	for i := range cs {
		for _, t := range tables {
			for _, rt := range t.HttpRoutes {
				if rt.GetTls().GetCertificateRef() != cs[i].ID {
					continue
				}
				for _, h := range rt.Hosts {
					if router.Covers(cs[i].Hosts, h) && !slices.Contains(cs[i].InUse, h) {
						cs[i].InUse = append(cs[i].InUse, h)
					}
				}
			}
		}
	}
}

// ---- expiry ----

// warnDays parses router.certs.warn_days, largest first.
func warnDays(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(f)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

// Run checks uploaded certificates every router.certs.check_interval and
// notifies each threshold once (and once more when one expires).
func (s *Service) Run(ctx context.Context) {
	for {
		if err := s.CheckExpiry(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("certificate expiry check", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(SetCertCheck.Get(s.cfg, config.Instance)):
		}
	}
}

// CheckExpiry runs one expiry check.
func (s *Service) CheckExpiry(ctx context.Context) error {
	if s.notify == nil {
		return nil
	}
	certs, err := s.listCerts(ctx, s.st, nil)
	if err != nil {
		return err
	}
	now := s.now()
	chain := s.chains(ctx)
	for _, c := range certs {
		if c.Pending || c.NotAfter.IsZero() {
			continue
		}
		left := int(c.NotAfter.Sub(now).Hours() / 24)
		level := 0 // the smallest threshold reached; -1: expired
		if !now.Before(c.NotAfter) {
			level = -1
		} else {
			for _, d := range warnDays(SetCertWarnDays.Get(s.cfg, chain(c.ProjectID, ""))) {
				if left < d {
					level = d
				}
			}
		}
		if level == 0 || c.Warned != 0 && (level == -1 && c.Warned == -1 || level > 0 && c.Warned > 0 && c.Warned <= level) {
			continue
		}
		n := notify.Notification{Event: "certificate.expiring", Severity: notify.Warning, ProjectID: c.ProjectID, Link: "/p/" + c.ProjectID + "/settings/certificates",
			Title:    fmt.Sprintf("Certificate %s expires in %d days", c.Name, left),
			Body:     fmt.Sprintf("The uploaded certificate for %s expires on %s. Renew it with its issuer and upload the new one on the certificate (Replace keeps its id), or delete it to go back to automatic certificates.", strings.Join(c.Hosts, ", "), c.NotAfter.Format(time.DateOnly)),
			Fields:   map[string]string{"Expires": c.NotAfter.Format(time.RFC3339), "Issuer": c.Issuer},
			DedupKey: fmt.Sprintf("router.cert:%s:%d", c.ID, level)}
		if level == -1 {
			n.Event, n.Severity = "certificate.expired", notify.Critical
			n.Title = "Certificate " + c.Name + " expired"
			n.Body = fmt.Sprintf("The uploaded certificate for %s expired on %s, so Kild serves automatic certificates for those domains instead (where they can be issued). Upload a renewed one to switch back.", strings.Join(c.Hosts, ", "), c.NotAfter.Format(time.DateOnly))
		}
		if err := s.notify.Send(ctx, n); err != nil {
			s.log.Warn("certificate notification not sent", "certificate", c.ID, "err", err)
			continue
		}
		c.Warned = level
		data, _ := json.Marshal(c)
		if err := s.st.PutRecord(ctx, &store.Record{Kind: KindCert, ID: c.ID, Scope: "project", ScopeID: c.ProjectID, Data: data}); err != nil {
			return err
		}
	}
	return nil
}
