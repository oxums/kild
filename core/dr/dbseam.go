package dr

import (
	"context"

	"github.com/lu2000luk/kild/core/dr/dbfile"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// FileWriter and FileReader are core/dr/dbfile's file access contract.
type (
	FileWriter = dbfile.FileWriter
	FileReader = dbfile.FileReader
)

// dbStats is what the export header needs from the database dump.
type dbStats struct {
	SchemaVersion int64
	Tables        int
	Rows          int64
}

// dumpDB and loadDB are the database dump and load (core/dr/dbfile); tests may replace them.
var (
	dumpDB = func(ctx context.Context, st *sqlite.Store, w FileWriter, kildVersion string) (dbStats, error) {
		m, err := dbfile.Export(ctx, st, w, kildVersion)
		if err != nil {
			return dbStats{}, err
		}
		s := dbStats{SchemaVersion: m.SchemaVersion, Tables: len(m.Tables)}
		for _, t := range m.Tables {
			s.Rows += t.Rows
		}
		return s, nil
	}
	loadDB = func(ctx context.Context, st *sqlite.Store, r FileReader) error {
		_, err := dbfile.Import(ctx, st, r, dbfile.ImportOptions{})
		return err
	}
)
