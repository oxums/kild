package dbx

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Sizer reports how much the whole database server stores (every database,
// tables plus indexes). All four clients implement it; quotas use it.
type Sizer interface {
	Size(ctx context.Context) (int64, error)
}

// ReadOnly switches a database to refusing writes from new sessions, and back.
// Postgres and MySQL/MariaDB implement it (quota enforcement, off by default).
type ReadOnly interface {
	SetReadOnly(ctx context.Context, on bool) error
}

func (c *pgClient) Size(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	var n int64
	if err := c.conn.QueryRow(ctx, `SELECT coalesce(sum(pg_database_size(datname)), 0)::bigint FROM pg_database WHERE NOT datistemplate`).Scan(&n); err != nil {
		return 0, pgError(c.t, err, false)
	}
	return n, nil
}

// SetReadOnly sets default_transaction_read_only on every non-template
// database; sessions opened afterwards are read-only (open ones keep theirs).
func (c *pgClient) SetReadOnly(ctx context.Context, on bool) error {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	v := "off"
	if on {
		v = "on"
	}
	// A session opened while the database is read-only inherits it: lift it here first.
	if _, err := c.conn.Exec(ctx, "SET default_transaction_read_only = off"); err != nil {
		return pgError(c.t, err, false)
	}
	_, err := c.conn.Exec(ctx, `DO $$ DECLARE d text; BEGIN
		FOR d IN SELECT datname FROM pg_database WHERE NOT datistemplate LOOP
			EXECUTE format('ALTER DATABASE %I SET default_transaction_read_only = `+v+`', d);
		END LOOP; END $$`)
	if err != nil {
		return pgError(c.t, err, false)
	}
	return nil
}

func (c *myClient) Size(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	var n sql.NullInt64
	err := c.conn.QueryRowContext(ctx, `SELECT CAST(coalesce(sum(DATA_LENGTH + INDEX_LENGTH), 0) AS SIGNED) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA NOT IN (?, ?, ?, ?)`, mySystemSchemas[0], mySystemSchemas[1], mySystemSchemas[2], mySystemSchemas[3]).Scan(&n)
	if err != nil {
		return 0, myError(c.t, err, false)
	}
	return n.Int64, nil
}

// SetReadOnly uses super_read_only on MySQL (read_only alone lets the root
// user write) and read_only on MariaDB, which has no super_read_only.
func (c *myClient) SetReadOnly(ctx context.Context, on bool) error {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	v := "OFF"
	if on {
		v = "ON"
	}
	stmt := "SET GLOBAL super_read_only = " + v
	if c.mariadb {
		stmt = "SET GLOBAL read_only = " + v
	}
	if _, err := c.conn.ExecContext(ctx, stmt); err != nil {
		return myError(c.t, err, false)
	}
	return nil
}

// Size is Redis's used_memory: a Redis dataset lives in memory.
func (c *redisClient) Size(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	info, err := c.rdb.Info(ctx, "memory").Result()
	if err != nil {
		return 0, redisError(c.t, err, false)
	}
	return parseUsedMemory(info)
}

func parseUsedMemory(info string) (int64, error) {
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "used_memory:"); ok {
			return strconv.ParseInt(v, 10, 64)
		}
	}
	return 0, fmt.Errorf("dbx: INFO memory has no used_memory line")
}

// Size is listDatabases' totalSize; a user without that right gets its own
// database's storage and index size.
func (c *mongoClient) Size(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	if res, err := c.client.ListDatabases(ctx, bson.D{}); err == nil {
		return res.TotalSize, nil
	}
	var st bson.M
	if err := c.client.Database(c.db).RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}}).Decode(&st); err != nil {
		return 0, mongoError(c.t, err, false)
	}
	return bsonNumber(st["storageSize"]) + bsonNumber(st["indexSize"]), nil
}

func bsonNumber(v any) int64 {
	switch n := v.(type) {
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
