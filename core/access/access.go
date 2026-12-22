package access

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/share"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Record kinds.
const (
	KindProject = "access.project" // id = project id: membership changes, identity key, project default
	KindState   = "access.state"   // id = resource id (scope project): sign-out-all, password, machine tokens
	KindCode    = "access.code"    // id = digest of resource and email (scope project): an emailed code
	KindDefault = "access.default" // id "instance" or "workspace:<id>": the default policy there (a project's is in access.project)
	KindHandoff = "access.handoff" // id = digest of the code (scope project): a Kild sign-in on its way to a service host
)

// projectRecord is a project's access state.
type projectRecord struct {
	MembersAt int64        `json:"membersAt,omitempty"` // a membership changed: Kild sessions renew
	KeyID     string       `json:"keyId,omitempty"`
	Key       string       `json:"key,omitempty"` // sealed P-256 scalar for X-Kild-Identity
	Default   *ProjectDflt `json:"default,omitempty"`
}

// ProjectDflt is a project's, workspace's or instance's default policy, for
// services without their own.
type ProjectDflt struct {
	Policy       Policy `json:"policy"`
	PreviewsOnly bool   `json:"previewsOnly" doc:"Apply it only in pull request preview environments (every PR preview needs a Kild login)."`
}

// DefaultScope names where a default policy is set.
type DefaultScope struct {
	Kind string // instance, workspace or project
	ID   string // empty for the instance
}

func (d DefaultScope) recordID() string {
	if d.Kind == "instance" {
		return "instance"
	}
	return d.Kind + ":" + d.ID
}

// Defaults are the default policies above a service, nil where none is set.
type Defaults struct{ Project, Workspace, Instance *ProjectDflt }

// For is the default that decides, and the kind of scope it was set at: the
// nearest one set, public ones included. One for previews only does not count
// elsewhere, so the next scope decides there.
func (d Defaults) For(preview bool) (*ProjectDflt, string) {
	for _, x := range []struct {
		d    *ProjectDflt
		kind string
	}{{d.Project, "project"}, {d.Workspace, "workspace"}, {d.Instance, "instance"}} {
		if x.d != nil && (!x.d.PreviewsOnly || preview) {
			return x.d, x.kind
		}
	}
	return nil, ""
}

// stateRecord is one service's access state.
type stateRecord struct {
	SignedOutAt   int64        `json:"signedOutAt,omitempty"`
	Password      string       `json:"password,omitempty"` // sealed
	PasswordSetAt int64        `json:"passwordSetAt,omitempty"`
	Tokens        []TokenEntry `json:"tokens,omitempty"`
}

// TokenEntry is a machine token: only its hash is kept.
type TokenEntry struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Hash       string     `json:"hash,omitempty"`
	CreatedBy  string     `json:"createdBy,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" doc:"When the core last saw it (shortcut: routers check tokens on their own and do not report use yet)."`
}

// Mailer sends emailed codes (core/notify).
type Mailer interface {
	EmailConfigured() bool
	SendEmail(ctx context.Context, to string, n notify.Notification) error
}

// Keys gives projects' cookie signing keys, newest first (core/challenge).
type Keys func(ctx context.Context, pids []string) (map[string][]gate.Key, error)

// Service is the core side of access policies.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	log    *slog.Logger
	mail   Mailer
	keys   Keys
	shares *share.Service
	now    func() time.Time

	// Wired by the API: the instance's public URL ("" when unset), whether
	// a session signed in through SSO (provider id, ok), membership.
	PublicURL  func() string
	SSOOf      func(ctx context.Context, sessionID string) (string, bool)
	Resync     func()
	Challenged func(ctx context.Context, workspaceID, projectID string) bool // a Cap provider applies

	// TCPHost reports whether host (and base, /tcp/<id> on Kild's own) is
	// where one of a service's TCP addresses answers (core/tcphttp).
	TCPHost func(ctx context.Context, envID, resourceID, host, base string) bool

	attempts *gate.Limiter // wrong passwords per service and address
	dev      devices       // kild-tcp sign-ins waiting to be allowed (tcp.go)

	mu       sync.Mutex
	cache    *memo
	good     map[string]*projectEntry // what each project last read as, for when the store fails; dropped by every write here
	retrying bool                     // a sync is due because a read failed
	idKeys   map[string]cachedKey
	limited  map[string]time.Time // audit "limited" once per window
	sendWait sync.WaitGroup
}

