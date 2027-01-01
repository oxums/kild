package mysql

import (
	"testing"
)

func TestRewrite(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"reserved column quoted", `SELECT key FROM config_overrides WHERE key = ?`, `SELECT "key" FROM config_overrides WHERE "key" = ?`},
		{"keyword case kept", `SELECT a FROM t WHERE b = 'key'`, `SELECT a FROM t WHERE b = 'key'`},
		{"scalar max", `UPDATE t SET a = MAX(a, ?)`, `UPDATE t SET a = GREATEST(a, ?)`},
		{"derived alias", `SELECT MIN(t) FROM (SELECT 1 AS t)`, `SELECT MIN(t) FROM (SELECT 1 AS t) AS _d1`},
		{"limit in IN", `DELETE FROM j WHERE id IN (SELECT id FROM j ORDER BY id LIMIT ?)`,
			`DELETE FROM j WHERE id IN (SELECT * FROM (SELECT id FROM j ORDER BY id LIMIT ?) AS _l1)`},
		{"IN without limit untouched", `DELETE FROM j WHERE id IN (SELECT id FROM j)`, `DELETE FROM j WHERE id IN (SELECT id FROM j)`},
		{"from dual", `INSERT INTO w (a, b) SELECT ?, ? WHERE EXISTS (SELECT 1 FROM e WHERE id = ?)`,
			`INSERT INTO w (a, b) SELECT ?, ? FROM DUAL WHERE EXISTS (SELECT 1 FROM e WHERE id = ?)`},
		{"no dual with from", `SELECT a FROM t WHERE a = ?`, `SELECT a FROM t WHERE a = ?`},
		{"upsert do update", `INSERT INTO c (scope, key, value) VALUES (?, ?, ?) ON CONFLICT (scope, key) DO UPDATE SET value = excluded.value, at = MAX(at, excluded.at)`,
			`INSERT INTO c (scope, "key", value) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE value = VALUES(value), at = GREATEST(at, VALUES(at))`},
		{"upsert do nothing with target", `INSERT INTO d (id, s) VALUES (?, ?) ON CONFLICT (s) DO NOTHING`,
			`INSERT INTO d (id, s) VALUES (?, ?) ON DUPLICATE KEY UPDATE s = s`},
		{"upsert do nothing", `INSERT INTO g (a, b) VALUES (?, ?) ON CONFLICT DO NOTHING`, `INSERT INTO g (a, b) VALUES (?, ?) ON DUPLICATE KEY UPDATE a = a`},
		{"insert or ignore", `INSERT OR IGNORE INTO g (a, b) VALUES (?, ?)`, `INSERT INTO g (a, b) VALUES (?, ?) ON DUPLICATE KEY UPDATE a = a `},
		{"insert or replace", `INSERT OR REPLACE INTO s (id, p) VALUES (?, ?)`, `REPLACE INTO s (id, p) VALUES (?, ?)`},
		{"sqlite_sequence", `SELECT seq FROM sqlite_sequence WHERE name = 'events'`, `SELECT seq FROM (` + sequenceTable + `) AS sqlite_sequence WHERE name = 'events'`},
		{"insert returning native", `INSERT INTO events (topic) VALUES (?) RETURNING seq`, `INSERT INTO events (topic) VALUES (?) RETURNING seq`},
		{"delete returning native", `DELETE FROM s WHERE id = ? RETURNING user_id`, `DELETE FROM s WHERE id = ? RETURNING user_id`},
		{"update returning: lock step", `UPDATE jobs SET a = ? WHERE id = ? AND b = ? RETURNING a, b`, `SELECT id FROM jobs WHERE id = ? AND b = ? FOR UPDATE`},
		{"conditional upsert: update step", `INSERT INTO k (o, key, f, at) VALUES (?, ?, ?, ?) ON CONFLICT (o, key) DO UPDATE SET f = excluded.f, at = excluded.at WHERE k.at <= excluded.at RETURNING 1`,
			`UPDATE k SET f = (?), at = (?) WHERE o = (?) AND "key" = (?) AND (k.at <= (?))`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Rewrite(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}
