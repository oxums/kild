package deploy_test

import (
	"reflect"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

func TestStartOrder(t *testing.T) {
	doc := &domain.Document{Resources: map[string]*domain.Resource{
		"db":     {},
		"cache":  {},
		"api":    {DependsOn: []domain.Dependency{{Service: "db"}, {Service: "cache", Condition: domain.DependStarted}}},
		"web":    {DependsOn: []domain.Dependency{{Service: "api"}}},
		"worker": {DependsOn: []domain.Dependency{{Service: "db"}, {Service: "gone"}}},
	}}
	ids := []string{"web", "worker", "api", "db", "cache"}
	want := [][]string{{"cache", "db"}, {"api", "worker"}, {"web"}}
	if got := deploy.StartOrder(doc, ids); !reflect.DeepEqual(got, want) {
		t.Fatalf("start order %v, want %v", got, want)
	}
	if got := deploy.StopOrder(doc, ids); !reflect.DeepEqual(got, [][]string{{"web"}, {"api", "worker"}, {"cache", "db"}}) {
		t.Fatalf("stop order %v", got)
	}
	// Only the ids asked for: web alone is one wave.
	if got := deploy.StartOrder(doc, []string{"web"}); !reflect.DeepEqual(got, [][]string{{"web"}}) {
		t.Fatalf("subset %v", got)
	}
	// A cycle (refused when staged) still starts everything, last.
	doc.Resources["db"].DependsOn = []domain.Dependency{{Service: "web"}}
	if got := deploy.StartOrder(doc, ids); !reflect.DeepEqual(got, [][]string{{"cache"}, {"api", "db", "web", "worker"}}) {
		t.Fatalf("with a cycle %v, want cache, then the rest together", got)
	}
	if cyc := domain.DependencyCycle(doc); len(cyc) < 2 || cyc[0] != cyc[len(cyc)-1] {
		t.Fatalf("DependencyCycle = %v, want a closed loop", cyc)
	}
}
