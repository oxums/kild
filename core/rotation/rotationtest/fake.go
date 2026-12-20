// Package rotationtest is an in-memory rotation.Host and database for the
// engine's tests and the parity checks: environments with revisions,
// deployments that run a revision, and a database whose logins accept or
// refuse a password.
package rotationtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/store"
)

// ErrCrash is what a save returns at CrashAt: the process "dies" there.
var ErrCrash = errors.New("crash")

// Env is one environment: its revisions and what runs.
type Env struct {
	Env     *domain.Environment
	Revs    []*domain.Revision
	Running map[string]int64 // resource → the revision its serving deployment runs (0: never deployed)
	pending map[string]int64 // resource → the revision a deployment brings once healthy
	Paused  map[string]bool  // paused by hand: not redeployed
	DB      *DB
}

// Head is the newest revision.
func (e *Env) Head() *domain.Revision { return e.Revs[len(e.Revs)-1] }

// Host is the fake.
type Host struct {
	mu      sync.Mutex
	Now     time.Time
	Envs    map[string]*Env
	runs    map[string][]byte
	order   []string
	Booked  map[string]time.Time
	seq     int
	Saves   int
	CrashAt int // the save number that fails with ErrCrash (0: none)

	BusyFn       func(envID string, ids []string) string
	GateFn       func(envID string) error
	Unhealthy    map[string]bool // resource → its rotation deployment fails
	Deploys      []string        // "<resource>@<revision>" in the order they were made
	Notices      []string        // "<event>|<dedup>"
	Audits       []string
	BeforeSwitch func(r *rotation.Run)
	InvokeFn     func(fnID string, header http.Header, body []byte) (int, []byte, error)
}

// New makes an empty fake at now.
func New(now time.Time) *Host {
	return &Host{Now: now, Envs: map[string]*Env{}, runs: map[string][]byte{}, Booked: map[string]time.Time{}, Unhealthy: map[string]bool{}}
}

var _ rotation.Host = (*Host)(nil)

// Seal is the fake's sealing: readable, and bound to env/owner/name like vars.Seal.
func Seal(envID, owner, name, plaintext string) string {
	return "sealed:" + envID + "|" + owner + "|" + name + "|" + plaintext
}

func open(envID, owner, name, sealed string) (string, error) {
	p := "sealed:" + envID + "|" + owner + "|" + name + "|"
	v, ok := strings.CutPrefix(sealed, p)
	if !ok {
		return "", fmt.Errorf("sealed for another place (want %s)", p)
	}
	return v, nil
}

// AddEnv adds an environment whose first revision is doc; every resource runs it.
func (h *Host) AddEnv(id, projectID string, doc *domain.Document, db *DB) *Env {
	e := &Env{Env: &domain.Environment{ID: id, ProjectID: projectID, Name: id}, Running: map[string]int64{}, pending: map[string]int64{}, Paused: map[string]bool{}, DB: db}
	e.Revs = []*domain.Revision{{EnvironmentID: id, Number: 1, Document: doc, CreatedAt: h.Now}}
	for rid := range doc.Resources {
		e.Running[rid] = 1
	}
	h.Envs[id] = e
	return e
}

// Commit adds a revision made by hand (an edit applied outside the rotation).
func (h *Host) Commit(envID string, edit func(doc *domain.Document)) *domain.Revision {
	e := h.Envs[envID]
	doc := clone(e.Head().Document)
	edit(doc)
	rev := &domain.Revision{EnvironmentID: envID, Number: e.Head().Number + 1, Document: doc, CreatedAt: h.Now}
	e.Revs = append(e.Revs, rev)
	return rev
}

func clone(d *domain.Document) *domain.Document {
	b, _ := json.Marshal(d)
	var out domain.Document
	_ = json.Unmarshal(b, &out)
	return &out
}

// Value opens owner/name in rev (resource variables, or shared).
func (h *Host) Value(envID string, rev *domain.Revision, owner, name string) string {
	var v domain.Variable
	if owner == rotation.SharedOwner {
		v = rev.Document.SharedVariables[name]
	} else {
		v = rev.Document.Resources[owner].Variables[name]
	}
	if !v.Sealed {
		return v.Value
	}
	s, err := open(envID, owner, name, v.Value)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return s
}

// Run reads a stored run.
func (h *Host) Run(id string) *rotation.Run {
	h.mu.Lock()
	defer h.mu.Unlock()
	var r rotation.Run
	if err := json.Unmarshal(h.runs[id], &r); err != nil {
		return nil
	}
	return &r
}

// Raw is a run's stored record, as the store would keep it.
func (h *Host) Raw(id string) string { h.mu.Lock(); defer h.mu.Unlock(); return string(h.runs[id]) }

