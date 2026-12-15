package fake

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"strings"
)

// backupTool fakes the archive and database tools core/backup runs through
// `sh -c` (its detect.go engines and templates' x-kild backup commands), so
// backups, restores and restore tests work under `kild dev`. It returns what
// the command prints, whether it reads stdin to the end first, and ok=false
// for any other script.
// shortcut: keyword matching on the scripts, update when core/backup's scripts change.
func backupTool(script string) (stdout []byte, readsStdin, ok bool) {
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(script, w) {
				return true
			}
		}
		return false
	}
	// The last command, unwrapped from core/backup's shellJoin of a template's argv (exec 'sh' '-c' '…').
	last := strings.ReplaceAll(strings.TrimSpace(script[strings.LastIndexByte(script, ';')+1:]), "'", "")
	last = strings.TrimPrefix(strings.TrimPrefix(last, "exec "), "sh -c ")
	starts := func(words ...string) bool {
		for _, w := range words {
			if strings.HasPrefix(last, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("DESC SCHEMA"): // ScyllaDB: schema and per-table CSVs in a tar
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		body := []byte("CREATE KEYSPACE app WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': 1};\n")
		_ = tw.WriteHeader(&tar.Header{Name: "./schema.cql", Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write(body)
		_ = tw.Close()
		return buf.Bytes(), false, true
	case has(`POST "/snapshots`): // Qdrant full storage snapshot
		return []byte("pretend qdrant snapshot\n"), false, true
	case has("SAVE RDB"): // Dragonfly
		return []byte("REDIS0011 pretend rdb\n"), false, true
	case has("COUCHDB_VERSION"):
		return []byte("3.5.3\n"), false, true
	case has("/_up", "/readyz", "/tmp/kild-dragonfly", "/tmp/kild-scylla"): // ready checks that start the server
		return nil, false, true
	case has("tar -cf -"):
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		body := []byte("files of a pretend volume\n")
		_ = tw.WriteHeader(&tar.Header{Name: "./README", Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write(body)
		_ = tw.Close()
		return buf.Bytes(), false, true
	case has("tar -xpf -"):
		return nil, true, true
	case has("--version"):
		return []byte("17.2\n"), false, true
	case has("pg_isready", " ping", "adminCommand", "ALTER ROLE"): // ready checks; the post-restore password reset
		return nil, false, true
	case has("string_agg", "group_concat"): // facts: the user databases
		return []byte("app\n"), false, true
	case has("dbsize"):
		return []byte("keys=0\n"), false, true
	case starts("psql ", "pg_restore", `"$M"`, "mysql ", "mariadb ", "mongorestore", "cat > "): // restores
		return nil, true, true
	case has("mongodump"): // --archive --gzip
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write([]byte("pretend mongodump archive\n"))
		_ = zw.Close()
		return buf.Bytes(), false, true
	case has("pg_dump", "mysqldump", "mariadb-dump", "--rdb"):
		return []byte("-- pretend dump from the fake container\n"), false, true
	}
	return nil, false, false
}
