package dr

import (
	"context"
	"os"
	"path/filepath"

	sqlitelib "modernc.org/sqlite/lib"

	"github.com/lu2000luk/kild/core/store/sqlite"
)

// StoreInfo describes the system database (Settings › Backups).
type StoreInfo struct {
	Engine        string `json:"engine" enum:"sqlite,postgres,mariadb"`
	ServerVersion string `json:"serverVersion" doc:"Database server version (for SQLite, the embedded library's)."`
	SchemaVersion int64  `json:"schemaVersion" doc:"Newest applied migration."`
	SizeBytes     int64  `json:"sizeBytes" doc:"Bytes on disk; -1 when the engine does not say."`
}

// serverInfo is implemented by engines that can report their server (Postgres, MariaDB).
type serverInfo interface {
	ServerInfo(ctx context.Context) (version string, sizeBytes int64, err error)
}

// Info reports the engine, versions and size of st.
func Info(ctx context.Context, st *sqlite.Store, dataDir string) (StoreInfo, error) {
	v, err := st.SchemaVersion(ctx)
	if err != nil {
		return StoreInfo{}, err
	}
	out := StoreInfo{Engine: st.Engine(), SchemaVersion: v, SizeBytes: -1}
	if si, ok := any(st).(serverInfo); ok {
		out.ServerVersion, out.SizeBytes, err = si.ServerInfo(ctx)
		return out, err
	}
	if out.Engine == "sqlite" {
		out.ServerVersion, out.SizeBytes = sqlitelib.SQLITE_VERSION, 0
		for _, s := range []string{"", "-wal", "-shm"} {
			if fi, err := os.Stat(filepath.Join(dataDir, "kild.db"+s)); err == nil {
				out.SizeBytes += fi.Size()
			}
		}
	}
	return out, nil
}
