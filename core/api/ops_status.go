package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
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
		config.Desc("Show platform components", "List the instance's running components (sources, builders, storage…) last, in a folded Platform group. Choose which in Choose services."))
	setStatusHistory = config.NewInt("statuspage.page.history_days", 14, config.UnitOf("days"), config.Range(0, 365),
		config.Desc("Resolved incidents shown", "How many days a resolved incident stays on the page."))
	setStatusCache = config.NewDuration("statuspage.page.cache_ttl", 15*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.IsAdvanced(),
		config.Desc("Cache", "How long the page reuses what it read, so heavy traffic does not reach the database. Incidents and service choices clear it at once."))
	setStatusRefresh = config.NewInt("statuspage.page.refresh_seconds", 60, config.UnitOf("s"), config.Range(0, 3600), config.IsAdvanced(),
		config.Desc("Auto-refresh", "How often an open page checks for changes and updates only what changed, without reloading. 0: never."))

	// The page's look (D188).
	setStatusDescription = config.NewString("statuspage.page.description", "",
		config.Desc("Description", "One line for search results and link previews (Slack, iMessage). Empty: the current verdict."))
	setStatusLogo = config.NewString("statuspage.page.logo_url", "", config.CheckedBy(checkStatusURL(true)),
		config.Desc("Logo", "An https:// image URL or a path on this server, shown 24 px tall before the title. Empty: none."))
	setStatusHome = config.NewString("statuspage.page.home_url", "", config.CheckedBy(checkStatusURL(false)),
		config.Desc("Home link", "An https:// link in the page's header, for example your website. Empty: none."))
	setStatusHomeLabel = config.NewString("statuspage.page.home_label", "Home",
		config.Desc("Home link text", "The words of the home link."))
	setStatusAccent = config.NewColor("statuspage.page.accent", "#2f6fd6",
		config.Desc("Accent colour", "Links and focus rings. Dark mode uses a lighter mix of it."))
	setStatusTheme = config.NewEnum("statuspage.page.theme", "auto", []string{"auto", "light", "dark"},
		config.Desc("Theme", "Auto follows each visitor's system and shows a switch in the footer; light or dark fixes it."))
	setStatusCollapse = config.NewEnum("statuspage.page.collapse_groups", "platform", []string{"never", "platform", "operational"},
		config.Desc("Fold groups", "platform: the Platform group starts folded while it is all operational; operational: every all-operational group does; never: none. A group with a problem always starts open."))
	setStatusMotion = config.NewEnum("statuspage.page.motion", "full", []string{"full", "reduced", "off"}, config.IsAdvanced(),
		config.Desc("Motion", "Animations on the page. Visitors who ask their system for less motion always get reduced."))
	setStatusPoweredBy = config.NewBool("statuspage.page.show_powered_by", true,
		config.Desc("Show \"Powered by Kild\"", "A small credit in the footer."))
	setStatusIndexable = config.NewBool("statuspage.page.indexable", false, config.IsAdvanced(),
		config.Desc("Let search engines index it", "Off sends noindex, so the page stays out of search results."))
	setStatusEmbed = config.NewBool("statuspage.page.allow_embed", false, config.IsAdvanced(),
		config.Desc("Allow embedding", "Let other sites show the page in an iframe. Off blocks framing (clickjacking protection)."))
	setStatusLang = config.NewString("statuspage.page.lang", "en", config.IsAdvanced(),
		config.Desc("Language tag", "The page's lang attribute (en, it, de…), for screen readers and translation."))
	setStatusMaxWidth = config.NewInt("statuspage.page.max_width", 720, config.UnitOf("px"), config.Range(560, 960), config.IsAdvanced(),
		config.Desc("Column width", "The page's content width on wide screens."))
)

