package api

// Databases (docs/08-data-and-storage.md "Explorer", "Pooling, extensions"):
// what a database resource is and offers, the explorer (the server connects to
// the running database on the private network through core/dbx; the browser
// never does), the PgBouncer toggle and the Postgres extensions panel.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
)

var (
	dbScopes             = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)
	setExplorerConnect   = config.NewDuration("db.explorer.connect_timeout", 5*time.Second, config.Desc("Explorer connect timeout", "How long the explorer waits to reach and log in to a database."), config.UnitOf("ms"), config.Range(500, 120_000), dbScopes)
	setExplorerStatement = config.NewDuration("db.explorer.statement_timeout", 15*time.Second, config.Desc("Explorer statement timeout", "Longest a query or page may run; the database cancels it after that."), config.UnitOf("ms"), config.Range(100, 600_000), dbScopes)
	setExplorerMaxRows   = config.NewInt("db.explorer.max_rows", 500, config.Desc("Explorer rows per page", "Most rows, documents or keys one result returns; more are paged or cut."), config.Range(10, 10_000), dbScopes)
	setExplorerMaxCell   = config.NewInt("db.explorer.max_cell_bytes", 16<<10, config.Desc("Explorer cell size", "Longer values are cut in results (shown with …)."), config.UnitOf("bytes"), config.Range(256, 1<<20), dbScopes)
	setExplorerWrites    = config.NewBool("db.explorer.allow_writes", true, config.Desc("Explorer write mode", "Allow Write mode in the explorer (each write still needs confirming and is recorded in the activity feed). Off: the explorer is read-only."), dbScopes)
	setPoolerMode        = config.NewEnum("db.pooler.mode", "transaction", []string{"transaction", "session", "statement"}, config.Desc("Default pool mode", "PgBouncer's pool mode when pooling is turned on. Transaction pooling breaks LISTEN/NOTIFY, session advisory locks and SET; apps that need them use DATABASE_UNPOOLED_URL."), dbScopes)
	setPoolerClients     = config.NewInt("db.pooler.max_client_conn", 200, config.Desc("Pooler client connections", "Most client connections PgBouncer accepts."), config.Range(10, 100_000), dbScopes)
	setPoolerPool        = config.NewInt("db.pooler.default_pool_size", 20, config.Desc("Pooler server connections", "Server connections PgBouncer keeps per database and user."), config.Range(1, 10_000), dbScopes)
	setPoolerImageTag    = config.NewString("db.pooler.image_tag", "v1.26.1-p0@sha256:488422e38cff912895d0d65d8963fcd306e6ac589a724398b6eb8e294e94d624", config.Desc("PgBouncer image tag", "Tag (and digest) of edoburu/pgbouncer the pooler runs, pinned so every pooler runs the same tested build. Use tag@sha256:… or a plain tag."), config.IsAdvanced(), dbScopes)
)

const activityDBWrite = "database.write" // activity kind: a write ran in the explorer (until core/audit exists)

// DatabaseView is what a database resource is and what it offers.
type DatabaseView struct {
	Engine     string            `json:"engine" doc:"postgres, mysql (also MariaDB), redis (also Valkey and Dragonfly), mongo, couchdb or qdrant; empty when Kild can't open it (ScyllaDB, ClickHouse…)."`
	Template   *templates.Meta   `json:"template,omitempty" doc:"What it keeps of its template (spec.template)."`
	Image      string            `json:"image,omitempty"`
	Version    string            `json:"version,omitempty" doc:"The image tag."`
	Running    bool              `json:"running" doc:"A deployment is serving; the explorer needs one."`
	Deployment string            `json:"deploymentId,omitempty"`
	Explorer   bool              `json:"explorer"`
	Extensions bool              `json:"extensions" doc:"The extensions panel applies (Postgres)."`
	Pooling    *PoolingView      `json:"pooling,omitempty" doc:"Postgres only."`
	Connect    []string          `json:"connect" doc:"Variables a connected service gets."`
	Backup     *templates.Backup `json:"backup,omitempty" doc:"How backups dump and restore it."`
	SizeBytes  int64             `json:"sizeBytes,omitempty" doc:"What it stores (all databases, tables plus indexes; Redis: memory; CouchDB: database files; Qdrant: not measured), measured every db.size.interval."`
	SizeAt     *time.Time        `json:"sizeMeasuredAt,omitempty"`
}

// PoolingView is a Postgres database's PgBouncer.
type PoolingView struct {
	Enabled         bool   `json:"enabled"`
	ResourceID      string `json:"resourceId,omitempty" doc:"The pooler resource."`
	Name            string `json:"name,omitempty"`
	Mode            string `json:"mode"`
	MaxClientConn   int    `json:"maxClientConn"`
	DefaultPoolSize int    `json:"defaultPoolSize"`
}

