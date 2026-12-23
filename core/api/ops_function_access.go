package api

// What functions reach through the data API (D358): their tokens (core/functions
// token.go), objects of buckets, SQL over HTTP (core/dataapi/sql), and the list
// of a function's connections with code for each.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	sqlapi "github.com/lu2000luk/kild/core/dataapi/sql"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/s3gw"
	"github.com/lu2000luk/kild/core/s3gw/buckets"
	"github.com/lu2000luk/kild/core/store"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
)

// registerFunctionAccess wires it onto the queues' data API and key (called by registerQueueResources).
func (s *Server) registerFunctionAccess(q *queuesState) {
	s.fn.Data = &functions.DataAPI{
		Handler: q.data,
		Mint: func(envID, fid string, until time.Time) (string, error) {
			if len(q.root.Secret) == 0 {
				return "", errors.New("the data API's signing key is not loaded")
			}
			return dataapi.MintFunction(dataapi.EnvKey(q.root, envID), fid, until), nil
		},
		Origin: func(projectID string) string {
			u, err := url.Parse(s.dataURL(projectID))
			if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" || strings.ContainsAny(u.Host, "%@ ") {
				return "" // the runner would refuse all functions' tokens for it
			}
			return u.Scheme + "://" + u.Host
		},
		Head: func(ctx context.Context, envID string) (*domain.Document, error) {
			doc, _, err := s.index.state(ctx, envID)
			return doc, err
		},
		Fork: func(ctx context.Context, envID string) (bool, error) {
			p, err := previews.Get(ctx, s.st, envID)
			if errors.Is(err, previews.ErrNotPreview) {
				return false, nil
			}
			return err == nil && p.Fork, err
		},
	}
	s.registerBucketData(q.data)
	q.sql.Server = sqlapi.New(sqlapi.Options{Config: s.cfg, Log: s.log.With("area", "sql over http"), Open: s.openSQL,
		Secret: func(env string) ([]byte, error) {
			if len(q.root.Secret) == 0 {
				return nil, errors.New("the data API's signing key is not loaded")
			}
			return dataapi.EnvKey(q.root, env).Secret, nil
		}})
	q.sql.Register(q.data)
	s.registerFunctionConnections()
}

func (s *Server) startFunctionAccess(ctx context.Context) {
	s.wg.Go(func() {
		defer s.qr.sql.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(functions.SetReconcile.Get(s.cfg, config.Instance)):
			}
			if err := s.dropSQLRoles(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("functions' roles in databases", "err", err)
			}
		}
	})
}

// grantFunction is dataapi.Options.Grant.
func (s *Server) grantFunction(ctx context.Context, fn dataapi.Resource, ref string) (dataapi.Resource, []string, error) {
	id, verbs, err := s.fn.Grant(ctx, fn.Env, fn.ID, ref)
	if err != nil {
		return dataapi.Resource{}, nil, err
	}
	res, err := s.dataResource(ctx, id)
	if errors.Is(err, dataapi.ErrUnknown) || err == nil && res.Env != fn.Env { // deleted a moment ago
		return dataapi.Resource{}, nil, dataapi.ErrNoEdge
	}
	return res, verbs, err
}

func (s *Server) recheckFunction() time.Duration {
	return functions.SetTokenRecheck.Get(s.cfg, config.Instance)
}

// ---- buckets ----