// checkStatusURL accepts https URLs (and, for images, a path on this server).
func checkStatusURL(pathOK bool) func(string) error {
	return func(v string) error {
		if v == "" || pathOK && strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") {
			return nil
		}
		u, err := url.Parse(v)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			if pathOK {
				return fmt.Errorf("%q is not an https:// URL or a path on this server: use https://example.com/logo.svg or /logo.svg", v)
			}
			return fmt.Errorf("%q is not an https:// URL: use for example https://example.com", v)
		}
		return nil
	}
}

// legacyStatusEnvs is the removed setting the service choices replaced (see statuspage.Legacy).
const legacyStatusEnvs = "statuspage.page.environments"

type statusCache struct {
	mu           sync.Mutex
	at           time.Time
	page         *statuspage.Page
	out          *statusOut // page rendered, for the public handler
	good         *statusOut // the last good rendering, served stale when a rebuild fails
	failAt       time.Time  // the last failed rebuild: wait before trying again
	sel          sync.Mutex // serialises read-modify-write of the selection record
	up           uptimeState
	statusExtras // subscriptions and the static copy (ops_status_publish.go)
}

// statusOut is one rendering in every format the handler serves, gzipped once.
type statusOut struct {
	page             *statuspage.Page
	html, htmlGz     []byte
	json, jsonGz     []byte
	etag, jetag, csp string
}

func (s *Server) statusCache() *statusCache { return &s.statusPage }

// statusPageHandler serves the public page at statuspage.page.path (HTML,
// ?format=json) and its font; other paths pass through, also while it is off.
func (s *Server) statusPageHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := "/" + strings.Trim(setStatusPath.Get(s.cfg, config.Instance), "/")
		at := strings.TrimRight(r.URL.Path, "/")
		if path != "/" && !strings.HasPrefix(path, "/v1/") && s.serveStatusLinks(w, r, path) {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead || at != path && at != path+"/cal-sans.woff2" || path == "/" ||
			strings.HasPrefix(path, "/v1/") || !setStatusEnabled.Get(s.cfg, config.Instance) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		if at != path { // the headline font: public, versioned in its URL, cached for a year
			h.Set("Content-Type", "font/woff2")
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
			h.Set("Access-Control-Allow-Origin", "*")
			_, _ = w.Write(statuspage.Font())
			return
		}
		out, stale, err := s.statusOutput(r.Context())
		if err != nil {
			s.log.Error("status page", "err", err)
			retry := 15
			h.Set("Retry-After", strconv.Itoa(retry))
			h.Set("Cache-Control", "no-store")
			if wantsJSON(r) {
				writeProblem(w, http.StatusServiceUnavailable, "status_unavailable", "Status unavailable",
					"Kild could not read its own state (the database is busy or restarting). Retry in 15 s; nothing you need to do.")
				return
			}
			h.Set("Content-Type", "text/html; charset=utf-8")
			h.Set("Content-Security-Policy", statuspage.UnavailableCSP())
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = statuspage.RenderUnavailable(w, setStatusTitle.Get(s.cfg, config.Instance), retry)
			return
		}
		ttl := int(setStatusCache.Get(s.cfg, config.Instance) / time.Second)
		if stale {
			ttl = 0
		}
		h.Set("Cache-Control", fmt.Sprintf("public, max-age=%d, stale-while-revalidate=60, stale-if-error=600", ttl))
		h.Set("Vary", "Accept, Accept-Encoding")
		if r.URL.Query().Get("format") == "atom" {
			base := s.publicURL()
			if base == "" {
				base = baseOf(r)
			}
			feed, err := statuspage.Atom(out.page, base+path, 50)
			if err != nil {
				http.Error(w, "the feed could not be built: "+err.Error(), http.StatusInternalServerError)
				return
			}
			h.Set("Content-Type", "application/atom+xml; charset=utf-8")
			h.Set("Access-Control-Allow-Origin", "*")
			if r.Method != http.MethodHead {
				_, _ = w.Write(feed)
			}
			return
		}
		body, gz, etag, ctype := out.html, out.htmlGz, out.etag, "text/html; charset=utf-8"
		if wantsJSON(r) {
			body, gz, etag, ctype = out.json, out.jsonGz, out.jetag, "application/json"
		} else {
			h.Set("Content-Security-Policy", out.csp+frameAncestors(setStatusEmbed.Get(s.cfg, config.Instance)))
			h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
			if !setStatusEmbed.Get(s.cfg, config.Instance) {
				h.Set("X-Frame-Options", "DENY")
			}
		}
		h.Set("ETag", etag)
		if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, strings.TrimPrefix(etag, "W/")) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		h.Set("Content-Type", ctype)
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && gz != nil {
			h.Set("Content-Encoding", "gzip")
			body = gz
		}
		h.Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	})
}

