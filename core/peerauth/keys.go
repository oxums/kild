package peerauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
)

// What this instance signs with: ES256 and one key at a time. A new one is published
// peers.signin.key.overlap before it signs, and the old one until the last thing it signed ran out. All
// of that happens when somebody needs a key, so there is no clock to run and nothing to catch up on after
// a long stop.

type key struct {
	ID      string          `json:"-"` // the record's, and "kid"
	Public  jose.JSONWebKey `json:"public"`
	Private string          `json:"private"` // the whole JWK, sealed
	From    time.Time       `json:"from"`    // it signs from then on
}

func keyAD(id string) string { return kindKey + ":" + id }

func (s *Service) newKey(ctx context.Context, tx store.Tx, from time.Time) (*key, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	k := &key{ID: random(9), From: from}
	whole := jose.JSONWebKey{Key: priv, KeyID: k.ID, Algorithm: string(jose.ES256), Use: "sig"}
	k.Public = whole.Public()
	b, err := whole.MarshalJSON()
	if err != nil {
		return nil, err
	}
	if k.Private, err = s.o.Store.Sealer().Seal(ctx, tx, secrets.Instance, keyAD(k.ID), b); err != nil {
		return nil, err
	}
	return k, put(ctx, tx, store.Record{Kind: kindKey, ID: k.ID, Scope: "instance"}, k)
}

// keys are all there are, the one that signed first first.
func keys(ctx context.Context, ops store.Ops) (out []*key, err error) {
	var bad error
	err = each(ctx, ops, store.RecordFilter{Kind: kindKey}, func(r *store.Record) {
		k := key{ID: r.ID}
		if err := json.Unmarshal(r.Data, &k); err != nil {
			bad = err
			return
		}
		out = append(out, &k)
	})
	slices.SortFunc(out, func(a, b *key) int { return a.From.Compare(b.From) })
	return out, errors.Join(err, bad)
}

// signing is the index of the key that signs at now; -1: none does yet.
func signing(list []*key, now time.Time) int {
	at := -1
	for i, k := range list {
		if !k.From.After(now) {
			at = i
		}
	}
	return at
}

// ring returns the key that signs now, after making and dropping what is due.
func (s *Service) ring(ctx context.Context) (*key, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	now := s.o.Now().UTC()
	list, err := keys(ctx, s.o.Store)
	if err != nil {
		return nil, err
	}
	rotate, overlap := sso.SetKeyRotate.Get(s.o.Config, config.Instance), setKeyOverlap.Get(s.o.Config, config.Instance)
	live := max(setTokenTTL.Get(s.o.Config, config.Instance), sso.LogoutLife)
	at := signing(list, now)
	var next time.Time // set: a key is due, and signs from then
	switch {
	case len(list) == 0:
		next = now
	case at < 0: // the clock was set back: the oldest will do
		at = 0
	case at == len(list)-1 && !now.Before(list[at].From.Add(rotate-overlap)):
		if next = list[at].From.Add(rotate); next.Before(now.Add(overlap)) {
			next = now.Add(overlap)
		}
	}
	var over []*key
	for i := 0; i < at; i++ {
		if now.After(list[i+1].From.Add(live)) {
			over = append(over, list[i])
		}
	}
	if next.IsZero() && len(over) == 0 {
		return list[at], nil
	}
	var made *key
	err = s.o.Store.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		for _, k := range over {
			if err := tx.DeleteRecord(ctx, kindKey, k.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if next.IsZero() {
			return nil
		}
		if made, err = s.newKey(ctx, tx, next); err != nil || len(list) == 0 {
			return err
		}
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.key_rotated", ActorID: "system", TargetKind: "instance",
			Meta: map[string]any{"kid": made.ID, "from": next, "replaces": list[at].ID}})
	})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return made, nil
	}
	return list[at], nil
}

// Rotate replaces the key at once: for the day somebody else may have it. What it signed counts for nothing
// from now on, on every instance, because each of them reads the keys at every sign-in.
func (s *Service) Rotate(ctx context.Context) error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		old, err := keys(ctx, tx)
		if err != nil {
			return err
		}
		ids := []string{}
		for _, k := range old {
			if err := tx.DeleteRecord(ctx, kindKey, k.ID); err != nil {
				return err
			}
			ids = append(ids, k.ID)
		}
		k, err := s.newKey(ctx, tx, s.o.Now().UTC())
		if err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.key_rotated", TargetKind: "instance",
			Meta: map[string]any{"kid": k.ID, "dropped": ids, "now": true}})
	})
}

// Keys are the public halves, for whoever checks what this instance signed. While it signs nobody in, the
// ones that are there stay readable: it may still have to say that somebody left.
func (s *Service) Keys(ctx context.Context) (*jose.JSONWebKeySet, error) {
	if s.off(ctx) == nil {
		if _, err := s.ring(ctx); err != nil {
			return nil, err
		}
	}
	list, err := keys(ctx, s.o.Store)
	out := &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{}}
	for _, k := range list {
		out.Keys = append(out.Keys, k.Public)
	}
	return out, err
}

// sign returns claims as a compact JWS of the given type, and the name of the key.
func (s *Service) sign(ctx context.Context, typ string, claims any) (raw, kid string, err error) {
	k, err := s.ring(ctx)
	if err != nil {
		return "", "", err
	}
	b, err := s.o.Store.Sealer().Open(ctx, s.o.Store, keyAD(k.ID), k.Private)
	if err != nil {
		return "", "", err
	}
	var priv jose.JSONWebKey
	if err := priv.UnmarshalJSON(b); err != nil {
		return "", "", err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: priv}, (&jose.SignerOptions{}).WithType(jose.ContentType(typ)))
	if err != nil {
		return "", "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", "", err
	}
	sig, err := signer.Sign(payload)
	if err != nil {
		return "", "", err
	}
	raw, err = sig.CompactSerialize()
	return raw, k.ID, err
}

// KeyView is the key this instance signs with.
type KeyView struct {
	ID     string    `json:"id"`
	Since  time.Time `json:"since"`
	NextAt time.Time `json:"nextAt" doc:"When the next one signs. The other instances notice nothing."`
}

func (s *Service) keyView(ctx context.Context) (*KeyView, error) {
	list, err := keys(ctx, s.o.Store)
	at := signing(list, s.o.Now())
	if err != nil || at < 0 {
		return nil, err
	}
	out := &KeyView{ID: list[at].ID, Since: list[at].From, NextAt: list[at].From.Add(sso.SetKeyRotate.Get(s.o.Config, config.Instance))}
	if at+1 < len(list) {
		out.NextAt = list[at+1].From
	}
	return out, nil
}
