package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Sessions that came through the main instance (D388, core/sso/main.go). The other machine says who
// somebody is. What that is worth here is decided in this file, at every request and not only when they
// sign in: a changed setting, and a person who was made admin since, count from the next request on. So
// whoever takes over the main instance gets into no admin account here, and makes nothing that lasts.

const groupInstances = "Instances" // one group with core/peers

var (
	setMainAdmins = config.NewEnum("peers.signin.admins", "confirm", []string{"confirm", "allow", "never"}, config.GroupOf(groupInstances),
		config.Desc("Admins through the main instance", "What owners and admins of this instance do after signing in on the main one. confirm: enter the password they have here, once per browser and peers.signin.confirm_every. allow: nothing, so whoever runs the main instance can become an admin here. never: they sign in here with their password."),
		config.IsDangerous())
	setMainConfirm = config.NewDuration("peers.signin.confirm_every", 7*24*time.Hour, config.GroupOf(groupInstances),
		config.Desc("Ask for this instance's password every", "Somebody who came through the main instance enters the password they have here before making something that outlives their session (an access token, an SSH key, an invite), and an admin before coming in at all. How long one browser remembers it."),
		config.UnitOf("ms"), config.Range(float64(5*time.Minute/time.Millisecond), float64(365*24*time.Hour/time.Millisecond)))
	setMainSession = config.NewDuration("peers.signin.session.max", 7*24*time.Hour, config.GroupOf(groupInstances),
		config.Desc("Session through the main instance", "A session that came through the main instance ends after this long, however much it is used. Signing in again takes one click."),
		config.UnitOf("ms"), config.Range(float64(5*time.Minute/time.Millisecond), float64(365*24*time.Hour/time.Millisecond)))
)

// The cookie that remembers, for one browser, that somebody proved who they are to this instance itself.
const (
	confirmCookie       = "kild_confirmed"
	confirmCookieSecure = "__Host-kild_confirmed"
	confirmAD           = "auth/confirm"
)

var (
	// ErrConfirm: the password of this instance comes first.
	ErrConfirm = errors.New("you came in through the main instance, and this needs the password you have on this instance first")
	// ErrMainAdmins: peers.signin.admins is never.
	ErrMainAdmins = errors.New("admins of this instance do not come in through the main one (peers.signin.admins is never); sign in with the password you have here")
)

// ThroughMain reports whether p came through the main instance: the session did, or the token was made in
// one that did.
func (p *Principal) ThroughMain() bool {
	return p.Session != nil && p.Session.Provider == domain.SSOMain || p.Token != nil && p.Token.ThroughMain()
}

// MainSessionMax is peers.signin.session.max: the main instance is told, so it can say how long somebody it
// disabled may still be signed in here.
func (s *Service) MainSessionMax() time.Duration { return setMainSession.Get(s.cfg, config.Instance) }

// ConfirmEvery is peers.signin.confirm_every.
func (s *Service) ConfirmEvery() time.Duration { return setMainConfirm.Get(s.cfg, config.Instance) }

// MainAdmins is peers.signin.admins: confirm, allow or never.
func (s *Service) MainAdmins() string { return setMainAdmins.Get(s.cfg, config.Instance) }

func (s *Service) fresh(confirmed time.Time) bool {
	d := s.now().Sub(confirmed)
	return !confirmed.IsZero() && d >= 0 && d < s.ConfirmEvery()
}

// MainMay says whether u may be signed in through the main instance, given when this browser last
// confirmed: ErrConfirm asks for that first, ErrMainAdmins is final. A role is read at every request, so
// this holds for somebody who becomes an admin later too.
func (s *Service) MainMay(u *domain.User, confirmed time.Time) error {
	if u.Role != domain.InstanceOwner && u.Role != domain.InstanceAdmin {
		return nil
	}
	switch s.MainAdmins() {
	case "allow":
		return nil
	case "confirm":
		if s.fresh(confirmed) {
			return nil
		}
		return ErrConfirm
	}
	return ErrMainAdmins
}

// Lasting says whether p may make something that outlives its session: ErrConfirm while a session that
// came through the main instance has not entered this instance's password in peers.signin.confirm_every.
// A token may (it was made after that) and hands its mark on to what it makes (Via).
func (s *Service) Lasting(p *Principal) error {
	for p.from != nil {
		p = p.from
	}
	if p.Session == nil || p.Session.Provider != domain.SSOMain || s.fresh(p.ConfirmedAt) {
		return nil
	}
	return ErrConfirm
}

