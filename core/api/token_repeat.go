package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
)

// createTokenOnce makes a token for a request that may be the repeat of one whose answer got lost.
// Kild keeps no token's secret, so it cannot answer the same again (idemSkip): it remembers which token
// a key made, and the repeat takes that one's place. Whoever has used it did get the answer: it stays.
func (s *Server) createTokenOnce(ctx context.Context, p *auth.Principal, key string, in tokens.CreateInput) (*domain.Token, string, error) {
	if key == "" {
		return s.p2.tokens.Create(ctx, p, in)
	}
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	base := "token:" + sum([]byte(key))
	claim := &store.IdempotencyKey{Owner: p.User.ID, Fingerprint: sum(mustJSON(in))}
	last := ""          // the token the request before this one made
	for n := 0; ; n++ { // one row per repeat: a stored answer is never written again
		now := time.Now()
		claim.Key, claim.CreatedAt, claim.ExpiresAt = fmt.Sprintf("%s:%d", base, n), now, now.Add(setIdemLease.Get(s.cfg, config.Instance))
		e, claimed, err := s.st.ClaimIdempotencyKey(ctx, claim)
		if err != nil {
			return nil, "", err
		}
		if claimed {
			break
		}
		if e.Fingerprint != claim.Fingerprint {
			return nil, "", problem(http.StatusUnprocessableEntity, "idempotency_key_reused", "Idempotency-Key already used", "This key was used for a different request. Use a new key for a new request.")
		}
		if !e.Done {
			return nil, "", problem(http.StatusConflict, "idempotency_in_progress", "Request still running", "The first request with this Idempotency-Key has not finished. Retry shortly.")
		}
		last = string(e.Body)
	}
	keep := context.WithoutCancel(ctx) // the client may be gone: that is when this matters
	release := func(err error) (*domain.Token, string, error) {
		_ = s.st.ReleaseIdempotencyKey(keep, claim) // best effort: its lease ends
		return nil, "", err
	}
	if last != "" {
		list, err := s.st.ListTokens(ctx, p.User.ID)
		if err != nil {
			return release(err)
		}
		for _, t := range list {
			if t.ID == last && t.LastUsedAt == nil && t.RevokedAt == nil {
				if err := s.p2.tokens.Revoke(ctx, p.User.ID, t.ID); err != nil {
					return release(err)
				}
			}
		}
	}
	t, secret, err := s.p2.tokens.Create(ctx, p, in)
	if err != nil {
		return release(err)
	}
	claim.Done, claim.Status, claim.Body = true, http.StatusCreated, []byte(t.ID)
	claim.ExpiresAt = time.Now().Add(setIdemTTL.Get(s.cfg, config.Instance))
	if err := s.st.FinishIdempotencyKey(keep, claim); err != nil {
		s.log.Warn("remember which token a request made", "token", t.ID, "err", err)
	}
	return t, secret, nil
}
