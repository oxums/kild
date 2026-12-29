package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
)

// A new password (D435): somebody changes theirs, sets a first one, or opens a link that works once. An
// admin makes such a link and never learns the password. kild password reset on the server's host is the
// way in when nobody can sign in any more. All of them end in setPassword.

var (
	setLinkTTL = config.NewDuration("auth.password.link_ttl", 24*time.Hour,
		config.Desc("Password link lifetime", "How long a link to set a new password works. It works once, and a new password ends it too. NIST SP 800-63B allows at most 24 hours for one that is sent by mail."),
		config.UnitOf("ms"), config.Range(float64(5*time.Minute/time.Millisecond), float64(maxLinkTTL/time.Millisecond)))
	setMailEvery = config.NewDuration("auth.password.mail_every", 5*time.Minute,
		config.Desc("Pause between password mails", "Somebody who forgot their password can have a link sent to them from the sign-in page. One account gets at most one such mail in this time, whoever asks. While nobody uses one, the next waits twice as long each time, but not longer than a link works (auth.password.link_ttl)."),
		config.UnitOf("ms"), config.Range(float64(time.Minute/time.Millisecond), float64(24*time.Hour/time.Millisecond)))
	setFirstWithin = config.NewDuration("auth.password.first_within", 15*time.Minute,
		config.Desc("First password after a sign-in", "Whoever has no password here yet can set one this long after they signed in. Later they sign in again first: a stolen session is not enough for a way in that stays."),
		config.UnitOf("ms"), config.Range(float64(time.Minute/time.Millisecond), float64(24*time.Hour/time.Millisecond)))
)

const maxLinkTTL = 7 * 24 * time.Hour

// KindPasswordLink is a link to set a new password: a record of the person, whose id is the hash of the
// link's secret.
const KindPasswordLink = "auth.password_link"

var (
	ErrPasswordLink = errors.New("this link is not valid, or not any more")
	ErrSignInAgain  = errors.New("a first password needs a recent sign-in")
	ErrBrowserOnly  = errors.New("a first password is set in the browser")
)

// PasswordLink is what is known of a link while it works.
type PasswordLink struct {
	By        string    `json:"by,omitempty"` // the admin who made it; "": it was asked for on the sign-in page
	ByName    string    `json:"byName,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`

	User *domain.User `json:"-"`
	id   string
}

// Where says in the audit log where the link came from.
func (l *PasswordLink) where() string {
	if l.By == "" {
		return "a link that was asked for on the sign-in page"
	}
	return "a link that " + l.ByName + " made"
}

// PasswordLinks are the links of users that work, by user id. One query, unless hundreds ran out in the last
// days. It reads every page: ending somebody's links relies on it, and one that is missed still works.
func (s *Service) PasswordLinks(ctx context.Context, ops store.Ops, users ...string) (map[string][]*PasswordLink, error) {
	out := map[string][]*PasswordLink{}
	if len(users) == 0 {
		return out, nil
	}
	for page := (store.Page{Limit: 500}); ; {
		recs, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindPasswordLink, Scope: "user", ScopeIDs: users}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range recs.Items {
			l := &PasswordLink{id: r.ID}
			if json.Unmarshal(r.Data, l) == nil && s.now().Before(l.ExpiresAt) {
				out[r.ScopeID] = append(out[r.ScopeID], l)
			}
		}
		if recs.Next == "" {
			return out, nil
		}
		page.After = recs.Next
	}
}

