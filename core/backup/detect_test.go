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

// Each newer engine is found from its official image, and Dragonfly from its
// template (engine redis, for the explorer) still backs up as Dragonfly.
func TestDetectNewEngines(t *testing.T) {
	for img, want := range map[string]string{
		"docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0": "dragonfly",
		"couchdb:3.5":               "couchdb",
		"qdrant/qdrant:v1.20.3":     "qdrant",
		"scylladb/scylla:2026.1":    "scylla",
		"docker.io/library/mongo:8": "mongo",
	} {
		if got := ImageEngine(img); got != want {
			t.Errorf("ImageEngine(%s) = %q, want %q", img, got, want)
		}
	}
	df := &domain.Resource{Kind: domain.KindDatabase, Spec: json.RawMessage(`{"source":{"image":"docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0"},"template":{"engine":"redis"}}`)}
	if e, how := Detect(df, ""); e == nil || e.Name != "dragonfly" || how != "its template" {
		t.Errorf("Dragonfly from its template: %+v %q", e, how)
	}
	valkey := &domain.Resource{Kind: domain.KindDatabase, Spec: json.RawMessage(`{"source":{"image":"valkey/valkey:8"},"template":{"engine":"redis"}}`)}
	if e, _ := Detect(valkey, ""); e == nil || e.Name != "redis" {
		t.Errorf("Valkey stays redis: %+v", e)
	}
	for _, name := range []string{"dragonfly", "couchdb", "qdrant", "scylla"} {
		e := EngineByName(name)
		if e == nil || e.Mode != "file" || e.Dump == "" || e.Restore == "" || e.Ready == "" || e.Version == "" || e.Tools == "" {
			t.Errorf("%s: incomplete engine %+v", name, e)
			continue
		}
		if !strings.Contains(e.Restore, "$KILD_DATA") {
			t.Errorf("%s: a file-mode restore writes into the staged volume ($KILD_DATA)", name)
		}
	}
}

// A restore keeps the target's users: with --drop, restoring admin.system.users
// replaces them with the dump's (mongorestore docs).
func TestMongoRestoreKeepsUsers(t *testing.T) {
	if r := EngineByName("mongo").Restore; !strings.Contains(r, "--nsExclude 'admin.system.*'") {
		t.Fatalf("restore: %s", r)
	}
}
