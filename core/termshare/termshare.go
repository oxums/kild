// Package termshare lets a guest into the terminal of a running service or
// sandbox (D402, docs/37-share-terminal.md). A share is an invite with an
// audience, a number of uses and a time to use it. Its token, in the link,
// is turned into a session with a token of its own; that session is one shell
// of core/terminal, and its token opens nothing but its socket.
//
// Tokens are domain.NewSecret secrets of types the auth layer does not know,
// stored as hashes only; a record's id comes from its hash, so finding one is
// a read by key. Uses are counted in one transaction. Shells live in memory:
// a restart ends them, and Run closes the records it left open.
package termshare

import (
	"context"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"crypto/sha256"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/terminal"
)

// Record kinds, and the types of the two tokens.
const (
	KindShare = "terminal.share"
	KindGuest = "terminal.guest"

	tokenShare domain.TokenType = "tsh"
	tokenGuest domain.TokenType = "tgs"
)

// Audiences.
const (
	Everyone  = "everyone"
	Workspace = "workspace"
)

// TerminalShare is an invite as stored.
type TerminalShare struct {
	ID             string     `json:"id"`
	WorkspaceID    string     `json:"workspaceId"`
	ProjectID      string     `json:"projectId"`
	EnvironmentID  string     `json:"environmentId"`
	ResourceID     string     `json:"resourceId" doc:"A service, database or sandbox."`
	ResourceName   string     `json:"resourceName"`
	Audience       string     `json:"audience" enum:"workspace,everyone"`
	MaxUses        int        `json:"maxUses" doc:"Sessions it gives."`
	Uses           int        `json:"uses" doc:"Sessions it gave so far."`
	SessionSeconds int        `json:"sessionSeconds" doc:"How long each session lasts."`
	ExpiresAt      time.Time  `json:"expiresAt" doc:"It gives no session after this."`
	Replica        *int       `json:"replica,omitempty" doc:"The replica guests get; absent: the first running one."`
	Label          string     `json:"label,omitempty" doc:"Who it is for. Guests never see it."`
	CreatedBy      string     `json:"createdBy"`
	CreatedByName  string     `json:"createdByName"`
	TokenID        string     `json:"tokenId,omitempty" doc:"The API token it was made with: it ends with that."`
	ThroughMain    bool       `json:"throughMain,omitempty" doc:"It was made in a session that came through the main instance: cutting that one off ends it."`
	CreatedAt      time.Time  `json:"createdAt"`
	RevokedAt      *time.Time `json:"revokedAt,omitempty"`
	RevokedBy      string     `json:"revokedBy,omitempty" doc:"Name of who revoked it."`
	KeepSessions   bool       `json:"keepSessions,omitempty" doc:"Revoked, but sessions it had given went on."`
	Hash           string     `json:"hash,omitempty" doc:"Never returned by the API."`
}

// State is pending, used_up, expired or revoked.
func (s *TerminalShare) State(now time.Time) string {
	switch {
	case s.RevokedAt != nil:
		return "revoked"
	case s.Uses >= s.MaxUses:
		return "used_up"
	case !now.Before(s.ExpiresAt):
		return "expired"
	}
	return "pending"
}

