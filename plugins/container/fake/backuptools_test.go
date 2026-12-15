package fake

import (
	"testing"

	"github.com/lu2000luk/kild/core/backup"
)

// TestBackupToolsCoverEngines keeps the fake in step with core/backup's scripts.
func TestBackupToolsCoverEngines(t *testing.T) {
	for _, name := range []string{"postgres", "mysql", "mariadb", "redis", "mongo", "dragonfly", "couchdb", "qdrant", "scylla"} {
		e := backup.EngineByName(name)
		for what, c := range map[string]struct {
			script string
			stdin  bool
			out    bool
		}{"dump": {e.Dump, false, true}, "restore": {e.Restore, true, false}, "ready": {e.Ready, false, false}, "version": {e.Version, false, true}} {
			out, stdin, ok := backupTool(c.script)
			if !ok || stdin != c.stdin || (len(out) > 0) != c.out {
				t.Errorf("%s %s: ok %v stdin %v output %d bytes", name, what, ok, stdin, len(out))
			}
		}
	}
	for _, s := range []string{`cd "$KILD_DATA" && exec tar -cf - .`, `unset PGHOST PGHOSTADDR; pg_dump --format=custom --no-owner -U "$POSTGRES_USER" "$POSTGRES_DB"`} {
		if out, stdin, ok := backupTool(s); !ok || stdin || len(out) == 0 {
			t.Errorf("%q should print a dump", s)
		}
	}
	for _, s := range []string{`unset PGHOST PGHOSTADDR; exec 'sh' '-c' 'pg_restore --clean --if-exists --no-owner -U "$POSTGRES_USER" -d "$POSTGRES_DB"'`,
		`exec 'mysql' '-uroot' '-p"$MYSQL_ROOT_PASSWORD"'`,
		`exec 'sh' '-c' 'export MYSQL_PWD="$MARIADB_ROOT_PASSWORD"; exec mariadb -uroot "$MARIADB_DATABASE"'`,
		`exec 'sh' '-c' 'mongorestore --archive --gzip --drop --nsExclude "admin.system.*" -u "$MONGO_INITDB_ROOT_USERNAME"'`} {
		if _, stdin, ok := backupTool(s); !ok || !stdin {
			t.Errorf("%q should read stdin", s)
		}
	}
	if _, _, ok := backupTool("exit 0"); ok {
		t.Error("the shell probe is not a backup tool")
	}
}