// NewPasswordLink makes a link's secret for u inside tx. by is the admin, or nil when somebody asked for it on
// the sign-in page: the two do not end each other, so that nobody outside can end the link an admin made.
func (s *Service) NewPasswordLink(ctx context.Context, tx store.Tx, u, by *domain.User) (string, *PasswordLink, error) {
	now := s.now().UTC()
	l := &PasswordLink{ExpiresAt: now.Add(setLinkTTL.Get(s.cfg, config.Instance)), User: u}
	if by != nil {
		l.By, l.ByName = by.ID, by.Name
	}
	if _, err := tx.PruneRecords(ctx, KindPasswordLink, now.Add(-maxLinkTTL)); err != nil {
		return "", nil, err
	}
	old, err := s.PasswordLinks(ctx, tx, u.ID)
	if err != nil {
		return "", nil, err
	}
	for _, o := range old[u.ID] {
		if (o.By == "") == (by == nil) {
			if err := tx.DeleteRecord(ctx, KindPasswordLink, o.id); err != nil {
				return "", nil, err
			}
		}
	}
	secret, hash := domain.NewSecret(domain.TokenPassword)
	data, err := json.Marshal(l)
	if err != nil {
		return "", nil, err
	}
	l.id = hash
	return secret, l, tx.PutRecord(ctx, &store.Record{Kind: KindPasswordLink, ID: hash, Scope: "user", ScopeID: u.ID, Data: data})
}

// EndPasswordLinks ends every link of a person and says how many still worked.
func (s *Service) EndPasswordLinks(ctx context.Context, tx store.Tx, userID string) (int, error) {
	l, err := s.PasswordLinks(ctx, tx, userID)
	if err != nil {
		return 0, err
	}
	for _, o := range l[userID] {
		if err := tx.DeleteRecord(ctx, KindPasswordLink, o.id); err != nil {
			return 0, err
		}
	}
	return len(l[userID]), nil
}

// EndPasswordLink ends l and no other link of the person.
func (s *Service) EndPasswordLink(ctx context.Context, tx store.Tx, l *PasswordLink) error {
	if err := tx.DeleteRecord(ctx, KindPasswordLink, l.id); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// OpenPasswordLink looks at a link without using it. Wrong ones are counted for the address they come from.
func (s *Service) OpenPasswordLink(ctx context.Context, secret, ip string) (*PasswordLink, error) {
	key := "password-link|" + network(ip)
	if wait := s.lockedFor(key, loginLimit); wait > 0 {
		return nil, &RateLimitError{RetryAfter: wait, What: "wrong password links"}
	}
	l, err := s.passwordLink(ctx, strings.TrimSpace(secret))
	if errors.Is(err, ErrPasswordLink) {
		s.fail(key, loginLimit)
	}
	return l, err
}

func (s *Service) passwordLink(ctx context.Context, secret string) (*PasswordLink, error) {
	if typ, err := domain.ParseSecret(secret); err != nil || typ != domain.TokenPassword {
		return nil, ErrPasswordLink // the checksum rejects a typo without a lookup
	}
	r, err := s.st.GetRecord(ctx, KindPasswordLink, domain.HashSecret(secret))
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrPasswordLink
	} else if err != nil {
		return nil, err
	}
	l := &PasswordLink{id: r.ID}
	if err := json.Unmarshal(r.Data, l); err != nil || !s.now().Before(l.ExpiresAt) {
		return nil, ErrPasswordLink
	}
	if l.User, err = s.st.GetUser(ctx, r.ScopeID); errors.Is(err, store.ErrNotFound) {
		return nil, ErrPasswordLink
	} else if err != nil {
		return nil, err
	}
	if err := l.stands(ctx, s.st); err != nil {
		return nil, err
	}
	return l, s.mayHavePassword(ctx, l.User)
}

// stands refuses a link whose maker could not make it any more, as teams.PasswordTarget decides: they were
// disabled, deleted or are no admin now, or the person has become one since.
func (l *PasswordLink) stands(ctx context.Context, ops store.Ops) error {
	if l.By == "" {
		return nil
	}
	by, err := ops.GetUser(ctx, l.By)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil || by.DisabledAt != nil || l.User.Role == domain.InstanceOwner ||
		by.Role != domain.InstanceOwner && (by.Role != domain.InstanceAdmin || l.User.Role == domain.InstanceAdmin) {
		return ErrPasswordLink
	}
	return nil
}

// mayHavePassword refuses a password that would let nobody in.
func (s *Service) mayHavePassword(ctx context.Context, u *domain.User) error {
	if u.DisabledAt != nil {
		return ErrDisabled
	}
	if s.PasswordCounts != nil {
		return s.PasswordCounts(ctx, u)
	}
	return nil
}