// registerBucketData adds the objects of a bucket to the data API. The S3
// gateway has far more; this is what a function without an S3 client needs.
func (s *Server) registerBucketData(d *dataapi.Server) {
	d.BodyMax("buckets", func(config.Chain) int64 { return int64(s3gw.SetMaxObjectBytes.Get(s.cfg, config.Instance)) })
	open := func(h func(w http.ResponseWriter, r *http.Request, rec *buckets.Record, b *s3gw.Bucket)) dataapi.Handler {
		return func(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
			e, err := s.st.GetEnvironment(r.Context(), res.Env)
			if err != nil {
				writeErr(w, s.fail(err))
				return
			}
			rec, err := s.bucketRecord(r.Context(), e, res.ID)
			if err != nil {
				writeErr(w, s.fail(err))
				return
			}
			b, err := s.openBucket(rec)
			if err != nil {
				writeErr(w, s.fail(err))
				return
			}
			h(w, r, rec, b)
		}
	}
	key := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		k := r.PathValue("key")
		if k == "" || len(k) > 1024 {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_key", "Bad object key", "The object's key is what follows /objects/, 1 to 1024 bytes, each part percent-encoded.")
			return "", false
		}
		return k, true
	}
	d.Handle("buckets", http.MethodGet, "objects", dataapi.VerbRead, open(func(w http.ResponseWriter, r *http.Request, _ *buckets.Record, b *s3gw.Bucket) {
		q := r.URL.Query()
		limit, err := strconv.Atoi(firstNonEmpty(q.Get("limit"), "0"))
		if err != nil || limit < 0 {
			writeProblem(w, http.StatusBadRequest, "invalid", "Bad limit", "limit is a whole number from 1 to 1000; leave it out for s3.api.list_max.")
			return
		}
		page, err := s.listObjects(r.Context(), b, q.Get("prefix"), q.Get("delimiter"), q.Get("after"), limit)
		if err != nil {
			writeErr(w, s.fail(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page) // the client may have left
	}))
	d.Handle("buckets", http.MethodGet, "objects/{key...}", dataapi.VerbRead, open(func(w http.ResponseWriter, r *http.Request, _ *buckets.Record, b *s3gw.Bucket) {
		if k, ok := key(w, r); ok {
			s.serveObject(w, r, b, k)
		}
	}))
	d.Handle("buckets", http.MethodPut, "objects/{key...}", dataapi.VerbWrite, open(func(w http.ResponseWriter, r *http.Request, rec *buckets.Record, b *s3gw.Bucket) {
		if k, ok := key(w, r); ok {
			s.storeObject(w, r, rec, b, k)
		}
	}))
	d.Handle("buckets", http.MethodDelete, "objects/{key...}", dataapi.VerbWrite, open(func(w http.ResponseWriter, r *http.Request, rec *buckets.Record, b *s3gw.Bucket) {
		k, ok := key(w, r)
		if !ok {
			return
		}
		res, err := b.Storage.DeleteObjects(r.Context(), connect.NewRequest(&storagev1.DeleteObjectsRequest{Bucket: b.Backend, Keys: []string{k}}))
		if err != nil {
			writeErr(w, s.fail(storageErr(err)))
			return
		}
		for _, one := range res.Msg.Results {
			if one.Error != "" {
				writeProblem(w, http.StatusServiceUnavailable, "storage_unavailable", "The object was not deleted", one.Error+". Try again in a moment.")
				return
			}
		}
		s.storage.svc.Forget(rec.Name)
		w.WriteHeader(http.StatusNoContent)
	}))
}

// ---- SQL over HTTP ----

// sqlAccess is SQL over HTTP with what the core keeps for it.
type sqlAccess struct {
	*sqlapi.Server
	logins sync.Map // database → sqlLogin
	noted  sync.Map // ids of the sqlRoleKind records this process wrote

	mu    sync.Mutex
	fails map[string]int // record → times its role could not be dropped
	after map[string]time.Time
}

type sqlLogin struct {
	db  sqlapi.Database
	dep string
	at  time.Time
}

var sqlEngines = []string{"postgres", "mysql"}

// openSQL is how sqlapi reaches a database as its administrator. A sleeping one
// is woken first, unless its environment's sleep schedule says no.
func (s *Server) openSQL(ctx context.Context, res dataapi.Resource) (sqlapi.Database, error) {
	doc, latest, err := s.index.state(ctx, res.Env)
	if err != nil {
		return sqlapi.Database{}, err
	}
	r := doc.Resources[res.ID]
	if r == nil {
		return sqlapi.Database{}, dataapi.ErrUnknown
	}
	engine := s.engineOf(r)
	if r.Kind != domain.KindService && r.Kind != domain.KindDatabase || !slices.Contains(sqlEngines, engine) {
		return sqlapi.Database{Engine: "none"}, nil // sqlapi says what does
	}
	if fn, ok := dataapi.Caller(ctx); ok {
		if err := s.noteSQLRole(ctx, res, fn); err != nil {
			return sqlapi.Database{}, err
		}
	}
	// A new deployment is seen at once here. One that moved without a new one within this time.
	d := latest[res.ID]
	if v, ok := s.qr.sql.logins.Load(res.ID); ok && d != nil && d.State == domain.DeployActive {
		if l := v.(sqlLogin); l.dep == d.ID && time.Since(l.at) < functions.SetServingCacheTTL.Get(s.cfg, config.Instance) {
			return l.db, nil
		}
	}
	refuse := func(status int, code, title, detail string) (sqlapi.Database, error) {
		return sqlapi.Database{}, &dataapi.Refusal{Status: status, Code: code, Title: title, Detail: detail}
	}
	port := map[string]int{"postgres": 5432, "mysql": 3306}[engine]
	if m := templateMeta(r); m != nil && m.Port != 0 {
		port = m.Port
	}
	ctx, cancel := context.WithTimeout(ctx, deploy.WakeTimeout(s.cfg))
	defer cancel()
	addr, err := s.deploy.Address(ctx, res.Env, domain.HAFront(doc, res.ID), port)
	if errors.Is(err, deploy.ErrNotServing) {
		return refuse(http.StatusConflict, "database_not_running", r.Name+" is not running", "The function is connected to it, but it has no running deployment. Deploy it, or resume it if it was paused.")
	}
	if err != nil {
		// The reason can name images, hosts and paths, and a function may show its visitors what it is told.
		s.log.Warn("sql over http: the database did not start", "database", res.ID, "err", err)
		return refuse(http.StatusServiceUnavailable, "database_not_ready", r.Name+" did not start", "It was asleep or restarting and is not up yet. Nothing was run. Try again in a moment; its page in Kild says what went wrong.")
	}
	serving, err := s.st.ServingDeployments(ctx, res.Env)
	if err != nil {
		return sqlapi.Database{}, err
	}
	if d = whereDB(doc, serving, res.ID).own; d == nil {
		return refuse(http.StatusConflict, "database_not_running", r.Name+" is not running", "It stopped just now. Deploy it, or try again if a deployment is on its way.")
	}
	env, err := s.deploy.RunEnv(ctx, d)
	if err != nil {
		return sqlapi.Database{}, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return sqlapi.Database{}, err
	}
	raw, err := explorerURL(engine, env, host, port)
	if err != nil {
		return refuse(http.StatusConflict, "database_credentials", "Kild cannot log in to "+r.Name, sentenceCase(err.Error())+".")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return sqlapi.Database{}, errors.New("the database's address could not be put together") // not err: it quotes the password
	}
	pw, _ := u.User.Password()
	db := sqlapi.Database{Engine: engine, Host: host, Port: port, User: u.User.Username(), Password: pw, Name: strings.TrimPrefix(u.Path, "/")}
	switch {
	case engine == "mysql" && db.User != "root":
		return refuse(http.StatusConflict, "database_credentials", "Kild cannot make a user in "+r.Name, "Each function gets a user of its own, which only root can make, and this database has no MYSQL_ROOT_PASSWORD (or MARIADB_ROOT_PASSWORD) variable. Set it to root's password and redeploy the database.")
	case db.Name == "":
		return refuse(http.StatusConflict, "no_database", r.Name+" names no database", "Functions work in the database its MYSQL_DATABASE variable names (or MARIADB_DATABASE), and it is not set. Set it and redeploy the database.")
	}
	s.qr.sql.logins.Store(res.ID, sqlLogin{db, d.ID, time.Now()})
	return db, nil
}

func sentenceCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// sqlRoleKind is the record of a role that was made for a function in a
// database, so that it is dropped once nothing connects them, also after a
// restart of Kild.
const sqlRoleKind = "function.sqlrole"

type sqlRole struct {
	Database string `json:"database"`
	Function string `json:"function"`
}

func (s *Server) noteSQLRole(ctx context.Context, db, fn dataapi.Resource) error {
	id := db.ID + "." + fn.ID
	if _, ok := s.qr.sql.noted.Load(id); ok {
		return nil
	}
	err := s.st.PutRecord(ctx, &store.Record{Kind: sqlRoleKind, ID: id, Scope: "environment", ScopeID: db.Env, Data: mustJSON(sqlRole{db.ID, fn.ID})})
	if err == nil {
		s.qr.sql.noted.Store(id, struct{}{})
	}
	return err
}

// dropSQLRoles removes the roles of functions that are no longer connected. It
// tidies up: the function is refused at the data API since its connection went.
// So a database that sleeps is not woken for it, only looked at again later.
func (s *Server) dropSQLRoles(ctx context.Context) error {
	var bad []error // one that fails must not keep the others from being tidied
	for after := ""; ; {
		page, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: sqlRoleKind}, store.Page{After: after, Limit: 500})
		if err != nil {
			return errors.Join(append(bad, err)...)
		}
		for _, rec := range page.Items {
			var role sqlRole
			err := json.Unmarshal(rec.Data, &role)
			if err == nil {
				err = s.dropSQLRole(ctx, rec, role)
			}
			if err != nil {
				bad = append(bad, fmt.Errorf("record %s: %w", rec.ID, err))
			}
		}
		if after = page.Next; after == "" {
			return errors.Join(bad...)
		}
	}
}

