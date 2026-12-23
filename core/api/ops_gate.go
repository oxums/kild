package api

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/challenge"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/bots"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/store"
)

// The edge gate's API (D197, D198, D200): challenge providers, clearance
// key rotation, firewall presets and the GeoIP databases.

var (
	setGeoIPAutoUpdate = config.NewBool("geoip.dbip.auto_update", false,
		config.Desc("Refresh DB-IP Lite monthly", "Download the new month's DB-IP Lite files by themselves once they are out. Off: nothing downloads until an admin clicks Download or Update in Settings › GeoIP."),
		config.In(config.ScopeInstance), config.GroupOf("GeoIP"))
	setGeoIPMaxBytes = config.NewInt("geoip.download.max_bytes", 512<<20,
		config.Desc("GeoIP download size limit", "The largest unpacked database file accepted; a download past it stops (a broken or hostile file cannot fill the disk)."),
		config.UnitOf("B"), config.Range(1<<20, 8<<30), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("GeoIP"))
	setGeoIPProgress = config.NewDuration("geoip.download.progress_interval", 500*time.Millisecond,
		config.Desc("GeoIP download progress updates", "How often a running download's progress is sent to open Settings › GeoIP pages."),
		config.UnitOf("ms"), config.Range(100, 10_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("GeoIP"))
	setGeoIPCheckEvery = config.NewDuration("geoip.dbip.check_interval", 24*time.Hour,
		config.Desc("DB-IP Lite refresh check", "How often Kild looks for a new month's files when geoip.dbip.auto_update is on."),
		config.UnitOf("ms"), config.Range(3_600_000, 30*86_400_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("GeoIP"))
)

// gateState is the server's edge-gate state.
type gateState struct {
	ch  *challenge.Service
	geo *geoip.Manager

	mu      sync.Mutex
	ticking bool // a progress ticker runs
}

func (s *Server) initGate() {
	var n notify.Sender
	if s.p2.notify != nil {
		n = s.p2.notify
	}
	g := &gateState{ch: challenge.New(s.st, s.cfg, n, s.log), geo: geoip.NewManager(filepath.Join(s.dataDir, "geoip"))}
	s.gate = g
	g.geo.Changed = s.geoipChanged
	edge.GateBase = func(ctx context.Context, pids []string) (string, string, map[string][]gate.Key) {
		keys, err := g.ch.Keys(ctx, pids)
		if err != nil {
			s.log.Warn("gate keys", "err", err)
		}
		return g.ch.Addr(), g.ch.Token(), keys
	}
	edge.GeoIPDownloaded = func(id string) string {
		st, err := g.geo.Get(id)
		if err != nil || st.State != "installed" && st.State != "update" {
			return ""
		}
		return st.Path
	}
}

func (s *Server) startGate(ctx context.Context) {
	if err := s.gate.ch.Start(ctx); err != nil {
		s.log.Error("challenge pages are off", "err", err)
	} else {
		s.deploy.ResyncRoutes() // routes now carry the listener's address
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(setGeoIPCheckEvery.Get(s.cfg, config.Instance)):
			}
			if !setGeoIPAutoUpdate.Get(s.cfg, config.Instance) {
				continue
			}
			s.gate.geo.MaxBytes = int64(setGeoIPMaxBytes.Get(s.cfg, config.Instance))
			for _, id := range s.gate.geo.Stale() {
				if err := s.gate.geo.Download(id); err != nil && !errors.Is(err, geoip.ErrBusy) {
					s.log.Warn("geoip: monthly refresh", "database", id, "err", err)
				}
			}
		}
	}()
}

// geoipChanged tells open settings pages, and while a download runs keeps
// sending its progress; a finished download reaches the routers.
func (s *Server) geoipChanged() {
	s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicInstance, "geoip.updated", "", s.geoipStatus()))
	g := s.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ticking {
		return
	}
	g.ticking = true
	go func() {
		for {
			time.Sleep(setGeoIPProgress.Get(s.cfg, config.Instance))
			st := s.geoipStatus()
			busy := false
			for _, d := range st.Databases {
				busy = busy || d.State == "downloading"
			}
			s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicInstance, "geoip.updated", "", st))
			if !busy {
				g.mu.Lock()
				g.ticking = false
				g.mu.Unlock()
				s.deploy.ResyncRoutes() // a new or removed file changes the routes' geoip path
				return
			}
		}
	}()
}

