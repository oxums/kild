// Package secrets encrypts secret values at rest (docs/11-platform-core.md,
// "Secrets at rest").
//
// Envelope encryption: the instance master key (outside the database, see
// LoadMasterKey) wraps data keys; data keys encrypt values. There is one data
// key per project and one for the instance (component configs, instance and
// user settings). Data keys live in the database wrapped, are created on first
// use and are cached unwrapped in memory (32 bytes each, so the cache is not
// bounded).
//
// Values are sealed with AES-256-GCM and a random 96-bit nonce. A data key is
// used for few writes (secret values change rarely), far below the 2^32
// invocations NIST SP 800-38D §8.3 allows for random nonces. Every value is
// sealed with associated data naming its owner and field, so a ciphertext
// copied to another row or field fails to open. A sealed value is a string:
//
//	kild:enc:v1:<data key id>:<base64url(nonce || ciphertext+tag)>
//
// so plaintext rows written before encryption are recognisable (IsSealed).
//
// Rotation: each data key records the id of the master key that wrapped it.
// To rotate the master key, start with the new key as primary and the old one
// in previous (New), then call Rewrap: it rewraps every data key under the new
// key in one transaction; values are untouched. Verify refuses to start when a
// data key's master key is missing.
package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Prefix starts every sealed value.
const Prefix = "kild:enc:v1:"

// KeySize is the size of master and data keys (AES-256).
const KeySize = 32

// ErrOpen means a sealed value could not be decrypted: wrong owner or field
// (associated data), tampering, or an unknown data key.
var ErrOpen = errors.New("secrets: cannot decrypt value")

// Scope owns a data key.
type Scope struct {
	Kind string // "instance" or "project"
	ID   string // project id; empty for the instance
}

// Instance is the instance-wide scope.
var Instance = Scope{Kind: "instance"}

// Project is the scope of one project.
func Project(id string) Scope { return Scope{Kind: "project", ID: id} }

// DataKey is a stored, wrapped data key.
type DataKey struct {
	ID          string
	Scope       string
	ScopeID     string
	MasterKeyID string // which master key wrapped it
	Wrapped     []byte // nonce || AES-GCM(master, key)
	CreatedAt   time.Time
}

// KeyStore persists data keys (the system database implements it). Getters
// return nil, nil when there is no such key.
type KeyStore interface {
	GetDataKey(ctx context.Context, id string) (*DataKey, error)
	ScopeDataKey(ctx context.Context, scope, scopeID string) (*DataKey, error)
	// InsertDataKey stores k unless its scope already has a key, and returns
	// the scope's key: the existing one wins a race.
	InsertDataKey(ctx context.Context, k *DataKey) (*DataKey, error)
	ListDataKeys(ctx context.Context) ([]*DataKey, error)
	UpdateDataKeyWrap(ctx context.Context, id, masterKeyID string, wrapped []byte) error
}

// Sealer encrypts and decrypts values at rest. Keyring is the local
// implementation; an external store (OpenBao, a cloud KMS) would be another.
// ks is where data keys live; pass the transaction when inside one.
type Sealer interface {
	Seal(ctx context.Context, ks KeyStore, scope Scope, ad string, plaintext []byte) (string, error)
	Open(ctx context.Context, ks KeyStore, ad, sealed string) ([]byte, error)
}

// IsSealed reports whether s is a sealed value.
func IsSealed(s string) bool { return strings.HasPrefix(s, Prefix) }

// Keyring is the local Sealer: master keys in memory, data keys in a KeyStore.
type Keyring struct {
	mu        sync.RWMutex
	primaryID string
	primary   []byte                 // raw primary master key: the recovery copy
	masters   map[string]cipher.AEAD // master key id -> key
	keys      map[string]cipher.AEAD // data key id -> unwrapped key
	byScope   map[Scope]string       // scope -> data key id
}

var _ Sealer = (*Keyring)(nil)

