package dataapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Signing keys (D252). One random root key per instance, sealed with the
// instance data key in the record dataapi.root/r1; each environment's key is
// HMAC-SHA256(root, "kild.dataapi/<environment id>"). So no environment
// stores a key (a clone or a preview gets its own at once), the key is
// loaded once at start, and tokens are pure functions of what the head
// revision already holds, computed when a deployment resolves its variables.

const (
	rootKind = "dataapi.root"
	rootID   = "r1"
	rootAD   = "kild.dataapi/root"
)

type rootRecord struct {
	Sealed string `json:"sealed"`
}

// LoadRoot reads the instance's root key, making it on first use.
func LoadRoot(ctx context.Context, st store.Store) (Key, error) {
	var out Key
	err := st.Tx(ctx, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, rootKind, rootID)
		switch {
		case err == nil:
			var r rootRecord
			if err := json.Unmarshal(rec.Data, &r); err != nil {
				return fmt.Errorf("data API root key record is damaged: %w", err)
			}
			b, err := st.Sealer().Open(ctx, tx, rootAD, r.Sealed)
			if err != nil {
				return fmt.Errorf("opening the data API root key: %w", err)
			}
			out = Key{ID: rootID, Secret: b}
			return nil
		case errors.Is(err, store.ErrNotFound):
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			sealed, err := st.Sealer().Seal(ctx, tx, secrets.Instance, rootAD, b)
			if err != nil {
				return err
			}
			data, _ := json.Marshal(rootRecord{Sealed: sealed})
			if err := tx.PutRecord(ctx, &store.Record{Kind: rootKind, ID: rootID, Scope: "instance", Data: data}); err != nil {
				return err
			}
			out = Key{ID: rootID, Secret: b}
			return nil
		default:
			return err
		}
	})
	return out, err
}

// EnvKey derives an environment's signing key from the root.
func EnvKey(root Key, env string) Key {
	m := hmac.New(sha256.New, root.Secret)
	m.Write([]byte("kild.dataapi/" + env))
	return Key{ID: root.ID, Secret: m.Sum(nil)}
}