// UsePasswordLink sets a new password with a link, which works once. Every session of the person ends, and
// nobody is signed in: whoever knows the new password proves it at the form. It says how many ended.
func (s *Service) UsePasswordLink(ctx context.Context, secret, password, ip string) (*PasswordLink, int, error) {
	l, err := s.OpenPasswordLink(ctx, secret, ip)
	if err != nil {
		return nil, 0, err
	}
	hash, err := s.newPassword(password, l.User)
	if err != nil {
		return nil, 0, err
	}
	ended := 0
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindPasswordLink, l.id); errors.Is(err, store.ErrNotFound) {
			return ErrPasswordLink // used or withdrawn while this one was hashed
		} else if err != nil {
			return err
		}
		if l.User, err = tx.GetUser(ctx, l.User.ID); err != nil {
			return err
		}
		if l.User.DisabledAt != nil {
			return ErrDisabled
		}
		if err := l.stands(ctx, tx); err != nil {
			return err
		}
		if ended, err = s.setPassword(ctx, tx, l.User, hash, true); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.password_reset", ActorID: l.User.ID, TargetKind: "user", TargetID: l.User.ID, TargetName: l.User.Email,
			Meta: map[string]any{"with": l.where(), "linkBy": l.By, "sessions": ended}})
	})
	if err == nil {
		s.clearFailures(mailKey(l.User.ID)) // they have what they asked for: the next time starts anew
	}
	return l, ended, err
}

// newPassword is the hash of a password that u may take. Not in a transaction: hashing is slow.
func (s *Service) newPassword(password string, u *domain.User) (string, error) {
	if err := s.CheckPassword(password, u.Name, u.Email); err != nil {
		return "", err
	}
	return s.HashPassword(password)
}

// setPassword is the one place where somebody gets another password. The links to set one end with it, and
// so does every cookie that remembers the old one was entered (ConfirmedAt). With out, so do their sessions,
// here and where they signed in with their account here. It says how many that were here.
func (s *Service) setPassword(ctx context.Context, tx store.Tx, u *domain.User, hash string, out bool) (int, error) {
	if err := tx.SetPasswordHash(ctx, u.ID, u.PasswordHash, hash); err != nil {
		return 0, err
	}
	u.PasswordHash = hash
	if _, err := s.EndPasswordLinks(ctx, tx, u.ID); err != nil || !out {
		return 0, err
	}
	n, err := tx.DeleteUserSessions(ctx, u.ID, "")
	if err != nil || s.SignedOut == nil {
		return n, err
	}
	return n, s.SignedOut(ctx, tx, u.ID)
}

// PasswordChange is what came of ChangePassword.
type PasswordChange struct {
	Principal *Principal
	Cookie    string // of the session that takes the place of this one; "" for a token
	Ended     int    // sessions of theirs
	First     bool   // they had none
}

