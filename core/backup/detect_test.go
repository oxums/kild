package backup

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// The Postgres template sets PGHOST on the database itself; every command
// that talks to the local server must ignore it (a restore workload has no
// network, so psql failed with "could not translate host name").
func TestPostgresCommandsIgnorePGHOST(t *testing.T) {
	e := EngineByName("postgres")
	for name, cmd := range map[string]string{"dump": e.Dump, "restore": e.Restore, "facts": e.Facts, "post": e.Post} {
		if !strings.HasPrefix(cmd, "unset PGHOST PGHOSTADDR;") {
			t.Errorf("%s does not drop PGHOST first: %s", name, cmd)
		}
	}
}

// A template's own commands reach the local server too.
func TestTemplateCommandsIgnorePGHOST(t *testing.T) {
	r := &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(tplSpec)}
	e, _ := Detect(r, "")
	if e == nil || e.Dump != tplDump || e.Restore != tplRestore {
		t.Fatalf("Detect: %+v", e)
	}
}

// pg_dumpall's -d takes a connection string: "-d postgres" failed with
// `missing "=" after "postgres" in connection info string`. -l names the database.
func TestPostgresDumpConnects(t *testing.T) {
	if d := EngineByName("postgres").Dump; strings.Contains(d, " -d ") || !strings.Contains(d, "-l postgres") {
		t.Fatalf("dump: %s", d)
	}
}

// Post gets no stdin (containerd never delivers EOF on an exec's stdin): its SQL is a heredoc.
func TestPostgresPostNeedsNoStdin(t *testing.T) {
	if p := EngineByName("postgres").Post; !strings.Contains(p, "<<'SQL'\nALTER ROLE") {
		t.Fatalf("post: %s", p)
	}
}
