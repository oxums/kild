package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/config"
)

// Engine-neutral dump and load: the raw rows of every data table, as typed
// values, in foreign-key order. core/dr/dbfile turns them into files; engine
// migration (`kild db copy`) pipes one store into another.

var (
	setLoadBatchRows = config.NewInt("store.dump.batch_rows", 500,
		config.Desc("Import batch rows", "Rows per INSERT statement when importing a database export or copying between engines."),
		config.Range(1, 10_000), config.IsAdvanced())
	setLoadBatchBytes = config.NewInt("store.dump.batch_bytes", 4<<20,
		config.Desc("Import batch size", "Bytes of values per INSERT statement when importing (keep below MariaDB's max_allowed_packet)."),
		config.Range(1024, 1<<30), config.UnitOf("bytes"), config.IsAdvanced())
)

// ColumnType is a column's value type, the same on every engine.
type ColumnType string

const (
	ColInt  ColumnType = "int"  // int64
	ColReal ColumnType = "real" // float64
	ColText ColumnType = "text" // string
	ColBlob ColumnType = "blob" // []byte
)

// TypeOf classifies a declared column type (any engine's spelling).
func TypeOf(declared string) ColumnType {
	d := strings.ToLower(declared)
	switch {
	case strings.Contains(d, "int"), d == "serial", d == "bigserial", d == "boolean", d == "bool":
		return ColInt
	case strings.Contains(d, "real"), strings.Contains(d, "double"), strings.Contains(d, "float"), strings.Contains(d, "numeric"), strings.Contains(d, "decimal"):
		return ColReal
	case strings.Contains(d, "blob"), d == "bytea", strings.Contains(d, "binary"):
		return ColBlob
	}
	return ColText
}

// Column is one stored (not generated) column.
type Column struct {
	Name string     `json:"name"`
	Type ColumnType `json:"type"`
}

// Table is one data table.
type Table struct {
	Name    string
	Columns []Column
	Key     []string // primary key columns, in order (dump order)
	Parents []string // tables its foreign keys point at
	Serial  string   // auto-increment column, "" if none
}

// Rows yields one row of values per call (int64, float64, string, []byte or
// nil, in Table.Columns order) and io.EOF after the last.
type Rows func() ([]any, error)

// excludedTables are bookkeeping, never data: goose's version table and the dialects' writer lock.
var excludedTables = []string{"goose_db_version", "kild_store_lock"}

// Tables lists the data tables, parents before children.
func (s *Store) Tables(ctx context.Context) ([]Table, error) {
	return s.catalog(ctx, sqlQuerier{s.r})
}

func (s *Store) catalog(ctx context.Context, q Querier) ([]Table, error) {
	var ts []Table
	var err error
	if s.dialect != nil {
		ts, err = s.dialect.Catalog(ctx, q)
	} else {
		ts, err = sqliteCatalog(ctx, q)
	}
	if err != nil {
		return nil, fmt.Errorf("read the table catalog: %w", err)
	}
	return orderTables(ts)
}

// SchemaVersion is the newest applied migration (goose version).
func (s *Store) SchemaVersion(ctx context.Context) (int64, error) {
	var v int64
	err := s.r.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&v)
	return v, err
}

