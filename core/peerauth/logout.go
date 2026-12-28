package peerauth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
)

// Somebody who signs out everywhere, or whose account is disabled or deleted, is signed out on every
// instance they went to: OpenID Connect Back-Channel Logout, as a job, because the other instance may be
// off right now. Each try signs a new token, which lives two minutes.

const jobLogout = "peer.logout"

const logoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// visit is one person on one instance: since when they may be signed in there and until when at most. It
// holds all that telling that instance needs, so it outlives the account and the card.
type visit struct {
	ID       string    `json:"-"`
	Client   string    `json:"client"`
	Peer     string    `json:"peer"`
	Instance string    `json:"instance"` // its name
	Base     string    `json:"base"`     // its address
	User     string    `json:"user"`
	Name     string    `json:"name"` // the person's
	At       time.Time `json:"at"`
	Until    time.Time `json:"until"`
	GoneAt   time.Time `json:"goneAt,omitzero"` // they left here: it has to be told
	Error    string    `json:"error,omitempty"`
}

func putVisit(ctx context.Context, ops store.Ops, v *visit) error {
	return put(ctx, ops, store.Record{Kind: kindVisit, ID: v.ID, Scope: "user", ScopeID: v.User}, v)
}

// visitsOf lists one person's, or everybody's for "".
func visitsOf(ctx context.Context, ops store.Ops, user string) (out []*visit, err error) {
	f := store.RecordFilter{Kind: kindVisit}
	if user != "" {
		f.Scope, f.ScopeIDs = "user", []string{user}
	}
	err = each(ctx, ops, f, func(r *store.Record) {
		v := visit{ID: r.ID}
		if json.Unmarshal(r.Data, &v) == nil {
			out = append(out, &v)
		}
	})
	return out, err
}

// lastTry is when nobody asks again.
func (s *Service) lastTry(v *visit) time.Time {
	t := v.GoneAt.Add(setRetryFor.Get(s.o.Config, config.Instance))
	if v.Until.Before(t) {
		return v.Until // no session there lives longer, so nothing is left to end
	}
	return t
}

var errLeftMeanwhile = errors.New("they signed out, or were disabled, while they were on the way")

// visited keeps and audits that u, who has sess here, is let in on c's instance now.
func (s *Service) visited(ctx context.Context, c *client, sess *domain.Session, u *domain.User, tokenID, kid string) error {
	peer, err := s.o.Peers.Get(ctx, c.Peer)
	if err != nil {
		return err
	}
	now := s.o.Now().UTC()
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		// Once more, now that no other change runs: whatever ended the session since it was looked at did not
		// find this visit, and told nobody.
		if _, err := tx.GetSessionByHash(ctx, sess.TokenHash); errors.Is(err, store.ErrNotFound) {
			return errLeftMeanwhile
		} else if err != nil {
			return err
		}
		if now, err := tx.GetUser(ctx, u.ID); errors.Is(err, store.ErrNotFound) || err == nil && now.DisabledAt != nil {
			return errLeftMeanwhile
		} else if err != nil {
			return err
		}
		v := &visit{ID: c.ID + "." + u.ID, Client: c.ID, Peer: peer.ID, Instance: peer.Name, Base: peer.URL, User: u.ID, Name: cmp.Or(u.Name, u.Email), At: now, Until: now.Add(time.Duration(c.Lives) * time.Second)}
		if r, err := tx.GetRecord(ctx, kindVisit, v.ID); err == nil {
			was := visit{}
			if err := json.Unmarshal(r.Data, &was); err != nil {
				return err
			}
			v.GoneAt, v.Error = was.GoneAt, was.Error // still to be told, though that may end this session too
			if was.Until.After(v.Until) {
				v.Until = was.Until
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := putVisit(ctx, tx, v); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.issued", ActorID: u.ID, TargetKind: "peer", TargetID: peer.ID, TargetName: peer.Name,
			Meta: map[string]any{"email": u.Email, "instanceId": c.Instance, "url": peer.URL, "jti": tokenID, "kid": kid}})
	})
}

// Gone has every instance told that somebody left: they signed out everywhere, or their account was
// disabled or deleted. It runs in the transaction that does that.
func (s *Service) Gone(ctx context.Context, tx store.Tx, userID string) error {
	return s.gone(ctx, tx, userID, "")
}

// gone is Gone for one client only, or for all with "".
func (s *Service) gone(ctx context.Context, tx store.Tx, userID, client string) error {
	list, err := visitsOf(ctx, tx, userID)
	if err != nil {
		return err
	}
	now := s.o.Now().UTC()
	for _, v := range list {
		if client != "" && v.Client != client {
			continue
		}
		if !now.Before(v.Until) {
			if err := tx.DeleteRecord(ctx, kindVisit, v.ID); err != nil {
				return err
			}
			continue
		}
		v.GoneAt, v.Error = now, ""
		if err := putVisit(ctx, tx, v); err != nil {
			return err
		}
		// Enough tries for peers.signin.logout.retry_for: the pause between two grows to jobs.retry.max.
		if _, err := jobs.Enqueue(ctx, tx, s.o.Config, jobLogout, logoutJob{v.ID}, jobs.UniqueKey(jobLogout+":"+v.ID), jobs.MaxAttempts(100_000)); err != nil {
			return err
		}
	}
	return nil
}

