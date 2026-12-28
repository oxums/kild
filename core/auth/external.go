package auth

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Entry points for sign-in paths outside this package: invites (core/teams)
// and single sign-on (core/sso).

// NewUserTx inserts u with its personal workspace inside tx. passwordHash is
// from HashPassword (hash before the transaction: it is slow), or "" for an
// account that signs in with SSO only.
func (s *Service) NewUserTx(ctx context.Context, tx store.Tx, u *domain.User, passwordHash string) error {
	u.PasswordHash = passwordHash
	return createUser(ctx, tx, u)
}

// OpenSession signs userID in (a verified SSO login, an accepted invite) and
// returns the principal with the cookie value. ops may be a Tx.
func (s *Service) OpenSession(ctx context.Context, ops store.Ops, u *domain.User, meta Meta) (*Principal, string, error) {
	if u.DisabledAt != nil {
		return nil, "", ErrDisabled
	}
	sess, token, err := s.newSession(ctx, ops, u.ID, "", meta)
	if err != nil {
		return nil, "", err
	}
	return &Principal{User: u, Session: sess}, token, nil
}