// GeoIPFile is an admin-supplied database file (geoip.database.path, geoip.asn.path).
type GeoIPFile struct {
	Setting string `json:"setting" doc:"The setting that names it."`
	geoip.Status
}

// GeoIPStatus is Settings › GeoIP.
type GeoIPStatus struct {
	Files       []GeoIPFile     `json:"files" doc:"Your own files: shown as rows when their setting is set."`
	Databases   []geoip.DBState `json:"databases" doc:"The DB-IP Lite databases Kild can download."`
	Using       string          `json:"using" doc:"The country database routers read now; empty: none, and country conditions are refused."`
	Ready       bool            `json:"ready"`
	Problem     string          `json:"problem,omitempty" doc:"Why country conditions cannot run, and what to do."`
	AutoUpdate  bool            `json:"autoUpdate" doc:"geoip.dbip.auto_update."`
	Attribution struct {
		Text       string `json:"text"`
		URL        string `json:"url"`
		License    string `json:"license"`
		LicenseURL string `json:"licenseUrl"`
	} `json:"attribution" doc:"DB-IP Lite is CC BY 4.0: show this link wherever its data is used."`
}

func (s *Server) geoipStatus() GeoIPStatus {
	var out GeoIPStatus
	for _, f := range []struct{ key, path string }{{edge.SetGeoIPPath.Key, edge.SetGeoIPPath.Get(s.cfg, config.Instance)}, {edge.SetGeoIPASNPath.Key, edge.SetGeoIPASNPath.Get(s.cfg, config.Instance)}} {
		if f.path != "" {
			out.Files = append(out.Files, GeoIPFile{Setting: f.key, Status: geoip.Shared(f.path, gate.GeoIPReload).Status()})
		}
	}
	out.Files = orEmpty(out.Files)
	out.Databases = s.gate.geo.List()
	out.Using = edge.GeoIPPath(s.cfg)
	out.Ready, out.Problem = edge.GeoIPReady(s.cfg)
	out.AutoUpdate = setGeoIPAutoUpdate.Get(s.cfg, config.Instance)
	out.Attribution.Text, out.Attribution.URL, out.Attribution.License, out.Attribution.LicenseURL = geoip.AttributionText, geoip.AttributionURL, geoip.License, geoip.LicenseURL
	return out
}

// geoipFail turns a download problem into an answer that says what, why and how to fix it.
func (s *Server) geoipFail(err error) error {
	var p *geoip.DBProblem
	switch {
	case errors.As(err, &p):
		return problem(http.StatusBadGateway, "geoip_failed", p.What, p.Why+". "+p.Fix)
	case errors.Is(err, geoip.ErrBusy):
		return problem(http.StatusConflict, "busy", "Already downloading", "This database is downloading now; wait for it, or remove it to cancel.")
	}
	return s.fail(err)
}

// ProviderView is a scope's challenge provider.
type ProviderView struct {
	Bound       *challenge.Binding `json:"bound" doc:"The provider bound at this scope (null: none; the effective one applies)."`
	Effective   *challenge.Binding `json:"effective" doc:"The provider that applies here: this scope's, else the workspace's, else the instance's (secret never shown)."`
	Unreachable bool               `json:"unreachable" doc:"Kild is skipping the effective provider after failures in a row (challenge.breaker.*)."`
	CanManage   bool               `json:"canManage"`
}

