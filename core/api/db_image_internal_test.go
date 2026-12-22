package api

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pgupgrade"
	"github.com/lu2000luk/kild/core/templates"
)

func dbRes(name, image string, vs map[string]string) *domain.Resource {
	r := &domain.Resource{Kind: domain.KindDatabase, Name: name, Variables: map[string]domain.Variable{}, Spec: mustJSON(resourceSpec{Source: &SourceView{Image: image}})}
	for k, v := range vs {
		r.Variables[k] = domain.Variable{Value: v}
	}
	return r
}

func TestDatabaseImageChoices(t *testing.T) {
	c, err := bundledCatalog()
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{"valkey": "valkey/valkey:8", "dragonfly": "docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0", "redis": "redis:8", "postgres": "postgres:17", "mysql": "mysql:8.4", "mariadb": "mariadb:12.3"}

	// Postgres on pgvector keeps its major everywhere and lists no other product.
	pg := dbRes("db", "pgvector/pgvector:pg16", nil)
	own, engine := dbFamily(c, pg)
	if own == nil || own.Template.ID != "postgres" || engine != "postgres" {
		t.Fatalf("family of pgvector = %v %q, want postgres", own, engine)
	}
	got := imageChoices(c, own, engine, "pgvector/pgvector:pg16", defaultsOf(defaults))
	want := map[string]string{"postgres": "postgres:16", "pgvector/pgvector": "pgvector/pgvector:pg16", "postgis/postgis": "postgis/postgis:16-3.7", "timescale/timescaledb": "timescale/timescaledb:latest-pg16", "ghcr.io/railwayapp-templates/postgres-ssl": "ghcr.io/railwayapp-templates/postgres-ssl:16"}
	if len(got) != len(want) {
		t.Fatalf("postgres choices = %+v", got)
	}
	for _, ch := range got {
		if want[ch.Repo] != ch.Image || ch.Risk != riskNone || ch.Note == "" || ch.Current != (ch.Repo == "pgvector/pgvector") {
			t.Errorf("choice %+v: want image %q, risk none, a note, current only for pgvector", ch, want[ch.Repo])
		}
	}

	// Redis lists Valkey and Dragonfly as other products.
	rd := dbRes("cache", "redis:7.2", nil)
	own, engine = dbFamily(c, rd)
	got = imageChoices(c, own, engine, "redis:7.2", defaultsOf(defaults))
	var products []string
	for _, ch := range got {
		if ch.Risk == riskProduct {
			products = append(products, ch.TemplateID)
		}
	}
	slices.Sort(products)
	if !slices.Equal(products, []string{"dragonfly", "valkey"}) {
		t.Errorf("redis products = %v, want dragonfly and valkey", products)
	}

	// Risks.
	for _, tc := range []struct {
		cur, img, risk string
		mismatch       bool
	}{
		{"postgres:17", "postgres:17-alpine", riskNone, false},
		{"postgres:17", "pgvector/pgvector:pg17", riskNone, false},
		{"postgres:16", "postgres:17", riskMajor, false},
		{"mysql:8.4", "mariadb:11.8", riskProduct, false},
		{"redis:8", "docker.dragonflydb.io/dragonflydb/dragonfly:v1.30.0", riskProduct, false},
		{"postgres:17", "mysql:8.4", "", true},
		{"postgres:17", "example.com/my/pg:17", riskUnknown, false},
	} {
		own, engine := dbFamily(c, dbRes("x", tc.cur, nil))
		risk, err := imageRisk(own.Template.ID, databaseOf(c, tc.img), engine, tc.cur, tc.img)
		if (err != nil) != tc.mismatch || risk != tc.risk {
			t.Errorf("%s → %s: risk %q err %v, want %q (mismatch %v)", tc.cur, tc.img, risk, err, tc.risk, tc.mismatch)
		}
	}
}

// defaultsOf stands in for the rendered default image of each template.
func defaultsOf(m map[string]string) func(*templates.Template) string {
	return func(t *templates.Template) string { return m[t.ID] }
}

func TestDatabaseTypeChoicesAndReferences(t *testing.T) {
	c, err := bundledCatalog()
	if err != nil {
		t.Fatal(err)
	}
	db := dbRes("pg", "postgres:17", map[string]string{"DATABASE_URL": "postgresql://x", "PGHOST": "pg.internal", "POSTGRES_PASSWORD": "pw"})
	app := dbRes("api", "", map[string]string{"DATABASE_URL": "${{ pg.DATABASE_URL }}", "PGHOST": "${{ pg.PGHOST }}", "HOST": "${{ pg.KILD_PRIVATE_DOMAIN }}", "OTHER": "plain"})
	app.Kind = domain.KindService
	doc := &domain.Document{Resources: map[string]*domain.Resource{"r_pg": db, "r_api": app}}
	refs := dbReferences(doc, "r_pg", "")
	if len(refs) != 3 || refs[0].Variable != "DATABASE_URL" || refs[1].Key != "KILD_PRIVATE_DOMAIN" || refs[2].Key != "PGHOST" {
		t.Fatalf("references = %+v", refs)
	}
	own, engine := dbFamily(c, db)
	types := typeChoices(c, own, engine, refs)
	i := slices.IndexFunc(types, func(tc TypeChoice) bool { return tc.TemplateID == "mysql" })
	if i < 0 || slices.ContainsFunc(types, func(tc TypeChoice) bool { return tc.TemplateID == "postgres" }) {
		t.Fatalf("types = %+v: want mysql, not postgres", types)
	}
	// MySQL exports DATABASE_URL but no PGHOST; the platform's private domain always resolves.
	if b := types[i].Breaks; len(b) != 1 || b[0].Key != "PGHOST" {
		t.Errorf("mysql breaks = %+v, want only PGHOST", b)
	}
}

