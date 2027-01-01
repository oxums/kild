package deploy

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestDeployDiffSharedFiles(t *testing.T) {
	doc := func(content string) *domain.Document {
		return &domain.Document{
			SharedFiles: map[string]domain.SharedFile{"ca.pem": {Content: content}},
			Resources: map[string]*domain.Resource{
				"a": {Name: "api", Files: []domain.FileMount{{ID: "f1", Path: "/etc/ca.pem", Shared: "ca.pem"}}},
				"b": {Name: "web", Files: []domain.FileMount{{ID: "f1", Path: "/ca.pem", Shared: "ca.pem"}}},
				"c": {Name: "db"},
			},
		}
	}
	if d := DeployDiff(doc("x"), doc("x")); len(d.Resources) != 0 {
		t.Errorf("no change redeploys %+v", d.Resources)
	}
	d := DeployDiff(doc("x"), doc("y"))
	if len(d.Resources) != 2 || d.Resources[0].ID != "a" || d.Resources[1].ID != "b" {
		t.Errorf("a shared file edit redeploys %+v, want api and web", d.Resources)
	}
}