func wantsJSON(r *http.Request) bool {
	return r.URL.Query().Get("format") == "json" || strings.Contains(r.Header.Get("Accept"), "application/json")
}

func frameAncestors(allow bool) string {
	if allow {
		return "; frame-ancestors *"
	}
	return "; frame-ancestors 'none'"
}

// statusOutput is the rendered page from memory; it rebuilds after
// statuspage.page.cache_ttl. When a rebuild fails it serves the last good
// rendering marked stale (and waits 5 s before the next try, so an outage
// of the database is not hammered by visitors).
func (s *Server) statusOutput(ctx context.Context) (*statusOut, bool, error) {
	c := s.statusCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	fresh := c.page != nil && time.Since(c.at) < setStatusCache.Get(s.cfg, config.Instance)
	if fresh && c.out != nil && c.out.page == c.page {
		return c.out, false, nil
	}
	if !fresh {
		if time.Since(c.failAt) < 5*time.Second && c.good != nil {
			return s.staleOut(c.good), true, nil
		}
		p, err := s.buildStatusPage(ctx)
		if err != nil {
			c.failAt = time.Now()
			if c.good != nil {
				s.log.Warn("status page: serving the last good page", "err", err)
				return s.staleOut(c.good), true, nil
			}
			return nil, false, err
		}
		c.page, c.at = p, time.Now()
	}
	out, err := s.renderStatus(c.page, time.Time{})
	if err != nil {
		return nil, false, err
	}
	c.out, c.good = out, out
	return out, false, nil
}

func (s *Server) staleOut(good *statusOut) *statusOut {
	out, err := s.renderStatus(good.page, good.page.UpdatedAt)
	if err != nil {
		return good
	}
	return out
}

func (s *Server) renderStatus(p *statuspage.Page, stale time.Time) (*statusOut, error) {
	o := s.statusOptions(stale)
	if l := s.subscriptions().Limits(); s.subscriptionsOpen() && l.EmailConfigured && (l.EmailOn || l.WebhookOn) {
		o.SubscribeURL, o.SubEmail, o.SubWebhook = o.Path+"/subscribe", l.EmailOn, l.WebhookOn
	}
	r, err := statuspage.Render(p, o)
	if err != nil {
		return nil, err
	}
	js, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(js[:bytes.LastIndex(js, []byte(`"updatedAt"`))+1])
	return &statusOut{page: p, html: r.HTML, htmlGz: gzipped(r.HTML), json: js, jsonGz: gzipped(js), etag: r.ETag, jetag: `W/"` + hex.EncodeToString(sum[:8]) + `"`, csp: r.CSP}, nil
}