func TestSwitchVars(t *testing.T) {
	have := map[string]domain.Variable{
		"MYSQL_ROOT_PASSWORD": {Value: "s3cret"},
		"MYSQL_DATABASE":      {Value: "app"},
		"MYSQLPASSWORD":       {Value: "${{ MYSQL_ROOT_PASSWORD }}"},
		"MYSQLDATABASE":       {Value: "${{ MYSQL_DATABASE }}"},
		"MYSQLHOST":           {Value: "${{ KILD_PRIVATE_DOMAIN }}"},
	}
	want := map[string]string{
		"MARIADB_ROOT_PASSWORD": "${{ secret(32) }}",
		"MARIADB_DATABASE":      "app",
		"MARIADB_AUTO_UPGRADE":  "1",
		"MYSQLPASSWORD":         "${{ MARIADB_ROOT_PASSWORD }}",
		"MYSQLDATABASE":         "${{ MARIADB_DATABASE }}",
		"MYSQLHOST":             "${{ KILD_PRIVATE_DOMAIN }}",
	}
	got := map[string]string{}
	for k, v := range switchVars(have, want) {
		got[k] = *v
	}
	exp := map[string]string{"MARIADB_ROOT_PASSWORD": "${{ MYSQL_ROOT_PASSWORD }}", "MARIADB_DATABASE": "${{ MYSQL_DATABASE }}", "MARIADB_AUTO_UPGRADE": "1"}
	if a, b := mustJSON(got), mustJSON(exp); string(a) != string(b) {
		t.Errorf("switchVars = %s, want %s", a, b)
	}
}

func TestMetaPatchRemovesOldKeys(t *testing.T) {
	old := &templates.Meta{ID: "mysql", Engine: "mysql", Port: 3306, Backup: &templates.Backup{Dump: []string{"a"}, Restore: []string{"b"}}}
	got := metaPatch(old, &templates.Meta{ID: "mariadb", Engine: "mysql", Port: 3306})
	if got["id"] != "mariadb" || got["engine"] != "mysql" {
		t.Errorf("metaPatch = %v: want the new id and engine", got)
	}
	if v, ok := got["backup"]; !ok || v != nil {
		t.Errorf("metaPatch = %v: want backup removed (null), the old product's commands would fail", got)
	}
}

// The newer volume is kept after going back, so the next upgrade needs another name for its own.
func TestSwitchNamesTheVolume(t *testing.T) {
	doc := &domain.Document{Resources: map[string]*domain.Resource{
		"db": {Kind: domain.KindDatabase, Name: "db", Spec: json.RawMessage(`{"source":{"image":"postgres:16"}}`), Volumes: []domain.VolumeAttachment{{Volume: "v1", MountPath: "/data"}}},
		"v1": {Kind: domain.KindVolume, Name: "data"},
	}}
	step := func(from, to, img, next, suffix, want string) {
		t.Helper()
		if err := switchDocument(doc, pgupgrade.Switch{ResourceID: "db", FromVolume: from, ToVolume: to, FromImage: img, ToImage: next, Suffix: suffix}); err != nil {
			t.Fatal(err)
		}
		if r := doc.Resources["db"]; r.Volumes[0].Volume != to || specOf(r).imageRef() != next || doc.Resources[to].Name != want {
			t.Fatalf("%s on %s, a volume called %q instead of %q", specOf(r).imageRef(), r.Volumes[0].Volume, doc.Resources[to].Name, want)
		}
	}
	step("v1", "v2", "postgres:16", "postgres:17", "Postgres 17", "data (Postgres 17)")
	step("v2", "v1", "postgres:17", "postgres:16", "", "data")
	step("v1", "v3", "postgres:16", "postgres:17", "Postgres 17", "data (Postgres 17) 2")
	step("v3", "v4", "postgres:17", "postgres:18", "Postgres 18", "data (Postgres 18)")
	if err := switchDocument(doc, pgupgrade.Switch{ResourceID: "db", FromVolume: "v1", ToVolume: "v5", FromImage: "postgres:18", ToImage: "postgres:19", Suffix: "Postgres 19"}); !errors.Is(err, pgupgrade.ErrChanged) {
		t.Fatalf("it switched away from a volume that is not in use: %v", err)
	}
}
