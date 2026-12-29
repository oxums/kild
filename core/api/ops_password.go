package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
)

// A new password (D435, core/auth/reset.go): people change theirs, an admin makes a link that sets one, and
// the sign-in page has a link sent where Kild can send mail.

const (
	jobPasswordMail = "auth.password_mail"
	accountPage     = "/team?section=account"
)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "auth.password", Group: "Security", Title: "Your password",
		Description: "Your password was changed, or a link set a new one. Only you are told: in your inbox, and by mail where Kild can send any.", Severity: notify.Warning})
}

func (s *Server) initPasswords() {
	s.Auth.PasswordCounts, s.Auth.SignedOut = s.team.sso.PasswordCounts, s.issuer.Gone
	if s.jobs != nil {
		s.jobs.Handle(jobPasswordMail, s.passwordMailJob)
		s.jobs.Handle(auth.JobPasswordReset, s.resetOnHost)
	}
}

// passwordMails says whether somebody who forgot their password can have a link sent to them. Its address is
// only ever the one that is set, never the one a request came to: whoever asks could name their own.
func (s *Server) passwordMails() bool {
	n := s.Notify()
	return n != nil && n.EmailConfigured() && s.team.sso.BaseURL(nil) != ""
}

func passwordLinkURL(base, secret string) string {
	return base + "/reset#token=" + secret // a fragment never reaches server logs or Referer headers
}

// PasswordLinkView is what the page behind a link shows before it is used.
type PasswordLinkView struct {
	Email       string    `json:"email" doc:"Whose password it sets."`
	Name        string    `json:"name"`
	MadeBy      string    `json:"madeBy,omitempty" doc:"The admin who made the link. Empty: it was asked for on the sign-in page."`
	ExpiresAt   time.Time `json:"expiresAt"`
	HasPassword bool      `json:"hasPassword" doc:"false: they have none yet, so far they came in with another provider."`
}

