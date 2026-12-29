package termshare

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/terminal"
)

// The guest's side: what a link opens, turning it into a session, the session's
// socket, and everything that ends a session.

// Visitor is who holds a token.
type Visitor struct {
	Principal *auth.Principal // nil: not signed in
	Address   string
	UserAgent string
	Client    string // web, cli
}

// errUnknown is the one answer for every token that is not in the database.
var errUnknown = problem(404, "terminal_link_unknown", "This link does not work",
	"It is incomplete, was mistyped, or ended long ago. Copy it again in full, or ask the person who sent it for a new one.")

// network is what an address's failures count against: for IPv6 its /64, inside which a machine picks its own.
func network(address string) string {
	a, err := netip.ParseAddr(address)
	if err != nil {
		return address
	}
	if a = a.Unmap(); a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return a.String()
}

// limited refuses an address that failed too often: with the link of this id, or without a real one ("").
// Kept apart, so strangers at the same address (an office, a proxy) lock out nobody who has a link that works.
func (s *Service) limited(address, id string) error {
	mx, win := setRateCount.Get(s.o.Config, config.Instance), setRateWindow.Get(s.o.Config, config.Instance)
	now := s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.rates[network(address)+" "+id]; w != nil && w.n >= mx && now.Sub(w.start) < win {
		return &auth.RateLimitError{RetryAfter: w.start.Add(win).Sub(now), What: "failed terminal link attempts"}
	}
	return nil
}

// failed counts a failure for limited.
func (s *Service) failed(address, id string) {
	win := setRateWindow.Get(s.o.Config, config.Instance)
	key := network(address) + " " + id
	now := s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.swept) >= win { // drop finished windows so the map stays small
		s.swept = now
		for k, w := range s.rates {
			if now.Sub(w.start) >= win {
				delete(s.rates, k)
			}
		}
	}
	w := s.rates[key]
	if w == nil || now.Sub(w.start) >= win {
		w = &window{start: now}
		s.rates[key] = w
	}
	w.n++
}

// enter finds a share that still gives sessions, for somebody who did not fail too often.
func (s *Service) enter(ctx context.Context, token, address string) (*TerminalShare, error) {
	sh, err := s.shareOf(ctx, s.o.Store, token)
	if errors.Is(err, errUnknown) {
		if wait := s.limited(address, ""); wait != nil {
			return nil, wait
		}
		s.failed(address, "")
	}
	if err != nil {
		return nil, err
	}
	if err := over(sh, s.o.Now()); err != nil {
		return nil, err
	}
	return sh, s.limited(address, sh.ID)
}

// shareOf finds the share of a token. Whoever does not hold a real one learns nothing.
func (s *Service) shareOf(ctx context.Context, ops store.Ops, token string) (*TerminalShare, error) {
	hash := domain.HashSecret(strings.TrimSpace(token))
	sh, err := get[TerminalShare](ctx, ops, KindShare, recordID("tsh", hash))
	if errors.Is(err, store.ErrNotFound) || err == nil && !same(sh.Hash, hash) {
		return nil, errUnknown
	}
	return sh, err
}

// over says why a share gives no more sessions, to somebody who holds its real token.
func over(sh *TerminalShare, now time.Time) error {
	ask := "Ask the person who sent it for a new one."
	if sh.Audience == Everyone { // a workspace link names nobody to a stranger
		ask = "Ask " + sh.CreatedByName + " for a new one."
	}
	switch sh.State(now) {
	case "revoked":
		return problem(410, "terminal_link_revoked", "This link was withdrawn", "It no longer opens a terminal. "+ask)
	case "used_up":
		n := "It was good for one session, and somebody has opened it."
		if sh.MaxUses > 1 {
			n = fmt.Sprintf("It was good for %d sessions, and all of them have been opened.", sh.MaxUses)
		}
		return problem(410, "terminal_link_used", "This link has been used", n+" If that was you, go back to the tab or window where the terminal is open. Otherwise: "+strings.ToLower(ask[:1])+ask[1:])
	case "expired":
		return problem(410, "terminal_link_expired", "This link has expired", "The time to open it is over. "+ask)
	}
	return nil
}

