package secrets

import (
	"bytes"
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Files next to KeyFile used by rotation.
const (
	PendingKeyFile = "keys/master.key.new" // a rotation's new key until its transaction commits
	PreviousDir    = "keys/previous"       // old master keys, <UTC timestamp>.key, until forgotten
)

// recoveryEnc is RFC 4648 base32 without padding: no lowercase or symbols to
// misread, and 32 bytes become 52 characters, printed in groups of four.
var recoveryEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// RecoveryCode formats a master key for people: 13 groups of 4 base32
// characters (XXXX-XXXX-…). LoadMasterKey and KILD_MASTER_KEY accept it as is.
func RecoveryCode(key []byte) string {
	s := recoveryEnc.EncodeToString(key)
	var b strings.Builder
	for i := 0; i < len(s); i += 4 {
		if i > 0 {
			b.WriteByte('-')
		}
		b.WriteString(s[i:min(i+4, len(s))])
	}
	return b.String()
}

// parseRecoveryCode reads RecoveryCode's format, ignoring case, dashes and spaces.
func parseRecoveryCode(s string) ([]byte, bool) {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\n", "", "\r", "", "\t", "").Replace(s))
	b, err := recoveryEnc.DecodeString(s)
	return b, err == nil && len(b) == KeySize
}

// RecoveryFile is the text of the downloadable recovery copy.
func RecoveryFile(key []byte, instance string, at time.Time) string {
	return fmt.Sprintf(`Kild recovery key
=================

Instance:   %s
Key id:     %s
Saved at:   %s

    %s

This key decrypts every secret stored by this Kild instance (variables,
component credentials, secret settings). Kild keeps it in <data>/%s.
If that file is lost and you do not have this copy, the secrets are gone.

Keep this file somewhere safe and offline (a password manager, a printed copy).
Anyone with it and a copy of the database can read your secrets.

To restore: write the key above into <data>/%s, or start Kild with
KILD_MASTER_KEY set to it. The dashes are optional.
`, instance, MasterKeyID(key), at.UTC().Format(time.RFC3339), RecoveryCode(key), KeyFile, KeyFile)
}

// LoadPreviousKeys reads the old master keys kept after rotations (keys/previous/*.key)
// and a pending rotation's new key, if any, so data keys wrapped by either still open.
func LoadPreviousKeys(dataDir string) ([][]byte, error) {
	var out [][]byte
	files, _ := filepath.Glob(filepath.Join(dataDir, filepath.FromSlash(PreviousDir), "*.key"))
	sort.Strings(files)
	files = append(files, filepath.Join(dataDir, filepath.FromSlash(PendingKeyFile)))
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		k, err := parseKey(raw)
		if err != nil {
			return nil, wrapErr(p, err)
		}
		out = append(out, k)
	}
	return out, nil
}

// Txer runs fn in one database transaction (the store's Tx, adapted).
type Txer func(ctx context.Context, fn func(ks KeyStore) error) error

// RotateResult says what a rotation did.
type RotateResult struct {
	NewKey    []byte
	OldKeyID  string
	NewKeyID  string
	Rewrapped int
	Previous  string // where the old key was kept
}