func (s *Server) registerPasswords() {
	tags := []string{"Auth"} // never a tool of the assistant or of an MCP client

	// The names of these types are schema names, so they have to differ from those of every other operation.
	type passwordChangeIn struct {
		Body struct {
			Current      string `json:"current,omitempty" doc:"The password you have now. Without one yet, leave it out: then this needs a browser that signed in within auth.password.first_within."`
			Password     string `json:"password" minLength:"1" doc:"The new one (auth.password.*)."`
			KeepSessions bool   `json:"keepSessions,omitempty" doc:"true: your other browsers stay signed in."`
		}
	}
	type passwordChangeOut struct {
		SetCookie []http.Cookie `header:"Set-Cookie"`
		Body      struct {
			Ended int `json:"ended" doc:"Other browsers that were signed out."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "change-password", Method: http.MethodPost, Path: "/v1/me/password", Tags: tags,
		Summary: "Change your password, or set a first one",
		Description: "Signs your other browsers out, here and on every instance you signed in on with your account here. This browser gets a new session cookie. " +
			"Access tokens, SSH keys, terminal links and connected accounts keep working. Links to set a new password end. " +
			"Needs a signed-in session, or a personal token with every scope. " +
			"Wrong current passwords are limited (auth.login.*). Audited as auth.password_changed, and you are told."},
		func(ctx context.Context, in *passwordChangeIn) (*passwordChangeOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if tokens.CanMint(p, time.Time{}) != nil { // what may not make a token may not try passwords either
				return nil, problem(http.StatusForbidden, "forbidden", "Not with this token", "A password is changed from a signed-in browser, or with a personal token that has every scope. Sign in with kild login, or open Team → Linked accounts.")
			}
			r := requestFrom(ctx)
			c, err := s.Auth.ChangePassword(ctx, p, in.Body.Current, in.Body.Password, in.Body.KeepSessions, s.Auth.MetaOf(r))
			if err != nil {
				if rl := (*auth.RateLimitError)(nil); errors.Is(err, auth.ErrWrongPassword) || errors.As(err, &rl) {
					s.auditQuiet(ctx, audit.Entry{Action: "auth.password_change_failed", TargetKind: "user", TargetID: p.User.ID, TargetName: p.User.Email, Meta: map[string]any{"reason": err.Error()}})
				}
				return nil, s.fail(err)
			}
			out := &passwordChangeOut{}
			out.Body.Ended = c.Ended
			if c.Cookie != "" {
				out.SetCookie = s.signedInCookies(ctx, r, c.Principal, c.Cookie)
			}
			title, body := "Your password was changed", "It was changed where you were signed in."
			if c.First {
				title, body = "Your account has a password now", "It was set where you were signed in. It lets you in without another provider."
			}
			if in.Body.KeepSessions {
				body += " Your other browsers stay signed in."
			}
			s.tellPassword(ctx, p.User, title, body+browsersOut(c.Ended)+" If that was not you, somebody knew your password or sat at your browser: "+lookThrough(p.User), s.Auth.MetaOf(r).IP, time.Now())
			return out, nil
		})

	type passwordLinkIn struct {
		ID   string `path:"id"`
		Body struct {
			Send bool `json:"send,omitempty" doc:"true: mail it to the person instead of answering with it (notify.smtp.*)."`
		}
	}
	type passwordLinkOut struct {
		CacheControl string `header:"Cache-Control"`
		Body         struct {
			URL       string    `json:"url,omitempty" doc:"The link to pass on. Shown once. Empty when it was mailed."`
			ExpiresAt time.Time `json:"expiresAt"`
		}
	}
	const linkPath = "/v1/team/users/{id}/password-link"
	huma.Register(s.api, huma.Operation{OperationID: "create-password-link", Method: http.MethodPost, Path: linkPath, Tags: tags,
		Summary: "Make a link with which somebody sets a new password (admins)", DefaultStatus: http.StatusCreated,
		Description: "It works once, for auth.password.link_ttl, and ends the one an admin made for them before. Nobody but the person learns the password. " +
			"Not for yourself, not for the owner (kild password reset on the server), and for an admin only by the owner, and never by mail. " +
			"Not while addressUnchecked is set. Audited as auth.password_link_created."},
		func(ctx context.Context, in *passwordLinkIn) (*passwordLinkOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := s.team.teams.PasswordTarget(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if u.DisabledAt != nil {
				return nil, problem(http.StatusConflict, "user_disabled", "This account is disabled", "A new password would let nobody in. Enable the account first.")
			}
			if err := s.team.sso.PasswordCounts(ctx, u); err != nil {
				return nil, s.fail(err)
			}
			if unproven, err := sso.Unproven(ctx, s.st, []string{u.ID}); err != nil {
				return nil, s.fail(err)
			} else if unproven[u.ID] { // whoever made it comes in through the main instance, whatever its password is
				return nil, problem(http.StatusConflict, "address_not_checked", "Nobody checked whose account this is", "Somebody made it when they came through the main instance, and they get in with a new password too. Ask the person: if they made it, choose Mark as checked, then make the link. If not, delete the account.")
			}
			out := &passwordLinkOut{CacheControl: "no-store"}
			if !in.Body.Send {
				secret, l, err := s.newPasswordLink(ctx, u, p.User, false)
				if err != nil {
					return nil, s.fail(err)
				}
				out.Body.URL, out.Body.ExpiresAt = passwordLinkURL(s.team.sso.BaseURL(requestFrom(ctx)), secret), l.ExpiresAt
				return out, nil
			}
			if !s.passwordMails() {
				return nil, errNoPasswordMail()
			}
			if u.Role != domain.InstanceUser {
				return nil, problem(http.StatusConflict, "no_password_mail", "Kild mails no link to an admin", mailReadable+" Show the link and pass it on yourself.")
			}
			l, err := s.mailPasswordLink(ctx, u, p.User)
			if undelivered := (*notify.DeliveryError)(nil); errors.As(err, &undelivered) {
				return nil, problem(http.StatusBadGateway, "mail_failed", "The mail did not go out", "The link was withdrawn. "+err.Error()+". Or make a link and pass it on yourself.")
			} else if err != nil {
				return nil, s.fail(err)
			}
			out.Body.ExpiresAt = l.ExpiresAt
			return out, nil
		})
	type passwordPersonIn struct {
		ID string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-password-link", Method: http.MethodDelete, Path: linkPath, Tags: tags,
		Summary: "Withdraw somebody's links to set a new password (admins)", DefaultStatus: http.StatusNoContent, Description: "Also one that was asked for on the sign-in page. Audited as auth.password_link_revoked."},
		func(ctx context.Context, in *passwordPersonIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := s.team.teams.PasswordTarget(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.endPasswordLinks(ctx, u))
		})

	// ---- for whoever is not signed in ----

	type passwordAskIn struct {
		Body struct {
			Email string `json:"email" minLength:"3" maxLength:"320"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "request-password-link", Method: http.MethodPost, Path: "/v1/password-links/request", Tags: tags, Security: public,
		Summary: "Have a link to set a new password mailed", DefaultStatus: http.StatusAccepted,
		Description: "The answer is the same whether there is an account with this address or not, and the mail goes out later. At most one per account in auth.password.mail_every. " +
			"409 no_password_mail: this Kild sends none (GET /v1/sso says so too), so an admin makes the link."},
		func(ctx context.Context, in *passwordAskIn) (*empty, error) {
			if !s.passwordMails() || s.jobs == nil {
				return nil, errNoPasswordMail()
			}
			if err := s.Auth.AskPasswordMail(s.Auth.MetaOf(requestFrom(ctx)).IP); err != nil {
				return nil, s.fail(err)
			}
			// A job, so that the answer takes as long for an address nobody has.
			_, err := jobs.Enqueue(ctx, s.st, s.cfg, jobPasswordMail, passwordMailArgs{Email: in.Body.Email}, jobs.MaxAttempts(3))
			return nil, s.fail(err)
		})

	type passwordTokenIn struct {
		Body struct {
			Token string `json:"token" maxLength:"512"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "inspect-password-link", Method: http.MethodPost, Path: "/v1/password-links/inspect", Tags: tags, Security: public,
		Summary: "Whose password a link sets", Description: "Does not use it. Wrong links are limited per address (auth.login.*)."},
		func(ctx context.Context, in *passwordTokenIn) (*struct{ Body PasswordLinkView }, error) {
			l, err := s.Auth.OpenPasswordLink(ctx, in.Body.Token, s.Auth.MetaOf(requestFrom(ctx)).IP)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body PasswordLinkView }{PasswordLinkView{Email: l.User.Email, Name: l.User.Name, MadeBy: l.ByName, ExpiresAt: l.ExpiresAt, HasPassword: l.User.PasswordHash != ""}}, nil
		})

	type passwordUseIn struct {
		Body struct {
			Token    string `json:"token" maxLength:"512"`
			Password string `json:"password" minLength:"1" doc:"The new one (auth.password.*)."`
		}
	}
	type passwordUseOut struct {
		Body struct {
			Email string `json:"email"`
			Ended int    `json:"ended" doc:"Browsers that were signed out."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "use-password-link", Method: http.MethodPost, Path: "/v1/password-links/use", Tags: tags, Security: public,
		Summary: "Set a new password with a link", Description: "The link works once. Every browser of the person is signed out, here and on every instance they signed in on with their account here, and this one is not signed in. " +
			"Access tokens, SSH keys, terminal links and connected accounts keep working. Audited as auth.password_reset, and the person is told."},
		func(ctx context.Context, in *passwordUseIn) (*passwordUseOut, error) {
			l, ended, err := s.Auth.UsePasswordLink(ctx, in.Body.Token, in.Body.Password, s.Auth.MetaOf(requestFrom(ctx)).IP)
			if err != nil {
				return nil, s.fail(err)
			}
			how := "Somebody asked for a link on the sign-in page and set a new one with it."
			if l.ByName != "" {
				how = l.ByName + " made a link, and somebody set a new one with it."
			}
			s.tellPassword(ctx, l.User, "Your password was reset", how+browsersOut(ended)+" If that was not you, somebody else could read the link: "+lookThrough(l.User), s.Auth.MetaOf(requestFrom(ctx)).IP, time.Now())
			s.sessionsEnded()
			out := &passwordUseOut{}
			out.Body.Email, out.Body.Ended = l.User.Email, ended
			return out, nil
		})
}

