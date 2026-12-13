// Package dbfile is the engine-neutral file format of a system database dump
// (docs/08 › System database): one NDJSON file per table plus manifest.json.
// It is how an instance moves between SQLite, Postgres and MariaDB, and the
// database part of an instance export (core/dr).
//
// Each line of <table>.ndjson is a JSON array of one row's values in the
// manifest's column order: integers as JSON numbers (exact, never through
// float64), reals as numbers, text as strings (invalid UTF-8 as {"b64": …}),
// blobs as base64 strings, NULL as null. Sealed secrets travel as the
// ciphertext they are. manifest.json is written last, so a dump without it is
// incomplete.
package dbfile

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/store/sqlite"
)

// Format is the manifest's format tag.
const Format = "kild-db/1"

// ManifestFile is the manifest's file name.
const ManifestFile = "manifest.json"

// Manifest describes a dump.
type Manifest struct {
	Format        string      `json:"format"`
	Engine        string      `json:"engine"`        // source engine
	SchemaVersion int64       `json:"schemaVersion"` // newest applied migration (goose version)
	KildVersion   string      `json:"kildVersion"`
	CreatedAt     time.Time   `json:"createdAt"`
	Tables        []TableInfo `json:"tables"` // parents before children
}

// TableInfo is one table file.
type TableInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Rows    int64    `json:"rows"`
	SHA256  string   `json:"sha256"` // of <name>.ndjson
}

// Rows is the total row count.
func (m *Manifest) Rows() int64 {
	var n int64
	for _, t := range m.Tables {
		n += t.Rows
	}
	return n
}

// FileWriter creates the dump's files.
type FileWriter interface {
	Create(name string) (io.WriteCloser, error)
}

// FileReader opens the dump's files.
type FileReader interface {
	Open(name string) (io.ReadCloser, error)
}

// ImportOptions configures Import.
type ImportOptions struct {
	// Progress, if set, is called after each table loads.
	Progress func(table string, rows int64)
}

// Export dumps every data table of st from one read snapshot into w.
func Export(ctx context.Context, st *sqlite.Store, w FileWriter, kildVersion string) (*Manifest, error) {
	ver, err := st.SchemaVersion(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the schema version: %w", err)
	}
	m := &Manifest{Format: Format, Engine: st.Engine(), SchemaVersion: ver, KildVersion: kildVersion, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	err = st.DumpTables(ctx, func(t sqlite.Table, next sqlite.Rows) error {
		info, err := writeTable(w, t, next)
		if err != nil {
			return err
		}
		m.Tables = append(m.Tables, info)
		return nil
	})
	if err != nil {
		return nil, err
	}
	f, err := w.Create(ManifestFile)
	if err != nil {
		return nil, err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := errors.Join(enc.Encode(m), f.Close()); err != nil {
		return nil, fmt.Errorf("write %s: %w", ManifestFile, err)
	}
	return m, nil
}

func writeTable(w FileWriter, t sqlite.Table, next sqlite.Rows) (TableInfo, error) {
	info := TableInfo{Name: t.Name}
	for _, c := range t.Columns {
		info.Columns = append(info.Columns, c.Name)
	}
	f, err := w.Create(t.Name + ".ndjson")
	if err != nil {
		return info, err
	}
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(f, h), 1<<16)
	var line []byte
	for {
		vals, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = f.Close() // the read error is the one to report
			return info, err
		}
		if line, err = appendRow(line[:0], t, vals); err != nil {
			_ = f.Close() // the encode error is the one to report
			return info, err
		}
		if _, err := bw.Write(line); err != nil {
			_ = f.Close() // the write error is the one to report
			return info, err
		}
		info.Rows++
	}
	if err := errors.Join(bw.Flush(), f.Close()); err != nil {
		return info, fmt.Errorf("write %s.ndjson: %w", t.Name, err)
	}
	info.SHA256 = hex.EncodeToString(h.Sum(nil))
	return info, nil
}

