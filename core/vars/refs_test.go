package vars

import (
	"encoding/json"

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