type cachedKey struct {
	at time.Time
	d  []byte
}

// New builds the service.
func New(st store.Store, cfg *config.Resolver, log *slog.Logger, mail Mailer, keys Keys, shares *share.Service) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, log: log.With("area", "access"), mail: mail, keys: keys, shares: shares, now: time.Now,
		attempts: gate.NewLimiter(100_000), idKeys: map[string]cachedKey{}, good: map[string]*projectEntry{}, limited: map[string]time.Time{},
		PublicURL: func() string { return "" }}
}

// SetNow replaces the clock (tests).
func (s *Service) SetNow(f func() time.Time) { s.now = f }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func idKeyAD(pid string) string    { return KindProject + ":" + pid + ":key" }
func passwordAD(rid string) string { return KindState + ":" + rid + ":password" }

// ---- records ----

func getJSON[T any](ctx context.Context, ops store.Ops, kind, id string) (*T, *store.Record, error) {
	r, err := ops.GetRecord(ctx, kind, id)
	if errors.Is(err, store.ErrNotFound) {
		return new(T), nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var v T
	if err := json.Unmarshal(r.Data, &v); err != nil {
		return nil, nil, err
	}
	return &v, r, nil
}

func putJSON(ctx context.Context, ops store.Ops, kind, id, pid string, v any) error {
	data, _ := json.Marshal(v)
	return ops.PutRecord(ctx, &store.Record{Kind: kind, ID: id, Scope: "project", ScopeID: pid, Data: data})
}

func listJSON[T any](ctx context.Context, ops store.Ops, kind string, pids []string) (map[string]*T, map[string]*store.Record, error) {
	out, recs := map[string]*T{}, map[string]*store.Record{}
	for page := (store.Page{Limit: 500}); len(pids) > 0; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "project", ScopeIDs: pids}, page)
		if err != nil {
			return out, recs, err
		}
		for _, r := range list.Items {
			var v T
			if json.Unmarshal(r.Data, &v) == nil {
				out[r.ID], recs[r.ID] = &v, r
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	return out, recs, nil
}

// MembersChanged raises every Kild-account session's renewal point in the
// projects (a member was added, removed or changed role): such sessions go
// back through the core once, silently, and end there if the person no
// longer qualifies (edge case: membership change revokes).
func (s *Service) MembersChanged(ctx context.Context, pids ...string) error {
	now := s.now().Unix()
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		for _, pid := range pids {
			pr, _, err := getJSON[projectRecord](ctx, tx, KindProject, pid)
			if err != nil {
				return err
			}
			pr.MembersAt = now
			if err := putJSON(ctx, tx, KindProject, pid, pid, pr); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.Changed()
	}
	return err
}

// SignOutAll ends every session of a service now (audited by the caller).
func (s *Service) SignOutAll(ctx context.Context, ops store.Ops, pid, rid string) error {
	st, _, err := getJSON[stateRecord](ctx, ops, KindState, rid)
	if err != nil {
		return err
	}
	st.SignedOutAt = s.now().Unix() + 1 // a session issued this very second ends too
	if err := putJSON(ctx, ops, KindState, rid, pid, st); err != nil {
		return err
	}
	s.Changed()
	return nil
}

// SetPassword seals a service's shared password ("" removes it). Every
// session signed in with the old one ends (the policy digest changes).
func (s *Service) SetPassword(ctx context.Context, ops store.Ops, pid, rid, password string) error {
	st, _, err := getJSON[stateRecord](ctx, ops, KindState, rid)
	if err != nil {
		return err
	}
	if password == "" {
		st.Password = ""
	} else {
		if len(password) < 8 || len(password) > 200 {
			return fmt.Errorf("%w: a shared password is 8 to 200 characters; longer is safer, since anyone who has it gets in", store.ErrInvalid)
		}
		if st.Password, err = s.st.Sealer().Seal(ctx, ops, secrets.Project(pid), passwordAD(rid), []byte(password)); err != nil {
			return err
		}
	}
	st.PasswordSetAt = s.now().UnixNano()
	if err := putJSON(ctx, ops, KindState, rid, pid, st); err != nil {
		return err
	}
	s.Changed()
	return nil
}

// Status is a service's access state for its settings.
type Status struct {
	HasPassword   bool         `json:"hasPassword"`
	PasswordSetAt *time.Time   `json:"passwordSetAt,omitempty"`
	SignedOutAt   *time.Time   `json:"signedOutAt,omitempty" doc:"The last \"sign everyone out\"."`
	Tokens        []TokenEntry `json:"tokens" doc:"Machine tokens by name (their values are never shown again)."`
}

// StatusOf reads a service's access state.
func (s *Service) StatusOf(ctx context.Context, rid string) (*Status, error) {
	st, _, err := getJSON[stateRecord](ctx, s.st, KindState, rid)
	if err != nil {
		return nil, err
	}
	out := &Status{HasPassword: st.Password != "", Tokens: []TokenEntry{}}
	if st.PasswordSetAt > 0 && st.Password != "" {
		t := time.Unix(0, st.PasswordSetAt).UTC()
		out.PasswordSetAt = &t
	}
	if st.SignedOutAt > 0 {
		t := time.Unix(st.SignedOutAt, 0).UTC()
		out.SignedOutAt = &t
	}
	for _, t := range st.Tokens {
		t.Hash = ""
		out.Tokens = append(out.Tokens, t)
	}
	return out, nil
}

// CreateToken makes a machine token; the value is returned once.
func (s *Service) CreateToken(ctx context.Context, ops store.Ops, pid, rid, name, actor string, chain config.Chain) (*TokenEntry, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return nil, "", fmt.Errorf("%w: name the token after what uses it (1 to 80 characters), e.g. ci-smoke-tests", store.ErrInvalid)
	}
	st, _, err := getJSON[stateRecord](ctx, ops, KindState, rid)
	if err != nil {
		return nil, "", err
	}
	if mx := SetMaxTokens.Get(s.cfg, chain); len(st.Tokens) >= mx {
		return nil, "", fmt.Errorf("%w: this service has %d machine tokens, the most access.tokens.max_per_service allows; delete one, or raise the setting", store.ErrConflict, len(st.Tokens))
	}
	if slices.ContainsFunc(st.Tokens, func(t TokenEntry) bool { return strings.EqualFold(t.Name, name) }) {
		return nil, "", fmt.Errorf("%w: a token named %q exists; pick another name, or delete that one first", store.ErrConflict, name)
	}
	value := "kat_" + randomHex(24)
	t := TokenEntry{ID: "tok_" + randomHex(6), Name: name, Hash: gate.HashToken(value), CreatedBy: actor, CreatedAt: s.now().UTC()}
	st.Tokens = append(st.Tokens, t)
	if err := putJSON(ctx, ops, KindState, rid, pid, st); err != nil {
		return nil, "", err
	}
	s.Changed()
	t.Hash = ""
	return &t, value, nil
}