// Marked returns dev with the mark that p came through the main instance, or dev as it is. Every token p
// makes gets it, so that cutting the main instance off finds them.
func (p *Principal) Marked(dev *domain.TokenDevice) *domain.TokenDevice {
	if !p.ThroughMain() {
		return dev
	}
	out := domain.TokenDevice{}
	if dev != nil {
		out = *dev
	}
	out.Via = domain.SSOMain
	return &out
}

// As is p acting through t, a credential for one request that may do less: the assistant's, or that of an MCP
// connection to one project. That p came through the main instance goes with it, and so does the question for
// this instance's password (Lasting).
func (p *Principal) As(t *domain.Token) *Principal {
	t.Device = p.Marked(t.Device)
	return &Principal{User: p.User, Token: t, from: p}
}

// OpenMainSession signs u in on the word of the main instance. It is the only way such a session begins,
// so none exists for an admin who has not confirmed. ops may be a Tx.
func (s *Service) OpenMainSession(ctx context.Context, ops store.Ops, u *domain.User, confirmed time.Time, meta Meta) (*Principal, string, error) {
	if u.DisabledAt != nil {
		return nil, "", ErrDisabled
	}
	if err := s.MainMay(u, confirmed); err != nil {
		return nil, "", err
	}
	sess, token, err := s.newSession(ctx, ops, u.ID, domain.SSOMain, meta)
	if err != nil {
		return nil, "", err
	}
	return &Principal{User: u, Session: sess, ConfirmedAt: confirmed}, token, nil
}

// EndMainSessions ends u's sessions that came through the main instance. Whatever makes somebody an admin
// calls it in the same transaction: they come in again, and confirm, as an admin.
func EndMainSessions(ctx context.Context, ops store.Ops, userID string) error {
	st, ok := ops.(interface {
		DeleteSSOSessions(ctx context.Context, providerID, userID, exceptID string) (int, error)
	})
	if !ok {
		return nil // an engine without sign-in providers has no such session
	}
	_, err := st.DeleteSSOSessions(ctx, domain.SSOMain, userID, "")
	return err
}

// Confirm checks the password u has on this instance, where it counts for signing in: SSO-only mode
// refuses it for everybody but the owner. ConfirmCookie remembers the answer. Wrong ones are counted apart
// from Reauthenticate: whoever sits in a session of the main instance and guesses must not lock the person
// out of what they do in their own.
func (s *Service) Confirm(ctx context.Context, u *domain.User, password string) error {
	if err := s.reauthenticate(ctx, "reauth-main|"+u.ID, u, password); err != nil {
		return err
	}
	if s.PasswordPolicy != nil {
		return s.PasswordPolicy(ctx, u)
	}
	return nil
}

// ConfirmCookie remembers in this browser that u just proved who they are to this instance itself. It
// opens nothing: it only counts together with a session of the same person. The mark of the password in
// it makes it worthless once that changes.
func (s *Service) ConfirmCookie(r *http.Request, u *domain.User) (http.Cookie, time.Time, error) {
	now := s.now().UTC().Truncate(time.Second)
	sealed, err := s.st.Sealer().Seal(r.Context(), s.st, secrets.Instance, confirmAD, []byte(u.ID+"|"+strconv.FormatInt(now.Unix(), 10)+"|"+passwordMark(u)))
	if err != nil {
		return http.Cookie{}, time.Time{}, err
	}
	name, sec := confirmCookie, s.Secure(r)
	if sec {
		name = confirmCookieSecure
	}
	return http.Cookie{Name: name, Value: sealed, Path: "/", MaxAge: max(1, int(s.ConfirmEvery().Seconds())),
		HttpOnly: true, Secure: sec, SameSite: http.SameSiteLaxMode}, now, nil
}

func passwordMark(u *domain.User) string { return domain.HashSecret(u.PasswordHash)[:16] }

// ConfirmedAt reads when r's browser last proved, to this instance, that it is u; zero when it never did.
func (s *Service) ConfirmedAt(r *http.Request, u *domain.User) time.Time {
	c, err := r.Cookie(confirmCookieSecure)
	if err != nil {
		if c, err = r.Cookie(confirmCookie); err != nil {
			return time.Time{}
		}
	}
	plain, err := s.st.Sealer().Open(r.Context(), s.st, confirmAD, c.Value)
	if err != nil {
		return time.Time{}
	}
	parts := strings.Split(string(plain), "|")
	if len(parts) != 3 || parts[0] != u.ID || parts[2] != passwordMark(u) {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}