// New builds a keyring. primary wraps new data keys; previous keys only
// unwrap (for Rewrap after a rotation).
func New(primary []byte, previous ...[]byte) (*Keyring, error) {
	k := &Keyring{masters: map[string]cipher.AEAD{}, keys: map[string]cipher.AEAD{}, byScope: map[Scope]string{}}
	for i, raw := range append([][]byte{primary}, previous...) {
		a, err := newAEAD(raw)
		if err != nil {
			return nil, fmt.Errorf("secrets: master key: %w", err)
		}
		id := MasterKeyID(raw)
		if i == 0 {
			k.primaryID, k.primary = id, append([]byte(nil), raw...)
		}
		k.masters[id] = a
	}
	return k, nil
}

// NewEphemeral builds a keyring with a random master key that lives only in
// memory: for tests and throwaway stores. Secrets sealed with it are lost
// when the process exits.
func NewEphemeral() *Keyring {
	k, err := New(NewKey())
	if err != nil {
		panic(err)
	}
	return k
}

// NewKey returns a random 256-bit key.
func NewKey() []byte {
	b := make([]byte, KeySize)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return b
}

// MasterKeyID is a short public fingerprint of a master key: the first 8
// bytes of its SHA-256, in hex. Safe to log and store.
func MasterKeyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

// PrimaryID is the id of the master key that wraps new data keys.
func (k *Keyring) PrimaryID() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.primaryID
}

// PrimaryKey returns a copy of the primary master key (for the recovery copy).
func (k *Keyring) PrimaryKey() []byte {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return append([]byte(nil), k.primary...)
}

// SetPrimary makes raw the primary master key; the old primary stays loaded
// to unwrap data keys until Rewrap. It returns the old primary.
func (k *Keyring) SetPrimary(raw []byte) ([]byte, error) {
	a, err := newAEAD(raw)
	if err != nil {
		return nil, fmt.Errorf("secrets: master key: %w", err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	old := k.primary
	k.primaryID, k.primary = MasterKeyID(raw), append([]byte(nil), raw...)
	k.masters[k.primaryID] = a
	return old, nil
}

// Forget drops a scope's unwrapped data key from memory (after its stored key
// was deleted: crypto-shredding).
func (k *Keyring) Forget(scope Scope) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if id, ok := k.byScope[scope]; ok {
		delete(k.keys, id)
		delete(k.byScope, scope)
	}
}

// master returns a loaded master key by id, and the primary's id.
func (k *Keyring) master(id string) (cipher.AEAD, string) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if id == "" {
		id = k.primaryID
	}
	return k.masters[id], k.primaryID
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("need %d bytes, got %d", KeySize, len(key))
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b) // 96-bit nonce, 128-bit tag
}

func seal(a cipher.AEAD, plaintext, ad []byte) []byte {
	nonce := make([]byte, a.NonceSize(), a.NonceSize()+len(plaintext)+a.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return a.Seal(nonce, nonce, plaintext, ad)
}

func open(a cipher.AEAD, box, ad []byte) ([]byte, error) {
	if len(box) < a.NonceSize()+a.Overhead() {
		return nil, ErrOpen
	}
	pt, err := a.Open(nil, box[:a.NonceSize()], box[a.NonceSize():], ad)
	if err != nil {
		return nil, ErrOpen
	}
	return pt, nil
}

// wrapAD binds a wrapped data key to its id and scope.
func wrapAD(k *DataKey) []byte {
	return []byte("kild:datakey:" + k.ID + ":" + k.Scope + ":" + k.ScopeID)
}

// Seal encrypts plaintext with scope's data key, creating the key on first use.
func (k *Keyring) Seal(ctx context.Context, ks KeyStore, scope Scope, ad string, plaintext []byte) (string, error) {
	id, a, err := k.scopeKey(ctx, ks, scope)
	if err != nil {
		return "", err
	}
	return Prefix + id + ":" + base64.RawURLEncoding.EncodeToString(seal(a, plaintext, []byte(ad))), nil
}

// Open decrypts a sealed value. ad must be the one it was sealed with.
func (k *Keyring) Open(ctx context.Context, ks KeyStore, ad, sealed string) ([]byte, error) {
	rest, ok := strings.CutPrefix(sealed, Prefix)
	if !ok {
		return nil, fmt.Errorf("%w: not sealed", ErrOpen)
	}
	id, body, ok := strings.Cut(rest, ":")
	if !ok {
		return nil, fmt.Errorf("%w: malformed", ErrOpen)
	}
	box, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed", ErrOpen)
	}
	a, err := k.dataKey(ctx, ks, id)
	if err != nil {
		return nil, err
	}
	return open(a, box, []byte(ad))
}