// TerminalInvite is what a link opens, for the page before the terminal.
type TerminalInvite struct {
	State          string `json:"state" enum:"ready,sign_in,not_member" doc:"ready: join works. sign_in: the link is for members of a workspace, and nobody is signed in. not_member: whoever is signed in is no member."`
	Audience       string `json:"audience" enum:"workspace,everyone"`
	Service        string `json:"service,omitempty" doc:"What the terminal is in. Absent unless state is ready."`
	Maker          string `json:"maker,omitempty" doc:"Who invites. Absent unless state is ready."`
	SessionSeconds int    `json:"sessionSeconds,omitempty" doc:"How long the session will last."`
	SignedInAs     string `json:"signedInAs,omitempty"`
}

// Look says what a token opens. It costs no use, so a preview that opens the link harms nobody.
func (s *Service) Look(ctx context.Context, token string, v Visitor) (_ *TerminalInvite, err error) {
	sh, err := s.enter(ctx, token, v.Address)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.failed(v.Address, sh.ID)
		}
	}()
	out := &TerminalInvite{State: "ready", Audience: sh.Audience}
	if v.Principal != nil {
		out.SignedInAs = nameOf(v.Principal.User)
	}
	if err := s.admit(ctx, sh, v); err != nil {
		var p *terminal.Problem
		if errors.As(err, &p) && (p.Code == "sign_in" || p.Code == "not_member") {
			out.State = p.Code
			return out, nil
		}
		return nil, err
	}
	t, err := s.open(ctx, sh)
	if err != nil {
		return nil, err
	}
	now := s.o.Now()
	out.Service, out.Maker, out.SessionSeconds = sh.ResourceName, sh.CreatedByName, int(s.sessionEnd(sh, t, now).Sub(now).Seconds())
	return out, nil
}

// sessionEnd is when a session that starts now is over: by the limits of now, not of when the link was made.
func (s *Service) sessionEnd(sh *TerminalShare, t *Target, now time.Time) time.Time {
	ends := now.Add(time.Duration(min(sh.SessionSeconds, s.LimitsOf(t.Chain).MaxSessionSeconds)) * time.Second)
	if !t.Until.IsZero() && t.Until.Before(ends) {
		return t.Until
	}
	return ends
}

// open finds where a share leads, or says why it lets nobody in: its maker may no longer open a shell
// there, the API token they used is over, the place is gone, or shells or sharing are off.
func (s *Service) open(ctx context.Context, sh *TerminalShare) (*Target, error) {
	var t *Target
	maker, err := s.o.Maker(ctx, sh.CreatedBy, sh.TokenID)
	if err == nil {
		t, err = s.o.Target(ctx, maker, sh.EnvironmentID, sh.ResourceID)
	}
	p := &terminal.Problem{}
	errors.As(err, &p)
	switch {
	case p.Code == Gone:
		return nil, problem(410, "terminal_link_blocked", sh.ResourceName+" no longer exists", "It was removed after this link was made. Ask "+sh.CreatedByName+" about it.")
	case p.Code == TokenEnded:
		return nil, problem(403, "terminal_link_blocked", "This link no longer works", "The access it was made with has ended. Ask "+sh.CreatedByName+" for a new one.")
	case denied(err):
		return nil, problem(403, "terminal_link_blocked", "This link no longer works", "The person who made it can no longer open a terminal there. Ask somebody else of the team for a new link.")
	case err != nil:
		return nil, err
	}
	if why := s.off(t.Chain, sh.Audience); why != "" {
		return nil, problem(403, "terminal_link_blocked", "Terminals are switched off there", "Somebody turned shared terminals off after this link was made. Ask "+sh.CreatedByName+" about it.")
	}
	return t, nil
}

// admit checks who may use a share.
func (s *Service) admit(ctx context.Context, sh *TerminalShare, v Visitor) error {
	if sh.Audience == Everyone {
		return nil
	}
	if v.Principal == nil {
		return problem(401, "sign_in", "Sign in to open this terminal", "This link is for members of a workspace. Sign in with your Kild account, then open it again.")
	}
	if err := s.o.Member(ctx, v.Principal, sh.WorkspaceID); err != nil {
		if !denied(err) {
			return err
		}
		return problem(403, "not_member", "This link is for members of another workspace",
			"You are signed in as "+nameOf(v.Principal.User)+", who is not in the workspace this terminal belongs to. Sign in with another account, or ask the person who sent the link to add you or to make a link for everyone.")
	}
	return nil
}