// DeleteToken removes a machine token (it stops working at the next sync).
func (s *Service) DeleteToken(ctx context.Context, ops store.Ops, pid, rid, id string) (*TokenEntry, error) {
	st, _, err := getJSON[stateRecord](ctx, ops, KindState, rid)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(st.Tokens, func(t TokenEntry) bool { return t.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("machine token %s: %w", id, store.ErrNotFound)
	}
	t := st.Tokens[i]
	st.Tokens = slices.Delete(st.Tokens, i, i+1)
	if err := putJSON(ctx, ops, KindState, rid, pid, st); err != nil {
		return nil, err
	}
	s.Changed()
	t.Hash = ""
	return &t, nil
}

// Default reads the default policy set at exactly one scope (nil: none).
func (s *Service) Default(ctx context.Context, ops store.Ops, at DefaultScope) (*ProjectDflt, error) {
	if at.Kind == "project" {
		pr, _, err := getJSON[projectRecord](ctx, ops, KindProject, at.ID)
		if err != nil {
			return nil, err
		}
		return pr.Default, nil
	}
	up, err := uppers(ctx, ops, []string{at.ID})
	return up[at.recordID()], err
}

// SetDefault sets (nil: removes) a scope's default policy and returns the
// one before. In a transaction, call Changed once it is committed.
func (s *Service) SetDefault(ctx context.Context, ops store.Ops, at DefaultScope, d *ProjectDflt) (*ProjectDflt, error) {
	var before *ProjectDflt
	if at.Kind == "project" {
		pr, _, err := getJSON[projectRecord](ctx, ops, KindProject, at.ID)
		if err != nil {
			return nil, err
		}
		before, pr.Default = pr.Default, d
		if err := putJSON(ctx, ops, KindProject, at.ID, at.ID, pr); err != nil {
			return nil, err
		}
		s.Changed()
		return before, nil
	}
	if at.Kind == "workspace" { // deleted meanwhile: no record may outlive it
		if _, err := ops.GetWorkspace(ctx, at.ID); err != nil {
			return nil, err
		}
	}
	old, rec, err := getJSON[ProjectDflt](ctx, ops, KindDefault, at.recordID())
	if err != nil {
		return nil, err
	}
	if rec != nil {
		before = old
	}
	switch {
	case d != nil:
		data, _ := json.Marshal(d)
		err = ops.PutRecord(ctx, &store.Record{Kind: KindDefault, ID: at.recordID(), Scope: at.Kind, ScopeID: at.ID, Data: data})
	case rec != nil:
		err = ops.DeleteRecord(ctx, KindDefault, at.recordID())
	}
	if err != nil {
		return nil, err
	}
	s.Changed()
	return before, nil
}

// uppers reads the defaults of the instance (id "") and workspaces, by
// record id; nil ids: all of them. One that can't be decoded is an error:
// left out, it would open what it protects.
func uppers(ctx context.Context, ops store.Ops, ids []string) (map[string]*ProjectDflt, error) {
	out := map[string]*ProjectDflt{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindDefault, ScopeIDs: ids}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			var d ProjectDflt
			if err := json.Unmarshal(r.Data, &d); err != nil {
				return nil, fmt.Errorf("the default access policy %s can't be read: %w", r.ID, err)
			}
			out[r.ID] = &d
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// DefaultsOf reads the defaults set at the instance, workspaces and
// projects (three queries however many): the instance's, then by id.
func (s *Service) DefaultsOf(ctx context.Context, instance bool, wsIDs, pids []string) (inst *ProjectDflt, ws, pr map[string]*ProjectDflt, err error) {
	ws, pr = map[string]*ProjectDflt{}, map[string]*ProjectDflt{}
	ids := slices.Clone(wsIDs)
	if instance {
		ids = append(ids, "")
	}
	if len(ids) > 0 {
		up, err := uppers(ctx, s.st, ids)
		if err != nil {
			return nil, nil, nil, err
		}
		inst = up["instance"]
		for _, id := range wsIDs {
			ws[id] = up["workspace:"+id]
		}
	}
	recs, _, err := listJSON[projectRecord](ctx, s.st, KindProject, pids)
	for id, r := range recs {
		pr[id] = r.Default
	}
	return inst, ws, pr, err
}

// DefaultFor is the default that applies in an environment, and where it was
// set (nil: none).
func (s *Service) DefaultFor(ctx context.Context, pid, envID string) (*ProjectDflt, DefaultScope, error) {
	rec, _, err := getJSON[projectRecord](ctx, s.st, KindProject, pid)
	if err != nil {
		return nil, DefaultScope{}, err
	}
	return s.defaultFor(ctx, pid, envID, rec)
}

func (s *Service) defaultFor(ctx context.Context, pid, envID string, rec *projectRecord) (*ProjectDflt, DefaultScope, error) {
	pr, err := s.st.GetProject(ctx, pid) // its workspace now, wherever the caller found it
	if err != nil {
		return nil, DefaultScope{}, err
	}
	up, err := uppers(ctx, s.st, []string{"", pr.WorkspaceID})
	if err != nil {
		return nil, DefaultScope{}, err
	}
	_, err = previews.Get(ctx, s.st, envID)
	if err != nil && !errors.Is(err, previews.ErrNotPreview) {
		return nil, DefaultScope{}, err
	}
	d, kind := Defaults{Project: rec.Default, Workspace: up["workspace:"+pr.WorkspaceID], Instance: up["instance"]}.For(err == nil)
	return d, DefaultScope{Kind: kind, ID: map[string]string{"project": pid, "workspace": pr.WorkspaceID}[kind]}, nil
}

// identityKey returns a project's identity key, creating it once.
func (s *Service) identityKey(ctx context.Context, pid string, pr *projectRecord, rec *store.Record) (string, []byte, error) {
	if pr != nil && pr.Key != "" && rec != nil {
		s.mu.Lock()
		c, ok := s.idKeys[pid]
		s.mu.Unlock()
		if ok && c.at.Equal(rec.UpdatedAt) {
			return pr.KeyID, c.d, nil
		}
		d, err := s.st.Sealer().Open(ctx, s.st, idKeyAD(pid), pr.Key)
		if err != nil {
			return "", nil, err
		}
		s.mu.Lock()
		s.idKeys[pid] = cachedKey{at: rec.UpdatedAt, d: d}
		s.mu.Unlock()
		return pr.KeyID, d, nil
	}
	var kid string
	var d []byte
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cur, _, err := getJSON[projectRecord](ctx, tx, KindProject, pid)
		if err != nil {
			return err
		}
		if cur.Key != "" { // made meanwhile
			kid = cur.KeyID
			d, err = s.st.Sealer().Open(ctx, tx, idKeyAD(pid), cur.Key)
			return err
		}
		if d, err = gate.NewIdentityKey(); err != nil {
			return err
		}
		if cur.Key, err = s.st.Sealer().Seal(ctx, tx, secrets.Project(pid), idKeyAD(pid), d); err != nil {
			return err
		}
		kid = "kid_" + randomHex(6)
		cur.KeyID = kid
		return putJSON(ctx, tx, KindProject, pid, pid, cur)
	})
	return kid, d, err
}