// TerminalGuest is a guest session as stored.
type TerminalGuest struct {
	ID            string     `json:"id"`
	ShareID       string     `json:"shareId"`
	EnvironmentID string     `json:"environmentId"`
	ProjectID     string     `json:"projectId"`
	ResourceID    string     `json:"resourceId"`
	ResourceName  string     `json:"resourceName"`
	Replica       int        `json:"replica"`
	Audience      string     `json:"audience" enum:"workspace,everyone"`
	Label         string     `json:"label,omitempty" doc:"The label of its link."`
	UserID        string     `json:"userId,omitempty" doc:"Set when the guest was signed in."`
	Name          string     `json:"name" doc:"The person's name, or Guest."`
	Address       string     `json:"address"`
	UserAgent     string     `json:"userAgent,omitempty"`
	Client        string     `json:"client" enum:"web,cli"`
	StartedAt     time.Time  `json:"startedAt"`
	EndsAt        time.Time  `json:"endsAt"`
	EndedAt       *time.Time `json:"endedAt,omitempty"`
	Reason        string     `json:"reason,omitempty" doc:"Why it ended: exited, closed, idle, detached, max_duration, time_up, revoked, ended, claimed, shell_off, share_off, everyone_off, maker_lost_access, token_ended, guest_lost_access, service_gone, redeployed, stopped, restarted."`
	EndedBy       string     `json:"endedBy,omitempty" doc:"Name of who ended or claimed it."`
	MakerID       string     `json:"makerId,omitempty"`
	MakerName     string     `json:"makerName,omitempty"`
	WorkspaceID   string     `json:"workspaceId,omitempty"`
	DeploymentID  string     `json:"deploymentId,omitempty"`
	Hash          string     `json:"hash,omitempty" doc:"Never returned by the API."`
}

// TerminalGuestView is a session with what only the running server knows.
type TerminalGuestView struct {
	*TerminalGuest
	Live      bool       `json:"live"`
	Connected bool       `json:"connected" doc:"A client is attached; false while the guest reconnects."`
	IdleSince *time.Time `json:"idleSince,omitempty" doc:"Set when nothing was typed for terminal.share.idle_after."`
}

// TerminalShareView is a share with its state.
type TerminalShareView struct {
	*TerminalShare
	State   string `json:"state" enum:"pending,used_up,expired,revoked"`
	Blocked string `json:"blocked,omitempty" doc:"Why a pending link would not let anybody in right now."`
}

// Target is a place somebody may open a shell in.
type Target struct {
	WorkspaceID, ProjectID, EnvironmentID, ResourceID, Name string
	Chain                                                   config.Chain
	Until                                                   time.Time // the asker's API token ends then, and what it made; zero: no such end
	// Workload finds the replica (-1: the first running one), the shell to run ("": the image's)
	// and what to call when the session is over.
	Workload func(ctx context.Context, replica int) (*terminal.Workload, string, func(), error)
}

// Options wire a Service.
type Options struct {
	Store     store.Store
	Config    *config.Resolver
	Logger    *slog.Logger
	Terminals *terminal.Manager
	// Target checks that p may open a shell in the resource and resolves it.
	// A resource that is gone from an environment p may use is a problem with the code service_gone.
	Target func(ctx context.Context, p *auth.Principal, envID, resourceID string) (*Target, error)
	// Maker is a link's maker as they are now, with the API token it was made with ("": none). ErrTokenEnded when that is over.
	Maker func(ctx context.Context, userID, tokenID string) (*auth.Principal, error)
	// Member checks that p is (still) signed in and in the workspace.
	Member func(ctx context.Context, p *auth.Principal, workspaceID string) error
	// Changed is called after every change of an environment's shares or sessions; id is what changed.
	Changed func(ctx context.Context, envID, id string)
	// Happened records what people did (audit, notifications). g is nil for what concerns a share alone.
	Happened func(ctx context.Context, what string, s *TerminalShare, g *TerminalGuest)
	Now      func() time.Time
}

// Reasons that are problem codes too.
const (
	Gone       = "service_gone" // the service was removed
	TokenEnded = "token_ended"
)

// ErrTokenEnded: the API token somebody used was revoked or is past its end.
var ErrTokenEnded = problem(403, TokenEnded, "The API token has ended", "It was revoked, or it expired.")

// What Happened reports.
const (
	Created = "created"
	Used    = "used"
	Claimed = "claimed"
	Revoked = "revoked"
	Ended   = "ended"
)

// live is a running guest session.
type live struct {
	g       *TerminalGuest
	ctx     context.Context // who joined, for the audit log
	ses     *terminal.Session
	tokenID string // its link's
	main    bool   // its link's ThroughMain
	wl      *terminal.Workload
	guest   *auth.Principal // workspace shares: checked again and again
	attempt string
	idle    bool
	telling bool      // presence is about to tell the lists
	told    time.Time // when it last did
	release func()
}