// JoinInput turns a token into a session.
type JoinInput struct {
	Token      string
	Attempt    string // made up by the client: asking again with the same one gives the same session
	Cols, Rows uint32
}

// TerminalJoined is a session for its guest.
type TerminalJoined struct {
	SessionToken string    `json:"sessionToken" doc:"Opens the terminal socket of this session, and nothing else."`
	Service      string    `json:"service"`
	Maker        string    `json:"maker"`
	Replica      int       `json:"replica"`
	EndsAt       time.Time `json:"endsAt"`
}

// attemptMin keeps an attempt key from being guessed by somebody else who has the link.
const attemptMin = 16

// Join spends one use of a share and starts a shell. If the shell does not
// start, the use is given back.
func (s *Service) Join(ctx context.Context, in JoinInput, v Visitor) (_ *TerminalJoined, err error) {
	hash := domain.HashSecret(strings.TrimSpace(in.Token))
	attempt := ""
	if len(in.Attempt) >= attemptMin {
		who := "" // somebody else with a copy of the request is not the one who asks again
		if v.Principal != nil {
			who = v.Principal.User.ID
		}
		attempt = domain.HashSecret(hash + "\x00" + in.Attempt + "\x00" + who)
		j, done, err := s.again(ctx, attempt)
		if j != nil || err != nil {
			return j, err
		}
		defer done()
	}
	sh, err := s.enter(ctx, in.Token, v.Address)
	if err != nil {
		return nil, err
	}
	id := sh.ID
	defer func() {
		if err != nil {
			s.failed(v.Address, id)
		}
	}()
	if err := s.admit(ctx, sh, v); err != nil {
		return nil, err
	}
	t, err := s.open(ctx, sh)
	if err != nil {
		return nil, err
	}
	replica := -1
	if sh.Replica != nil {
		replica = *sh.Replica
	}
	wl, shell, release, err := t.Workload(ctx, replica)
	if err != nil {
		return nil, guestProblem(sh, err)
	}
	started := false
	defer func() {
		if !started {
			release()
		}
	}()

	// A place first, then the use: neither is taken without the other.
	if err := s.reserve(sh, t.Chain); err != nil {
		return nil, err
	}
	defer s.unreserve(sh.EnvironmentID)
	token, ghash := domain.NewSecret(tokenGuest)
	now := s.o.Now().UTC()
	ends := s.sessionEnd(sh, t, now)
	g := &TerminalGuest{ID: recordID("tgs", ghash), ShareID: sh.ID, EnvironmentID: sh.EnvironmentID, ProjectID: sh.ProjectID, WorkspaceID: sh.WorkspaceID, ResourceID: sh.ResourceID, ResourceName: t.Name,
		Replica: wl.Replica.Index, Audience: sh.Audience, Label: sh.Label, Name: "Guest", Address: v.Address, UserAgent: cut(v.UserAgent, 256), Client: v.Client,
		StartedAt: now, EndsAt: ends, MakerID: sh.CreatedBy, MakerName: sh.CreatedByName, DeploymentID: wl.DeploymentID, Hash: ghash}
	if v.Principal != nil {
		g.UserID, g.Name = v.Principal.User.ID, nameOf(v.Principal.User)
	}
	if sh, err = s.spend(ctx, sh.ID, g); err != nil {
		return nil, err
	}

	l := &live{g: g, ctx: context.WithoutCancel(ctx), tokenID: sh.TokenID, main: sh.ThroughMain, wl: wl, guest: v.Principal, attempt: attempt, release: release}
	ready := make(chan struct{}) // the shell may end before it is listed
	ses, err := s.o.Terminals.Start(ctx, terminal.StartParams{Owner: owner(g.ID), OwnerName: g.Name, EnvID: g.EnvironmentID, ProjectID: g.ProjectID, ResourceID: g.ResourceID, ResName: t.Name,
		Workload: wl, Chain: t.Chain, Cols: in.Cols, Rows: in.Rows, Source: v.Client, AuditCtx: l.ctx, Shell: shell, Until: ends,
		Guest: &terminal.GuestHooks{
			Changed:  func() { s.presence(l) },
			Ended:    func(ctx context.Context, why, by string, _ int32) { <-ready; s.ended(ctx, l, why, by) },
			Explain:  func(why string, code int32) string { return s.explain(l, why, code) },
			Describe: func(why, by string) (string, string) { return Describe(why, by, g) },
			Warn:     setWarn.Get(s.o.Config, config.Instance),
		}})
	if err != nil {
		s.giveBack(sh.ID, g.ID)
		return nil, guestProblem(sh, err)
	}
	started = true
	l.ses = ses
	s.mu.Lock()
	s.live[g.ID] = l
	if attempt != "" {
		s.fresh[attempt] = &fresh{token: token, id: g.ID}
	}
	s.mu.Unlock()
	close(ready)
	s.o.Happened(ctx, Used, sh, g)
	s.o.Changed(ctx, g.EnvironmentID, g.ID)
	// Revoked while the shell was starting: Revoke did not see this session yet.
	if sh, err := get[TerminalShare](ctx, s.o.Store, KindShare, sh.ID); err == nil && sh.RevokedAt != nil && !sh.KeepSessions {
		ses.EndGuest(ctx, "revoked", sh.RevokedBy)
	}
	return &TerminalJoined{SessionToken: token, Service: g.ResourceName, Maker: g.MakerName, Replica: g.Replica, EndsAt: g.EndsAt}, nil
}