type snapshot struct {
	runs             map[string][]byte
	order            []string
	booked           map[string]time.Time
	revs             map[string]int
	running, pending map[string]map[string]int64
	deploys          int
}

func (h *Host) snap() snapshot {
	s := snapshot{runs: maps.Clone(h.runs), order: slices.Clone(h.order), booked: maps.Clone(h.Booked), revs: map[string]int{},
		running: map[string]map[string]int64{}, pending: map[string]map[string]int64{}, deploys: len(h.Deploys)}
	for id, e := range h.Envs {
		s.revs[id], s.running[id], s.pending[id] = len(e.Revs), maps.Clone(e.Running), maps.Clone(e.pending)
	}
	return s
}

func (h *Host) restore(s snapshot) {
	h.runs, h.order, h.Booked, h.Deploys = s.runs, s.order, s.booked, h.Deploys[:s.deploys]
	for id, e := range h.Envs {
		e.Revs, e.Running, e.pending = e.Revs[:s.revs[id]], s.running[id], s.pending[id]
	}
}

// Tx is all or nothing, like the store's.
func (h *Host) Tx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	s := h.snap()
	if err := fn(ctx, nil); err != nil {
		h.restore(s)
		return err
	}
	return nil
}

func (h *Host) Load(_ context.Context, id string) (*rotation.Run, error) {
	if r := h.Run(id); r != nil {
		return r, nil
	}
	return nil, store.ErrNotFound
}

