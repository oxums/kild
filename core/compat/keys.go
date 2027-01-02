package compat

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// KindKey is the record kind of connection string keys (id = the key's id, scope environment).
const KindKey = "compat.key"

// Permissions of a key. A queue's keys always have PermReadWrite.
const (
	PermRead      = "read"
	PermReadWrite = "readwrite"
)

// Key is one key of a connection string: a Redis password, or an AWS access
// key pair. The first key of a resource (Derived) comes from the
// environment's signing key, so a deployment can use it before anything was
// written; it is stored at the next reconcile. Later ones are random.
//
// Exactly one key that is not revoked is Primary: the one in the variables
// and in the string Kild shows.
type Key struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Permission    string     `json:"permission"`
	ResourceID    string     `json:"resourceId"`
	EnvironmentID string     `json:"environmentId"`
	ProjectID     string     `json:"projectId"`
	Kind          string     `json:"kind"`
	Primary       bool       `json:"primary,omitempty"`
	Derived       bool       `json:"derived,omitempty"`
	Secret        string     `json:"secret,omitempty"` // sealed with the project's data key; empty once revoked
	CreatedBy     string     `json:"createdBy,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	RevokedAt     *time.Time `json:"revokedAt,omitempty"` // a revoked first key stays, so it is not derived again

	plain string
	used  time.Time // the last use not written yet
}

func (k *Key) clone() *Key { c := *k; return &c }

// Plain is the key's secret.
func (k *Key) Plain() string { return k.plain }

const (
	base62 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	base32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
)

func randString(n int, alphabet string) string {
	b := make([]byte, n)
	for i := range b {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			panic(err) // crypto/rand never fails on supported systems
		}
		b[i] = alphabet[j.Int64()]
	}
	return string(b)
}

// derive is n characters only this instance can compute (HMAC-SHA512; 64
// bytes, so taking each modulo the alphabet leaves well over 200 bits in 40 characters).
func derive(secret []byte, label string, n int, alphabet string) string {
	m := hmac.New(sha512.New, secret)
	m.Write([]byte("kild.compat/" + label))
	sum := m.Sum(nil)
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[int(sum[i])%len(alphabet)]
	}
	return string(b)
}

func newID(kind domain.ResourceKind, body func(n int, alphabet string) string) string {
	if kind == domain.KindQueue {
		return "KILD" + body(16, base32)
	}
	return "kvk_" + body(16, base62)
}

func hashOf(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func keyAD(id string) string { return "kild.compat.key/" + id }

// first is the derived first key of a resource (nil: the signing key is not loaded).
func (s *Service) first(kind domain.ResourceKind, projectID, envID, resID string) *Key {
	if s.o.EnvKey == nil {
		return nil
	}
	ek, ok := s.o.EnvKey(envID)
	if !ok || len(ek.Secret) == 0 {
		return nil
	}
	id := newID(kind, func(n int, a string) string { return derive(ek.Secret, resID+"/id", n, a) })
	return &Key{ID: id, Name: "First key", Permission: PermReadWrite, ResourceID: resID, EnvironmentID: envID, ProjectID: projectID, Kind: string(kind),
		Primary: true, Derived: true, CreatedAt: s.o.Now().UTC(), plain: derive(ek.Secret, resID+"/secret", 40, base62)}
}

// Primary is the key a resource's variables carry (nil: not known yet). It
// reads memory only, so it is safe inside a store transaction.
func (s *Service) Primary(kind domain.ResourceKind, projectID, envID, resID string) *Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return nil
	}
	for _, k := range s.byRes[resID] {
		if k.Primary && k.RevokedAt == nil && k.plain != "" {
			return k.clone()
		}
	}
	if len(s.byRes[resID]) == 0 {
		return s.first(kind, projectID, envID, resID)
	}
	return nil
}

// Keys lists a resource's keys, oldest first, without revoked ones.
func (s *Service) Keys(resID string) []*Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*Key{}
	for _, k := range s.byRes[resID] {
		if k.RevokedAt == nil {
			c := k.clone()
			if used := k.used; !used.IsZero() { // a copy: Used writes the key's own
				c.LastUsedAt = &used
			}
			out = append(out, c)
		}
	}
	return out
}

// Load reads every key into memory.
func (s *Service) Load(ctx context.Context) error {
	p := store.Page{Limit: 1000}
	var all []*Key
	for {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: KindKey}, p)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			k := &Key{}
			if json.Unmarshal(r.Data, k) != nil {
				continue
			}
			if k.Secret != "" {
				b, err := s.st.Sealer().Open(ctx, s.st, keyAD(k.ID), k.Secret)
				if err != nil {
					s.log.Error("connection string key cannot be decrypted (did the master key change?): make a new one in the resource's settings", "key", k.ID, "resource", k.ResourceID, "err", err)
				}
				k.plain = string(b)
			}
			all = append(all, k)
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.keys)
	clear(s.hashes)
	clear(s.byRes)
	for _, k := range all {
		s.index(k)
	}
	s.loaded = true
	return nil
}

// index puts a key in memory. Callers hold s.mu.
func (s *Service) index(k *Key) {
	if old := s.keys[k.ID]; old != nil {
		s.unindex(old)
	}
	s.keys[k.ID] = k
	if k.plain != "" && k.RevokedAt == nil && k.Kind == string(domain.KindKV) {
		s.hashes[hashOf(k.plain)] = k
	}
	l := s.byRes[k.ResourceID]
	i := len(l)
	for i > 0 && l[i-1].CreatedAt.After(k.CreatedAt) {
		i--
	}
	l = append(l, nil)
	copy(l[i+1:], l[i:])
	l[i] = k
	s.byRes[k.ResourceID] = l
}

func (s *Service) unindex(k *Key) {
	delete(s.keys, k.ID)
	for h, x := range s.hashes {
		if x == k {
			delete(s.hashes, h)
		}
	}
	l := s.byRes[k.ResourceID]
	for i, x := range l {
		if x == k {
			s.byRes[k.ResourceID] = append(l[:i:i], l[i+1:]...)
			break
		}
	}
	if len(s.byRes[k.ResourceID]) == 0 {
		delete(s.byRes, k.ResourceID)
	}
}

// ByPassword finds the key of a Redis password. The lookup goes through its
// SHA-256, and the digests are compared in constant time, so timing tells a
// guesser nothing about a real key.
func (s *Service) ByPassword(password string) string {
	h := hashOf(password)
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.hashes[h]
	if k == nil || subtle.ConstantTimeCompare([]byte(hashOf(k.plain)), []byte(h)) != 1 {
		return ""
	}
	return k.ID
}

// Secret is the secret of a queue's access key ("" when there is no such key).
func (s *Service) Secret(accessKey string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k := s.keys[accessKey]; k != nil && k.RevokedAt == nil && k.Kind == string(domain.KindQueue) {
		return k.plain
	}
	return ""
}

// Used notes that a key was used now.
func (s *Service) Used(keyID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k := s.keys[keyID]; k != nil {
		k.used = s.o.Now().UTC()
	}
}

// touchAll writes last-used times, each at most once per compat.key_touch_interval.
func (s *Service) touchAll(ctx context.Context) {
	every := SetTouch.Get(s.cfg, config.Instance)
	s.mu.Lock()
	var due []string
	for id, k := range s.keys {
		if !k.used.IsZero() && k.RevokedAt == nil && (k.LastUsedAt == nil || k.used.Sub(*k.LastUsedAt) >= every) {
			due = append(due, id)
		}
	}
	s.mu.Unlock()
	for _, id := range due {
		s.wmu.Lock()
		s.mu.Lock()
		k := s.keys[id]
		var rec *Key
		if k != nil && k.RevokedAt == nil {
			t := k.used
			k.LastUsedAt = &t
			rec = k.clone()
		}
		s.mu.Unlock()
		if rec != nil {
			if err := put(ctx, s.st, rec); err != nil {
				s.log.Warn("connection string key last-used time", "key", id, "err", err)
			}
		}
		s.wmu.Unlock()
	}
}

func put(ctx context.Context, ops store.Ops, k *Key) error {
	data, err := json.Marshal(k)
	if err != nil {
		return err
	}
	return ops.PutRecord(ctx, &store.Record{Kind: KindKey, ID: k.ID, Scope: "environment", ScopeID: k.EnvironmentID, Data: data})
}

// save seals and stores changed keys together, then updates memory.
func (s *Service) save(ctx context.Context, changed []*Key, removed ...string) error {
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		for _, k := range changed {
			if k.Secret == "" && k.plain != "" && k.RevokedAt == nil {
				sealed, err := s.st.Sealer().Seal(ctx, tx, secrets.Project(k.ProjectID), keyAD(k.ID), []byte(k.plain))
				if err != nil {
					return err
				}
				k.Secret = sealed
			}
			if err := put(ctx, tx, k); err != nil {
				return err
			}
		}
		for _, id := range removed {
			if err := tx.DeleteRecord(ctx, KindKey, id); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	for _, k := range changed {
		s.index(k.clone()) // the caller goes on reading its own, and Used writes to this one
	}
	for _, id := range removed {
		if k := s.keys[id]; k != nil {
			s.unindex(k)
		}
	}
	s.mu.Unlock()
	return nil
}

// ensure stores a resource's first key when it has none.
func (s *Service) ensure(ctx context.Context, r *Resource) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.ensureLocked(ctx, r)
}

func (s *Service) ensureLocked(ctx context.Context, r *Resource) error {
	s.mu.Lock()
	n, loaded := len(s.byRes[r.ID]), s.loaded
	s.mu.Unlock()
	if !loaded {
		return errors.New("the connection string keys are not loaded yet; retry in a moment")
	}
	if n > 0 {
		return nil
	}
	k := s.first(r.Kind, r.Project, r.Env, r.ID)
	if k == nil {
		return errors.New("the data API signing key is not loaded, so the first key cannot be made: check the instance's data key (kild doctor)")
	}
	if err := s.save(ctx, []*Key{k}); err != nil {
		return err
	}
	if s.o.Changed != nil {
		s.o.Changed(ctx, r)
	}
	return nil
}

// Errors of key operations.
var (
	ErrNoKey       = errors.New("no such key")
	ErrTooManyKeys = errors.New("too many keys")
)

func (s *Service) newKey(r *Resource, name, perm, by string) *Key {
	if name = strings.TrimSpace(name); name == "" {
		name = "Key " + s.o.Now().UTC().Format("2006-01-02 15:04")
	}
	return &Key{ID: newID(r.Kind, randString), Name: name, Permission: perm, ResourceID: r.ID, EnvironmentID: r.Env, ProjectID: r.Project, Kind: string(r.Kind),
		CreatedBy: by, CreatedAt: s.o.Now().UTC(), plain: randString(40, base62)}
}

func (s *Service) room(r *Resource) error {
	if limit := SetMaxKeys.Get(s.cfg, r.Chain()); len(s.Keys(r.ID)) >= limit {
		return fmt.Errorf("%w: %s has %d keys, the limit (compat.keys.max). Revoke one that is not used, or raise the setting", ErrTooManyKeys, r.Name, limit)
	}
	return nil
}

// NewKey makes one more key.
func (s *Service) NewKey(ctx context.Context, r *Resource, name, perm, by string) (*Key, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if err := s.ensureLocked(ctx, r); err != nil {
		return nil, err
	}
	if err := s.room(r); err != nil {
		return nil, err
	}
	k := s.newKey(r, name, perm, by)
	if err := s.save(ctx, []*Key{k}); err != nil {
		return nil, err
	}
	return k.clone(), nil
}

// Rotate makes a new primary key. The old one keeps working until it is
// revoked, so services move over without an outage.
func (s *Service) Rotate(ctx context.Context, r *Resource, by string) (fresh *Key, old string, err error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if err := s.ensureLocked(ctx, r); err != nil {
		return nil, "", err
	}
	if err := s.room(r); err != nil {
		return nil, "", err
	}
	k := s.newKey(r, "Rotated "+s.o.Now().UTC().Format("2006-01-02 15:04"), PermReadWrite, by)
	k.Primary = true
	changed := []*Key{k}
	for _, x := range s.Keys(r.ID) {
		if x.Primary {
			x.Primary, old = false, x.ID
			changed = append(changed, x)
		}
	}
	if err := s.save(ctx, changed); err != nil {
		return nil, "", err
	}
	return k.clone(), old, nil
}

// Revoke ends a key: connections signed in with it close at once. Revoking
// the primary key makes the newest other key that may write primary, or a new
// one when there is none; primary is then the key services need.
func (s *Service) Revoke(ctx context.Context, r *Resource, id, by string) (revoked, primary *Key, err error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if err := s.ensureLocked(ctx, r); err != nil {
		return nil, nil, err
	}
	keys := s.Keys(r.ID)
	for _, k := range keys {
		if k.ID == id {
			revoked = k
		}
	}
	if revoked == nil {
		return nil, nil, fmt.Errorf("%w: %s has no key %s (revoked already?)", ErrNoKey, r.Name, id)
	}
	var changed []*Key
	var removed []string
	if revoked.Primary {
		for _, k := range keys {
			if k.ID != id && k.Permission == PermReadWrite && k.plain != "" {
				primary = k // the newest: keys are oldest first
			}
		}
		if primary == nil {
			primary = s.newKey(r, "", PermReadWrite, by)
		}
		primary.Primary = true
		changed = append(changed, primary)
	}
	if revoked.Derived {
		now := s.o.Now().UTC()
		revoked.RevokedAt, revoked.Secret, revoked.plain, revoked.Primary = &now, "", "", false
		changed = append(changed, revoked)
	} else {
		removed = append(removed, id)
	}
	if err := s.save(ctx, changed, removed...); err != nil {
		return nil, nil, err
	}
	s.Sweep()
	return revoked, primary, nil
}

// prune erases the keys of resources that are gone for good. A deleted
// resource's keys stay for its grace period, so undoing the delete or
// restoring it brings them back with its data.
func (s *Service) prune(ctx context.Context) {
	s.mu.Lock()
	type gone struct{ id, res, kind string }
	var all []gone
	for id, k := range s.keys {
		all = append(all, gone{id, k.ResourceID, k.Kind})
	}
	loaded := s.loaded
	s.mu.Unlock()
	if !loaded {
		if err := s.Load(ctx); err != nil {
			s.log.Warn("connection string keys", "err", err)
		}
		return
	}
	for _, g := range all {
		if _, err := s.Resource(ctx, g.res); !errors.Is(err, ErrUnknown) {
			continue
		}
		if s.o.Kept == nil || s.o.Kept(ctx, domain.ResourceKind(g.kind), g.res) {
			continue
		}
		s.wmu.Lock()
		if err := s.save(ctx, nil, g.id); err != nil {
			s.log.Warn("erase a deleted resource's connection string key", "key", g.id, "err", err)
		}
		s.wmu.Unlock()
		s.mu.Lock()
		if s.byRes[g.res] == nil {
			delete(s.stats, g.res)
		}
		s.mu.Unlock()
	}
}
