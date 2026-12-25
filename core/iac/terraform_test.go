package iac

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// The file is also read by the provider's tests (sdk/terraform), which check
// that it has every attribute named here.
const tfGolden = "testdata/project.tf"

func TestTerraformExport(t *testing.T) {
	doc := oneDoc()
	doc.Resources["res_05"] = &domain.Resource{Kind: domain.KindService, Name: "api", Icon: domain.Icon{Kind: "emoji", Value: "🚀"},
		Spec:            json.RawMessage(`{"source":{"repo":"acme/api","branch":"main"},"config":{"replicas":2,"watchPaths":["api/**"],"domains":[{"kind":"custom","host":"shop.example.com","targetPort":8080}]}}`),
		SharedVariables: []string{"LOG_LEVEL"}, Bindings: map[string]string{"volumeDriver": "dir"},
		Variables: map[string]domain.Variable{"DB": {Value: "${{ db.DATABASE_URL }}"}, "WEB": {Value: "${{ Web.A }}"}, "ODD": {Value: "a \"b\" \\ $${x} %{ if } 100%\nend", Scope: "build"}},
		Files:     []domain.FileMount{{ID: "file_2", Path: "/etc/tls.key", Content: "sealed", Sealed: true}, {ID: "file_3", Path: "/etc/a", Content: "x\ny\n"}}}
	doc.Resources["res_01"].Variables["API"] = domain.Variable{Value: "${{ api.DB }}"} // api names web, too
	doc.Resources["res_06"] = &domain.Resource{Kind: domain.KindSandbox, Name: "box"}
	kinds := map[string]json.RawMessage{"service": json.RawMessage(`{"properties":{"replicas":{"type":"integer"},"watchPaths":{"type":"array","items":{"type":"string"}},"domains":{"type":"array","items":{"type":"object"}}}}`), "database": json.RawMessage(`"service"`)}
	in := TerraformProject{ID: "prj_1", Name: "Shop", URL: "https://kild.example.com", Kinds: kinds, First: "production", Environments: []TerraformEnvironment{
		{ID: "env_1", Name: "production", Protected: true, Body: Export(doc), Waits: map[string][]string{"web": {"db"}}}, {ID: "env_2", Name: "staging", Protected: true, Body: Export(oneDoc())}}}
	got := string(Terraform(in))
	for _, want := range []string{
		`"$${{ db.DATABASE_URL }}"`, `a \"b\" \\ \u0024$${x} %%{ if } 100%\nend`, `watch_paths`, `depends_on = [kild_database.db`, "secrets = {\n    FILE_ETC_TLS_KEY = null\n",
		`id = "env_1/api"`, "kild_volume.data.key", "kild_shared_variable.log_level.name", "sandbox box", `resource "kild_service" "staging_web"`, "kild_environment.staging.id",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("it does not have %s", want)
		}
	}
	if strings.Contains(got, "sealed") || strings.Contains(got, `"dir"`) {
		t.Error("it has what does not belong into it")
	}
	api, web, _ := strings.Cut(got[strings.Index(got, `resource "kild_service" "api"`):], `resource "kild_service" "web"`)
	web, _, _ = strings.Cut(web, "\n}\n")
	if !strings.Contains(api, "kild_service.web]") || strings.Contains(web, "kild_service.api") {
		t.Errorf("a circle, or no order at all:\n%s\n%s", api, web)
	}
	if os.Getenv("KILD_UPDATE_TERRAFORM") == "1" {
		_ = os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(tfGolden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(tfGolden); err != nil || strings.ReplaceAll(string(b), "\r\n", "\n") != got {
		t.Errorf("%s is out of date: run KILD_UPDATE_TERRAFORM=1 go test ./core/iac -run TestTerraformExport (%v)\n%s", tfGolden, err, got)
	}
}

// Without the first environment the file says nothing about the project: a
// kild_project that is silent about protection takes it off production.
func TestTerraformExportWithoutTheFirst(t *testing.T) {
	got := string(Terraform(TerraformProject{ID: "prj_1", Name: "Shop", URL: "https://kild.example.com", First: "production", Environments: []TerraformEnvironment{
		{ID: "env_2", Name: "staging", Body: Export(oneDoc())}}}))
	if strings.Contains(got, "kild_project") || strings.Contains(got, "production") || !strings.Contains(got, "  project = \"prj_1\"\n  name    = \"staging\"\n") || !strings.Contains(got, "\n# The project itself is not in here") {
		t.Error(got)
	}
}

// Many services that all name each other are written in no time.
func TestTerraformExportDense(t *testing.T) {
	doc := domain.NewDocument()
	for i := range 60 {
		r := &domain.Resource{Kind: domain.KindService, Name: fmt.Sprintf("s%d", i), Variables: map[string]domain.Variable{}}
		for j := range 60 {
			r.Variables[fmt.Sprintf("V%d", j)] = domain.Variable{Value: fmt.Sprintf("${{ s%d.PORT }}", j)}
		}
		doc.Resources[fmt.Sprintf("res_%02d", i)] = r
	}
	start := time.Now()
	Terraform(TerraformProject{Name: "p", First: "e", Environments: []TerraformEnvironment{{ID: "env_1", Name: "e", Body: Export(doc)}}})
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
}