// JWKS is a project's identity keys as a JSON Web Key Set.
func (s *Service) JWKS(ctx context.Context, pids ...string) ([]gate.JWK, error) {
	prs, recs, err := listJSON[projectRecord](ctx, s.st, KindProject, pids)
	if err != nil {
		return nil, err
	}
	out := []gate.JWK{}
	for pid, pr := range prs {
		if pr.Key == "" {
			continue
		}
		kid, d, err := s.identityKey(ctx, pid, pr, recs[pid])
		if err != nil {
			s.log.Warn("access: identity key left out of the key set", "project", pid, "err", err)
			continue
		}
		if k, err := gate.PublicJWK(kid, d); err == nil {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, func(a, b gate.JWK) int { return strings.Compare(a.Kid, b.Kid) })
	return out, nil
}

// ---- compiling routes ----

// Effective is the policy that applies to a resource: its own, else the
// default that applies to it (Defaults.For), else public.
func Effective(r *domain.Resource, d *ProjectDflt) (Policy, bool) {
	if p, ok := Of(r); ok {
		return p, p.Protected
	}
	if d != nil && d.Policy.Protected {
		return d.Policy, true
	}
	return Policy{}, false
}

// memo is what route compiling read, per project and environment, so a
// route table costs a few queries per project, never one per route. It is
// dropped when this package writes (Invalidate) and after memoTTL, so a
// change made elsewhere (a new preview environment) is seen at the next
// sync.
type memo struct {
	at       time.Time
	projects map[string]*projectEntry
	envs     map[string]*envEntry
	upper    map[string]*ProjectDflt // every instance and workspace default (uppers); nil: not read yet
}

type projectEntry struct {
	rec     *projectRecord
	raw     *store.Record
	states  map[string]*stateRecord
	preview map[string]bool
	ws      string
	dflts   Defaults
	unread  bool // the store failed and there is nothing to fall back on
}

type envEntry struct {
	links map[string]*share.Link
}

const memoTTL = time.Second

// Changed drops what was read before a write (the fallback too: it may be
// more open than what was just written) and syncs the routers soon.
func (s *Service) Changed() {
	s.mu.Lock()
	s.cache = nil
	clear(s.good)
	s.mu.Unlock()
	if s.Resync != nil {
		s.Resync()
	}
}

// Invalidate drops what route compiling read, so the next table reads again.
func (s *Service) Invalidate() {
	s.mu.Lock()
	s.cache = nil
	s.mu.Unlock()
}

func (s *Service) project(ctx context.Context, pid string) *projectEntry {
	s.mu.Lock()
	if s.cache == nil || s.now().Sub(s.cache.at) > memoTTL {
		s.cache = &memo{at: s.now(), projects: map[string]*projectEntry{}, envs: map[string]*envEntry{}}
	}
	m := s.cache
	e := m.projects[pid]
	s.mu.Unlock()
	if e != nil {
		return e
	}
	e, err := s.readProject(ctx, m, pid)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) { // a deleted project's last routes: nothing to retry
			s.log.Warn("access: read a project's policies; keeping the last ones", "project", pid, "err", err)
			s.retry()
		}
		s.mu.Lock()
		if last := s.good[pid]; last != nil {
			e = last
		} else {
			e.unread = true
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	m.projects[pid] = e
	if err == nil && s.cache == m { // no write since the read
		s.good[pid] = e
	}
	s.mu.Unlock()
	return e
}

// readProject reads what a project's routes need. Any error means the whole
// entry is unusable: a missing default or sign-out time would let people in.
func (s *Service) readProject(ctx context.Context, m *memo, pid string) (*projectEntry, error) {
	e := &projectEntry{preview: map[string]bool{}}
	pr, err := s.st.GetProject(ctx, pid)
	if err != nil {
		return e, err
	}
	e.ws = pr.WorkspaceID
	if e.rec, e.raw, err = getJSON[projectRecord](ctx, s.st, KindProject, pid); err != nil {
		return e, err
	}
	if e.states, _, err = listJSON[stateRecord](ctx, s.st, KindState, []string{pid}); err != nil {
		return e, err
	}
	ps, err := previews.List(ctx, s.st, pid)
	if err != nil {
		return e, err
	}
	for _, p := range ps {
		e.preview[p.EnvironmentID] = true
	}
	s.mu.Lock()
	up := m.upper
	s.mu.Unlock()
	if up == nil { // once per route table, whatever the number of workspaces
		if up, err = uppers(ctx, s.st, nil); err != nil {
			return e, err
		}
		s.mu.Lock()
		m.upper = up
		s.mu.Unlock()
	}
	e.dflts = Defaults{Project: e.rec.Default, Workspace: up["workspace:"+e.ws], Instance: up["instance"]}
	return e, nil
}

// retry syncs the routers again after a failed read, sooner than the
// periodic sync would (one timer at a time).
func (s *Service) retry() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retrying || s.Resync == nil {
		return
	}
	s.retrying = true
	time.AfterFunc(SetReadRetry.Get(s.cfg, config.Instance), func() {
		s.mu.Lock()
		s.retrying = false
		s.mu.Unlock()
		s.Resync()
	})
}