func (s *Server) engineOf(r *domain.Resource) string {
	if m := templateMeta(r); m != nil && m.Engine != "" {
		return m.Engine
	}
	if r.InHA(domain.HADatabase, domain.HAMember) {
		return "postgres"
	}
	c, err := bundledCatalog()
	if err != nil {
		return ""
	}
	return c.EngineOf(specOf(r).imageRef())
}

func (sp resourceSpec) imageRef() string {
	if sp.Source != nil {
		return sp.Source.Image
	}
	return ""
}

// poolerOf is the pooler resource of database id in doc.
func poolerOf(doc *domain.Document, id string) (string, *domain.Resource) {
	for pid, r := range doc.Resources {
		if m := templateMeta(r); m != nil && m.PoolerOf == id {
			return pid, r
		}
	}
	return "", nil
}

func (s *Server) databaseView(ctx context.Context, e *domain.Environment, doc *domain.Document, id string, r *domain.Resource) (*DatabaseView, error) {
	img := specOf(r).imageRef()
	v := &DatabaseView{Engine: s.engineOf(r), Template: templateMeta(r), Image: img, Version: templates.Tag(img), Connect: connectKeys(r)}
	if v.Template != nil {
		v.Backup = v.Template.Backup
	}
	if v.Connect == nil {
		v.Connect = []string{}
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	if d := whereDB(doc, serving, id).front; d != nil && d.State == domain.DeployActive {
		v.Running, v.Deployment = true, d.ID
	}
	v.Explorer = v.Engine != ""
	if sz, ok := s.dbSizeOf(id); ok {
		v.SizeBytes, v.SizeAt = sz.Bytes, &sz.At
	}
	if v.Engine == "postgres" {
		v.Extensions = true
		chain := s.envChain(ctx, e)
		pv := &PoolingView{Mode: setPoolerMode.Get(s.cfg, chain), MaxClientConn: setPoolerClients.Get(s.cfg, chain), DefaultPoolSize: setPoolerPool.Get(s.cfg, chain)}
		if pid, pr := poolerOf(doc, id); pr != nil {
			pv.Enabled, pv.ResourceID, pv.Name = true, pid, pr.Name
			pv.Mode = firstNonEmpty(pr.Variables["POOL_MODE"].Value, pv.Mode)
			if n, err := strconv.Atoi(pr.Variables["MAX_CLIENT_CONN"].Value); err == nil {
				pv.MaxClientConn = n
			}
			if n, err := strconv.Atoi(pr.Variables["DEFAULT_POOL_SIZE"].Value); err == nil {
				pv.DefaultPoolSize = n
			}
		}
		v.Pooling = pv
	}
	return v, nil
}

func (s *Server) dbOptions(ctx context.Context, e *domain.Environment) dbx.Options {
	c := s.envChain(ctx, e)
	return dbx.Options{ConnectTimeout: setExplorerConnect.Get(s.cfg, c), StatementTimeout: setExplorerStatement.Get(s.cfg, c),
		MaxRows: setExplorerMaxRows.Get(s.cfg, c), MaxCellBytes: setExplorerMaxCell.Get(s.cfg, c)}
}

// openDB connects the explorer to resource id's serving deployment.
func (s *Server) openDB(ctx context.Context, p *auth.Principal, id string) (dbx.Client, *domain.Environment, *domain.Resource, string, error) {
	// Reading a database's rows can reveal anything in it: Edit, not Read.
	e, _, head, r, err := s.resource(ctx, p, authz.Edit, id)
	if err != nil {
		return nil, nil, nil, "", err
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return nil, nil, nil, "", err
	}
	c, engine, err := s.connectDB(ctx, e, r, whereDB(head.Document, serving, id))
	if err != nil {
		return nil, nil, nil, "", err
	}
	return c, e, r, engine, nil
}

// dbAt is where a database answers and what knows its credentials. Both are
// the same deployment, except in a high-availability group (D360): there the proxy answers,
// and any member that runs was started with the credentials.
type dbAt struct{ front, own *domain.Deployment }

func whereDB(doc *domain.Document, serving map[string]*domain.Deployment, id string) dbAt {
	at := dbAt{serving[domain.HAFront(doc, id)], serving[id]}
	for _, p := range domain.HAParts(doc, id) {
		if d := serving[p]; d != nil && doc.Resources[p].InHA(domain.HAMember) && (at.own == nil || d.Revision > at.own.Revision) {
			at.own = d // the one started last has the password of now
		}
	}
	if at.own == nil {
		at.front = nil
	}
	return at
}

// endpoint is the database's address with the environment that has its credentials.
func (s *Server) endpoint(ctx context.Context, at dbAt) (*deploy.Endpoint, error) {
	ep, err := s.deploy.Endpoint(ctx, at.front)
	if err == nil && at.own.ID != at.front.ID {
		ep.Env, err = s.deploy.RunEnv(ctx, at.own)
	}
	return ep, err
}

// connectDB opens the running database r with its own credentials. No authorization: callers check.
func (s *Server) connectDB(ctx context.Context, e *domain.Environment, r *domain.Resource, at dbAt) (dbx.Client, string, error) {
	engine := s.engineOf(r)
	if engine == "" {
		return nil, "", problem(http.StatusUnprocessableEntity, "not_a_database", "Kild can't open this one",
			fmt.Sprintf("%s runs %q, which isn't an engine the explorer knows (Postgres, MySQL/MariaDB, Redis/Valkey/Dragonfly, MongoDB, CouchDB, Qdrant). Deploy it from a database template, or open its own client inside it with `kild shell %s` (ScyllaDB: cqlsh -u \"$SCYLLA_USER\" -p \"$SCYLLA_PASSWORD\").", r.Name, specOf(r).imageRef(), r.Name))
	}
	if at.front == nil || at.front.State != domain.DeployActive {
		return nil, "", problem(http.StatusConflict, "database_not_running", r.Name+" isn't running",
			"The explorer connects to the running database, and there is none. Deploy it (Review › Deploy in the canvas bar) or wake it, then try again.")
	}
	ep, err := s.endpoint(ctx, at)
	if err != nil {
		return nil, "", problem(http.StatusServiceUnavailable, "database_unreachable", "Can't find "+r.Name+" on the private network",
			err.Error()+". Check the network component in Settings › Components and that the database's deployment is Running; redeploying it reattaches it.")
	}
	port := 0
	if m := templateMeta(r); m != nil {
		port = m.Port
	}
	u, err := explorerURL(engine, ep.Env, ep.IP, port)
	if err != nil {
		return nil, "", problem(http.StatusUnprocessableEntity, "database_credentials", "Can't tell how to log in to "+r.Name, err.Error())
	}
	if u, err = ep.Reach(u); err != nil {
		return nil, "", problem(http.StatusServiceUnavailable, "database_unreachable", "Can't reach "+r.Name, err.Error())
	}
	c, err := dbx.Open(ctx, dbx.Engine(engine), u, s.dbOptions(ctx, e))
	if err != nil {
		return nil, "", dbProblem(err)
	}
	return c, engine, nil
}

// explorerURL builds the connection URL to the database at ip from the
// variables it was started with. It never uses DATABASE_URL's host: with
// pooling on, that is the pooler.
func explorerURL(engine string, env map[string]string, ip string, port int) (string, error) {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := env[k]; v != "" {
				return v
			}
		}
		return ""
	}
	hostport := func(def int) string {
		if port == 0 {
			port = def
		}
		return net.JoinHostPort(ip, strconv.Itoa(port))
	}
	switch engine {
	case "postgres":
		user := firstNonEmpty(get("POSTGRES_USER", "PGUSER"), "postgres")
		pw := get("POSTGRES_PASSWORD", "PGPASSWORD")
		if pw == "" {
			return "", errors.New("it has no POSTGRES_PASSWORD variable; set one (and redeploy) so the explorer can log in")
		}
		db := firstNonEmpty(get("POSTGRES_DB", "PGDATABASE"), user)
		return (&url.URL{Scheme: "postgresql", User: url.UserPassword(user, pw), Host: hostport(5432), Path: "/" + db, RawQuery: "sslmode=disable"}).String(), nil
	case "mysql":
		user, pw := "root", get("MYSQL_ROOT_PASSWORD", "MARIADB_ROOT_PASSWORD")
		if pw == "" {
			user, pw = get("MYSQL_USER", "MARIADB_USER"), get("MYSQL_PASSWORD", "MARIADB_PASSWORD")
		}
		if user == "" || pw == "" {
			return "", errors.New("it has neither MYSQL_ROOT_PASSWORD (MARIADB_ROOT_PASSWORD) nor MYSQL_USER and MYSQL_PASSWORD; set them and redeploy")
		}
		return (&url.URL{Scheme: "mysql", User: url.UserPassword(user, pw), Host: hostport(3306), Path: "/" + get("MYSQL_DATABASE", "MARIADB_DATABASE")}).String(), nil
	case "redis":
		pw := get("REDIS_PASSWORD")
		if pw == "" {
			if u, err := url.Parse(get("REDIS_URL")); err == nil && u.User != nil {
				pw, _ = u.User.Password()
			}
		}
		u := &url.URL{Scheme: "redis", Host: hostport(6379)}
		if pw != "" {
			u.User = url.UserPassword("default", pw)
		}
		return u.String(), nil
	case "mongo":
		u := &url.URL{Scheme: "mongodb", Host: hostport(27017), Path: "/"}
		if user := get("MONGO_INITDB_ROOT_USERNAME"); user != "" {
			u.User, u.RawQuery = url.UserPassword(user, get("MONGO_INITDB_ROOT_PASSWORD")), "authSource=admin"
		}
		return u.String(), nil
	case "couchdb":
		user, pw := get("COUCHDB_USER"), get("COUCHDB_PASSWORD")
		if user == "" || pw == "" {
			return "", errors.New("it has no COUCHDB_USER and COUCHDB_PASSWORD (the admin CouchDB 3 needs); set both and redeploy")
		}
		return (&url.URL{Scheme: "http", User: url.UserPassword(user, pw), Host: hostport(5984)}).String(), nil
	case "qdrant":
		u := &url.URL{Scheme: "http", Host: hostport(6333)}
		if key := get("QDRANT__SERVICE__API_KEY"); key != "" { // the full key: the read-only one can't run Write mode
			u.User = url.UserPassword("", key)
		}
		return u.String(), nil
	}
	return "", fmt.Errorf("unknown engine %q", engine)
}