func (s *Server) dropSQLRole(ctx context.Context, rec *store.Record, role sqlRole) error {
	doc, latest, err := s.index.state(ctx, rec.ScopeID)
	if err != nil {
		return err
	}
	if doc.Resources[role.Database] == nil { // it took the role with it
		return s.st.DeleteRecord(ctx, sqlRoleKind, rec.ID)
	}
	if slices.ContainsFunc(functions.Connections(doc, role.Function), func(c functions.Connection) bool { return c.ID == role.Database }) {
		return nil
	}
	s.qr.sql.mu.Lock()
	wait := time.Now().Before(s.qr.sql.after[rec.ID])
	s.qr.sql.mu.Unlock()
	if d := latest[role.Database]; wait || d == nil || d.State != domain.DeployActive {
		return nil
	}
	res, err := s.dataResource(ctx, role.Database)
	if err != nil {
		return err
	}
	// The record goes first: a request that comes meanwhile, with a new connection, writes it again.
	s.qr.sql.noted.Delete(rec.ID)
	if err := s.st.DeleteRecord(ctx, sqlRoleKind, rec.ID); err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, sqlapi.SetTimeout.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: res.Project}}))
	defer cancel()
	err = s.qr.sql.Revoke(cctx, res, role.Function)
	s.qr.sql.mu.Lock()
	defer s.qr.sql.mu.Unlock()
	if err == nil {
		delete(s.qr.sql.fails, rec.ID)
		delete(s.qr.sql.after, rec.ID)
		return nil
	}
	if s.qr.sql.fails == nil {
		s.qr.sql.fails, s.qr.sql.after = map[string]int{}, map[string]time.Time{}
	}
	n := s.qr.sql.fails[rec.ID]
	s.qr.sql.fails[rec.ID] = min(n+1, 10)
	s.qr.sql.after[rec.ID] = time.Now().Add(functions.SetReconcile.Get(s.cfg, config.Instance) << n)
	if n == 0 && ctx.Err() == nil {
		s.log.Warn("a function's role stays in a database it is no longer connected to; trying again later", "database", role.Database, "function", role.Function, "err", err)
		s.logs.append(role.Database, "", "system", "A function that is no longer connected still has a role here, which nobody can use: "+err.Error()+". Kild tries again later")
	}
	return s.st.PutRecord(context.WithoutCancel(ctx), rec)
}