// presence tells the lists that a guest came or went. Every open list loads again then, so a guest who
// does nothing but reconnect is told about once per terminal.share.presence_interval.
func (s *Service) presence(l *live) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.telling {
		return
	}
	l.telling = true
	time.AfterFunc(max(0, setPresence.Get(s.o.Config, config.Instance)-s.o.Now().Sub(l.told)), func() {
		s.mu.Lock()
		l.telling, l.told = false, s.o.Now()
		s.mu.Unlock()
		s.o.Changed(l.ctx, l.g.EnvironmentID, l.g.ID)
	})
}

func owner(guestID string) string { return "guest:" + guestID }

func cut(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return s
}

// guestProblem keeps what a guest can use of an error about the service: they have no dashboard to fix it in.
func guestProblem(sh *TerminalShare, err error) error {
	var p *terminal.Problem
	if !errors.As(err, &p) {
		return err
	}
	if p.Code == "too_many_sessions" {
		return p
	}
	return problem(p.Status, p.Code, sh.ResourceName+" has no terminal to open right now",
		p.Title+". The link was not used up: try again in a moment, or tell "+sh.CreatedByName+".")
}

// again answers a repeated join whose first answer got lost, and waits for one
// that is still running. Without either, the caller is the one to join: done
// lets the others go on.
func (s *Service) again(ctx context.Context, attempt string) (j *TerminalJoined, done func(), err error) {
	for {
		s.mu.Lock()
		if f := s.fresh[attempt]; f != nil {
			if l := s.live[f.id]; l != nil {
				s.mu.Unlock()
				return &TerminalJoined{SessionToken: f.token, Service: l.g.ResourceName, Maker: l.g.MakerName, Replica: l.g.Replica, EndsAt: l.g.EndsAt}, nil, nil
			}
		}
		wait := s.joining[attempt]
		if wait == nil {
			mine := make(chan struct{})
			s.joining[attempt] = mine
			s.mu.Unlock()
			return nil, func() {
				s.mu.Lock()
				delete(s.joining, attempt)
				s.mu.Unlock()
				close(mine)
			}, nil
		}
		s.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func (s *Service) reserve(sh *TerminalShare, chain config.Chain) error {
	mx := SetMaxSessions.Get(s.o.Config, chain)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.starting[sh.EnvironmentID]
	for _, l := range s.live {
		if l.g.EnvironmentID == sh.EnvironmentID {
			n++
		}
	}
	if n >= mx {
		return problem(429, "too_many_guests", "Too many guests right now", fmt.Sprintf("%d guests are in the terminals there, the most allowed (terminal.share.max_sessions). The link was not used up: try again later, or ask %s.", n, sh.CreatedByName))
	}
	s.starting[sh.EnvironmentID]++
	return nil
}

func (s *Service) unreserve(envID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting[envID]--; s.starting[envID] <= 0 {
		delete(s.starting, envID)
	}
}

// spend counts a use and stores the session, or neither: of two guests on the last use, one gets in.
func (s *Service) spend(ctx context.Context, id string, g *TerminalGuest) (sh *TerminalShare, err error) {
	s.join.Lock()
	defer s.join.Unlock()
	err = s.o.Store.Tx(ctx, func(tx store.Tx) error {
		if sh, err = get[TerminalShare](ctx, tx, KindShare, id); err != nil {
			return err
		}
		if err := over(sh, s.o.Now()); err != nil {
			return err
		}
		sh.Uses++
		if err := putShare(ctx, tx, sh); err != nil {
			return err
		}
		return putGuest(ctx, tx, g)
	})
	return sh, err
}

// giveBack undoes spend after the shell did not start.
func (s *Service) giveBack(id, guestID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.join.Lock()
	defer s.join.Unlock()
	if err := s.o.Store.Tx(ctx, func(tx store.Tx) error {
		sh, err := get[TerminalShare](ctx, tx, KindShare, id)
		if err != nil {
			return err
		}
		sh.Uses = max(0, sh.Uses-1)
		if err := putShare(ctx, tx, sh); err != nil {
			return err
		}
		return tx.DeleteRecord(ctx, KindGuest, guestID)
	}); err != nil {
		s.log.Warn("a use was not given back", "share", id, "err", err)
	}
}

// AuthWait is how long a guest's socket may take to present its token.
func (s *Service) AuthWait() time.Duration { return setAuthWait.Get(s.o.Config, config.Instance) }

// Attach finds the running session of a session token, or says why it is over.
func (s *Service) Attach(ctx context.Context, token, address string) (*terminal.Session, string, error) {
	hash := domain.HashSecret(token)
	id := recordID("tgs", hash)
	s.mu.Lock()
	l := s.live[id]
	if l != nil && same(l.g.Hash, hash) {
		delete(s.fresh, l.attempt) // the answer arrived
		s.mu.Unlock()
		return l.ses, owner(id), nil
	}
	s.mu.Unlock()
	if err := s.limited(address, ""); err != nil {
		return nil, "", err
	}
	g, err := get[TerminalGuest](ctx, s.o.Store, KindGuest, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !same(g.Hash, hash) {
		s.failed(address, "")
		return nil, "", problem(404, "session_unknown", "This terminal is closed", "Its session ended, and Kild no longer knows why. Ask the person who invited you for a new link.")
	}
	if err != nil {
		s.log.Error("a guest's session could not be looked up", "session", id, "err", err)
		return nil, "", problem(503, "unavailable", "Kild can't look your terminal up", "The server has a problem of its own right now; your shell may still be there. Try again in a minute, or tell the person who invited you.")
	}
	why := g.Reason
	if why == "" {
		why = "restarted"
	}
	title, detail := Describe(why, g.EndedBy, g)
	return nil, "", problem(410, "session_over", title, detail)
}

// ended closes a session's record. It runs once per session. who is of the person who
// ended or claimed it, or of the guest.
func (s *Service) ended(who context.Context, l *live, why, by string) {
	if why == "server shutting down" {
		why = "restarted"
	}
	s.mu.Lock()
	delete(s.live, l.g.ID)
	delete(s.fresh, l.attempt)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(who), 10*time.Second)
	defer cancel()
	l.release()
	g := *l.g
	now := s.o.Now().UTC()
	g.EndedAt, g.Reason, g.EndedBy = &now, why, by
	s.save(ctx, &g)
	what := Ended
	if why == "claimed" {
		what = Claimed
	}
	s.o.Happened(ctx, what, nil, &g)
	s.o.Changed(ctx, g.EnvironmentID, g.ID)
}

// save stores a session that ended, or leaves it to the next Check: it would stay on the list as a guest nobody can end.
func (s *Service) save(ctx context.Context, g *TerminalGuest) bool {
	err := putGuest(ctx, s.o.Store, g)
	if err != nil {
		s.log.Warn("the end of a guest session was not saved yet", "session", g.ID, "err", err)
		s.mu.Lock()
		s.unsaved = append(s.unsaved, g)
		s.mu.Unlock()
	}
	return err == nil
}

// explain tells a shell that somebody left from one whose container went away. Both may end with 137 or
// 143: a shell also passes on the status of a last command that was killed.
func (s *Service) explain(l *live, why string, code int32) string {
	if why == "exited" && code >= 0 && code != 137 && code != 143 {
		return why
	}
	ctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
	defer cancel()
	if l.g.DeploymentID != "" { // not a sandbox
		serving, err := s.o.Store.ServingDeployments(ctx, l.g.EnvironmentID)
		if err != nil {
			return why
		}
		if d := serving[l.g.ResourceID]; d == nil {
			return "stopped"
		} else if d.ID != l.g.DeploymentID {
			return "redeployed"
		}
	}
	for range 8 { // two seconds: a container that stops ends its shells first
		runs, err := l.wl.RunsSince(ctx, l.g.StartedAt)
		if err != nil && why != "exited" {
			return why // the backend is away, and took the connection with it
		}
		if !runs {
			return "stopped"
		}
		time.Sleep(250 * time.Millisecond)
	}
	return why
}

// Describe says why a session ended, to its guest.
func Describe(why, by string, g *TerminalGuest) (title, detail string) {
	ask := " To go on, open the link again if it has uses left, or ask " + g.MakerName + " for a new one."
	if by == "" {
		by = "Somebody of the team"
	}
	switch why {
	case "exited":
		return "The shell has ended", "It exited, and the session ended with it." + ask
	case "closed":
		return "You left the terminal", "The shell was stopped." + ask
	case "idle":
		return "Closed for inactivity", "Nothing was typed for a long time, so the shell was stopped." + ask
	case "detached":
		return "You were away for too long", "The connection was gone for longer than a session waits, so the shell was stopped." + ask
	case "time_up", "max_duration":
		return "Time is up", "The session reached the time it was made for, and the shell was stopped." + ask
	case "revoked":
		return by + " withdrew the invitation", "The shell was stopped." + ask
	case "ended":
		return by + " ended this session", "The shell was stopped." + ask
	case "claimed":
		return by + " took over this terminal", "It goes on in their window, with everything that is in it. Yours is disconnected for good." + ask
	case "shell_off", "share_off", "everyone_off":
		return "Shared terminals were switched off", "An admin turned them off for " + g.ResourceName + ", and the shell was stopped. Ask " + g.MakerName + " about it."
	case "maker_lost_access":
		return "This invitation is no longer valid", g.MakerName + ", who made it, can no longer open terminals there, so yours was stopped too. Ask somebody else of the team."
	case TokenEnded:
		return "This invitation is no longer valid", "The access it was made with has ended, so your shell was stopped. Ask " + g.MakerName + " for a new one."
	case "guest_lost_access":
		return "You no longer have access", "You signed out, or you are no longer in the workspace this terminal belongs to. The shell was stopped." + ask
	case Gone:
		return g.ResourceName + " was removed", "The service this terminal was in no longer exists." + ask
	case "redeployed":
		return g.ResourceName + " was deployed again", "The container this terminal was in was replaced by a new one, and the shell ended with it." + ask
	case "stopped":
		return g.ResourceName + " stopped", "The container this terminal was in stopped or restarted, and the shell ended with it." + ask
	case "restarted", "server shutting down":
		return "Kild was restarted", "Terminals do not outlive a restart of the server they run through." + ask
	}
	return "The terminal was cut off", "The connection to the container broke." + ask
}

// ---- upkeep ----

// Run closes what a restart left open, then checks running sessions until ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.recover(ctx)
	pruned := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		case <-time.After(setCheck.Get(s.o.Config, config.Instance)):
		}
		s.Check(ctx)
		if now := s.o.Now(); now.Sub(pruned) > setPruneEvery.Get(s.o.Config, config.Instance) {
			pruned = now
			s.prune(ctx)
		}
	}
}