// dbProblem turns a dbx error into a problem that says what, why and how to fix it.
func dbProblem(err error) error {
	var de *dbx.Error
	if !errors.As(err, &de) {
		return err
	}
	status := map[string]int{"unreachable": 503, "auth_failed": 502, "timeout": 504, "read_only": 403, "syntax": 422, "not_found": 404,
		"multiple_statements": 422, "unsupported": 422, "query_failed": 422}[de.Code]
	if status == 0 {
		status = 422
	}
	detail := de.Detail
	if de.Fix != "" {
		detail = strings.TrimSpace(strings.TrimSuffix(detail, ".") + ". " + de.Fix)
	}
	return problem(status, "db_"+de.Code, de.Title, detail)
}

func (s *Server) recordDBWrite(ctx context.Context, e *domain.Environment, id string, r *domain.Resource, what string) {
	if utf8.RuneCountInString(what) > 300 {
		what = string([]rune(what)[:300]) + "…"
	}
	if err := s.st.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activityDBWrite, EnvironmentID: e.ID, ResourceID: id,
			Text: "Ran a write on " + r.Name + " in the explorer", Message: what}))
	}); err != nil {
		s.log.Warn("record database write", "resource", id, "err", err)
	}
}

var poolModes = []string{"transaction", "session", "statement"}