// ---- the function's page ----

// FunctionConnectionsView is what a function can reach through the data API.
type FunctionConnectionsView struct {
	API         string                   `json:"api" doc:"The data API's address inside the function (KILD_API)."`
	Token       FunctionTokenView        `json:"token"`
	Languages   []FunctionLanguageView   `json:"languages" nullable:"false" doc:"What the snippets come in."`
	Connections []FunctionConnectionView `json:"connections" nullable:"false" doc:"By name."`
}

// FunctionTokenView is whether the function has a token. The token itself is never shown.
type FunctionTokenView struct {
	State     string `json:"state" enum:"ready,not_deployed,no_runner,unsupported,fork,off,unknown" doc:"ready: the function has one while it runs."`
	Reason    string `json:"reason,omitempty" doc:"Why not, and what to do."`
	TTLMs     int64  `json:"ttlMs" doc:"How long one is good (functions.token.ttl); Kild replaces it at half this time."`
	RecheckMs int64  `json:"recheckMs" doc:"How soon a removed connection ends a request that is open (functions.token.recheck); new requests are refused at once."`
}

// FunctionLanguageView is a language of the snippets.
type FunctionLanguageView struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// FunctionConnectionView is one resource the function is connected to.
type FunctionConnectionView struct {
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Kind      string                `json:"kind" doc:"kv, queue, bucket, database, or service (a database in a container of its own)."`
	Engine    string                `json:"engine,omitempty" doc:"A database's: postgres, mysql."`
	Access    []string              `json:"access" nullable:"false" enum:"read,write,publish,consume" doc:"What the function's token may do there."`
	Variables []string              `json:"variables" nullable:"false" doc:"The function's variables that make the connection."`
	URL       string                `json:"url,omitempty" doc:"Its address for the function's token."`
	State     string                `json:"state" enum:"ready,sql_off,unreachable" doc:"sql_off: dataapi.sql.enabled is off. unreachable: the data API does not lead there."`
	Reason    string                `json:"reason,omitempty"`
	Snippets  []FunctionSnippetView `json:"snippets" nullable:"false"`
}