func (s *Server) registerGate() {
	s.initGate()
	tags := []string{"Router"}

	// ---- challenge providers ----
	type scopeIn struct {
		ID string `path:"id"`
	}
	// scopeOf authorizes the caller at a scope and returns it, its workspace and project ids.
	scopeOf := func(ctx context.Context, kind, id string, act authz.Action) (challenge.Scope, string, string, bool, error) {
		p, err := me(ctx)
		if err != nil {
			return challenge.Scope{}, "", "", false, err
		}
		switch kind {
		case "workspace":
			ws, err := s.Authz.Workspace(ctx, p, act, id)
			if err != nil {
				return challenge.Scope{}, "", "", false, err
			}
			can, _ := s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: ws.ID, WorkspaceID: ws.ID})
			return challenge.Scope{Kind: "workspace", ID: ws.ID}, ws.ID, "", can, nil
		case "project":
			pr, err := s.Authz.Project(ctx, p, act, id)
			if err != nil {
				return challenge.Scope{}, "", "", false, err
			}
			can, _ := s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindProject, ID: pr.ID, WorkspaceID: pr.WorkspaceID})
			return challenge.Scope{Kind: "project", ID: pr.ID}, pr.WorkspaceID, pr.ID, can, nil
		}
		if _, err := s.instanceAdmin(ctx, act); err != nil {
			return challenge.Scope{}, "", "", false, err
		}
		return challenge.Scope{Kind: "instance"}, "", "", authz.Admin(p, authz.Manage), nil
	}
	view := func(ctx context.Context, sc challenge.Scope, wsID, pid string, can bool) (*ProviderView, error) {
		b, err := s.gate.ch.Get(ctx, s.st, sc)
		if err != nil {
			return nil, err
		}
		eff, err := s.gate.ch.Effective(ctx, s.st, wsID, pid)
		if err != nil {
			return nil, err
		}
		v := &ProviderView{Bound: b, Effective: eff, CanManage: can}
		if eff != nil {
			eff.Secret = ""
			v.Unreachable = s.gate.ch.Open(eff.URL)
		}
		return v, nil
	}
	type putIn struct {
		ID   string `path:"id"`
		Body challenge.Provider
	}
	type delIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Required: challenged routes then use the next scope's provider, or none."`
	}
	type provOut struct{ Body ProviderView }
	// The instance routes have no {id}: a path field in their input would be required and always missing (422).
	type instanceProviderIn struct{}
	type instanceProviderPutIn struct{ Body challenge.Provider }
	type instanceProviderDelIn struct {
		Confirm bool `query:"confirm" doc:"Required: challenged routes then use the next scope's provider, or none."`
	}
	for _, sc := range []struct{ kind, path, name string }{
		{"instance", "/v1/instance/challenge-provider", "instance"},
		{"workspace", "/v1/workspaces/{id}/challenge-provider", "workspace"},
		{"project", "/v1/projects/{id}/challenge-provider", "project"},
	} {
		get := func(ctx context.Context, id string) (*provOut, error) {
			scope, ws, pid, can, err := scopeOf(ctx, sc.kind, id, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := view(ctx, scope, ws, pid, can)
			if err != nil {
				return nil, s.fail(err)
			}
			return &provOut{*v}, nil
		}
		put := func(ctx context.Context, id string, body *challenge.Provider) (*provOut, error) {
			scope, ws, pid, can, err := scopeOf(ctx, sc.kind, id, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, err := s.gate.ch.Set(ctx, tx, scope, body)
				if err != nil {
					return err
				}
				after := *body
				after.Secret = ""
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "challenge.provider.set", TargetKind: sc.name, TargetID: scope.ID,
					WorkspaceID: ws, ProjectID: pid, Before: before, After: after})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := view(ctx, scope, ws, pid, can)
			if err != nil {
				return nil, s.fail(err)
			}
			return &provOut{*v}, nil
		}
		del := func(ctx context.Context, id string, confirm bool) (*provOut, error) {
			scope, ws, pid, can, err := scopeOf(ctx, sc.kind, id, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if !confirm {
				return nil, s.fail(problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Unlinking the challenge provider changes what visitors on challenged routes see. Repeat the request with ?confirm=true."))
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				before, err := s.gate.ch.Set(ctx, tx, scope, nil)
				if err != nil || before == nil {
					return err
				}
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "challenge.provider.remove", TargetKind: sc.name, TargetID: scope.ID,
					WorkspaceID: ws, ProjectID: pid, Before: before})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := view(ctx, scope, ws, pid, can)
			if err != nil {
				return nil, s.fail(err)
			}
			return &provOut{*v}, nil
		}
		getOp := huma.Operation{OperationID: "get-" + sc.name + "-challenge-provider", Method: http.MethodGet, Path: sc.path, Tags: tags,
			Summary: "The " + sc.name + "'s challenge provider",
			Description: "The Cap instance that checks visitors on routes with a challenge rule, bound at this scope, and the one that applies here " +
				"(project, else workspace, else instance). The secret is never returned."}
		putOp := huma.Operation{OperationID: "put-" + sc.name + "-challenge-provider", Method: http.MethodPut, Path: sc.path, Tags: tags,
			Summary: "Bind the " + sc.name + "'s challenge provider",
			Description: "Links a Cap instance: its base URL as the Kild server reaches it, a site key and its secret (sealed; leave it empty to keep the stored one). " +
				"Test it first with POST /v1/challenge-provider/test. Needs manage rights at the scope; audited."}
		delOp := huma.Operation{OperationID: "delete-" + sc.name + "-challenge-provider", Method: http.MethodDelete, Path: sc.path, Tags: tags,
			Summary:     "Unlink the " + sc.name + "'s challenge provider",
			Description: "Challenged routes then use the next scope's provider; with none, visitors pass or are blocked as challenge.on_unreachable says. Needs confirm=true; audited."}
		if sc.kind == "instance" {
			huma.Register(s.api, getOp, func(ctx context.Context, _ *instanceProviderIn) (*provOut, error) { return get(ctx, "") })
			huma.Register(s.api, putOp, func(ctx context.Context, in *instanceProviderPutIn) (*provOut, error) { return put(ctx, "", &in.Body) })
			huma.Register(s.api, delOp, func(ctx context.Context, in *instanceProviderDelIn) (*provOut, error) {
				return del(ctx, "", in.Confirm)
			})
			continue
		}
		huma.Register(s.api, getOp, func(ctx context.Context, in *scopeIn) (*provOut, error) { return get(ctx, in.ID) })
		huma.Register(s.api, putOp, func(ctx context.Context, in *putIn) (*provOut, error) { return put(ctx, in.ID, &in.Body) })
		huma.Register(s.api, delOp, func(ctx context.Context, in *delIn) (*provOut, error) { return del(ctx, in.ID, in.Confirm) })
	}

	type testIn struct {
		Body struct {
			challenge.Provider
			Project   string `json:"project,omitempty" doc:"With an empty secret: test with the secret stored for this project (its effective provider)."`
			Workspace string `json:"workspace,omitempty"`
		}
	}
	type testOut struct {
		Body struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-challenge-provider", Method: http.MethodPost, Path: "/v1/challenge-provider/test", Tags: tags,
		Summary: "Test a challenge provider",
		Description: "Asks the Cap instance to verify a token that cannot exist: a working Cap with this site key and secret answers that the token was not found. " +
			"Says what is wrong otherwise (unreachable, not Cap, wrong key or secret)."},
		func(ctx context.Context, in *testIn) (*testOut, error) {
			p := in.Body.Provider
			if p.Secret == "" {
				kind, id := "instance", ""
				if in.Body.Project != "" {
					kind, id = "project", in.Body.Project
				} else if in.Body.Workspace != "" {
					kind, id = "workspace", in.Body.Workspace
				}
				_, ws, pid, _, err := scopeOf(ctx, kind, id, authz.Manage)
				if err != nil {
					return nil, s.fail(err)
				}
				eff, err := s.gate.ch.Effective(ctx, s.st, ws, pid)
				if err != nil {
					return nil, s.fail(err)
				}
				if eff != nil {
					p.Secret = eff.Secret
				}
			} else if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := &testOut{}
			if err := s.gate.ch.Test(ctx, p); err != nil {
				out.Body.Message = err.Error()
				return out, nil
			}
			out.Body.OK, out.Body.Message = true, "Cap answered and accepts this site key and secret."
			return out, nil
		})

	type rotateIn struct {
		ID   string `path:"id"`
		Body struct {
			Confirm bool `json:"confirm" doc:"Required: clearances signed with the key before the current one stop working."`
		}
	}
	type rotateOut struct {
		Body struct {
			KeyID string `json:"keyId"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rotate-gate-keys", Method: http.MethodPost, Path: "/v1/projects/{id}/gate/rotate-keys", Tags: tags,
		Summary: "Rotate a project's clearance keys",
		Description: "Makes a new signing key for the project's challenge clearances. The current key stays accepted, so visitors who passed keep going until their " +
			"clearance expires; the key before it is dropped, so clearances it signed end now. Needs manage rights and confirm; audited."},
		func(ctx context.Context, in *rotateIn) (*rotateOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				return nil, s.fail(confirmRequired("Rotating the keys ends clearances signed with the key before the current one; it", `"confirm": true`))
			}
			out := &rotateOut{}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				id, err := s.gate.ch.Rotate(ctx, tx, pr.ID)
				if err != nil {
					return err
				}
				out.Body.KeyID = id
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "gate.keys.rotate", TargetKind: "project", TargetID: pr.ID, TargetName: pr.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, After: map[string]string{"keyId": id}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.deploy.ResyncRoutes()
			return out, nil
		})

	// ---- firewall presets ----
	type presetsOut struct {
		Body struct {
			BotsVersion string      `json:"botsVersion" doc:"The bundled bot lists' version (YYYY-MM)."`
			Bots        []BotPreset `json:"bots"`
			GeoIP       bool        `json:"geoip" doc:"A country database is set up, so country presets can run."`
			GeoIPHint   string      `json:"geoipHint,omitempty"`
			BodyMax     int         `json:"bodyMax" doc:"router.body.max_bytes for the project (0: none)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-firewall-presets", Method: http.MethodGet, Path: "/v1/router/firewall-presets", Tags: tags,
		Summary: "Firewall presets",
		Description: "What the Firewall section offers: the bundled bot lists with the rule each adds (an ordinary block rule on the User-Agent), whether country " +
			"rules can run, and the request size limit. Presets add normal router rules, so there is one mechanism."},
		func(ctx context.Context, in *struct {
			Project string `query:"project" doc:"Project id, for its settings."`
		}) (*presetsOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := &presetsOut{}
			out.Body.BotsVersion = bots.Version
			for _, l := range bots.Lists {
				out.Body.Bots = append(out.Body.Bots, BotPreset{List: l, Rule: l.Rule()})
			}
			out.Body.GeoIP, out.Body.GeoIPHint = edge.GeoIPReady(s.cfg)
			out.Body.BodyMax = edge.SetBodyMax.Get(s.cfg, s.edge.Chain(ctx, in.Project, ""))
			return out, nil
		})

	// ---- GeoIP ----
	huma.Register(s.api, huma.Operation{OperationID: "get-geoip-status", Method: http.MethodGet, Path: "/v1/geoip/status", Tags: tags,
		Summary: "GeoIP databases",
		Description: "Your own database files (geoip.database.path, geoip.asn.path) and the DB-IP Lite databases Kild can download, each with its state " +
			"(missing, downloading, installed, update, failed), plus the CC BY 4.0 attribution to show. Live: geoip.updated on the instance topic."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body GeoIPStatus }, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body GeoIPStatus }{s.geoipStatus()}, nil
		})
	type dbIn struct {
		ID string `path:"id" enum:"country,asn"`
	}
	geoAction := func(id, summary, desc, method, path string, act func(ctx context.Context, in *dbIn) error) {
		huma.Register(s.api, huma.Operation{OperationID: id, Method: method, Path: path, Tags: tags, Summary: summary, Description: desc},
			func(ctx context.Context, in *dbIn) (*struct{ Body GeoIPStatus }, error) {
				if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
					return nil, s.fail(err)
				}
				s.gate.geo.MaxBytes = int64(setGeoIPMaxBytes.Get(s.cfg, config.Instance))
				if err := act(ctx, in); err != nil {
					return nil, s.geoipFail(err)
				}
				return &struct{ Body GeoIPStatus }{s.geoipStatus()}, nil
			})
	}
	geoAction("download-geoip", "Download a DB-IP Lite database", "Starts downloading (or updating) the database in the background; progress arrives as geoip.updated events. Audited.",
		http.MethodPost, "/v1/geoip/databases/{id}/download", func(ctx context.Context, in *dbIn) error {
			if err := s.gate.geo.Download(in.ID); err != nil {
				return err
			}
			return audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "geoip.download", TargetKind: "geoip", TargetID: in.ID})
		})
	type delDB struct {
		ID      string `path:"id" enum:"country,asn"`
		Confirm bool   `query:"confirm" doc:"Required: country conditions stop matching when the country database goes."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-geoip", Method: http.MethodDelete, Path: "/v1/geoip/databases/{id}", Tags: tags,
		Summary: "Remove a downloaded DB-IP Lite database", Description: "Deletes the file (and cancels a running download). Country conditions stop matching until a database is back. Needs confirm=true; audited."},
		func(ctx context.Context, in *delDB) (*struct{ Body GeoIPStatus }, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Removing the "+in.ID+" database stops country conditions from matching and", "?confirm=true"))
			}
			if err := s.gate.geo.Remove(in.ID); err != nil {
				return nil, s.geoipFail(err)
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "geoip.remove", TargetKind: "geoip", TargetID: in.ID})
			s.deploy.ResyncRoutes()
			return &struct{ Body GeoIPStatus }{s.geoipStatus()}, nil
		})
	geoAction("check-geoip", "Check for a newer DB-IP Lite month", "Asks DB-IP whether this month's file is out; the row then shows update.",
		http.MethodPost, "/v1/geoip/databases/{id}/check", func(ctx context.Context, in *dbIn) error {
			_, err := s.gate.geo.Check(ctx, in.ID)
			return err
		})
	huma.Register(s.api, huma.Operation{OperationID: "download-all-geoip", Method: http.MethodPost, Path: "/v1/geoip/download-all", Tags: tags,
		Summary: "Download every DB-IP Lite database", Description: "Starts the databases that are missing, failed or have an update. Audited."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body GeoIPStatus }, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			s.gate.geo.MaxBytes = int64(setGeoIPMaxBytes.Get(s.cfg, config.Instance))
			for _, d := range s.gate.geo.List() {
				if d.State == "missing" || d.State == "failed" || d.State == "update" {
					if err := s.gate.geo.Download(d.ID); err != nil && !errors.Is(err, geoip.ErrBusy) {
						return nil, s.geoipFail(err)
					}
				}
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "geoip.download", TargetKind: "geoip", TargetID: "all"})
			return &struct{ Body GeoIPStatus }{s.geoipStatus()}, nil
		})
}

// BotPreset is a bundled bot list with the rule it adds.
type BotPreset struct {
	bots.List
	Rule router.Rule `json:"rule"`
}

// checkGateRules refuses gate rules the instance cannot run: the gate is
// switched off, or a country condition has no GeoIP database (edge case 14).
func (s *Server) checkGateRules(rs []router.Rule) []string {
	if !router.UsesGate(rs) {
		return nil
	}
	if !edge.FlagGate.On(s.cfg, config.Instance) {
		return []string{"config.routerRules: rate limits, challenges and country conditions need the edge gate, which is switched off (flags.gate); turn it on in Settings › Flags or remove those rules"}
	}
	for _, r := range rs {
		if usesCountry(r.When) {
			if ok, why := edge.GeoIPReady(s.cfg); !ok {
				return []string{"config.routerRules: " + why}
			}
			break
		}
	}
	return nil
}

func usesCountry(c *router.Cond) bool {
	return router.UsesGate([]router.Rule{{When: c, Then: router.Action{Type: "headers"}}})
}
