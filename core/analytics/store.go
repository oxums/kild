package analytics

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lu2000luk/kild/core/projdb"
)

// File is the projdb file analytics keeps per project.
const File = "analytics"

func init() {
	projdb.Register(projdb.Schema{Name: File, Migrations: []string{
		// 1: hourly rollups, capped dimensions, daily salts, recount jobs.
		`CREATE TABLE hours (
			service   TEXT    NOT NULL,
			hour      INTEGER NOT NULL, -- unix seconds of the hour's start (UTC)
			env       TEXT    NOT NULL DEFAULT '',
			requests  INTEGER NOT NULL DEFAULT 0,
			filtered  INTEGER NOT NULL DEFAULT 0,
			s2        INTEGER NOT NULL DEFAULT 0,
			s3        INTEGER NOT NULL DEFAULT 0,
			s4        INTEGER NOT NULL DEFAULT 0,
			s5        INTEGER NOT NULL DEFAULT 0,
			bytes_out INTEGER NOT NULL DEFAULT 0,
			unhashed  INTEGER NOT NULL DEFAULT 0,
			lat       BLOB,
			vis       BLOB,
			PRIMARY KEY (service, hour)
		) WITHOUT ROWID;
		CREATE INDEX hours_hour ON hours (hour);
		CREATE INDEX hours_env ON hours (env);
		CREATE TABLE dims (
			service TEXT    NOT NULL,
			hour    INTEGER NOT NULL,
			dim     TEXT    NOT NULL,
			key     TEXT    NOT NULL,
			n       INTEGER NOT NULL,
			PRIMARY KEY (service, hour, dim, key)
		) WITHOUT ROWID;
		CREATE INDEX dims_hour ON dims (hour);
		CREATE TABLE salts (
			day  INTEGER PRIMARY KEY, -- unix seconds of the UTC day's start
			salt BLOB NOT NULL
		);
		CREATE TABLE recounts (
			service  TEXT PRIMARY KEY,
			env      TEXT    NOT NULL,
			state    TEXT    NOT NULL, -- running, done, failed
			cursor   INTEGER NOT NULL, -- next hour to rewrite
			first    INTEGER NOT NULL,
			until    INTEGER NOT NULL, -- exclusive: the hour the recount began in
			by       TEXT    NOT NULL DEFAULT '',
			started  INTEGER NOT NULL,
			finished INTEGER NOT NULL DEFAULT 0,
			error    TEXT    NOT NULL DEFAULT ''
		);`,
	}})
}

type aggKey struct {
	project, service string
	hour             int64
}

// writeAgg replaces one service hour whole (an empty one is deleted).
func writeAgg(ctx context.Context, tx *sql.Tx, k aggKey, a *agg) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM dims WHERE service = ? AND hour = ?`, k.service, k.hour); err != nil {
		return err
	}
	if a.empty() {
		_, err := tx.ExecContext(ctx, `DELETE FROM hours WHERE service = ? AND hour = ?`, k.service, k.hour)
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO hours (service, hour, env, requests, filtered, s2, s3, s4, s5, bytes_out, unhashed, lat, vis)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.service, k.hour, a.env, a.requests, a.filtered, a.s2, a.s3, a.s4, a.s5, a.bytesOut, a.unhashed, a.lat.encode(), a.vis.encode()); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO dims (service, hour, dim, key, n) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }() // the statement's errors surface through Exec
	for d, m := range a.dims {
		for key, n := range m {
			if _, err := stmt.ExecContext(ctx, k.service, k.hour, d, key, n); err != nil {
				return err
			}
		}
	}
	return nil
}

// readAgg loads one stored service hour (nil when there is none).
func readAgg(ctx context.Context, q projdb.Querier, k aggKey) (*agg, error) {
	a := newAgg("")
	var lat, vis []byte
	err := q.QueryRowContext(ctx, `SELECT env, requests, filtered, s2, s3, s4, s5, bytes_out, unhashed, lat, vis FROM hours WHERE service = ? AND hour = ?`, k.service, k.hour).
		Scan(&a.env, &a.requests, &a.filtered, &a.s2, &a.s3, &a.s4, &a.s5, &a.bytesOut, &a.unhashed, &lat, &vis)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.lat, err = decodeHist(lat); err != nil {
		return nil, err
	}
	if a.vis, err = decodeSketch(vis); err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT dim, key, n FROM dims WHERE service = ? AND hour = ?`, k.service, k.hour)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read errors surface through rows.Err
	for rows.Next() {
		var d, key string
		var n int64
		if err := rows.Scan(&d, &key, &n); err != nil {
			return nil, err
		}
		if a.dims[d] == nil {
			a.dims[d] = map[string]int64{}
		}
		a.dims[d][key] = n
	}
	return a, rows.Err()
}

// placeholders is "?, ?, ?" for n values.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func int64Args(xs []int64) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}