func sqliteCatalog(ctx context.Context, q Querier) ([]Table, error) {
	names, err := queryAll(ctx, q, func(r scanner) (string, error) {
		var n string
		return n, r.Scan(&n)
	}, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []Table
	for _, name := range names {
		if slices.Contains(excludedTables, name) {
			continue
		}
		t := Table{Name: name}
		type col struct {
			name, typ  string
			pk, hidden int
		}
		cols, err := queryAll(ctx, q, func(r scanner) (col, error) {
			var c col
			return c, r.Scan(&c.name, &c.typ, &c.pk, &c.hidden)
		}, `SELECT name, type, pk, hidden FROM pragma_table_xinfo(?) ORDER BY cid`, name)
		if err != nil {
			return nil, err
		}
		keys := map[int]string{}
		for _, c := range cols {
			if c.hidden != 0 { // generated columns
				continue
			}
			t.Columns = append(t.Columns, Column{Name: c.name, Type: TypeOf(c.typ)})
			if c.pk > 0 {
				keys[c.pk] = c.name
			}
		}
		for i := 1; i <= len(keys); i++ {
			t.Key = append(t.Key, keys[i])
		}
		// AUTOINCREMENT tables keep their counter in sqlite_sequence, which follows explicit inserts.
		if len(t.Key) == 1 {
			var sql string
			if err := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE name = ?`, name).Scan(&sql); err == nil &&
				strings.Contains(strings.ToUpper(sql), "AUTOINCREMENT") {
				t.Serial = t.Key[0]
			}
		}
		if t.Parents, err = queryAll(ctx, q, func(r scanner) (string, error) {
			var p string
			return p, r.Scan(&p)
		}, `SELECT DISTINCT "table" FROM pragma_foreign_key_list(?)`, name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// orderTables sorts parents before children (Kahn), ties by name, so dumps are deterministic.
func orderTables(ts []Table) ([]Table, error) {
	byName := map[string]Table{}
	for _, t := range ts {
		byName[t.Name] = t
	}
	done := map[string]bool{}
	var out []Table
	for len(out) < len(ts) {
		var ready []string
		for _, t := range ts {
			if done[t.Name] {
				continue
			}
			ok := true
			for _, p := range t.Parents {
				if p != t.Name && !done[p] && byName[p].Name != "" {
					ok = false
				}
			}
			if ok {
				ready = append(ready, t.Name)
			}
		}
		if len(ready) == 0 {
			return nil, errors.New("foreign keys form a cycle between tables; the dump cannot order them")
		}
		slices.Sort(ready)
		for _, n := range ready {
			done[n] = true
			out = append(out, byName[n])
		}
	}
	return out, nil
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func columnList(cols []Column) string {
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = quoteIdent(c.Name)
	}
	return strings.Join(names, ", ")
}

// DumpTables calls fn for every data table, parents first, all from one read
// snapshot. Rows are ordered by primary key.
func (s *Store) DumpTables(ctx context.Context, fn func(Table, Rows) error) error {
	tx, err := s.r.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin dump: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // read-only snapshot; nothing to undo
	tables, err := s.catalog(ctx, sqlQuerier{tx})
	if err != nil {
		return err
	}
	for _, t := range tables {
		if err := dumpTable(ctx, tx, t, fn); err != nil {
			return fmt.Errorf("dump %s: %w", t.Name, err)
		}
	}
	return nil
}

func dumpTable(ctx context.Context, tx *sql.Tx, t Table, fn func(Table, Rows) error) error {
	order := make([]string, 0, len(t.Columns))
	for _, k := range t.Key {
		order = append(order, quoteIdent(k))
	}
	if len(order) == 0 {
		for i := range t.Columns {
			order = append(order, fmt.Sprint(i+1))
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+columnList(t.Columns)+` FROM `+quoteIdent(t.Name)+` ORDER BY `+strings.Join(order, ", "))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }() // iteration errors surface through rows.Err()
	holders := make([]any, len(t.Columns))
	for i, c := range t.Columns {
		switch c.Type {
		case ColInt:
			holders[i] = new(sql.NullInt64)
		case ColReal:
			holders[i] = new(sql.NullFloat64)
		case ColBlob:
			holders[i] = new(sql.Null[[]byte])
		default:
			holders[i] = new(sql.NullString)
		}
	}
	next := func() ([]any, error) {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		if err := rows.Scan(holders...); err != nil {
			return nil, err
		}
		out := make([]any, len(holders))
		for i, h := range holders {
			switch v := h.(type) {
			case *sql.NullInt64:
				if v.Valid {
					out[i] = v.Int64
				}
			case *sql.NullFloat64:
				if v.Valid {
					out[i] = v.Float64
				}
			case *sql.Null[[]byte]:
				if v.Valid {
					out[i] = append([]byte{}, v.V...)
				}
			case *sql.NullString:
				if v.Valid {
					out[i] = v.String
				}
			}
		}
		return out, nil
	}
	if err := fn(t, next); err != nil {
		return err
	}
	return rows.Err()
}

// LoadTables fills a freshly migrated, empty store in one transaction:
// tables in the given order (parents first), each with the rows open returns,
// whose values follow that Table's Columns. The instance row the store made
// when it opened is replaced; any other existing row refuses the load.
func (s *Store) LoadTables(ctx context.Context, tables []Table, open func(Table) (Rows, error)) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin load: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if s.dialect != nil {
		if err := s.dialect.BeginWrite(ctx, tx); err != nil {
			return mapErr(err)
		}
	}
	target, err := s.catalog(ctx, sqlQuerier{tx})
	if err != nil {
		return err
	}
	for _, t := range target {
		if t.Name == "instance" {
			continue
		}
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM `+quoteIdent(t.Name)+` LIMIT 1`).Scan(&one)
		if err == nil {
			return fmt.Errorf("the target %s database is not empty (table %s has rows): an import only goes into a new, empty database; create a fresh one (or point at an empty SQLite file) and run it again", s.Engine(), t.Name)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM instance`); err != nil {
		return err
	}
	q := s.wrap(tx)
	maxRows, maxBytes := setLoadBatchRows.Get(s.cfg, config.Instance), setLoadBatchBytes.Get(s.cfg, config.Instance)
	for _, t := range tables {
		if len(t.Columns) == 0 {
			continue
		}
		next, err := open(t)
		if err != nil {
			return err
		}
		if err := loadTable(ctx, q, t, next, maxRows, maxBytes); err != nil {
			return fmt.Errorf("load %s: %w", t.Name, err)
		}
	}
	if s.dialect != nil {
		if err := s.dialect.ResetSequences(ctx, sqlQuerier{tx}, target); err != nil {
			return fmt.Errorf("reset sequences: %w", err)
		}
	}
	return tx.Commit()
}

func loadTable(ctx context.Context, q Querier, t Table, next Rows, maxRows, maxBytes int) error {
	// SQLite allows 32766 parameters per statement; stay under it everywhere.
	maxRows = max(1, min(maxRows, 30_000/len(t.Columns)))
	row := "(" + placeholders(len(t.Columns)) + ")"
	prefix := `INSERT INTO ` + quoteIdent(t.Name) + ` (` + columnList(t.Columns) + `) VALUES `
	var args []any
	n, size := 0, 0
	flush := func() error {
		if n == 0 {
			return nil
		}
		_, err := q.ExecContext(ctx, prefix+strings.TrimSuffix(strings.Repeat(row+", ", n), ", "), args...)
		args, n, size = args[:0], 0, 0
		return mapErr(err)
	}
	for {
		vals, err := next()
		if errors.Is(err, io.EOF) {
			return flush()
		}
		if err != nil {
			return err
		}
		if len(vals) != len(t.Columns) {
			return fmt.Errorf("row has %d values for %d columns", len(vals), len(t.Columns))
		}
		args = append(args, vals...)
		n++
		for _, v := range vals {
			switch v := v.(type) {
			case string:
				size += len(v)
			case []byte:
				size += 2 * len(v)
			default:
				size += 8
			}
		}
		if n >= maxRows || size >= maxBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
}

// BuildCatalog assembles tables from four catalog queries, for dialects:
// tables (name), columns (table, column, declared type, 1 if auto-increment)
// in column order, primary keys (table, column) in key order, and foreign
// keys (table, parent table).
func BuildCatalog(ctx context.Context, q Querier, tablesSQL, columnsSQL, keysSQL, fksSQL string) ([]Table, error) {
	pairs := func(query string) ([][2]string, error) {
		return queryAll(ctx, q, func(r scanner) ([2]string, error) {
			var p [2]string
			return p, r.Scan(&p[0], &p[1])
		}, query)
	}
	names, err := queryAll(ctx, q, func(r scanner) (string, error) {
		var n string
		return n, r.Scan(&n)
	}, tablesSQL)
	if err != nil {
		return nil, err
	}
	byName := map[string]*Table{}
	var order []string
	for _, n := range names {
		if !slices.Contains(excludedTables, n) {
			byName[n] = &Table{Name: n}
			order = append(order, n)
		}
	}
	type col struct {
		table, name, typ string
		serial           int
	}
	cols, err := queryAll(ctx, q, func(r scanner) (col, error) {
		var c col
		return c, r.Scan(&c.table, &c.name, &c.typ, &c.serial)
	}, columnsSQL)
	if err != nil {
		return nil, err
	}
	for _, c := range cols {
		if t := byName[c.table]; t != nil {
			t.Columns = append(t.Columns, Column{Name: c.name, Type: TypeOf(c.typ)})
			if c.serial == 1 {
				t.Serial = c.name
			}
		}
	}
	keys, err := pairs(keysSQL)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if t := byName[k[0]]; t != nil {
			t.Key = append(t.Key, k[1])
		}
	}
	fks, err := pairs(fksSQL)
	if err != nil {
		return nil, err
	}
	for _, f := range fks {
		if t := byName[f[0]]; t != nil && !slices.Contains(t.Parents, f[1]) {
			t.Parents = append(t.Parents, f[1])
		}
	}
	out := make([]Table, 0, len(order))
	for _, n := range order {
		out = append(out, *byName[n])
	}
	return out, nil
}