// fresh is a join whose answer may have been lost: the same browser may ask again.
type fresh struct {
	token string
	id    string
}

// Service keeps shares and guest sessions.
type Service struct {
	o    Options
	log  *slog.Logger
	boot time.Time

	join sync.Mutex // one join is counted at a time, on every database engine

	mu       sync.Mutex
	live     map[string]*live         // by guest id
	starting map[string]int           // joins between counting and a running shell, by environment
	fresh    map[string]*fresh        // by attempt
	joining  map[string]chan struct{} // by attempt: closed when that join is through
	rates    map[string]*window       // by address and link
	swept    time.Time                // rates, last
	unsaved  []*TerminalGuest         // ended while the database was away

	kick chan struct{}
}

type window struct {
	n     int
	start time.Time
}

// New builds the service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o: o, log: o.Logger.With("area", "termshare"), boot: o.Now(), live: map[string]*live{}, starting: map[string]int{},
		fresh: map[string]*fresh{}, joining: map[string]chan struct{}{}, rates: map[string]*window{}, kick: make(chan struct{}, 1)}
}

// Kick has Run look at the open sessions now: links were just revoked in the database (CutOffMain).
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func problem(status int, code, title, detail string) *terminal.Problem {
	return &terminal.Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// recordID is the id of the record a token's hash belongs to.
func recordID(prefix, hash string) string {
	sum := sha256.Sum256([]byte(hash))
	return prefix + "_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))[:20]
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func get[T any](ctx context.Context, ops store.Ops, kind, id string) (*T, error) {
	r, err := ops.GetRecord(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	var v T
	return &v, json.Unmarshal(r.Data, &v)
}

func each[T any](ctx context.Context, ops store.Ops, f store.RecordFilter, fn func(*T)) error {
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, f, page)
		if err != nil {
			return err
		}
		for _, r := range list.Items {
			var v T
			if json.Unmarshal(r.Data, &v) == nil {
				fn(&v)
			}
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

func putShare(ctx context.Context, ops store.Ops, s *TerminalShare) error {
	b, _ := json.Marshal(s)
	return ops.PutRecord(ctx, &store.Record{Kind: KindShare, ID: s.ID, Scope: "environment", ScopeID: s.EnvironmentID, Data: b, CreatedAt: s.CreatedAt})
}

func putGuest(ctx context.Context, ops store.Ops, g *TerminalGuest) error {
	b, _ := json.Marshal(g)
	return ops.PutRecord(ctx, &store.Record{Kind: KindGuest, ID: g.ID, Scope: "environment", ScopeID: g.EnvironmentID, Data: b, CreatedAt: g.StartedAt})
}

func inEnv(kind, envID string) store.RecordFilter {
	return store.RecordFilter{Kind: kind, Scope: "environment", ScopeIDs: []string{envID}}
}

// off is why nobody gets a shared shell in a scope: a reason code, or "".
func (s *Service) off(chain config.Chain, audience string) string {
	switch {
	case !terminal.SetEnabled.Get(s.o.Config, chain):
		return "shell_off"
	case !SetEnabled.Get(s.o.Config, chain):
		return "share_off"
	case audience == Everyone && !SetEveryone.Get(s.o.Config, chain):
		return "everyone_off"
	}
	return ""
}

// offErr explains a reason code of off, with the command that turns it back on where it counts.
func offErr(why, envID string) *terminal.Problem {
	on := func(key string) string { return "kild config set " + key + " true --scope environment --id " + envID }
	switch why {
	case "shell_off":
		return problem(403, "shell_disabled", "Shell access is off here",
			"terminal.enabled is off for this environment, so nobody can open shells in it, guests included. An admin can turn it on: "+on("terminal.enabled"))
	case "everyone_off":
		return problem(403, "terminal_share_everyone_off", "Only members of the workspace can be invited here",
			"terminal.share.everyone is off for this environment, so a link needs an account of the workspace. Choose Workspace, or an admin can allow links for everyone: "+on("terminal.share.everyone"))
	}
	return problem(403, "terminal_share_off", "Sharing a terminal is off here",
		"terminal.share.enabled is off for this environment. An admin can turn it on: "+on("terminal.share.enabled"))
}

func envOf(chain config.Chain) string {
	for _, r := range chain {
		if r.Scope == config.ScopeEnvironment {
			return r.ID
		}
	}
	return ""
}

// TerminalShareLimits are the defaults and limits of a scope.
type TerminalShareLimits struct {
	Enabled               bool   `json:"enabled" doc:"New links can be made here."`
	Reason                string `json:"reason,omitempty" doc:"Why not."`
	Everyone              bool   `json:"everyone" doc:"Links for everyone are allowed."`
	DefaultAudience       string `json:"defaultAudience" enum:"workspace,everyone"`
	DefaultUses           int    `json:"defaultUses"`
	MaxUses               int    `json:"maxUses"`
	DefaultSeconds        int    `json:"defaultLifetimeSeconds"`
	MaxSeconds            int    `json:"maxLifetimeSeconds"`
	DefaultSessionSeconds int    `json:"defaultSessionSeconds"`
	MaxSessionSeconds     int    `json:"maxSessionSeconds"`
}

// LimitsOf reads the settings of a scope.
func (s *Service) LimitsOf(chain config.Chain) TerminalShareLimits {
	c := s.o.Config
	secs := func(d time.Duration) int { return int(d / time.Second) }
	l := TerminalShareLimits{Enabled: true, Everyone: SetEveryone.Get(c, chain), DefaultAudience: SetAudience.Get(c, chain), MaxUses: SetMaxUses.Get(c, chain),
		MaxSeconds: secs(SetMaxLifetime.Get(c, chain)), MaxSessionSeconds: secs(SetMaxSession.Get(c, chain))}
	if d := secs(terminal.MaxDuration(c, chain)); d > 0 {
		l.MaxSessionSeconds = min(l.MaxSessionSeconds, d)
	}
	if !l.Everyone {
		l.DefaultAudience = Workspace
	}
	l.DefaultUses = min(SetUses.Get(c, chain), l.MaxUses)
	l.DefaultSeconds = min(secs(SetLifetime.Get(c, chain)), l.MaxSeconds)
	l.DefaultSessionSeconds = min(secs(SetSession.Get(c, chain)), l.MaxSessionSeconds)
	if why := s.off(chain, Workspace); why != "" {
		l.Enabled, l.Reason = false, offErr(why, envOf(chain)).Detail
	}
	return l
}

// CreateInput makes a share. Zero values mean the scope's defaults.
type CreateInput struct {
	Audience                string
	MaxUses                 int
	Lifetime, SessionLength time.Duration
	Replica                 *int
	Label                   string
	Maker                   *domain.User
	TokenID                 string // the API token the maker used
	ThroughMain             bool   // the maker came through the main instance
}

// Create makes a share in t; the token is returned this once.
func (s *Service) Create(ctx context.Context, t *Target, in CreateInput) (*TerminalShare, string, error) {
	lim := s.LimitsOf(t.Chain)
	if in.Audience == "" {
		in.Audience = lim.DefaultAudience
	}
	if in.Audience != Everyone && in.Audience != Workspace {
		return nil, "", problem(422, "invalid", "Unknown audience", "audience is workspace or everyone.")
	}
	if why := s.off(t.Chain, in.Audience); why != "" {
		return nil, "", offErr(why, t.EnvironmentID)
	}
	if in.MaxUses == 0 {
		in.MaxUses = lim.DefaultUses
	}
	if in.MaxUses < 1 || in.MaxUses > lim.MaxUses {
		return nil, "", problem(422, "invalid_uses", "Uses out of range", fmt.Sprintf("A terminal link gives 1 to %d sessions (terminal.share.max_uses). Pick fewer, or raise the setting.", lim.MaxUses))
	}
	if in.Lifetime == 0 {
		in.Lifetime = time.Duration(lim.DefaultSeconds) * time.Second
	}
	if mx := time.Duration(lim.MaxSeconds) * time.Second; in.Lifetime < time.Minute || in.Lifetime > mx {
		return nil, "", problem(422, "invalid_lifetime", "Time to join out of range", fmt.Sprintf("A terminal link can be used for one minute to %s (terminal.share.max_lifetime). Pick a shorter time, or raise the setting.", Words(mx)))
	}
	if in.SessionLength == 0 {
		in.SessionLength = time.Duration(lim.DefaultSessionSeconds) * time.Second
	}
	if mx := time.Duration(lim.MaxSessionSeconds) * time.Second; in.SessionLength < time.Minute || in.SessionLength > mx {
		return nil, "", problem(422, "invalid_session_length", "Session length out of range", fmt.Sprintf("A guest's session lasts one minute to %s (the shorter of terminal.share.max_session_lifetime and terminal.max_duration). Pick a shorter time, or raise them.", Words(mx)))
	}
	if in.Replica != nil && *in.Replica < 0 {
		return nil, "", problem(422, "invalid", "Not a replica", "replica is 0 or more; leave it out for the first running one.")
	}
	in.Label = strings.TrimSpace(in.Label)
	if len(in.Label) > 200 {
		return nil, "", problem(422, "invalid", "Label too long", "Keep the label under 200 characters.")
	}
	now := s.o.Now().UTC()
	ends := now.Add(in.Lifetime)
	if !t.Until.IsZero() && t.Until.Before(ends) {
		ends = t.Until
	}
	token, hash := domain.NewSecret(tokenShare)
	sh := &TerminalShare{ID: recordID("tsh", hash), WorkspaceID: t.WorkspaceID, ProjectID: t.ProjectID, EnvironmentID: t.EnvironmentID, ResourceID: t.ResourceID,
		ResourceName: t.Name, Audience: in.Audience, MaxUses: in.MaxUses, SessionSeconds: int(in.SessionLength / time.Second), ExpiresAt: ends.Truncate(time.Second),
		Replica: in.Replica, Label: in.Label, CreatedBy: in.Maker.ID, CreatedByName: nameOf(in.Maker), TokenID: in.TokenID, ThroughMain: in.ThroughMain, CreatedAt: now, Hash: hash}
	err := s.o.Store.Tx(ctx, func(tx store.Tx) error {
		n := 0
		if err := each(ctx, tx, inEnv(KindShare, t.EnvironmentID), func(x *TerminalShare) {
			if x.State(now) == "pending" {
				n++
			}
		}); err != nil {
			return err
		}
		if mx := SetMaxPerEnv.Get(s.o.Config, t.Chain); n >= mx {
			return problem(409, "limit", "Too many terminal links", fmt.Sprintf("This environment has %d links waiting to be used, the most terminal.share.max_per_environment allows. Revoke one, or raise the setting.", n))
		}
		return putShare(ctx, tx, sh)
	})
	if err != nil {
		return nil, "", err
	}
	s.o.Happened(ctx, Created, sh, nil)
	s.o.Changed(ctx, sh.EnvironmentID, sh.ID)
	return sh, token, nil
}

func nameOf(u *domain.User) string {
	if u.Name != "" {
		return u.Name
	}
	return u.Email
}

// Share loads a share.
func (s *Service) Share(ctx context.Context, id string) (*TerminalShare, error) {
	sh, err := get[TerminalShare](ctx, s.o.Store, KindShare, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(404, "not_found", "No such terminal link", "It ended and was cleaned up (terminal.share.keep_ended), or the id is wrong. List them: kild shell shares")
	}
	return sh, err
}

// Guest loads a session.
func (s *Service) Guest(ctx context.Context, id string) (*TerminalGuest, error) {
	g, err := get[TerminalGuest](ctx, s.o.Store, KindGuest, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(404, "not_found", "No such guest session", "It ended and was cleaned up (terminal.share.keep_ended), or the id is wrong. List them: kild shell shares")
	}
	return g, err
}

// List returns an environment's shares and sessions, newest first: what can be
// used or runs now, and with ended also what is over.
func (s *Service) List(ctx context.Context, envID, resourceID string, chain config.Chain, ended bool) ([]TerminalShareView, []TerminalGuestView, error) {
	now := s.o.Now()
	shares, guests := []TerminalShareView{}, []TerminalGuestView{}
	makers := map[string]string{}
	if err := each(ctx, s.o.Store, inEnv(KindShare, envID), func(x *TerminalShare) {
		st := x.State(now)
		if resourceID != "" && x.ResourceID != resourceID || st != "pending" && !ended {
			return
		}
		x.Hash = ""
		shares = append(shares, TerminalShareView{TerminalShare: x, State: st})
	}); err != nil {
		return nil, nil, err
	}
	for i := range shares { // after the listing: these read too
		x := &shares[i]
		if x.State != "pending" {
			continue
		}
		why := s.off(chain, x.Audience)
		if why == "" {
			key := x.CreatedBy + " " + x.TokenID + " " + x.ResourceID
			w, ok := makers[key]
			if !ok {
				w = s.makerWhy(ctx, x.CreatedBy, x.TokenID, envID, x.ResourceID)
				makers[key] = w
			}
			why = w
		}
		x.Blocked = why
	}
	if err := each(ctx, s.o.Store, inEnv(KindGuest, envID), func(g *TerminalGuest) {
		if resourceID != "" && g.ResourceID != resourceID || g.EndedAt != nil && !ended {
			return
		}
		guests = append(guests, s.view(g))
	}); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(shares, func(a, b TerminalShareView) int { return b.CreatedAt.Compare(a.CreatedAt) })
	slices.SortFunc(guests, func(a, b TerminalGuestView) int { return b.StartedAt.Compare(a.StartedAt) })
	return shares, guests, nil
}

func (s *Service) view(g *TerminalGuest) TerminalGuestView {
	c := *g
	c.Hash = ""
	v := TerminalGuestView{TerminalGuest: &c}
	s.mu.Lock()
	l := s.live[g.ID]
	s.mu.Unlock()
	if l == nil || g.EndedAt != nil {
		return v
	}
	v.Live = true
	var last time.Time
	if v.Connected, last = l.ses.Activity(); s.o.Now().Sub(last) >= setIdleAfter.Get(s.o.Config, config.Instance) {
		v.IdleSince = &last
	}
	return v
}

// makerWhy is "" while the maker may still open a shell there, else a reason code.
// An error that says nothing about their rights (a database that is away) is no reason.
func (s *Service) makerWhy(ctx context.Context, userID, tokenID, envID, resourceID string) string {
	maker, err := s.o.Maker(ctx, userID, tokenID)
	if err == nil {
		_, err = s.o.Target(ctx, maker, envID, resourceID)
	}
	if p := (*terminal.Problem)(nil); errors.As(err, &p) && (p.Code == Gone || p.Code == TokenEnded) {
		return p.Code
	}
	if denied(err) {
		return "maker_lost_access"
	}
	return ""
}

// denied tells a refusal from a failure to check.
func denied(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrDisabled) {
		return true
	}
	var p interface {
		Problem() (int, string, string, string)
	}
	if errors.As(err, &p) {
		status, _, _, _ := p.Problem()
		return status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusUnauthorized
	}
	return false
}

// Revoke stops a share. keep: sessions it gave go on until their own end.
func (s *Service) Revoke(ctx context.Context, id, by string, keep bool) (*TerminalShare, int, error) {
	var sh *TerminalShare
	s.join.Lock()
	err := s.o.Store.Tx(ctx, func(tx store.Tx) (err error) {
		if sh, err = get[TerminalShare](ctx, tx, KindShare, id); err != nil {
			return err
		}
		if sh.RevokedAt != nil && (keep || !sh.KeepSessions) {
			return problem(409, "already_revoked", "Already revoked", "This terminal link was revoked before; it lets nobody in.")
		}
		now := s.o.Now().UTC()
		sh.RevokedAt, sh.RevokedBy, sh.KeepSessions = &now, by, keep
		return putShare(ctx, tx, sh)
	})
	s.join.Unlock()
	if err != nil {
		return nil, 0, err
	}
	n := 0
	if !keep {
		for _, l := range s.running(func(l *live) bool { return l.g.ShareID == id }) {
			if l.ses.EndGuest(ctx, "revoked", by) {
				n++
			}
		}
	}
	s.o.Happened(ctx, Revoked, sh, nil)
	s.o.Changed(ctx, sh.EnvironmentID, sh.ID)
	return sh, n, nil
}

// CutOffMain revokes, in tx, every link made in a session that came through the main instance (D388),
// and says how many of them still let somebody in. Check ends the guests who are in through one, also
// when this ran beside the server, on its host.
func CutOffMain(ctx context.Context, tx store.Tx, now time.Time) (int, error) {
	list, err := throughMain(ctx, tx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, sh := range list {
		if sh.State(now) == "pending" {
			n++
		}
		at := now.UTC()
		sh.RevokedAt, sh.RevokedBy, sh.KeepSessions = &at, "Kild (the main instance was cut off)", false
		if err := putShare(ctx, tx, sh); err != nil {
			return n, err
		}
	}
	return n, nil
}

// WouldEnd counts what CutOffMain would.
func WouldEnd(ctx context.Context, ops store.Ops, now time.Time) (n int, err error) {
	list, err := throughMain(ctx, ops)
	for _, sh := range list {
		if sh.State(now) == "pending" {
			n++
		}
	}
	return n, err
}

// throughMain lists the marked links that were not revoked for good yet.
func throughMain(ctx context.Context, ops store.Ops) (out []*TerminalShare, err error) {
	err = each(ctx, ops, store.RecordFilter{Kind: KindShare}, func(sh *TerminalShare) {
		if sh.ThroughMain && (sh.RevokedAt == nil || sh.KeepSessions) {
			out = append(out, sh)
		}
	})
	return out, err
}

func (s *Service) running(ok func(*live) bool) []*live {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*live
	for _, l := range s.live {
		if ok(l) {
			out = append(out, l)
		}
	}
	return out
}

var errOver = problem(409, "session_over", "That session is over", "The guest left, or somebody ended it or took it over a moment ago.")

// find is a running session.
func (s *Service) find(id string) (*live, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.live[id]; l != nil {
		return l, nil
	}
	return nil, errOver
}

// End disconnects a guest for good.
func (s *Service) End(ctx context.Context, id, by string) error {
	l, err := s.find(id)
	if err != nil {
		return err
	}
	if !l.ses.EndGuest(ctx, "ended", by) {
		return errOver
	}
	return nil
}

// Claim hands a guest's session to u, for whom it is an ordinary shell from now on.
func (s *Service) Claim(ctx context.Context, id string, u *domain.User) (*terminal.Session, error) {
	l, err := s.find(id)
	if err != nil {
		return nil, err
	}
	if !terminal.SetEnabled.Get(s.o.Config, l.g.chain()) { // the next Check ends it; a claim must not save it
		return nil, offErr("shell_off", l.g.EnvironmentID)
	}
	if !l.ses.HandOver(ctx, u.ID, nameOf(u)) {
		return nil, errOver
	}
	return l.ses, nil
}

// Words writes a duration as people say it.
func Words(d time.Duration) string {
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case d >= 48*time.Hour && d%(24*time.Hour) == 0:
		return unit(int(d/(24*time.Hour)), "day")
	case d >= time.Hour && d%time.Hour == 0:
		return unit(int(d/time.Hour), "hour")
	case d >= time.Minute:
		return unit(int(d/time.Minute), "minute")
	}
	return unit(int(d/time.Second), "second")
}