// recover ends the records of sessions that ran when the last process stopped.
func (s *Service) recover(ctx context.Context) {
	var left []*TerminalGuest
	if err := each(ctx, s.o.Store, store.RecordFilter{Kind: KindGuest}, func(g *TerminalGuest) {
		if g.EndedAt == nil && g.StartedAt.Before(s.boot) {
			left = append(left, g)
		}
	}); err != nil {
		s.log.Warn("guest sessions of the last run", "err", err)
	}
	for _, g := range left {
		now := s.o.Now().UTC()
		g.EndedAt, g.Reason = &now, "restarted"
		if err := putGuest(ctx, s.o.Store, g); err != nil {
			s.log.Warn("guest session of the last run", "session", g.ID, "err", err)
			continue
		}
		s.o.Happened(ctx, Ended, nil, g)
		s.o.Changed(ctx, g.EnvironmentID, g.ID)
	}
}

func (g *TerminalGuest) chain() config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: g.WorkspaceID}, {Scope: config.ScopeProject, ID: g.ProjectID}, {Scope: config.ScopeEnvironment, ID: g.EnvironmentID}}
}

// Check ends sessions that would not be allowed to start now, and tells the
// owners when a guest falls idle or types again.
func (s *Service) Check(ctx context.Context) {
	s.mu.Lock()
	unsaved := s.unsaved
	s.unsaved = nil
	s.mu.Unlock()
	for _, g := range unsaved {
		if s.save(ctx, g) {
			s.o.Changed(ctx, g.EnvironmentID, g.ID)
		}
	}
	idleAfter := setIdleAfter.Get(s.o.Config, config.Instance)
	makers, guests := map[string]string{}, map[string]bool{}
	for _, l := range s.running(func(*live) bool { return true }) {
		if l.main { // CutOffMain revokes in the database alone, maybe from another process
			if sh, err := get[TerminalShare](ctx, s.o.Store, KindShare, l.g.ShareID); err == nil && sh.RevokedAt != nil && !sh.KeepSessions {
				l.ses.EndGuest(ctx, "revoked", sh.RevokedBy)
				continue
			}
		}
		why := s.off(l.g.chain(), l.g.Audience)
		if why == "" {
			key := l.g.MakerID + " " + l.tokenID + " " + l.g.ResourceID
			w, ok := makers[key]
			if !ok {
				w = s.makerWhy(ctx, l.g.MakerID, l.tokenID, l.g.EnvironmentID, l.g.ResourceID)
				makers[key] = w
			}
			why = w
		}
		if why == "" && l.g.Audience == Workspace && l.guest != nil {
			key := credential(l.guest) + " " + l.g.WorkspaceID
			gone, ok := guests[key]
			if !ok {
				gone = denied(s.o.Member(ctx, l.guest, l.g.WorkspaceID))
				guests[key] = gone
			}
			if gone {
				why = "guest_lost_access"
			}
		}
		if why != "" {
			l.ses.EndGuest(ctx, why, "")
			continue
		}
		_, last := l.ses.Activity()
		if idle := s.o.Now().Sub(last) >= idleAfter; idle != l.idle { // only Check reads and writes idle
			l.idle = idle
			s.o.Changed(ctx, l.g.EnvironmentID, l.g.ID)
		}
	}
}

func credential(p *auth.Principal) string {
	switch {
	case p.Session != nil:
		return "s" + p.Session.ID
	case p.Token != nil:
		return "t" + p.Token.ID
	}
	return "u" + p.User.ID
}

// prune forgets what ended longer than terminal.share.keep_ended ago.
func (s *Service) prune(ctx context.Context) {
	before := s.o.Now().Add(-setKeep.Get(s.o.Config, config.Instance))
	old := map[string]string{}
	_ = each(ctx, s.o.Store, store.RecordFilter{Kind: KindShare}, func(x *TerminalShare) {
		if x.RevokedAt != nil && x.RevokedAt.Before(before) || x.ExpiresAt.Before(before) {
			old[x.ID] = KindShare
		}
	})
	_ = each(ctx, s.o.Store, store.RecordFilter{Kind: KindGuest}, func(g *TerminalGuest) {
		if g.EndedAt != nil && g.EndedAt.Before(before) {
			old[g.ID] = KindGuest
		}
	})
	for id, kind := range old {
		if err := s.o.Store.DeleteRecord(ctx, kind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("old terminal share", "id", id, "err", err)
		}
	}
}