func errNoPasswordMail() error {
	return problem(http.StatusConflict, "no_password_mail", "This Kild sends no password mails",
		"Mail needs notify.smtp.host and notify.smtp.from, and the links in it need server.public_url. Without them an admin makes a link under Team → Users and passes it on.")
}

// signedInCookies are those of somebody who just entered their password: the session, and where this
// instance has a main one, that they need not enter it again in this browser.
func (s *Server) signedInCookies(ctx context.Context, r *http.Request, p *auth.Principal, token string) []http.Cookie {
	out := []http.Cookie{s.Auth.SessionCookie(r, token, p.Session.ExpiresAt)}
	if _, main, err := sso.Follows(ctx, s.st); err == nil && main {
		if c, _, err := s.Auth.ConfirmCookie(r, p.User); err == nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) newPasswordLink(ctx context.Context, u, by *domain.User, mailed bool) (secret string, l *auth.PasswordLink, err error) {
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if secret, l, err = s.Auth.NewPasswordLink(ctx, tx, u, by); err != nil {
			return err
		}
		actor, meta := "", map[string]any{"mailed": mailed, "expiresAt": l.ExpiresAt}
		if by == nil {
			actor, meta["askedFor"] = "system", "on the sign-in page"
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{ActorID: actor, Action: "auth.password_link_created", TargetKind: "user", TargetID: u.ID, TargetName: u.Email, Meta: meta})
	})
	return secret, l, err
}