func appendRow(b []byte, t sqlite.Table, vals []any) ([]byte, error) {
	b = append(b, '[')
	for i, v := range vals {
		if i > 0 {
			b = append(b, ',')
		}
		switch v := v.(type) {
		case nil:
			b = append(b, "null"...)
		case int64:
			b = strconv.AppendInt(b, v, 10)
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("%s.%s holds %v, which JSON cannot carry", t.Name, t.Columns[i].Name, v)
			}
			b = strconv.AppendFloat(b, v, 'g', -1, 64)
		case string:
			if utf8.ValidString(v) {
				s, _ := json.Marshal(v) // a valid string always marshals
				b = append(b, s...)
			} else {
				b = append(b, `{"b64":"`...)
				b = append(b, base64.StdEncoding.EncodeToString([]byte(v))...)
				b = append(b, `"}`...)
			}
		case []byte:
			b = append(b, '"')
			b = append(b, base64.StdEncoding.EncodeToString(v)...)
			b = append(b, '"')
		default:
			return nil, fmt.Errorf("%s.%s: unexpected value type %T", t.Name, t.Columns[i].Name, v)
		}
	}
	return append(b, ']', '\n'), nil
}

// ReadManifest reads and checks manifest.json.
func ReadManifest(r FileReader) (*Manifest, error) {
	f, err := r.Open(ManifestFile)
	if err != nil {
		return nil, fmt.Errorf("open %s (is this a Kild database dump, and is it complete?): %w", ManifestFile, err)
	}
	defer func() { _ = f.Close() }() // read-only
	var m Manifest
	if err := json.NewDecoder(f).Decode(&m); err != nil {
		return nil, fmt.Errorf("read %s: %w", ManifestFile, err)
	}
	if m.Format != Format {
		return nil, fmt.Errorf("%s has format %q; this kild reads %q: use a kild build that matches the export", ManifestFile, m.Format, Format)
	}
	return &m, nil
}