type logoutJob struct {
	Visit string `json:"visit"`
}

// logout is one try of the job. An error: try again later.
func (s *Service) logout(ctx context.Context, j *domain.Job) error {
	var a logoutJob
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	r, err := s.o.Store.GetRecord(ctx, kindVisit, a.Visit)
	if errors.Is(err, store.ErrNotFound) {
		return nil // told, or nothing left to end
	}
	if err != nil {
		return err
	}
	v := visit{ID: r.ID}
	if err := json.Unmarshal(r.Data, &v); err != nil {
		return jobs.Permanent(err)
	}
	return s.tell(ctx, &v)
}

// tell says it once and keeps what came of it.
func (s *Service) tell(ctx context.Context, v *visit) error {
	now := s.o.Now()
	switch {
	case v.GoneAt.IsZero():
		return nil
	case !now.Before(v.Until):
		return s.done(ctx, v)
	case !now.Before(s.lastTry(v)): // the page names it until v.Until, when this job forgets it
		_, err := jobs.Enqueue(ctx, s.o.Store, s.o.Config, jobLogout, logoutJob{v.ID}, jobs.UniqueKey(jobLogout+":over:"+v.ID), jobs.At(v.Until))
		return errors.Join(err, jobs.Permanent(fmt.Errorf("%s was not told that %s left: %s", v.Base, v.Name, v.Error)))
	}
	err := s.send(ctx, v)
	if err == nil {
		return s.done(ctx, v)
	}
	if why := peers.Clean(err.Error(), 300); why != v.Error && ctx.Err() == nil {
		// Somebody may have signed out again meanwhile: only the error is written.
		e := s.o.Store.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
			r, err := tx.GetRecord(ctx, kindVisit, v.ID)
			if err != nil {
				return err
			}
			now := visit{ID: v.ID}
			if err := json.Unmarshal(r.Data, &now); err != nil {
				return err
			}
			now.Error = why
			return putVisit(ctx, tx, &now)
		})
		if e != nil && !errors.Is(e, store.ErrNotFound) {
			s.log.Warn("signing out on another instance", "visit", v.ID, "err", e)
		}
		s.publish(ctx, v.Peer)
	}
	return err
}

// errLeftAgain: the instance was told, and has to be told once more. No job was added for that while this
// one ran, so this one tries again.
var errLeftAgain = errors.New("they left here once more meanwhile")

// done forgets a visit that is over, unless somebody left once more since it was read.
func (s *Service) done(ctx context.Context, v *visit) error {
	err := s.o.Store.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, kindVisit, v.ID)
		if err != nil {
			return err
		}
		var now visit
		if err := json.Unmarshal(r.Data, &now); err != nil {
			return err
		}
		if !now.GoneAt.Equal(v.GoneAt) {
			return errLeftAgain
		}
		return tx.DeleteRecord(ctx, kindVisit, v.ID)
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err == nil {
		s.publish(ctx, v.Peer)
	}
	return err
}

// catchUp tells an instance that somebody is on the way to what it could not be told before. It is done
// while their browser is still here: while its server waits for the answer, it takes a message like this
// for a sign-out on the way (core/sso, leftSince), and the two would wait for each other.
func (s *Service) catchUp(ctx context.Context, c *client, userID string) {
	r, err := s.o.Store.GetRecord(ctx, kindVisit, c.ID+"."+userID)
	if err != nil {
		return
	}
	v := visit{ID: r.ID}
	ctx, cancel := context.WithTimeout(ctx, sso.SetMainCheck.Get(s.o.Config, config.Instance))
	defer cancel()
	if json.Unmarshal(r.Data, &v) == nil && !v.GoneAt.IsZero() && s.send(ctx, &v) == nil {
		_ = s.done(ctx, &v) // the job goes on when this fails
	}
}

// twice ends the sign-in whose code was used a second time: one of the two who had it is not the person.
func (s *Service) twice(ctx context.Context, g *grant) error {
	u := g.who.User
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := s.gone(ctx, tx, u.ID, g.client); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.code_reused", ActorID: "system", TargetKind: "user", TargetID: u.ID, TargetName: u.Email,
			Meta: map[string]any{"clientId": g.client, "callback": g.callback}})
	})
}

// send posts one logout token.
func (s *Service) send(ctx context.Context, v *visit) error {
	now := s.o.Now()
	raw, _, err := s.sign(ctx, sso.LogoutType, claims{Issuer: s.issuerURL(), Subject: v.User, Audience: v.Client, IssuedAt: now.Unix(), Expiry: now.Add(sso.LogoutLife).Unix(), ID: random(16),
		Events: map[string]any{logoutEvent: struct{}{}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.Base+sso.MainLogoutPath, strings.NewReader(url.Values{"logout_token": {raw}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := s.o.Peers.Client(v.Base).Do(req)
	if err != nil {
		return fmt.Errorf("%s does not answer: %w", v.Base, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNoContent {
		return nil
	}
	var a struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<10))
	_ = json.Unmarshal(b, &a)
	if res.StatusCode == http.StatusNotFound && a.Error == "no_main" {
		return nil // it follows nobody any more, and signed everybody out who came that way
	}
	return fmt.Errorf("%s answered %s: %s", v.Base, res.Status, peers.Clean(a.Description, 200))
}