// mailPasswordLink makes a link and mails it. One that does not go out ends: it works, and nobody has it.
func (s *Server) mailPasswordLink(ctx context.Context, u, by *domain.User) (*auth.PasswordLink, error) {
	secret, l, err := s.newPasswordLink(ctx, u, by, true)
	if err != nil {
		return nil, err
	}
	if err = s.Notify().SendEmail(ctx, u.Email, passwordLinkMail(l, passwordLinkURL(s.team.sso.BaseURL(nil), secret))); err == nil {
		return l, nil
	}
	actor := ""
	if by == nil {
		actor = "system"
	}
	ctx = context.WithoutCancel(ctx)
	if e := s.st.Tx(ctx, func(tx store.Tx) error {
		if err := s.Auth.EndPasswordLink(ctx, tx, l); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{ActorID: actor, Action: "auth.password_link_revoked", TargetKind: "user", TargetID: u.ID, TargetName: u.Email, Meta: map[string]any{"why": "the mail did not go out"}})
	}); e != nil {
		s.log.Warn("ending a password link that could not be mailed", "user", u.ID, "err", e)
	}
	return nil, err
}

func (s *Server) endPasswordLinks(ctx context.Context, u *domain.User) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		n, err := s.Auth.EndPasswordLinks(ctx, tx, u.ID)
		if err != nil || n == 0 {
			return err
		}
		return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.password_link_revoked", TargetKind: "user", TargetID: u.ID, TargetName: u.Email})
	})
}

type passwordMailArgs struct {
	Email string               `json:"email"`
	Tell  *notify.Notification `json:"tell,omitempty"` // nil: they asked for a link on the sign-in page
}

// mailReadable is why only people with the role user get a link by mail: the wall between an admin and the
// owner, and between two admins, would be as high as a setting that every admin changes.
const mailReadable = "Every admin can change where the mail of this Kild goes, so another one could read it."