func (s *Service) env(ctx context.Context, envID string) *envEntry {
	s.mu.Lock()
	m := s.cache
	var e *envEntry
	if m != nil {
		e = m.envs[envID]
	}
	s.mu.Unlock()
	if e != nil || m == nil {
		return e
	}
	e = &envEntry{links: map[string]*share.Link{}}
	if s.shares != nil {
		if ls, err := s.shares.List(ctx, envID); err == nil {
			for _, l := range ls {
				e.links[l.ID] = l
			}
		}
	}
	s.mu.Lock()
	m.envs[envID] = e
	s.mu.Unlock()
	return e
}

// RouteCheck is the access check's config for one route
// (edge.RegisterGateCheck): a share link's pass, or the service's policy;
// nil when the route is public.
func (s *Service) RouteCheck(ctx context.Context, rt *ingressv1.HttpRoute, m deploy.RouteMeta, res *domain.Resource) json.RawMessage {
	pe := s.project(ctx, m.ProjectID)
	c := edge.ChainEnv(pe.ws, m.ProjectID, m.EnvironmentID)
	if pe.unread && (pe.ws == "" || Flag.On(s.cfg, c)) { // fail closed; the sign-in page reads the policy again
		scope := rt.ResourceId
		if id, ok := strings.CutPrefix(rt.Id, share.RoutePrefix); ok {
			scope = "share:" + id
		} else if own, set := Of(res); set && !own.Protected {
			return nil // public by its own policy, whatever could not be read
		}
		raw, _ := json.Marshal(gate.AccessConfig{Scope: scope, Policy: "unread"})
		return raw
	}
	if !Flag.On(s.cfg, c) {
		return nil
	}
	leeway := int(SetClockLeeway.Get(s.cfg, config.Instance) / time.Second)
	var cfg gate.AccessConfig
	if id, ok := strings.CutPrefix(rt.Id, share.RoutePrefix); ok {
		var l *share.Link
		if ee := s.env(ctx, m.EnvironmentID); ee != nil {
			l = ee.links[id]
		}
		if l == nil || !share.SetEnabled.Get(s.cfg, c) {
			cfg = gate.AccessConfig{Scope: "share:" + id, Policy: "gone", Expires: 1} // refuses everything
		} else {
			cfg = gate.AccessConfig{Scope: "share:" + l.ID, Policy: shareDigest(l), Open: !l.HasPassword && l.MaxUses == 0,
				Expires: l.ExpiresAt.Unix(), MaxAge: int(l.ExpiresAt.Sub(s.now())/time.Second) + 60, Leeway: leeway}
		}
		raw, _ := json.Marshal(cfg)
		return raw
	}
	d, _ := pe.dflts.For(pe.preview[m.EnvironmentID])
	p, on := Effective(res, d)
	if !on {
		return nil
	}
	st := pe.states[rt.ResourceId]
	if st == nil {
		st = &stateRecord{}
	}
	cfg = s.compile(p, st, rt.ResourceId, c, leeway)
	if p.Methods.Kild != nil || p.Methods.SSO != nil {
		cfg.NotBefore = max(cfg.NotBefore, pe.rec.MembersAt)
	}
	// Tailscale identities are read only on exposure routes, which the
	// exposure's origin front alone reaches (D140; n/cf's front strips them).
	if p.Methods.Tailscale != nil && rt.Exposure != "" && rt.ExposureToken != "" {
		cfg.Tailscale = p.Methods.Tailscale.Allow
		if len(cfg.Tailscale) == 0 {
			cfg.Tailscale = []string{"*"}
		}
	}
	issuer := strings.TrimRight(s.PublicURL(), "/")
	if issuer == "" {
		issuer = "kild"
	}
	if kid, d, err := s.identityKey(ctx, m.ProjectID, pe.rec, pe.raw); err == nil {
		cfg.Identity = &gate.IdentityKey{ID: kid, D: d, Issuer: issuer, Lifetime: int(SetIdentityLifetime.Get(s.cfg, c) / time.Second)}
	} else {
		s.log.Warn("access: identity key; X-Kild-Identity left out", "project", m.ProjectID, "err", err)
	}
	raw, _ := json.Marshal(cfg)
	return raw
}

func shareDigest(l *share.Link) string { return "s" + l.CreatedAt.Format("20060102150405") }

// compile turns a policy into a route's access check.
func (s *Service) compile(p Policy, st *stateRecord, rid string, c config.Chain, leeway int) gate.AccessConfig {
	maxAge := p.Session
	if maxAge == 0 {
		maxAge = int(SetSessionMaxAge.Get(s.cfg, c) / time.Second)
	}
	cfg := gate.AccessConfig{Scope: rid, Policy: p.Hash(st.PasswordSetAt), NotBefore: st.SignedOutAt, MaxAge: maxAge, Leeway: leeway,
		Hosts: p.Hosts, Paths: p.Paths, Bypass: p.Bypass, Addresses: p.Methods.Addresses}
	if p.Methods.Tokens {
		for _, t := range st.Tokens {
			cfg.Tokens = append(cfg.Tokens, gate.AccessToken{ID: t.ID, Name: t.Name, Hash: t.Hash})
		}
	}
	return cfg
}
