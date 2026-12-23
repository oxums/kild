package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/quota"
	"github.com/lu2000luk/kild/core/store"
)

// Database storage quota (teams' quota dimension database_bytes, docs/23):
// every db.size.interval Kild measures each running database (dbx.Sizer),
// sums the sizes per project and workspace, warns at db.quota.warn_percent
// and, at the limit, refuses explorer writes that don't free space and new
// template databases. With db.quota.read_only on it also switches Postgres
// and MySQL/MariaDB databases read-only until usage drops again.

var (
	dbQuotaScopes      = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)
	setDBSizeInterval  = config.NewDuration("db.size.interval", 15*time.Minute, config.Desc("Database size check", "How often Kild measures each running database's size for the database storage quota (quota.*.database_bytes). 0: never."), config.UnitOf("ms"), config.Range(0, 86_400_000), config.In(config.ScopeInstance))
	setDBQuotaWarn     = config.NewInt("db.quota.warn_percent", 80, config.Desc("Database quota warning", "Notify when a project's or workspace's databases reach this share of their storage quota."), config.UnitOf("%"), config.Range(1, 100), dbQuotaScopes)
	setDBQuotaReadOnly = config.NewBool("db.quota.read_only", false, config.Desc("Read-only at the database quota", "At the storage quota, switch Postgres and MySQL/MariaDB databases read-only for new sessions (apps included) until usage drops. Off: only the explorer and new databases are refused."), dbQuotaScopes)
)

const kindDBReadOnly = "db.readonly" // record: Kild switched this database read-only (id = resource id)

func init() {
	for _, e := range []notify.EventType{
		{Name: "database.quota_warning", Group: "Databases", Title: "Database storage nearly full", Description: "A project's or workspace's databases reached db.quota.warn_percent of their storage quota.", Severity: notify.Warning},
		{Name: "database.quota_exceeded", Group: "Databases", Title: "Database storage quota reached", Description: "A project's or workspace's databases use their whole storage quota; explorer writes and new databases are refused.", Severity: notify.Critical},
	} {
		notify.RegisterEvent(e)
	}
}

// dbSize is the last measurement of one database.
type dbSize struct {
	Project, Workspace, Env, Name string
	Bytes                         int64
	At                            time.Time
}

// dataState holds the measured sizes, by resource id.
type dataState struct {
	mu    sync.Mutex
	sizes map[string]dbSize
}