func (k *Keyring) scopeKey(ctx context.Context, ks KeyStore, scope Scope) (string, cipher.AEAD, error) {
	k.mu.RLock()
	id, ok := k.byScope[scope]
	a := k.keys[id]
	k.mu.RUnlock()
	if ok && a != nil {
		return id, a, nil
	}
	dk, err := ks.ScopeDataKey(ctx, scope.Kind, scope.ID)
	if err != nil {
		return "", nil, fmt.Errorf("secrets: load data key: %w", err)
	}
	if dk == nil {
		raw := NewKey()
		m, primaryID := k.master("")
		dk = &DataKey{ID: "dk_" + hex.EncodeToString(NewKey()[:12]), Scope: scope.Kind, ScopeID: scope.ID,
			MasterKeyID: primaryID, CreatedAt: time.Now().UTC()}
		dk.Wrapped = seal(m, raw, wrapAD(dk))
		if dk, err = ks.InsertDataKey(ctx, dk); err != nil {
			return "", nil, fmt.Errorf("secrets: store data key: %w", err)
		}
	}
	if a, err = k.unwrap(dk); err != nil {
		return "", nil, err
	}
	k.mu.Lock()
	k.byScope[scope] = dk.ID
	k.mu.Unlock()
	return dk.ID, a, nil
}

func (k *Keyring) dataKey(ctx context.Context, ks KeyStore, id string) (cipher.AEAD, error) {
	k.mu.RLock()
	a := k.keys[id]
	k.mu.RUnlock()
	if a != nil {
		return a, nil
	}
	dk, err := ks.GetDataKey(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("secrets: load data key: %w", err)
	}
	if dk == nil {
		return nil, fmt.Errorf("%w: unknown data key %s", ErrOpen, id)
	}
	return k.unwrap(dk)
}

// unwrap decrypts dk with its master key and caches it.
func (k *Keyring) unwrap(dk *DataKey) (cipher.AEAD, error) {
	m, _ := k.master(dk.MasterKeyID)
	if m == nil {
		return nil, fmt.Errorf("secrets: data key %s was wrapped by master key %s, which is not loaded", dk.ID, dk.MasterKeyID)
	}
	raw, err := open(m, dk.Wrapped, wrapAD(dk))
	if err != nil {
		return nil, fmt.Errorf("secrets: unwrap data key %s: %w", dk.ID, err)
	}
	a, err := newAEAD(raw)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.keys[dk.ID] = a
	k.mu.Unlock()
	return a, nil
}

// Verify checks that every stored data key can be unwrapped (one query), so
// a wrong or missing master key stops the server at start instead of
// failing later, secret by secret.
func (k *Keyring) Verify(ctx context.Context, ks KeyStore) error {
	keys, err := ks.ListDataKeys(ctx)
	if err != nil {
		return err
	}
	for _, dk := range keys {
		if _, err := k.unwrap(dk); err != nil {
			return err
		}
	}
	return nil
}

// Rewrap wraps every data key not yet under the primary master key with it,
// after a master key rotation. Run it in one transaction (pass the Tx as ks).
// It returns how many keys were rewrapped.
func (k *Keyring) Rewrap(ctx context.Context, ks KeyStore) (int, error) {
	keys, err := ks.ListDataKeys(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	pm, primaryID := k.master("")
	for _, dk := range keys {
		if dk.MasterKeyID == primaryID {
			continue
		}
		m, _ := k.master(dk.MasterKeyID)
		if m == nil {
			return n, fmt.Errorf("secrets: data key %s was wrapped by master key %s, which is not loaded", dk.ID, dk.MasterKeyID)
		}
		raw, err := open(m, dk.Wrapped, wrapAD(dk))
		if err != nil {
			return n, fmt.Errorf("secrets: unwrap data key %s: %w", dk.ID, err)
		}
		if err := ks.UpdateDataKeyWrap(ctx, dk.ID, primaryID, seal(pm, raw, wrapAD(dk))); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
