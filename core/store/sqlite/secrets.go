package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Sealer is the sealer the store was opened with.
func (s *Store) Sealer() secrets.Sealer { return s.sec }

// ---- data keys (secrets.KeyStore) ----

const dataKeyCols = `id, scope, scope_id, master_key_id, wrapped, created_at`

func scanDataKey(r scanner) (*secrets.DataKey, error) {
	var k secrets.DataKey
	var at int64
	err := r.Scan(&k.ID, &k.Scope, &k.ScopeID, &k.MasterKeyID, &k.Wrapped, &at)
	k.CreatedAt = fromMS(at)
	return &k, err
}

// orNil turns ErrNotFound into nil, nil, as secrets.KeyStore expects.
func orNil(k *secrets.DataKey, err error) (*secrets.DataKey, error) {
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return k, err
}

func (c *conn) GetDataKey(ctx context.Context, id string) (*secrets.DataKey, error) {
	return orNil(queryOne(ctx, c.db, scanDataKey, `SELECT `+dataKeyCols+` FROM data_keys WHERE id = ?`, id))
}

func (c *conn) ScopeDataKey(ctx context.Context, scope, scopeID string) (*secrets.DataKey, error) {
	return orNil(queryOne(ctx, c.db, scanDataKey, `SELECT `+dataKeyCols+` FROM data_keys WHERE scope = ? AND scope_id = ?`, scope, scopeID))
}

func (c *conn) InsertDataKey(ctx context.Context, k *secrets.DataKey) (*secrets.DataKey, error) {
	var out *secrets.DataKey
	err := c.write(ctx, func(c *conn) error {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO data_keys (`+dataKeyCols+`) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (scope, scope_id) DO NOTHING`,
			k.ID, k.Scope, k.ScopeID, k.MasterKeyID, k.Wrapped, ms(k.CreatedAt)); err != nil {
			return mapErr(err)
		}
		var err error
		out, err = queryOne(ctx, c.db, scanDataKey, `SELECT `+dataKeyCols+` FROM data_keys WHERE scope = ? AND scope_id = ?`, k.Scope, k.ScopeID)
		return err
	})
	return out, err
}

func (c *conn) ListDataKeys(ctx context.Context) ([]*secrets.DataKey, error) {
	return queryAll(ctx, c.db, scanDataKey, `SELECT `+dataKeyCols+` FROM data_keys ORDER BY id`)
}

func (c *conn) UpdateDataKeyWrap(ctx context.Context, id, masterKeyID string, wrapped []byte) error {
	return c.write(ctx, func(c *conn) error {
		return mustAffect(c.db.ExecContext(ctx, `UPDATE data_keys SET master_key_id = ?, wrapped = ? WHERE id = ?`, masterKeyID, wrapped, id))
	})
}

// ---- secret setting overrides ----

func overrideAD(ref config.Ref, key string) string {
	return "config:" + string(ref.Scope) + ":" + ref.ID + ":" + key
}

// sealScope picks the data key for an override: the project's for project and
// environment overrides, the instance's for everything else.
func (c *conn) sealScope(ctx context.Context, ref config.Ref) (secrets.Scope, error) {
	switch ref.Scope {
	case config.ScopeProject:
		return secrets.Project(ref.ID), nil
	case config.ScopeEnvironment:
		var projectID string
		if err := c.db.QueryRowContext(ctx, `SELECT project_id FROM environments WHERE id = ?`, ref.ID).Scan(&projectID); err != nil {
			return secrets.Scope{}, mapErr(err)
		}
		return secrets.Project(projectID), nil
	}
	return secrets.Instance, nil
}

// sealOverride seals the value of a secret setting; other values pass through.
func (c *conn) sealOverride(ctx context.Context, ref config.Ref, key string, value json.RawMessage) (json.RawMessage, error) {
	d, ok := config.Lookup(key)
	if !ok || !d.Secret || len(value) == 0 || string(value) == "null" || sealedJSON(value) != "" {
		return value, nil
	}
	scope, err := c.sealScope(ctx, ref)
	if err != nil {
		return nil, err
	}
	sealed, err := c.s.sec.Seal(ctx, c, scope, overrideAD(ref, key), value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sealed)
}

// sealedJSON returns the sealed string a JSON value holds, or "".
func sealedJSON(value json.RawMessage) string {
	if !strings.HasPrefix(string(value), `"`+secrets.Prefix) {
		return ""
	}
	var s string
	if json.Unmarshal(value, &s) != nil {
		return ""
	}
	return s
}

// openOverrides decrypts sealed values in place. A value that cannot be
// decrypted is dropped (logged), so one bad row does not hide every setting.
func (c *conn) openOverrides(ctx context.Context, rows []config.Override) []config.Override {
	out := rows[:0]
	for _, o := range rows {
		if s := sealedJSON(o.Value); s != "" {
			plain, err := c.s.sec.Open(ctx, c, overrideAD(o.Ref, o.Key), s)
			if err != nil {
				slog.Warn("secret setting cannot be decrypted; ignoring it", "scope", o.Scope, "id", o.ID, "key", o.Key, "err", err)
				continue
			}
			o.Value = plain
		}
		out = append(out, o)
	}
	return out
}

// SealPlaintextSettings seals secret setting overrides that were stored in
// plaintext (before encryption at rest existed), in one transaction. Values
// already sealed are skipped, so it is safe to run on every start.
func (s *Store) SealPlaintextSettings(ctx context.Context) (int, error) {
	var keys []any
	for _, d := range config.Defs(false) {
		if d.Secret {
			keys = append(keys, d.Key)
		}
	}
	if len(keys) == 0 {
		return 0, nil
	}
	n := 0
	err := s.Tx(ctx, func(t store.Tx) error {
		c := t.(*conn)
		rows, err := queryAll(ctx, c.db, func(r scanner) (config.Override, error) {
			var o config.Override
			var v string
			err := r.Scan(&o.Scope, &o.ID, &o.Key, &v)
			o.Value = json.RawMessage(v)
			return o, err
		}, `SELECT scope, scope_id, key, value FROM config_overrides WHERE key IN (?`+strings.Repeat(", ?", len(keys)-1)+`)`, keys...)
		if err != nil {
			return err
		}
		for _, o := range rows {
			sealed, err := c.sealOverride(ctx, o.Ref, o.Key, o.Value)
			if errors.Is(err, store.ErrNotFound) {
				continue // an override of a deleted environment
			}
			if err != nil {
				return err
			}
			if string(sealed) == string(o.Value) {
				continue
			}
			if _, err := c.db.ExecContext(ctx, `UPDATE config_overrides SET value = ? WHERE scope = ? AND scope_id = ? AND key = ?`,
				string(sealed), o.Scope, o.ID, o.Key); err != nil {
				return mapErr(err)
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