// Import loads a dump into st, which must be freshly migrated and empty (see
// sqlite.Store.LoadTables), in one transaction. Every file's checksum and row
// count is verified before commit. A dump from a newer schema is refused; an
// older one loads, its missing columns taking their defaults.
func Import(ctx context.Context, st *sqlite.Store, r FileReader, opts ImportOptions) (*Manifest, error) {
	m, err := ReadManifest(r)
	if err != nil {
		return nil, err
	}
	have, err := st.SchemaVersion(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the target schema version: %w", err)
	}
	if m.SchemaVersion > have {
		return nil, fmt.Errorf("the dump has schema version %d (made by kild %s) but this kild only knows up to %d: upgrade kild to a build with migration %05d or newer, then import again", m.SchemaVersion, m.KildVersion, have, m.SchemaVersion)
	}
	target, err := st.Tables(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]sqlite.Table{}
	for _, t := range target {
		byName[t.Name] = t
	}
	infos := map[string]TableInfo{}
	for _, ti := range m.Tables {
		t, ok := byName[ti.Name]
		if !ok {
			return nil, fmt.Errorf("the dump has table %s, which this kild's %s schema lacks: upgrade kild to the version that made the dump (%s)", ti.Name, st.Engine(), m.KildVersion)
		}
		types := map[string]sqlite.ColumnType{}
		for _, c := range t.Columns {
			types[c.Name] = c.Type
		}
		for _, c := range ti.Columns {
			if _, ok := types[c]; !ok {
				return nil, fmt.Errorf("the dump has column %s.%s, which this kild's %s schema lacks: upgrade kild to the version that made the dump (%s)", ti.Name, c, st.Engine(), m.KildVersion)
			}
		}
		infos[ti.Name] = ti
	}
	// Load in the target's foreign-key order, with the dump's columns.
	var load []sqlite.Table
	for _, t := range target {
		ti, ok := infos[t.Name]
		if !ok {
			continue
		}
		types := map[string]sqlite.ColumnType{}
		for _, c := range t.Columns {
			types[c.Name] = c.Type
		}
		lt := sqlite.Table{Name: t.Name}
		for _, c := range ti.Columns {
			lt.Columns = append(lt.Columns, sqlite.Column{Name: c, Type: types[c]})
		}
		load = append(load, lt)
	}
	var open []io.Closer
	defer func() {
		for _, c := range open {
			_ = c.Close() // read-only files
		}
	}()
	err = st.LoadTables(ctx, load, func(t sqlite.Table) (sqlite.Rows, error) {
		f, err := r.Open(t.Name + ".ndjson")
		if err != nil {
			return nil, err
		}
		open = append(open, f)
		return readTable(f, t, infos[t.Name], opts.Progress), nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func readTable(f io.Reader, t sqlite.Table, info TableInfo, progress func(string, int64)) sqlite.Rows {
	h := sha256.New()
	dec := json.NewDecoder(io.TeeReader(bufio.NewReaderSize(f, 1<<16), h))
	dec.UseNumber()
	var n int64
	return func() ([]any, error) {
		var raw []json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return nil, finish(t, info, h, n, progress)
		}
		if err != nil {
			return nil, fmt.Errorf("%s.ndjson row %d: %w", t.Name, n+1, err)
		}
		n++
		if len(raw) != len(t.Columns) {
			return nil, fmt.Errorf("%s.ndjson row %d has %d values for %d columns", t.Name, n, len(raw), len(t.Columns))
		}
		vals := make([]any, len(raw))
		for i, rv := range raw {
			if vals[i], err = decodeValue(rv, t.Columns[i].Type); err != nil {
				return nil, fmt.Errorf("%s.ndjson row %d, column %s: %w", t.Name, n, t.Columns[i].Name, err)
			}
		}
		return vals, nil
	}
}

func finish(t sqlite.Table, info TableInfo, h hash.Hash, n int64, progress func(string, int64)) error {
	if sum := hex.EncodeToString(h.Sum(nil)); sum != info.SHA256 {
		return fmt.Errorf("%s.ndjson is damaged (sha256 %s, manifest says %s): take the export again or restore an intact copy", t.Name, sum, info.SHA256)
	}
	if n != info.Rows {
		return fmt.Errorf("%s.ndjson has %d rows, manifest says %d: take the export again", t.Name, n, info.Rows)
	}
	if progress != nil {
		progress(t.Name, n)
	}
	return io.EOF
}

func decodeValue(rv json.RawMessage, typ sqlite.ColumnType) (any, error) {
	if string(rv) == "null" {
		return nil, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(rv))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	switch typ {
	case sqlite.ColInt:
		if n, ok := v.(json.Number); ok {
			return n.Int64()
		}
	case sqlite.ColReal:
		if n, ok := v.(json.Number); ok {
			return n.Float64()
		}
	case sqlite.ColBlob:
		if s, ok := v.(string); ok {
			return base64.StdEncoding.DecodeString(s)
		}
	default:
		switch v := v.(type) {
		case string:
			return v, nil
		case map[string]any:
			if s, ok := v["b64"].(string); ok {
				b, err := base64.StdEncoding.DecodeString(s)
				return string(b), err
			}
		}
	}
	return nil, fmt.Errorf("%s is not a valid %s value", rv, typ)
}

// DirWriter writes a dump into a directory (created if missing).
func DirWriter(dir string) FileWriter { return dirFS(dir) }

// DirReader reads a dump from a directory.
func DirReader(dir string) FileReader { return dirFS(dir) }

type dirFS string

func (d dirFS) path(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("dbfile: bad file name %q", name)
	}
	return filepath.Join(string(d), filepath.FromSlash(name)), nil
}

func (d dirFS) Create(name string) (io.WriteCloser, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

func (d dirFS) Open(name string) (io.ReadCloser, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}
