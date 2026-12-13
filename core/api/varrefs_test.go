package api

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// testDoc: API (DATABASE_URL → DB), Worker, DB (postgres image), a shared variable.
func testDoc() *domain.Document {
	d := domain.NewDocument()
	d.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"DATABASE_URL": {Value: "${{ db.DATABASE_URL }}"},
		"HOST":         {Value: "${{ Web app.RAILWAY_PRIVATE_DOMAIN }}"},
	}}
	d.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "Web app"}
	d.Resources["res_db"] = &domain.Resource{Kind: domain.KindDatabase, Name: "Postgres", Hostname: "db",
		Variables: map[string]domain.Variable{"POSTGRES_PASSWORD": {SecretRef: "s1", Value: "${{ API.HOST }}"}},
		Spec:      json.RawMessage(`{"source":{"image":"docker.io/library/postgres:16"}}`)}
	d.SharedVariables = map[string]domain.Variable{"REGION": {Value: "eu"}}
	return d
}

func TestViewReferences(t *testing.T) {
	d := testDoc()
	vc := &viewCtx{doc: d}
	if got := vc.resource("res_api", d.Resources["res_api"]).References; !reflect.DeepEqual(got, []string{"res_db", "res_web"}) {
		t.Errorf("view references: %v", got)
	}
	if w := varWires(d); len(w) != 2 {
		t.Errorf("wires: %+v", w)
	}
}

func TestVariableCatalogShape(t *testing.T) {
	d := testDoc()
	d.Resources["res_web"].Spec = mustJSON(resourceSpec{URL: "https://example.com/x"})
	c := variableCatalog(&domain.Project{ID: "prj_1", Name: "p"}, &domain.Environment{ID: "env_1", Name: "production"}, d, "1.2.3")
	var names []string
	for _, r := range c.Resources {
		names = append(names, r.Name+"="+r.Ref)
	}
	if !reflect.DeepEqual(names, []string{"API=API", "Postgres=Postgres", "Web app=web-app"}) {
		t.Fatalf("resources %v", names)
	}
	db := c.Resources[1]
	if db.Keys[0].Name != "POSTGRES_PASSWORD" || !db.Keys[0].Sealed || db.Keys[0].Value != "" {
		t.Errorf("sealed key %+v", db.Keys[0])
	}
	if db.Keys[1].Kind != "export" || db.Keys[1].Name != "DATABASE_URL" || db.Keys[2].Name != "KILD" {
		t.Errorf("db keys %+v", db.Keys)
	}
	find := func(r CatalogResource, k string) *CatalogKey {
		for i := range r.Keys {
			if r.Keys[i].Name == k {
				return &r.Keys[i]
			}
		}
		return nil
	}
	if k := find(c.Resources[2], "KILD_PUBLIC_DOMAIN"); k == nil || k.Value != "example.com" || k.Alias != "RAILWAY_PUBLIC_DOMAIN" {
		t.Errorf("public domain %+v", k)
	}
	if k := find(db, "KILD_PUBLIC_DOMAIN"); k != nil {
		t.Error("public domain without URL")
	}
	if k := find(db, "KILD_VERSION"); k == nil || k.Value != "1.2.3" {
		t.Errorf("version %+v", k)
	}
	if len(c.Shared) != 1 || c.Shared[0].Kind != "shared" || len(c.Functions) != 2 {
		t.Errorf("shared/functions %+v %+v", c.Shared, c.Functions)
	}
}
