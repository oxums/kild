package deploy

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestParseKillAt(t *testing.T) {
	const lim = 1 << 30
	for in, want := range map[string]uint64{"+25%": 1342177280, "+100%": 2 << 30, "1.5GiB": 1610612736, "1536MiB": 1610612736, "2g": 2 << 30, "1000000": 1000000} {
		if got, err := ParseKillAt(in, lim); err != nil || got != want {
			t.Errorf("ParseKillAt(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "lots", "+0%", "+2000%", "25%", "-1GiB"} {
		if _, err := ParseKillAt(bad, lim); err == nil {
			t.Errorf("ParseKillAt(%q) accepted", bad)
		}
	}
}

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

func TestWithoutReloadable(t *testing.T) {
	r := func(content, on string) *domain.Resource {
		return &domain.Resource{Files: []domain.FileMount{{ID: "f1", Path: "/x", Content: content, OnChange: on}}}
	}
	if string(withoutReloadable(r("1", "signal"))) != string(withoutReloadable(r("2", "signal"))) {
		t.Error("reloadable content changes count as a resource change")
	}
	if string(withoutReloadable(r("1", ""))) == string(withoutReloadable(r("2", ""))) {
		t.Error("a redeploy-on-change file's content was ignored")
	}
}