func (s *Server) startData(ctx context.Context) {
	// A changed interval or quota applies now, not after the current wait.
	wake := make(chan struct{}, 1)
	s.cfg.OnChange(func(_ config.Ref, key string) {
		if key == setDBSizeInterval.Key || strings.HasPrefix(key, "db.quota.") || strings.HasSuffix(key, ".database_bytes") {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			every := setDBSizeInterval.Get(s.cfg, config.Instance)
			if every > 0 {
				s.measureDatabases(ctx)
			} else {
				every = time.Minute // off: look at the setting again later
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			case <-wake:
			}
		}
	}()
}

// measured is one database reachable in this pass, for enforcement.
type measured struct {
	id string
	e  *domain.Environment
	r  *domain.Resource
	d  dbAt
	p  *domain.Project
}

// measureDatabases measures every running database, then enforces quotas.
// A database that isn't running keeps its last size (its data is still there).
func (s *Server) measureDatabases(ctx context.Context) {
	projects := map[string]*domain.Project{}
	seen := map[string]bool{}
	var live []measured
	for _, envID := range s.index.envIDs(ctx) {
		e, err := s.st.GetEnvironment(ctx, envID)
		if err != nil {
			continue
		}
		head, err := s.st.GetRevision(ctx, envID, 0)
		if err != nil {
			continue
		}
		var serving map[string]*domain.Deployment
		for id, r := range head.Document.Resources {
			if s.engineOf(r) == "" || r.InHA(domain.HAMember) { // a copy counts with its database
				continue
			}
			seen[id] = true
			pr := projects[e.ProjectID]
			if pr == nil {
				if pr, err = s.st.GetProject(ctx, e.ProjectID); err != nil {
					break
				}
				projects[e.ProjectID] = pr
			}
			if serving == nil {
				if serving, err = s.st.ServingDeployments(ctx, envID); err != nil {
					break
				}
			}
			d := whereDB(head.Document, serving, id)
			if d.front == nil || d.front.State != domain.DeployActive {
				continue
			}
			c, _, err := s.connectDB(ctx, e, r, d)
			if err != nil {
				s.log.Debug("database size: not reachable", "resource", id, "err", err)
				continue
			}
			n, err := c.(dbx.Sizer).Size(ctx)
			if s.engineOf(r) == "postgres" {
				s.dropCloneSlots(ctx, envID, id, c)
			}
			_ = c.Close()
			if err != nil {
				s.log.Debug("database size", "resource", id, "err", err)
				continue
			}
			s.data.mu.Lock()
			if s.data.sizes == nil {
				s.data.sizes = map[string]dbSize{}
			}
			s.data.sizes[id] = dbSize{Project: pr.ID, Workspace: pr.WorkspaceID, Env: envID, Name: r.Name, Bytes: n, At: time.Now()}
			s.data.mu.Unlock()
			live = append(live, measured{id: id, e: e, r: r, d: d, p: pr})
		}
	}
	s.data.mu.Lock()
	for id := range s.data.sizes {
		if !seen[id] {
			delete(s.data.sizes, id) // deleted databases free their share
		}
	}
	snap := make(map[string]dbSize, len(s.data.sizes))
	for k, v := range s.data.sizes {
		snap[k] = v
	}
	s.data.mu.Unlock()
	s.enforceDBQuota(ctx, snap, projects, live)
}

// dbUsage sums the measured sizes of pr's project and workspace.
func dbUsage(sizes map[string]dbSize, projectID, workspaceID string) (prj, ws float64) {
	for _, v := range sizes {
		if v.Project == projectID {
			prj += float64(v.Bytes)
		}
		if workspaceID != "" && v.Workspace == workspaceID {
			ws += float64(v.Bytes)
		}
	}
	return prj, ws
}

// dbLevel is ok, warn or full for used of limit (0 = no limit).
func dbLevel(used, limit float64, warnPercent int) string {
	switch {
	case limit <= 0:
		return "ok"
	case used >= limit:
		return "full"
	case used*100 >= limit*float64(warnPercent):
		return "warn"
	}
	return "ok"
}

func (s *Server) enforceDBQuota(ctx context.Context, sizes map[string]dbSize, projects map[string]*domain.Project, live []measured) {
	q := s.Quota()
	if q == nil {
		return
	}
	full := map[string]bool{} // project id → at the limit (either level)
	for _, pr := range projects {
		prjUsed, wsUsed := dbUsage(sizes, pr.ID, pr.WorkspaceID)
		wsLimit, prjLimit := q.Limit(quota.Scope{WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID}, quota.DatabaseBytes)
		chain := s.chainProject(pr)
		warn := setDBQuotaWarn.Get(s.cfg, chain)
		for _, lv := range []struct {
			level, id   string
			used, limit float64
		}{{"project", pr.ID, prjUsed, prjLimit}, {"workspace", pr.WorkspaceID, wsUsed, wsLimit}} {
			state := dbLevel(lv.used, lv.limit, warn)
			if state == "full" {
				full[pr.ID] = true
			}
			if state != "ok" {
				s.notifyDBQuota(ctx, pr, lv.level, lv.id, state, lv.used, lv.limit)
			}
		}
	}
	for _, m := range live {
		want := full[m.p.ID] && setDBQuotaReadOnly.Get(s.cfg, s.chainProject(m.p))
		_, err := s.st.GetRecord(ctx, kindDBReadOnly, m.id)
		has := err == nil
		if want == has {
			continue
		}
		if err := s.setDBReadOnly(ctx, m, want); err != nil {
			s.log.Warn("database quota: read-only switch failed", "resource", m.id, "on", want, "err", err)
		}
	}
}

func (s *Server) setDBReadOnly(ctx context.Context, m measured, on bool) error {
	c, _, err := s.connectDB(ctx, m.e, m.r, m.d)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	ro, ok := c.(dbx.ReadOnly)
	if !ok {
		return nil // Redis, MongoDB: only the explorer and new databases are refused
	}
	if err := ro.SetReadOnly(ctx, on); err != nil {
		return err
	}
	if !on {
		return s.st.DeleteRecord(ctx, kindDBReadOnly, m.id)
	}
	data, _ := json.Marshal(map[string]string{"name": m.r.Name, "environmentId": m.e.ID})
	return s.st.PutRecord(ctx, &store.Record{Kind: kindDBReadOnly, ID: m.id, Scope: "project", ScopeID: m.p.ID, Data: data})
}

func (s *Server) notifyDBQuota(ctx context.Context, pr *domain.Project, level, scopeID, state string, used, limit float64) {
	if s.p2.notify == nil {
		return
	}
	n := notify.Notification{Event: "database.quota_warning", Severity: notify.Warning,
		Title: fmt.Sprintf("Databases in %s %s use %.0f%% of their storage quota", level, pr.Name, used*100/limit),
		Body: fmt.Sprintf("They store %s of %s (quota.%s.database_bytes). Delete data you no longer need, or ask an admin to raise the quota in Settings → Team → Quotas.",
			humanize.IBytes(uint64(used)), humanize.IBytes(uint64(limit)), level),
		Link: "/p/" + pr.ID, ProjectID: pr.ID, DedupKey: "db.quota." + state + ":" + level + ":" + scopeID}
	if level == "workspace" {
		n.ProjectID, n.Title = "", fmt.Sprintf("Databases in this workspace use %.0f%% of their storage quota", used*100/limit)
	}
	if state == "full" {
		n.Event, n.Severity = "database.quota_exceeded", notify.Critical
		n.Body += " Until then the explorer refuses writes that don't free space and no new database can be added."
	}
	if err := s.p2.notify.Send(ctx, n); err != nil {
		s.log.Warn("database quota notification not sent", "project", pr.ID, "err", err)
	}
}

// dbQuotaFull refuses a change that would add database storage in pr while
// its databases are at their quota; what names it ("A write to Orders DB").
func (s *Server) dbQuotaFull(ctx context.Context, pr *domain.Project, what string) error {
	q := s.Quota()
	if q == nil || pr == nil {
		return nil
	}
	s.data.mu.Lock()
	prj, ws := dbUsage(s.data.sizes, pr.ID, pr.WorkspaceID)
	s.data.mu.Unlock()
	err := q.Allow(ctx, quota.Scope{WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID}, quota.DatabaseBytes, quota.Use{Workspace: ws, Project: prj}, 1)
	var qe *quota.Error
	if !errors.As(err, &qe) {
		return err
	}
	return problem(http.StatusForbidden, "quota_exceeded", "Database storage quota reached",
		fmt.Sprintf("%s is refused: the %s's databases store %s of their %s quota (%s, measured every db.size.interval). "+
			"Free space first (DELETE, DROP and TRUNCATE still run in the explorer), or ask an admin to raise %s in Settings → Team → Quotas.",
			what, qe.Level, humanize.IBytes(uint64(qe.Used)), humanize.IBytes(uint64(qe.Limit)), qe.Setting, qe.Setting))
}

// freesSpace reports statements that only remove data, which stay allowed at
// the quota so people can get back under it.
func freesSpace(engine, query string) bool {
	q := strings.TrimSpace(query)
	if engine == "mongo" {
		var doc map[string]json.RawMessage
		if json.Unmarshal([]byte(q), &doc) != nil || len(doc) == 0 {
			return false
		}
		first := strings.TrimLeft(q, "{ \t\r\n")
		for _, k := range []string{`"delete"`, `"drop"`, `"dropDatabase"`, `"dropIndexes"`} {
			if strings.HasPrefix(first, k) {
				return true
			}
		}
		return false
	}
	word, _, _ := strings.Cut(strings.ToLower(q), " ")
	word = strings.TrimSuffix(word, ";")
	switch engine {
	case "couchdb", "qdrant": // one HTTP request: DELETE, CouchDB's _purge, Qdrant's points/delete
		line, _, _ := strings.Cut(strings.ToLower(q), "\n")
		return word == "delete" || (word == "post" && (strings.Contains(line, "/_purge") || strings.Contains(line, "/points/delete")))
	case "redis":
		return word == "del" || word == "unlink" || word == "flushdb" || word == "flushall"
	default: // SQL
		return word == "delete" || word == "drop" || word == "truncate"
	}
}

// dbSizeOf is the last measurement of one database (zero when none yet).
func (s *Server) dbSizeOf(id string) (dbSize, bool) {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	v, ok := s.data.sizes[id]
	return v, ok
}