func (s *Server) registerDatabase() {
	tags := []string{"Databases"}

	huma.Register(s.api, huma.Operation{OperationID: "get-database", Method: http.MethodGet, Path: "/v1/resources/{id}/database", Tags: tags,
		Summary: "What a database is and offers", Description: "Engine, template metadata, whether it runs, pooling, extensions, connect variables and the backup commands (core/backup reads these). Uses your draft when you have one."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body *DatabaseView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			r := doc.Resources[in.ID]
			if r == nil {
				return nil, s.fail(fmt.Errorf("resource %s: %w (deleted in your draft)", in.ID, store.ErrNotFound))
			}
			v, err := s.databaseView(ctx, e, doc, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *DatabaseView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-database-objects", Method: http.MethodGet, Path: "/v1/resources/{id}/database/objects", Tags: tags,
		Summary: "Tables, collections or keyspaces", Description: "What the explorer can browse: SQL tables and views with estimated rows, Mongo collections, Redis databases with key counts, CouchDB databases with document counts, Qdrant collections."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body []dbx.Object }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			c, _, _, _, err := s.openDB(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			objs, err := c.Objects(ctx)
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			if objs == nil {
				objs = []dbx.Object{}
			}
			return &struct{ Body []dbx.Object }{objs}, nil
		})

	type browseIn struct {
		ID      string `path:"id"`
		Schema  string `query:"schema" doc:"SQL schema or Mongo database."`
		Name    string `query:"name" doc:"Table, collection, CouchDB database, or Redis database (db0…)."`
		Key     string `query:"key" doc:"Redis: show this key's value."`
		Pattern string `query:"pattern" doc:"Redis: keys matching this glob (default *)."`
		Cursor  string `query:"cursor" doc:"The previous page's next."`
		Limit   int    `query:"limit" minimum:"0" maximum:"10000" doc:"0: db.explorer.max_rows."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "browse-database", Method: http.MethodGet, Path: "/v1/resources/{id}/database/browse", Tags: tags,
		Summary: "One page of a table, collection or keyspace", Description: "Read-only. Rows in primary-key order, documents (Mongo, CouchDB by id), Qdrant points with their payloads, or Redis keys (with key, a key's value). Page with cursor."},
		func(ctx context.Context, in *browseIn) (*struct{ Body *dbx.Result }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			c, _, _, _, err := s.openDB(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			res, err := c.Browse(ctx, dbx.BrowseRequest{Schema: in.Schema, Name: in.Name, Key: in.Key, Pattern: in.Pattern, Cursor: in.Cursor, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			return &struct{ Body *dbx.Result }{res}, nil
		})

	type classifyIn struct {
		ID   string `path:"id"`
		Body struct {
			Query string `json:"query" maxLength:"1048576"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "classify-database-query", Method: http.MethodPost, Path: "/v1/resources/{id}/database/classify", Tags: tags,
		Summary: "Would this statement write?", Description: "A static read, without running it: whether it writes, whether it's dangerous (and needs the database's name typed to run) and why."},
		func(ctx context.Context, in *classifyIn) (*struct{ Body dbx.Classification }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			engine := s.engineOf(r)
			if engine == "" {
				return nil, s.fail(problem(http.StatusUnprocessableEntity, "not_a_database", "Kild can't open this one", r.Name+" isn't a database the explorer knows."))
			}
			return &struct{ Body dbx.Classification }{dbx.Classify(dbx.Engine(engine), in.Body.Query)}, nil
		})

	type queryIn struct {
		ID   string `path:"id"`
		Body struct {
			Query   string `json:"query" minLength:"1" maxLength:"1048576" doc:"One SQL statement, Redis command line, Mongo command document (JSON), or for CouchDB and Qdrant one HTTP request: METHOD /path, then an optional JSON body."`
			Write   bool   `json:"write,omitempty" doc:"Run it able to write. false (default): read-only, the database refuses writes."`
			Confirm string `json:"confirm,omitempty" doc:"Needed with write: any text for an ordinary write; the database's name, typed exactly, for a dangerous one (see classify)."`
		}
	}
	type queryOut struct {
		Body struct {
			Result         *dbx.Result        `json:"result"`
			Classification dbx.Classification `json:"classification"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "query-database", Method: http.MethodPost, Path: "/v1/resources/{id}/database/query", Tags: tags,
		Summary: "Run a statement", Description: "Read-only unless write is true (then confirm is required and the write is recorded in the activity feed). One statement per call; db.explorer.statement_timeout and db.explorer.max_rows apply."},
		func(ctx context.Context, in *queryIn) (*queryOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			engine := s.engineOf(r)
			cls := dbx.Classify(dbx.Engine(engine), in.Body.Query)
			if in.Body.Write && !freesSpace(engine, in.Body.Query) {
				if err := s.dbQuotaFull(ctx, pr, "A write to "+r.Name); err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Write {
				switch {
				case !setExplorerWrites.Get(s.cfg, s.envChain(ctx, e)):
					return nil, s.fail(problem(http.StatusForbidden, "db_writes_off", "Write mode is turned off",
						"An admin set db.explorer.allow_writes to off here. Run read-only queries, or ask them to turn it on in Settings."))
				case cls.Dangerous && strings.TrimSpace(in.Body.Confirm) != r.Name:
					return nil, s.fail(problem(http.StatusPreconditionRequired, "confirmation_required", "Type the database name to run this",
						fmt.Sprintf("%s Send confirm: %q to run it.", firstNonEmpty(cls.Reason, "This statement is destructive."), r.Name)))
				case strings.TrimSpace(in.Body.Confirm) == "":
					return nil, s.fail(confirmRequired("A write", `"confirm": "yes"`))
				}
			}
			c, _, _, _, err := s.openDB(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			res, err := c.Query(ctx, in.Body.Query, in.Body.Write)
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			if in.Body.Write {
				s.recordDBWrite(ctx, e, in.ID, r, in.Body.Query)
			}
			out := &queryOut{}
			out.Body.Result, out.Body.Classification = res, cls
			return out, nil
		})

	type extView struct {
		dbx.Extension
		Title     string `json:"title,omitempty"`
		Available bool   `json:"available" doc:"The running image has it."`
		Image     string `json:"image,omitempty" doc:"When not available: an image that has it (enabling it stages the switch)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-database-extensions", Method: http.MethodGet, Path: "/v1/resources/{id}/database/extensions", Tags: tags,
		Summary: "Postgres extensions", Description: "Every extension the running image has (installed or not), plus the ones its template knows another image for."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body []extView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			c, _, r, engine, err := s.openDB(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			xc, ok := c.(dbx.Extensions)
			if engine != "postgres" || !ok {
				return nil, s.fail(problem(http.StatusUnprocessableEntity, "extensions_unsupported", "Extensions are a Postgres feature", r.Name+" runs "+engine+"."))
			}
			list, err := xc.Extensions(ctx)
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			out := []extView{}
			have := map[string]bool{}
			for _, x := range list {
				have[x.Name] = true
				out = append(out, extView{Extension: x, Available: true})
			}
			if m := templateMeta(r); m != nil {
				for _, x := range m.Extensions {
					for i := range out {
						if out[i].Name == x.Name {
							out[i].Title = x.Title
						}
					}
					if !have[x.Name] {
						out = append(out, extView{Extension: dbx.Extension{Name: x.Name}, Title: x.Title, Image: variantImage(x.Image, specOf(r).imageRef())})
					}
				}
			}
			return &struct{ Body []extView }{out}, nil
		})

	type setExtIn struct {
		ID   string `path:"id"`
		Name string `path:"name" doc:"Extension name, as in pg_available_extensions."`
		Body struct {
			Enabled bool   `json:"enabled"`
			Cascade bool   `json:"cascade,omitempty" doc:"Disabling: also drop the objects that depend on it."`
			Confirm string `json:"confirm,omitempty" doc:"Disabling: the extension's name, typed."`
		}
	}
	type setExtOut struct {
		Body struct {
			State     string         `json:"state" enum:"enabled,disabled,staged" doc:"staged: it needs another image; the switch is in your draft, deploy it, then enable the extension."`
			Image     string         `json:"image,omitempty"`
			Changeset *ChangesetView `json:"changeset,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-database-extension", Method: http.MethodPut, Path: "/v1/resources/{id}/database/extensions/{name}", Tags: tags,
		Summary: "Turn a Postgres extension on or off",
		Description: "On: CREATE EXTENSION in the running database, or, when the image lacks it, stages a switch to an image that has it. " +
			"Off: DROP EXTENSION, after confirm with its name (cascade also drops what depends on it). Both are recorded in the activity feed."},
		func(ctx context.Context, in *setExtIn) (*setExtOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !extName.MatchString(in.Name) {
				return nil, s.fail(fmt.Errorf("%w: %q is not an extension name", store.ErrInvalid, in.Name))
			}
			if !in.Body.Enabled && in.Body.Confirm != in.Name {
				return nil, s.fail(problem(http.StatusPreconditionRequired, "confirmation_required", "Type the extension name to turn it off",
					fmt.Sprintf("DROP EXTENSION removes %s's types, functions and operators%s. Send confirm: %q.", in.Name, map[bool]string{true: " and everything built on them (cascade)"}[in.Body.Cascade], in.Name)))
			}
			c, e, r, engine, err := s.openDB(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = c.Close() }()
			xc, ok := c.(dbx.Extensions)
			if engine != "postgres" || !ok {
				return nil, s.fail(problem(http.StatusUnprocessableEntity, "extensions_unsupported", "Extensions are a Postgres feature", r.Name+" runs "+engine+"."))
			}
			out := &setExtOut{}
			list, err := xc.Extensions(ctx)
			if err != nil {
				return nil, s.fail(dbProblem(err))
			}
			available := slices.ContainsFunc(list, func(x dbx.Extension) bool { return x.Name == in.Name })
			if in.Body.Enabled && !available {
				img, err := s.stageVariant(ctx, p, e, in.ID, r, in.Name)
				if err != nil {
					return nil, s.fail(err)
				}
				out.Body.State, out.Body.Image, out.Body.Changeset = "staged", img.image, img.cs
				return out, nil
			}
			if err := xc.SetExtension(ctx, in.Name, in.Body.Enabled, in.Body.Cascade); err != nil {
				return nil, s.fail(dbProblem(err))
			}
			verb := map[bool]string{true: "CREATE EXTENSION ", false: "DROP EXTENSION "}[in.Body.Enabled]
			s.recordDBWrite(ctx, e, in.ID, r, verb+in.Name+map[bool]string{true: " CASCADE"}[in.Body.Cascade && !in.Body.Enabled])
			out.Body.State = map[bool]string{true: "enabled", false: "disabled"}[in.Body.Enabled]
			return out, nil
		})

	type poolingIn struct {
		ID   string `path:"id" doc:"The Postgres database."`
		Body struct {
			Enabled         bool      `json:"enabled"`
			Mode            string    `json:"mode,omitempty" enum:"transaction,session,statement,"`
			MaxClientConn   int       `json:"maxClientConn,omitempty" minimum:"0" maximum:"100000"`
			DefaultPoolSize int       `json:"defaultPoolSize,omitempty" minimum:"0" maximum:"10000"`
			Position        *Position `json:"position,omitempty" doc:"Canvas position of a new pooler."`
		}
	}
	type poolingOut struct {
		Body struct {
			Pooling   *PoolingView   `json:"pooling"`
			Changeset *ChangesetView `json:"changeset,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-database-pooling", Method: http.MethodPut, Path: "/v1/resources/{id}/database/pooling", Tags: tags,
		Summary: "Turn PgBouncer pooling on, off, or tune it",
		Description: "On: stages a PgBouncer service (<name>-pooler) and points the database's DATABASE_URL at it, so every connected service pools on its next deploy; DATABASE_UNPOOLED_URL stays direct for migrations and LISTEN/NOTIFY. " +
			"Off: stages the pooler's removal and points DATABASE_URL back. Apply the changeset to take effect."},
		func(ctx context.Context, in *poolingIn) (*poolingOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.setPooling(ctx, p, e, in.ID, in.Body.Enabled, in.Body.Mode, in.Body.MaxClientConn, in.Body.DefaultPoolSize, in.Body.Position)
			if err != nil {
				return nil, s.fail(err)
			}
			return &poolingOut{Body: *out}, nil
		})
}

var extName = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]{0,62}$`)

// variantImage fills ${MAJOR} in an extension's image from the running image's
// tag ("17", "16-alpine", "pg17" → 17).
func variantImage(tmpl, current string) string {
	major := regexp.MustCompile(`\d+`).FindString(templates.Tag(current))
	if major == "" {
		major = "17"
	}
	return strings.ReplaceAll(tmpl, "${MAJOR}", major)
}

type staged struct {
	image string
	cs    *ChangesetView
}

// stageVariant stages a switch to the image that has extension name.
func (s *Server) stageVariant(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, r *domain.Resource, name string) (*staged, error) {
	m := templateMeta(r)
	var x *templates.Extension
	if m != nil {
		for i := range m.Extensions {
			if m.Extensions[i].Name == name {
				x = &m.Extensions[i]
			}
		}
	}
	if x == nil {
		return nil, problem(http.StatusUnprocessableEntity, "extension_unavailable", name+" isn't in this image",
			fmt.Sprintf("%s's image has no %s and Kild knows no image that does. Build an image with it and set it in Settings › Source.", r.Name, name))
	}
	cur := specOf(r).imageRef()
	img := variantImage(x.Image, cur)
	if repo := templates.Repo(cur); repo != "postgres" && repo != templates.Repo(img) {
		return nil, problem(http.StatusConflict, "extension_image_conflict", "That needs a different image",
			fmt.Sprintf("%s runs %s; %s is in %s, which lacks what %s adds. Use an image with both (set it in Settings › Source), or go back to postgres first.", r.Name, cur, name, img, repo))
	}
	ch := &changeIn{ID: e.ID}
	ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", id, &ResourcePatch{Source: &SourceView{Image: img}}
	cs, err := s.stage(ctx, p, e, ch)
	if err != nil {
		return nil, err
	}
	return &staged{img, cs}, nil
}

// setPooling stages the pooler on or off (or retunes it).
func (s *Server) setPooling(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, on bool, mode string, clients, pool int, pos *Position) (*struct {
	Pooling   *PoolingView   `json:"pooling"`
	Changeset *ChangesetView `json:"changeset,omitempty"`
}, error) {
	out := &struct {
		Pooling   *PoolingView   `json:"pooling"`
		Changeset *ChangesetView `json:"changeset,omitempty"`
	}{}
	doc, err := s.draftOrHead(ctx, p, e)
	if err != nil {
		return nil, err
	}
	r := doc.Resources[id]
	if r == nil {
		return nil, fmt.Errorf("resource %s: %w", id, store.ErrNotFound)
	}
	if s.engineOf(r) != "postgres" {
		return nil, problem(http.StatusUnprocessableEntity, "pooling_unsupported", "Pooling is for Postgres", r.Name+" isn't a Postgres database. PgBouncer pools Postgres connections only.")
	}
	if mode != "" && !slices.Contains(poolModes, mode) {
		return nil, fmt.Errorf("%w: mode must be transaction, session or statement", store.ErrInvalid)
	}
	chain := s.envChain(ctx, e)
	values := map[string]string{"UPSTREAM": r.Name, "POOL_MODE": firstNonEmpty(mode, setPoolerMode.Get(s.cfg, chain)),
		"MAX_CLIENT_CONN": strconv.Itoa(cmp0(clients, setPoolerClients.Get(s.cfg, chain))), "DEFAULT_POOL_SIZE": strconv.Itoa(cmp0(pool, setPoolerPool.Get(s.cfg, chain))),
		"IMAGE_TAG": setPoolerImageTag.Get(s.cfg, chain)}
	pid, pr := poolerOf(doc, id)
	unpooled, hasUnpooled := r.Variables["DATABASE_UNPOOLED_URL"]
	switch {
	case on && pr == nil:
		c, err := catalogOrFail()
		if err != nil {
			return nil, err
		}
		in := &DeployTemplateInput{Values: values, Position: pos}
		plan, err := s.render(c.Get("pgbouncer"), in, doc, chain)
		if err != nil {
			return nil, err
		}
		plan.Resources[0].Meta.PoolerOf = id
		if !hasUnpooled { // a database added before templates: keep a direct URL first
			url := r.Variables["DATABASE_URL"].Value
			if url == "" {
				return nil, problem(http.StatusUnprocessableEntity, "pooling_no_url", r.Name+" has no DATABASE_URL",
					"The pooler connects through DATABASE_UNPOOLED_URL (or DATABASE_URL). Add one in its Variables tab, e.g. postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432/${{ POSTGRES_DB }}.")
			}
			ch := &changeIn{ID: e.ID}
			ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", id, &ResourcePatch{Variables: map[string]*string{"DATABASE_UNPOOLED_URL": &url}}
			if _, err := s.stage(ctx, p, e, ch); err != nil {
				return nil, err
			}
		}
		st, err := s.stagePlan(ctx, p, e, plan, in)
		if err != nil {
			return nil, err
		}
		pooler := plan.Resources[0].Name
		pooled := fmt.Sprintf("postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ %s.KILD_PRIVATE_DOMAIN }}:6432/${{ POSTGRES_DB }}", pooler)
		ch := &changeIn{ID: e.ID}
		ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", id, &ResourcePatch{Variables: map[string]*string{"DATABASE_URL": &pooled}}
		if out.Changeset, err = s.stage(ctx, p, e, ch); err != nil {
			_, _ = s.discard(ctx, p, e, st.IDs[plan.Resources[0].Key]) // don't leave half a pooler staged
			return nil, err
		}
	case on: // retune
		ch := &changeIn{ID: e.ID}
		vs := map[string]*string{}
		for _, k := range []string{"POOL_MODE", "MAX_CLIENT_CONN", "DEFAULT_POOL_SIZE"} {
			v := values[k]
			if (k == "POOL_MODE" && mode == "") || (k == "MAX_CLIENT_CONN" && clients == 0) || (k == "DEFAULT_POOL_SIZE" && pool == 0) {
				continue
			}
			vs[k] = &v
		}
		if len(vs) > 0 {
			ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", pid, &ResourcePatch{Variables: vs}
			if out.Changeset, err = s.stage(ctx, p, e, ch); err != nil {
				return nil, err
			}
		}
	case pr != nil: // off
		waiting := dependentsOf(doc, pid) // services that start after the pooler start after the database instead
		ch := &changeIn{ID: e.ID}
		ch.Body.Op, ch.Body.ResourceID, ch.Body.RemoveDependencies = "delete", pid, true
		if _, err := s.stage(ctx, p, e, ch); err != nil {
			return nil, err
		}
		if cs, failed := s.repoint(ctx, p, e, doc, waiting, []string{pid}, id); len(failed) > 0 {
			return nil, problem(http.StatusConflict, "pooler_dependents", "Some services lost their start order", "The pooler's removal is staged, and the services that started after it no longer wait for anything: "+strings.Join(failed, "; ")+".")
		} else if cs != nil {
			out.Changeset = cs
		}
		if hasUnpooled {
			direct := unpooled.Value
			ch := &changeIn{ID: e.ID}
			ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", id, &ResourcePatch{Variables: map[string]*string{"DATABASE_URL": &direct}}
			if out.Changeset, err = s.stage(ctx, p, e, ch); err != nil {
				return nil, err
			}
		}
	}
	doc, err = s.draftOrHead(ctx, p, e)
	if err != nil {
		return nil, err
	}
	v, err := s.databaseView(ctx, e, doc, id, doc.Resources[id])
	if err != nil {
		return nil, err
	}
	out.Pooling = v.Pooling
	return out, nil
}

func cmp0(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