// ChangePassword gives p a new password. They enter the one they have; whoever has none yet has just signed
// in instead. Their other sessions end unless keep. This one gets a new secret: the old one may be what
// somebody copied.
func (s *Service) ChangePassword(ctx context.Context, p *Principal, current, password string, keep bool, meta Meta) (*PasswordChange, error) {
	u, err := s.st.GetUser(ctx, p.User.ID)
	if err != nil {
		return nil, err
	}
	if err := s.mayHavePassword(ctx, u); err != nil {
		return nil, err
	}
	out := &PasswordChange{Principal: &Principal{User: u, Token: p.Token, ConfirmedAt: p.ConfirmedAt}, First: u.PasswordHash == ""}
	switch {
	case !out.First:
		if err := s.reauthenticate(ctx, triesOf(p), u, current); err != nil {
			return nil, err
		}
		if current == password {
			return nil, fmt.Errorf("%w: it is the one you have now", ErrWeakPassword)
		}
	case p.ThroughMain(): // the word of another machine is none for a way in that stays
		return nil, ErrConfirm
	case p.Session == nil:
		return nil, ErrBrowserOnly
	case !s.now().Before(s.FirstPasswordUntil(p)):
		return nil, ErrSignInAgain
	}
	hash, err := s.newPassword(password, u)
	if err != nil {
		return nil, err
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if p.Session != nil {
			if err := tx.DeleteSession(ctx, p.Session.ID); errors.Is(err, store.ErrNotFound) {
				return ErrUnauthenticated // signed out while this one was hashed
			} else if err != nil {
				return err
			}
		}
		if out.Ended, err = s.setPassword(ctx, tx, u, hash, !keep); err != nil {
			return err
		}
		if p.Session != nil {
			if out.Principal.Session, out.Cookie, err = s.newSession(ctx, tx, u.ID, p.Session.Provider, meta); err != nil {
				return err
			}
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.password_changed", TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			Meta: map[string]any{"first": out.First, "sessions": out.Ended, "kept": keep}})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// FirstPasswordUntil is how long p can set a first password without another sign-in. Zero: they have one, or
// may not set one with what they came with.
func (s *Service) FirstPasswordUntil(p *Principal) time.Time {
	if p.User.PasswordHash != "" || p.Session == nil || p.ThroughMain() {
		return time.Time{}
	}
	return p.Session.CreatedAt.Add(setFirstWithin.Get(s.cfg, config.Instance))
}

// triesOf is what wrong passwords of p are counted under. Whoever sits in a session that is not theirs must
// not lock the person out of changing the password in their own; whoever runs the main instance opens as many
// sessions as they like, so all of those count as one (as in Confirm).
func triesOf(p *Principal) string {
	switch {
	case p.ThroughMain():
		return "reauth-main|" + p.User.ID
	case p.Session != nil:
		return "password|" + p.Session.ID
	}
	return "password|" + p.User.ID
}

// JobPasswordReset is what ResetPassword leaves for the server that runs beside it, or starts later: it ends
// what is still open and tells the person.
const JobPasswordReset = "auth.password_reset"

// PasswordReset are its arguments.
type PasswordReset struct {
	UserID string `json:"userId"`
	Ended  int    `json:"ended"`
}

// ResetPassword is for the server's own host (kild password reset): no session, no link and no old password.
// Whoever can open the data directory is the root of trust.
func (s *Service) ResetPassword(ctx context.Context, u *domain.User, password string) (int, error) {
	hash, err := s.newPassword(password, u)
	if err != nil {
		return 0, err
	}
	ended := 0
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if ended, err = s.setPassword(ctx, tx, u, hash, true); err != nil {
			return err
		}
		if _, err := jobs.Enqueue(ctx, tx, s.cfg, JobPasswordReset, PasswordReset{u.ID, ended}, jobs.Priority(-1)); err != nil { // before whatever waits
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.password_reset", ActorID: "system", TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			Meta: map[string]any{"with": "kild password reset on the server's host", "sessions": ended}})
	})
	return ended, err
}

// AskPasswordMail says whether a request for a password mail from ip may go on, which counts it.
func (s *Service) AskPasswordMail(ip string) error {
	key := "password-ask|" + network(ip)
	if wait := s.lockedFor(key, loginLimit); wait > 0 {
		return &RateLimitError{RetryAfter: wait, What: "requests for a password link"}
	}
	s.fail(key, loginLimit)
	return nil
}

func mailKey(userID string) string { return "password-mail|" + userID }

// PasswordMailDue says whether userID may get such a mail now, and remembers it. A stranger who asks again and
// again soon waits as long as a link works, so the person always has one that does, and no full mailbox.
func (s *Service) PasswordMailDue(userID string) bool {
	pause := setMailEvery.Get(s.cfg, config.Instance)
	most := max(pause, setLinkTTL.Get(s.cfg, config.Instance))
	s.mu.Lock()
	defer s.mu.Unlock()
	key, now := mailKey(userID), s.now()
	f := s.failures[key]
	if f == nil || now.Sub(f.first) > 2*most { // the last one was another day
		s.failures[key] = &failure{n: 1, first: now}
		return true
	}
	for range f.n - 1 {
		pause = min(2*pause, most)
	}
	if now.Sub(f.first) < pause {
		return false
	}
	f.n, f.first = f.n+1, now
	return true
}