// passwordMailJob mails somebody about their password. An address nobody has gets nothing, and nobody hears
// that. Whoever has an account that a link cannot help reads why.
func (s *Server) passwordMailJob(ctx context.Context, j *domain.Job) error {
	var a passwordMailArgs
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	if a.Tell != nil {
		return s.Notify().SendEmail(ctx, a.Email, *a.Tell)
	}
	u, err := s.st.GetUserByEmail(ctx, a.Email)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if j.Attempt <= 1 && !s.Auth.PasswordMailDue(u.ID) {
		return nil
	}
	unproven, err := sso.Unproven(ctx, s.st, []string{u.ID})
	if err != nil {
		return err
	}
	why := ""
	switch {
	case u.DisabledAt != nil:
		why = "Your account is disabled. Ask an admin to enable it."
	case s.team.sso.PasswordCounts(ctx, u) != nil:
		why = "This Kild only allows single sign-on. Use a provider button on the sign-in page."
	case u.PasswordHash == "":
		why = "Your account has no password. Use a provider button on the sign-in page, then set one on your account page."
	case u.Role == domain.InstanceOwner:
		why = "You are the owner, and links are not mailed to you. " + mailReadable + " Set a new password on the server itself: sudo kild password reset"
	case u.Role == domain.InstanceAdmin:
		why = "You are an admin, and links are not mailed to admins. " + mailReadable + " Ask the owner for one."
	case unproven[u.ID]: // somebody else may have made it with this address, and gets in with a new password too
		why = "Somebody made it when they came through the main instance, and nobody checked that it was you. If it was, tell an admin, who marks it as checked and makes you a link. If not, ask an admin to delete it."
	}
	base := s.team.sso.BaseURL(nil)
	if why != "" {
		return s.Notify().SendEmail(ctx, u.Email, notify.Notification{Event: "auth.password", Severity: notify.Info, Title: "No link for a new password", Link: base + "/signin",
			Body: "Somebody asked for a link to set a new password for your account. " + why})
	}
	_, err = s.mailPasswordLink(ctx, u, nil)
	return err
}

func passwordLinkMail(l *auth.PasswordLink, link string) notify.Notification {
	who := "Somebody, hopefully you, asked for this link on the sign-in page."
	if l.ByName != "" {
		who = l.ByName + " made this link for you."
	}
	return notify.Notification{Event: "auth.password", Severity: notify.Info, Title: "Set a new password", Link: link,
		Body:   who + " It works once. You did not expect it? Then leave it: nothing has changed.",
		Fields: map[string]string{"Account": l.User.Email, "Works until": l.ExpiresAt.Format("2 Jan 2006 15:04 MST")}}
}

// lookThrough is what u does who did not change it themselves.
func lookThrough(u *domain.User) string {
	how := "ask an admin for a link to set a new one"
	switch u.Role {
	case domain.InstanceOwner:
		how = "set a new one on the server (sudo kild password reset)"
	case domain.InstanceAdmin:
		how = "ask the owner for a link to set a new one"
	}
	return how + ", and look through your access tokens, SSH keys and connected accounts."
}

func browsersOut(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" Browsers signed out: %d.", n)
}

// resetOnHost hears of kild password reset, which is another process.
func (s *Server) resetOnHost(ctx context.Context, j *domain.Job) error {
	var a auth.PasswordReset
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	s.sessionsEnded()
	u, err := s.st.GetUser(ctx, a.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	s.tellPassword(ctx, u, "Your password was reset", "It was set on the server itself, with kild password reset."+browsersOut(a.Ended)+" If you know nothing of that, somebody else can become root there.", "the server itself", j.CreatedAt)
	return nil
}

// tellPassword tells the person: in their inbox and, where Kild can send mail, at their address. The mail is
// for whoever cannot get in any more because somebody else did this.
func (s *Server) tellPassword(ctx context.Context, u *domain.User, title, body, from string, at time.Time) {
	n := notify.Notification{Event: "auth.password", Severity: notify.Warning, Title: title, Body: body, Link: accountPage, Fields: map[string]string{"From": from}, UserIDs: []string{u.ID}, Time: at.UTC()}
	ctx = context.WithoutCancel(ctx)
	err := (lazyNotify{s}).Send(ctx, n)
	if svc := s.Notify(); svc != nil && svc.EmailConfigured() && s.jobs != nil {
		_, e := jobs.Enqueue(ctx, s.st, s.cfg, jobPasswordMail, passwordMailArgs{u.Email, &n})
		err = errors.Join(err, e)
	}
	if err != nil {
		s.log.Warn("telling somebody about their password", "user", u.ID, "err", err)
	}
}