// statusOptions are the page's settings, shared by the page and its copy.
func (s *Server) statusOptions(stale time.Time) statuspage.Options {
	return statuspage.Options{
		Path: "/" + strings.Trim(setStatusPath.Get(s.cfg, config.Instance), "/"), Lang: setStatusLang.Get(s.cfg, config.Instance),
		Description: setStatusDescription.Get(s.cfg, config.Instance), LogoURL: setStatusLogo.Get(s.cfg, config.Instance),
		HomeURL: setStatusHome.Get(s.cfg, config.Instance), HomeLabel: setStatusHomeLabel.Get(s.cfg, config.Instance),
		Accent: setStatusAccent.Get(s.cfg, config.Instance), Theme: setStatusTheme.Get(s.cfg, config.Instance), Motion: setStatusMotion.Get(s.cfg, config.Instance),
		Uptime: setStatusUptime.Get(s.cfg, config.Instance), CollapseGroups: setStatusCollapse.Get(s.cfg, config.Instance),
		MaxWidth: setStatusMaxWidth.Get(s.cfg, config.Instance), Refresh: setStatusRefresh.Get(s.cfg, config.Instance),
		HistoryDays: setStatusHistory.Get(s.cfg, config.Instance), UptimeDays: setStatusUptimeDays.Get(s.cfg, config.Instance),
		Weight: setStatusWeight.Get(s.cfg, config.Instance), PoweredBy: setStatusPoweredBy.Get(s.cfg, config.Instance),
		Indexable: setStatusIndexable.Get(s.cfg, config.Instance), Zone: s.statusZone(), Stale: stale,
	}
}

func gzipped(b []byte) []byte {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := zw.Write(b); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil {
		return nil
	}
	return buf.Bytes()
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
	c.page, c.out = nil, nil
	c.mu.Unlock()
	s.touchPublish()
}

