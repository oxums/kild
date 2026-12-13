package postgres

import "testing"

func TestRewrite(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"placeholders", `SELECT a FROM t WHERE a = ? AND b IN (?, ?)`, `SELECT a FROM t WHERE a = $1 AND b IN ($2, $3)`},
		{"no placeholder in literals", `SELECT '?', "?" FROM t WHERE x = ? -- ?`, `SELECT '?', "?" FROM t WHERE x = $1 -- ?`},
		{"escaped quote in literal", `SELECT 'it''s ?' WHERE a = ?`, `SELECT 'it''s ?' WHERE a = $1`},
		{"scalar max", `UPDATE t SET last = MAX(last, excluded.last)`, `UPDATE t SET last = GREATEST(last, excluded.last)`},
		{"scalar min", `UPDATE t SET e = MIN(e, ?)`, `UPDATE t SET e = LEAST(e, $1)`},
		{"aggregate max untouched", `SELECT MAX(id) FROM t`, `SELECT MAX(id) FROM t`},
		{"aggregate min of expression", `SELECT MIN(f(a, b)) FROM t`, `SELECT MIN(f(a, b)) FROM t`},
		{"derived alias", `SELECT MIN(t) FROM (SELECT 1 AS t UNION ALL SELECT 2)`, `SELECT MIN(t) FROM (SELECT 1 AS t UNION ALL SELECT 2) AS _d1`},
		{"derived alias kept", `SELECT * FROM (SELECT 1) x WHERE 1 = 1`, `SELECT * FROM (SELECT 1) x WHERE 1 = 1`},
		{"derived alias before where", `SELECT * FROM (SELECT 1 AS a) WHERE a = ?`, `SELECT * FROM (SELECT 1 AS a) AS _d1 WHERE a = $1`},
		{"subquery in IN untouched", `SELECT 1 FROM t WHERE id IN (SELECT id FROM u)`, `SELECT 1 FROM t WHERE id IN (SELECT id FROM u)`},
		{"sqlite_sequence", `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)`,
			`SELECT COALESCE((SELECT seq FROM (` + sequenceTable + `) AS sqlite_sequence WHERE name = 'events'), 0)`},
		{"insert or ignore", `INSERT OR IGNORE INTO g (a, b) VALUES (?, ?)`, `INSERT INTO g (a, b) VALUES ($1, $2) ON CONFLICT DO NOTHING `},
		{"insert or replace", `INSERT OR REPLACE INTO s (id, p) VALUES (?, ?)`,
			`INSERT INTO s (id, p) VALUES ($1, $2) ON CONFLICT ON CONSTRAINT "s_pkey" DO UPDATE SET id = excluded.id, p = excluded.p `},
		{"like", `SELECT 1 FROM t WHERE lower(a) LIKE ? ESCAPE '\'`, `SELECT 1 FROM t WHERE lower(a) ILIKE $1 ESCAPE '\'`},
		{"upsert qualifies the existing row", `INSERT INTO w (a, n) VALUES (?, ?) ON CONFLICT (a) DO UPDATE SET n = CASE WHEN excluded.n = 0 THEN n ELSE n + excluded.n END, a = MAX(a, excluded.a)`,
			`INSERT INTO w (a, n) VALUES ($1, $2) ON CONFLICT (a) DO UPDATE SET n = CASE WHEN excluded.n = 0 THEN w.n ELSE w.n + excluded.n END, a = GREATEST(w.a, excluded.a)`},
		{"on conflict native", `INSERT INTO t (a) VALUES (?) ON CONFLICT (a) DO UPDATE SET a = excluded.a WHERE t.a <= excluded.a RETURNING 1`,
			`INSERT INTO t (a) VALUES ($1) ON CONFLICT (a) DO UPDATE SET a = excluded.a WHERE t.a <= excluded.a RETURNING 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Rewrite(tc.in); got != tc.want {
				t.Errorf("\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}