// Rotate replaces the master key in <dataDir>/keys/master.key: it keeps the old
// key in keys/previous/<timestamp>.key, rewraps every data key under a new one
// in one transaction, then installs the new key file. kr is switched to the
// new key; on failure it is switched back and nothing changes on disk except
// the kept copy of the old key.
//
// Crash safety: the new key is written to keys/master.key.new before the
// transaction and renamed after it. A server starting in between loads both
// (LoadPreviousKeys) and FinishRotation promotes the new key if the database
// already uses it.
//
// Only a file-based master key can be rotated: with KILD_MASTER_KEY or a
// systemd credential, the key source is outside Kild's reach.
func Rotate(ctx context.Context, dataDir string, kr *Keyring, tx Txer, now time.Time) (*RotateResult, error) {
	keyPath := filepath.Join(dataDir, filepath.FromSlash(KeyFile))
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("rotate: read %s: %w", keyPath, err)
	}
	cur, err := parseKey(raw)
	if err != nil {
		return nil, wrapErr(keyPath, err)
	}
	old := kr.PrimaryKey()
	if !bytes.Equal(cur, old) {
		return nil, fmt.Errorf("rotate: the master key in use does not come from %s (it is set by %s or a systemd credential): rotate it there, then run Rewrap", keyPath, EnvMasterKey)
	}
	prevPath := filepath.Join(dataDir, filepath.FromSlash(PreviousDir), now.UTC().Format("20060102T150405Z")+".key")
	if err := writeKeyFile(prevPath, old); err != nil {
		return nil, fmt.Errorf("rotate: keep the old key: %w", err)
	}
	newKey := NewKey()
	pending := filepath.Join(dataDir, filepath.FromSlash(PendingKeyFile))
	_ = os.Remove(pending) // a stale one from a rotation that never committed
	if err := writeKeyFile(pending, newKey); err != nil {
		return nil, fmt.Errorf("rotate: write the new key: %w", err)
	}
	if _, err := kr.SetPrimary(newKey); err != nil {
		_ = os.Remove(pending)
		return nil, err
	}
	n := 0
	err = tx(ctx, func(ks KeyStore) error {
		var err error
		n, err = kr.Rewrap(ctx, ks)
		return err
	})
	if err != nil {
		_, _ = kr.SetPrimary(old)
		_ = os.Remove(pending)
		return nil, fmt.Errorf("rotate: rewrap data keys: %w", err)
	}
	if err := os.Rename(pending, keyPath); err != nil {
		// The database already uses the new key; the next start promotes it (FinishRotation).
		return nil, fmt.Errorf("rotate: install the new key (the database already uses it; %s holds it and the next start installs it): %w", pending, err)
	}
	return &RotateResult{NewKey: newKey, OldKeyID: MasterKeyID(old), NewKeyID: MasterKeyID(newKey), Rewrapped: n, Previous: prevPath}, nil
}

// FinishRotation completes a rotation interrupted between its transaction and
// the key file rename: when keys/master.key.new exists and a stored data key
// is wrapped by it, it becomes keys/master.key (returned as the new primary);
// otherwise the stale file is removed. Call it after the store is open with
// every key loaded (LoadPreviousKeys).
func FinishRotation(ctx context.Context, dataDir string, ks KeyStore) ([]byte, error) {
	pending := filepath.Join(dataDir, filepath.FromSlash(PendingKeyFile))
	raw, err := os.ReadFile(pending)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := parseKey(raw)
	if err != nil {
		return nil, wrapErr(pending, err)
	}
	keys, err := ks.ListDataKeys(ctx)
	if err != nil {
		return nil, err
	}
	id := MasterKeyID(key)
	for _, dk := range keys {
		if dk.MasterKeyID == id {
			if err := os.Rename(pending, filepath.Join(dataDir, filepath.FromSlash(KeyFile))); err != nil {
				return nil, err
			}
			return key, nil
		}
	}
	return nil, os.Remove(pending)
}

// ForgetPrevious deletes the old master keys in keys/previous that no stored
// data key needs any more. It returns the files removed and those kept.
func ForgetPrevious(ctx context.Context, dataDir string, ks KeyStore) (removed, kept []string, err error) {
	keys, err := ks.ListDataKeys(ctx)
	if err != nil {
		return nil, nil, err
	}
	used := map[string]bool{}
	for _, dk := range keys {
		used[dk.MasterKeyID] = true
	}
	files, _ := filepath.Glob(filepath.Join(dataDir, filepath.FromSlash(PreviousDir), "*.key"))
	sort.Strings(files)
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if err != nil {
			return removed, kept, err
		}
		k, err := parseKey(raw)
		if err == nil && used[MasterKeyID(k)] {
			kept = append(kept, p)
			continue
		}
		if err := os.Remove(p); err != nil {
			return removed, kept, err
		}
		removed = append(removed, p)
	}
	return removed, kept, nil
}