func (s *Server) buildStatusPage(ctx context.Context) (*statuspage.Page, error) {
	p := &statuspage.Page{Schema: 2, Title: setStatusTitle.Get(s.cfg, config.Instance), Description: setStatusDescription.Get(s.cfg, config.Instance), Timezone: s.statusZone().String(),
		RefreshSeconds: setStatusRefresh.Get(s.cfg, config.Instance), UpdatedAt: time.Now(), Incidents: []statuspage.Incident{}, Items: []statuspage.Item{}}
	all, err := s.incidents(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cutoff := now.AddDate(0, 0, -setStatusHistory.Get(s.cfg, config.Instance))
	for _, in := range all {
		if st := in.Effective(now); st != in.Status { // a window that started or ended on schedule
			in.Status = st
			if in.Closed() && in.ResolvedAt == nil {
				in.ResolvedAt = in.EndsAt
			}
		}
		if !in.Closed() || in.ResolvedAt != nil && in.ResolvedAt.After(cutoff) {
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
			if h, ok := statuspage.FromDeployment(string(deploy.StateOf(d))); ok {
				p.Items = append(p.Items, statuspage.Item{Key: sv.Key, Name: sv.Name, Group: e.ProjectName + " · " + e.Name, Kind: sv.Kind, Health: h})
			}
		}
	}
	// Kild's own components come last, under Platform, the ones the owner picked (D188).
	if cat.ShowComponents && s.host != nil {
		shownC := map[string]bool{}
		for _, c := range cat.Components {
			shownC[c.Key] = c.Shown
		}
		snaps := s.host.List()
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].Name < snaps[j].Name })
		for _, c := range snaps {
			k := statuspage.Key("component", c.Name)
			if h, ok := statuspage.FromComponent(string(c.State), c.Enabled); ok && shownC[k] {
				p.Items = append(p.Items, statuspage.Item{Key: k, Name: c.Name, Group: platformGroup, Kind: "component", Health: h})
			}
		}
	}
	p.Raise()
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
		oi, oj := !out[i].Closed(), !out[j].Closed()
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
			if n := len(in.Body.Environments) + len(in.Body.Services) + len(in.Body.Components); n > 100_000 {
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
			Title        string     `json:"title" minLength:"1" maxLength:"200"`
			Kind         string     `json:"kind,omitempty" enum:"incident,maintenance," doc:"Default incident."`
			Impact       string     `json:"impact,omitempty" enum:"none,minor,major,critical," doc:"Default minor, or none for maintenance."`
			Status       string     `json:"status,omitempty" enum:"investigating,identified,monitoring,resolved,scheduled,in_progress,completed," doc:"Default investigating, or scheduled for maintenance."`
			Body         string     `json:"body" minLength:"1" maxLength:"5000" doc:"The first update: what is happening, in plain words."`
			Affected     []string   `json:"affected,omitempty" maxItems:"500" doc:"Item keys (GET /v1/status-page/services); empty: the whole page."`
			NextUpdateAt *time.Time `json:"nextUpdateAt,omitempty" doc:"When you promise the next update."`
			StartsAt     *time.Time `json:"startsAt,omitempty" doc:"Maintenance: required."`
			EndsAt       *time.Time `json:"endsAt,omitempty" doc:"Maintenance: required, after startsAt."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-incident", Method: http.MethodPost, Path: "/v1/status-page/incidents", Tags: tags,
		Summary: "Open an incident or schedule maintenance (admins)"},
		func(ctx context.Context, in *createIn) (*struct{ Body statuspage.Incident }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			now := time.Now().UTC()
			kind := ""
			if b.Kind == statuspage.KindMaintenance {
				kind = statuspage.KindMaintenance
			}
			inc := statuspage.Incident{Title: b.Title, Kind: kind, Impact: firstNonEmpty(b.Impact, map[string]string{"": "minor", statuspage.KindMaintenance: "none"}[kind]), Status: firstNonEmpty(b.Status, map[string]string{"": statuspage.Investigating, statuspage.KindMaintenance: statuspage.Scheduled}[kind]),
				Affected: b.Affected, NextUpdateAt: b.NextUpdateAt, StartsAt: b.StartsAt, EndsAt: b.EndsAt, CreatedAt: now}
			if err := checkIncident(&inc); err != nil {
				return nil, err
			}
			inc.Updates = []statuspage.Update{{At: now, Status: inc.Status, Body: b.Body}}
			if inc.Closed() {
				inc.ResolvedAt, inc.NextUpdateAt = &now, nil
			}
			if err := s.saveIncident(ctx, &inc); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body statuspage.Incident }{inc}, nil
		})

	type updateIn struct {
		ID   string `path:"id"`
		Body struct {
			Status       string     `json:"status" enum:"investigating,identified,monitoring,resolved,scheduled,in_progress,completed"`
			Body         string     `json:"body" minLength:"1" maxLength:"5000"`
			Impact       string     `json:"impact,omitempty" enum:"none,minor,major,critical," doc:"Change the impact; empty keeps it."`
			Title        string     `json:"title,omitempty" maxLength:"200" doc:"Rename; empty keeps it."`
			Affected     *[]string  `json:"affected,omitempty" maxItems:"500" doc:"Replace the affected items; omitted keeps them, [] is the whole page."`
			NextUpdateAt *time.Time `json:"nextUpdateAt,omitempty" doc:"The next promise; omitted: none."`
			StartsAt     *time.Time `json:"startsAt,omitempty" doc:"Maintenance: move the window; omitted keeps it."`
			EndsAt       *time.Time `json:"endsAt,omitempty" doc:"Maintenance: move the window; omitted keeps it."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-incident", Method: http.MethodPost, Path: "/v1/status-page/incidents/{id}/updates", Tags: tags,
		Summary: "Post an update on an incident or maintenance (admins)", Description: "Status resolved (or completed, for maintenance) closes it; it stays on the page for statuspage.page.history_days."},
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
			b := in.Body
			inc.ID = rec.ID
			now := time.Now().UTC()
			inc.Status = b.Status
			inc.Impact = firstNonEmpty(b.Impact, inc.Impact)
			inc.Title = firstNonEmpty(b.Title, inc.Title)
			if b.Affected != nil {
				inc.Affected = *b.Affected
			}
			if b.StartsAt != nil {
				inc.StartsAt = b.StartsAt
			}
			if b.EndsAt != nil {
				inc.EndsAt = b.EndsAt
			}
			inc.NextUpdateAt = b.NextUpdateAt
			if err := checkIncident(&inc); err != nil {
				return nil, err
			}
			inc.Updates = append([]statuspage.Update{{At: now, Status: b.Status, Body: b.Body}}, inc.Updates...)
			inc.ResolvedAt = nil
			if inc.Closed() {
				inc.ResolvedAt, inc.NextUpdateAt = &now, nil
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
			s.subscriptions().Drop(ctx, in.ID)
			s.dropStatusCache()
			return nil, nil
		})

	s.registerStatusSubscribe()
	s.registerStatusPublish()
}