// FunctionSnippetView is a whole function that does one thing with the connection.
type FunctionSnippetView struct {
	Action   string `json:"action" doc:"read, write, list, publish, query, batch."`
	Label    string `json:"label"`
	Language string `json:"language"`
	Code     string `json:"code"`
}

func (s *Server) registerFunctionConnections() {
	type functionConnectionsIn struct {
		ID string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "function-connections", Method: http.MethodGet, Path: "/v1/functions/{id}/connections", Tags: []string{"Functions"},
		Summary: "What a function can reach with its own token",
		Description: "The stores, queues, buckets and databases the function's variables refer to, as the canvas draws them, what its token (KILD_TOKEN) may do in each, and code to copy. " +
			"From the environment's current revision: staged changes count once they are applied."},
		func(ctx context.Context, in *functionConnectionsIn) (*struct{ Body FunctionConnectionsView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FunctionConnectionsView{API: functions.DataAPIURL, Connections: []FunctionConnectionView{}, Languages: []FunctionLanguageView{},
				Token: FunctionTokenView{State: "ready", TTLMs: functions.SetTokenTTL.Get(s.cfg, config.Instance).Milliseconds(), RecheckMs: s.recheckFunction().Milliseconds()}}
			for _, l := range functions.SnippetLanguages {
				out.Languages = append(out.Languages, FunctionLanguageView{l.ID, l.Label})
			}
			runner, _ := s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r)
			if state, why := s.fn.TokenState(ctx, e.ID, runner); state != "" {
				out.Token.State, out.Token.Reason = state, why
			} else if serving, err := s.st.ServingDeployments(ctx, e.ID); err != nil {
				return nil, s.fail(err)
			} else if serving[in.ID] == nil {
				out.Token.State, out.Token.Reason = "not_deployed", "The function gets its token when it is deployed."
			}
			for _, c := range functions.Connections(head.Document, in.ID) {
				v, err := s.functionConnection(c)
				if err != nil {
					return nil, s.fail(err)
				}
				out.Connections = append(out.Connections, v)
			}
			return &struct{ Body FunctionConnectionsView }{out}, nil
		})
}

func (s *Server) functionConnection(c functions.Connection) (FunctionConnectionView, error) {
	v := FunctionConnectionView{ID: c.ID, Name: c.Resource.Name, Kind: string(c.Resource.Kind), Access: c.Verbs, Variables: c.Vars, State: "ready", Snippets: []FunctionSnippetView{}}
	if v.Access == nil {
		v.Access = []string{}
	}
	if c.Resource.Kind == domain.KindService || c.Resource.Kind == domain.KindDatabase {
		v.Engine = s.engineOf(c.Resource)
	}
	path := functions.DataPath(c.Resource, v.Engine)
	if path == "" {
		v.State, v.Access = "unreachable", []string{}
		v.Reason = "The data API leads to key-value stores, queues, buckets, Postgres, MySQL and MariaDB. Use the address in the variable for this one, if the function's runner can reach it."
		return v, nil
	}
	v.URL = functions.DataAPIURL + path
	if v.Engine != "" && !sqlapi.SetEnabled.Get(s.cfg, config.Instance) {
		v.State, v.Reason = "sql_off", "SQL over HTTP is off on this server, because it lets functions run statements in databases. An admin can turn it on: dataapi.sql.enabled."
	}
	list, err := functions.Snippets(c, v.Engine)
	for _, sn := range list {
		v.Snippets = append(v.Snippets, FunctionSnippetView(sn))
	}
	return v, err
}