func (h *Host) SaveTx(_ context.Context, _ store.Tx, r *rotation.Run, next time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Saves++
	if h.Saves == h.CrashAt {
		return ErrCrash
	}
	if r.ID == "" {
		h.seq++
		r.ID = fmt.Sprintf("rot_%03d", h.seq)
		h.order = append(h.order, r.ID)
	} else {
		var cur rotation.Run
		if err := json.Unmarshal(h.runs[r.ID], &cur); err == nil && cur.Version != r.Version {
			return fmt.Errorf("%w: version %d, stored %d", store.ErrConflict, r.Version, cur.Version)
		}
	}
	r.Version++
	if r.CreatedAt.IsZero() {
		r.CreatedAt = h.Now
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	h.runs[r.ID] = b
	if !next.IsZero() {
		h.Booked[r.ID] = next
	} else {
		delete(h.Booked, r.ID)
	}
	return nil
}

func (h *Host) Book(_ context.Context, r *rotation.Run, at time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Booked[r.ID] = at
	return nil
}

func (h *Host) Runs(_ context.Context, envID string, active bool) ([]*rotation.Run, error) {
	var out []*rotation.Run
	for i := len(h.order) - 1; i >= 0; i-- {
		r := h.Run(h.order[i])
		if r != nil && (envID == "" || r.EnvironmentID == envID) && (!active || !r.Terminal()) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (h *Host) env(id string) (*Env, error) {
	if e := h.Envs[id]; e != nil {
		return e, nil
	}
	return nil, store.ErrNotFound
}

func (h *Host) Head(_ context.Context, envID string) (*domain.Environment, *domain.Revision, error) {
	e, err := h.env(envID)
	if err != nil {
		return nil, nil, err
	}
	return e.Env, e.Head(), nil
}

func (h *Host) Revision(_ context.Context, envID string, n int64) (*domain.Revision, error) {
	e, err := h.env(envID)
	if err != nil {
		return nil, err
	}
	if n < 1 || int(n) > len(e.Revs) {
		return nil, store.ErrNotFound
	}
	return e.Revs[n-1], nil
}

func (h *Host) Environments(context.Context) ([]*domain.Environment, map[string]*domain.Revision, error) {
	var envs []*domain.Environment
	heads := map[string]*domain.Revision{}
	for _, id := range slices.Sorted(maps.Keys(h.Envs)) {
		envs = append(envs, h.Envs[id].Env)
		heads[id] = h.Envs[id].Head()
	}
	return envs, heads, nil
}

func (h *Host) Seal(_ context.Context, _, envID, owner, name, plaintext string) (string, error) {
	return Seal(envID, owner, name, plaintext), nil
}

func (h *Host) Open(_ context.Context, _, envID, owner, name, sealed string) (string, error) {
	return open(envID, owner, name, sealed)
}

func (h *Host) Busy(_ context.Context, envID string, ids []string) (string, error) {
	if h.BusyFn == nil {
		return "", nil
	}
	return h.BusyFn(envID, ids), nil
}

func (h *Host) Gate(_ context.Context, envID string) error {
	if h.GateFn == nil {
		return nil
	}
	return h.GateFn(envID)
}

func (h *Host) Switch(ctx context.Context, r *rotation.Run, value, login, expect string, meta *domain.VariableRotation,
	commit func(ctx context.Context, tx store.Tx, rev *domain.Revision) error) error {
	if h.BeforeSwitch != nil {
		h.BeforeSwitch(r)
	}
	return h.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		e := h.Envs[r.EnvironmentID]
		vars := func(doc *domain.Document) map[string]domain.Variable {
			if r.Owner == rotation.SharedOwner {
				return doc.SharedVariables
			}
			return doc.Resources[r.Owner].Variables
		}
		if v, ok := vars(e.Head().Document)[r.Name]; !ok || v.Value != expect {
			return fmt.Errorf("%w: %s changed by hand", store.ErrConflict, r.Name)
		}
		rev := h.Commit(r.EnvironmentID, func(doc *domain.Document) {
			m := vars(doc)
			v := m[r.Name]
			v.Value, v.Sealed, v.SecretRef = Seal(r.EnvironmentID, r.Owner, r.Name, value), true, ""
			rot := domain.VariableRotation{}
			if v.Rotation != nil {
				rot = *v.Rotation
			}
			rot.RotatedAt = meta.RotatedAt
			if meta.BaseLogin != "" {
				rot.BaseLogin, rot.Clone = meta.BaseLogin, meta.Clone
			}
			v.Rotation = &rot
			m[r.Name] = v
			if login != "" && r.UserVar != "" {
				m[r.UserVar] = domain.Variable{Value: login}
			}
		})
		return commit(ctx, tx, rev)
	})
}

func (h *Host) Deploy(_ context.Context, _ store.Tx, r *rotation.Run, ids []string) (map[string]string, error) {
	e := h.Envs[r.EnvironmentID]
	out := map[string]string{}
	for _, id := range ids {
		if e.Paused[id] || e.Running[id] == 0 {
			continue
		}
		n := e.Head().Number
		e.pending[id] = n
		out[id] = fmt.Sprintf("dep_%s_%d", id, n)
		h.Deploys = append(h.Deploys, fmt.Sprintf("%s@%d", id, n))
	}
	return out, nil
}

func (h *Host) Health(_ context.Context, r *rotation.Run, ids []string) (map[string]rotation.Health, error) {
	e := h.Envs[r.EnvironmentID]
	out := map[string]rotation.Health{}
	for _, id := range ids {
		if h.Unhealthy[id] {
			out[id] = rotation.Health{State: "failed", Message: "crashed: password authentication failed"}
			continue
		}
		e.Running[id] = e.pending[id]
		out[id] = rotation.Health{State: "ok"}
	}
	return out, nil
}

func (h *Host) OldUsers(_ context.Context, envID string, ids []string, rev int64) ([]string, error) {
	e := h.Envs[envID]
	var out []string
	for _, id := range ids {
		if n := e.Running[id]; n != 0 && n < rev {
			out = append(out, id)
		}
	}
	return out, nil
}

func (h *Host) OpenDB(_ context.Context, r *rotation.Run, _ string) (rotation.DB, error) {
	d := h.Envs[r.EnvironmentID].DB
	if d == nil || d.Down {
		return nil, errors.New("dial tcp 10.0.0.5:5432: connect: connection refused")
	}
	return d, nil
}

func (h *Host) Login(_ context.Context, r *rotation.Run, user, password string) (string, error) {
	d := h.Envs[r.EnvironmentID].DB
	if d == nil || d.Down {
		return "", errors.New("connection refused")
	}
	if who, ok := d.Accepts(user, password); ok && !d.RefuseLogins {
		return who, nil
	}
	return "", fmt.Errorf("password authentication failed for user %q", user)
}

func (h *Host) Invoke(_ context.Context, _ *rotation.Run, fnID string, header http.Header, body []byte) (int, []byte, error) {
	if h.InvokeFn == nil {
		return 0, nil, errors.New("no function")
	}
	return h.InvokeFn(fnID, header, body)
}

func (h *Host) Notify(_ context.Context, _ *rotation.Run, event, _, _, _, dedup string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if dedup != "" && slices.Contains(h.Notices, event+"|"+dedup) {
		return // the real host keeps dedup keys
	}
	h.Notices = append(h.Notices, event+"|"+dedup)
}

func (h *Host) Audit(_ context.Context, _ *rotation.Run, action string, _ map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Audits = append(h.Audits, action)
}

// Login is one database login.
type Login struct {
	Password, Secondary string
	ActsAs              string // SET role: the role a session acts as
}

// DB is the fake database.
type DB struct {
	Kind         string // dbx.Postgres or dbx.MySQL
	AdminLogin   string
	Ver          string
	Logins       map[string]*Login
	Down         bool
	RefuseLogins bool
	Sets         int
	OnSet        func()
}

// NewPostgres has the postgres superuser and an application login.
func NewPostgres(user, password string) *DB {
	return &DB{Kind: string(dbx.Postgres), AdminLogin: "postgres", Ver: "PostgreSQL 16.4 on x86_64-pc-linux-gnu",
		Logins: map[string]*Login{"postgres": {Password: "admin-pw"}, user: {Password: password}}}
}

// Accepts says whether user logs in with password, and as whom.
func (d *DB) Accepts(user, password string) (string, bool) {
	l := d.Logins[user]
	if l == nil || password == "" || (l.Password != password && l.Secondary != password) {
		return "", false
	}
	if l.ActsAs != "" {
		return l.ActsAs, true
	}
	return user, true
}

func (d *DB) Engine() string                          { return d.Kind }
func (d *DB) Admin() string                           { return d.AdminLogin }
func (d *DB) Version(context.Context) (string, error) { return d.Ver, nil }
func (d *DB) Close() error                            { return nil }
func (d *DB) Exists(_ context.Context, login string) (bool, error) {
	return d.Logins[login] != nil, nil
}

func (d *DB) Set(_ context.Context, strategy, base, login, password string) error {
	d.Sets++
	l := d.Logins[login]
	switch strategy {
	case dbx.StrategySingle:
		l.Password = password
	case dbx.StrategyDual:
		l.Secondary, l.Password = l.Password, password
	default:
		if l == nil {
			l = &Login{}
			d.Logins[login] = l
		}
		if login != base {
			l.ActsAs = base
		}
		l.Password = password
	}
	if d.OnSet != nil {
		d.OnSet()
	}
	return nil
}

func (d *DB) Restore(_ context.Context, strategy, login, old string) error {
	l := d.Logins[login]
	switch strategy {
	case dbx.StrategySingle:
		l.Password = old
	case dbx.StrategyDual:
		l.Secondary, l.Password = l.Password, old
	}
	return nil
}

func (d *DB) Retire(_ context.Context, strategy, login string) error {
	l := d.Logins[login]
	if l == nil {
		return fmt.Errorf("no login %s", login)
	}
	switch strategy {
	case dbx.StrategyAlternate:
		l.Password = ""
	case dbx.StrategyDual:
		l.Secondary = ""
	case dbx.StrategyCopy:
		l.Password = "throwaway"
	}
	return nil
}

// PostgresTemplate adds an environment like Kild's Postgres template with
// three services: API uses its password in DATABASE_URL, Worker takes API's
// DATABASE_URL (a chain), Web uses neither. The database login is app.
func (h *Host) PostgresTemplate(envID, projectID string) *Env {
	doc := domain.NewDocument()
	doc.Resources["db"] = &domain.Resource{Kind: domain.KindDatabase, Name: "Postgres", Variables: map[string]domain.Variable{
		"POSTGRES_USER":     {Value: "app"},
		"POSTGRES_PASSWORD": {Value: Seal(envID, "db", "POSTGRES_PASSWORD", "old-pass"), Sealed: true, Rotation: &domain.VariableRotation{Rotator: domain.RotatorDatabase}},
		"POSTGRES_DB":       {Value: "app"},
	}}
	doc.Resources["api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"DATABASE_URL": {Value: "postgresql://${{ Postgres.POSTGRES_USER }}:${{ Postgres.POSTGRES_PASSWORD }}@postgres.internal:5432/app"},
	}}
	doc.Resources["worker"] = &domain.Resource{Kind: domain.KindService, Name: "Worker", Variables: map[string]domain.Variable{
		"DB": {Value: "${{ API.DATABASE_URL }}"},
	}}
	doc.Resources["web"] = &domain.Resource{Kind: domain.KindService, Name: "Web", Variables: map[string]domain.Variable{"PORT": {Value: "3000"}}}
	return h.AddEnv(envID, projectID, doc, NewPostgres("app", "old-pass"))
}

// Creds are the database login and password a resource running rev uses.
func (h *Host) Creds(envID string, rev int64) (user, password string) {
	r := h.Envs[envID].Revs[rev-1]
	return h.Value(envID, r, "db", "POSTGRES_USER"), h.Value(envID, r, "db", "POSTGRES_PASSWORD")
}

// Working fails unless every running service of ids logs in with the
// credentials of the revision it runs: the crash-safety invariant.
func (h *Host) Working(envID string, ids ...string) error {
	e := h.Envs[envID]
	for _, id := range ids {
		n := e.Running[id]
		if n == 0 {
			continue
		}
		u, p := h.Creds(envID, n)
		if _, ok := e.DB.Accepts(u, p); !ok {
			return fmt.Errorf("%s runs revision %d with login %s, which the database refuses", id, n, u)
		}
	}
	return nil
}
