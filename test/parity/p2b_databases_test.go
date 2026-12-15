package parity

import (
	"strings"
	"testing"
)

// More databases (P2b): CouchDB, Dragonfly, ScyllaDB and Qdrant next to
// MariaDB and MongoDB. Each quick-adds from the gallery with a version choice,
// resolves its connection variables, backs up with its own engine and passes a
// restore test (kild dev's fake container plays the tools).
func TestDataMoreDatabases(t *testing.T) {
	c := item(t, "data.more-databases")
	var gallery []templateInfo
	c.ok(t, "GET", "/v1/templates", nil, &gallery)
	quick := map[string]templateInfo{}
	for _, tp := range gallery {
		if tp.QuickAdd {
			quick[tp.ID] = tp
		}
	}
	p := newProject(t, c)
	p.fastExplorer(t)
	for _, want := range []struct {
		id, engine, backup, connect, prefix string
	}{
		{"couchdb", "couchdb", "couchdb", "COUCHDB_URL", "http://admin:"},
		{"dragonfly", "redis", "dragonfly", "REDIS_URL", "redis://default:"},
		{"scylladb", "", "scylla", "SCYLLA_HOST", ""},
		{"qdrant", "qdrant", "qdrant", "QDRANT_URL", "http://"},
		{"mariadb", "mysql", "mysql", "DATABASE_URL", "mysql://root:"},
		{"mongo", "mongo", "mongo", "MONGO_URL", "mongodb://mongo:"},
	} {
		t.Run(want.id, func(t *testing.T) {
			tp, ok := quick[want.id]
			if !ok {
				t.Fatalf("no quick-add %s template in the gallery", want.id)
			}
			if len(tp.Inputs) == 0 || tp.Inputs[0].Name != "VERSION" || len(tp.Inputs[0].Options) < 2 {
				t.Errorf("%s offers no version choice: %+v", want.id, tp.Inputs)
			}
			db := p.quickAdd(t, want.id, want.id, nil)
			v := database(t, c, db)
			if v.Engine != want.engine || v.Explorer != (want.engine != "") {
				t.Errorf("%s: engine %q explorer %v, want %q", want.id, v.Engine, v.Explorer, want.engine)
			}
			if v.Explorer {
				explorerAnswer(t, c, "GET", "/v1/resources/"+db+"/database/objects", nil)
			}
			vars, _ := p.resolved(t, db)
			if got := vars[want.connect].Value; got == "" || strings.Contains(got, "${{") || !strings.HasPrefix(got, want.prefix) {
				t.Errorf("%s: %s resolves to %q", want.id, want.connect, got)
			}
			b := p.backupNow(t, db)
			if b.Method != "dump" || b.Engine != want.backup {
				t.Errorf("%s: backup method %q engine %q, want a %s dump", want.id, b.Method, b.Engine, want.backup)
			}
			c.ok(t, "POST", "/v1/backups/"+b.ID+"/verify", nil, nil)
			eventually(t, func() string { return "the restore test of " + b.ID + " never finished: " + toJSON(b.RestoreTest) }, func() bool {
				c.ok(t, "GET", "/v1/backups/"+b.ID, nil, &b)
				return b.RestoreTest != nil && (b.RestoreTest.State == "passed" || b.RestoreTest.State == "failed")
			})
			if b.RestoreTest.State != "passed" {
				t.Errorf("%s: the restore test failed: %s", want.id, toJSON(b.RestoreTest))
			}
		})
	}
}