// checkIncident validates what the enums cannot: statuses per kind and the maintenance window.
func checkIncident(in *statuspage.Incident) error {
	maint := in.Kind == statuspage.KindMaintenance
	switch in.Status {
	case statuspage.Scheduled, statuspage.InProgress, statuspage.Completed:
		if !maint {
			return problem(http.StatusUnprocessableEntity, "bad_status", "Not a status for an incident",
				fmt.Sprintf("%s is for maintenance windows. An incident is investigating, identified, monitoring or resolved; to schedule maintenance send kind maintenance.", in.Status))
		}
	default:
		if maint {
			return problem(http.StatusUnprocessableEntity, "bad_status", "Not a status for maintenance",
				fmt.Sprintf("%s is for incidents. Maintenance is scheduled, in_progress or completed.", in.Status))
		}
	}
	if maint && (in.StartsAt == nil || in.EndsAt == nil || !in.EndsAt.After(*in.StartsAt)) {
		return problem(http.StatusUnprocessableEntity, "bad_window", "The maintenance window is incomplete",
			"Send startsAt and endsAt, with endsAt after startsAt, for example 2026-12-22T02:00:00Z and 2026-12-22T03:00:00Z.")
	}
	for _, k := range in.Affected {
		if len(k) == 0 || len(k) > 64 {
			return problem(http.StatusUnprocessableEntity, "bad_affected", "An affected item key is not valid",
				"Use the key field of GET /v1/status-page/services (environments' services and components).")
		}
	}
	return nil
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
	s.enqueueStatusUpdate(ctx, inc)
	return nil
}

// statusChoices is every environment the page may list, for Choose services.
type statusChoices struct {
	Environments   []statusChoiceEnv       `json:"environments" doc:"Production first, then by project and environment name."`
	Components     []statusChoiceComponent `json:"components" doc:"Kild's own components, listed under Platform while statuspage.page.show_components is on."`
	ShowComponents bool                    `json:"showComponents" doc:"statuspage.page.show_components."`
	NewServices    bool                    `json:"newServices" doc:"statuspage.page.new_services: whether services not chosen yet are shown."`
}

type statusChoiceComponent struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Shown bool   `json:"shown"`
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
	out := &statusChoices{Environments: []statusChoiceEnv{}, Components: []statusChoiceComponent{}, NewServices: newOn, ShowComponents: setStatusComponents.Get(s.cfg, config.Instance)}
	if s.host != nil {
		snaps := s.host.List()
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].Name < snaps[j].Name })
		for _, c := range snaps {
			if _, ok := statuspage.FromComponent(string(c.State), c.Enabled); ok && !strings.HasSuffix(c.Component, "/fake") {
				k := statuspage.Key("component", c.Name)
				out.Components = append(out.Components, statusChoiceComponent{Key: k, Name: c.Name, Shown: sel.ComponentShown(k)})
			}
		}
	}
	for _, e := range envs {
		head := heads[e.ID]
		if head == nil || head.Document == nil {
			continue // deleted since it was listed
		}
		isProd := statuspage.IsProduction(e.Name, e.Protected, prod)
		ce := statusChoiceEnv{ID: e.ID, Name: e.Name, ProjectID: e.ProjectID, ProjectName: names[e.ProjectID], Production: isProd, Shown: sel.EnvShown(e.ID, isProd), Services: []statusChoiceService{}}
		for id, r := range head.Document.Resources {
			if r == nil || r.Kind != domain.KindService && r.Kind != domain.KindDatabase && r.Kind != domain.KindVM {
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
