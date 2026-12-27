package egress

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// running answers which deployments run, and nothing else.
type running struct {
	store.Store
	list []*domain.Deployment
}

func (r running) ListDeployments(context.Context, store.DeploymentFilter, store.Page) (store.List[*domain.Deployment], error) {
	return store.List[*domain.Deployment]{Items: r.list}, nil
}

// What a virtual machine sends is counted too: its workload has the name of its resource, not of a deployment.
func TestOwnersKnowMachines(t *testing.T) {
	snap, err := json.Marshal(deploy.Snapshot{ProjectID: "prj_1", Resource: &domain.Resource{Kind: domain.KindVM}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{st: running{list: []*domain.Deployment{{ID: "dep_1", EnvironmentID: "env_1", ResourceID: "res_1", Snapshot: snap}}}}
	owners, err := s.owners(t.Context())
	if got, want := owners[deploymentOf(deploy.VMWorkload("res_1"))], (owner{"prj_1", "env_1", "res_1"}); err != nil || got != want {
		t.Errorf("%v %v, want %v", got, err, want)
	}
}

func TestSummarise(t *testing.T) {
	h := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	rows := []domain.EgressUsage{
		{EnvironmentID: "env_a", ResourceID: "res_web", Hour: h, TxBytes: 10, RxBytes: 1},
		{EnvironmentID: "env_a", ResourceID: "res_api", Hour: h, TxBytes: 30, RxBytes: 3},
		{EnvironmentID: "env_b", ResourceID: "res_api", Hour: h.Add(time.Hour), TxBytes: 5, RxBytes: 5},
	}
	u := Summarise(rows, h, "", false)
	if u.TxBytes != 45 || u.RxBytes != 9 || len(u.Hours) != 2 || u.Hours[0].TxBytes != 40 || len(u.Rows) != 0 {
		t.Fatalf("totals: %+v", u)
	}
	if len(u.Services) != 3 || u.Services[0].ResourceID != "res_api" || u.Services[0].EnvironmentID != "env_a" {
		t.Errorf("services not most bytes first: %+v", u.Services)
	}
	if one := Summarise(rows, h, "env_b", true); one.TxBytes != 5 || len(one.Services) != 1 || len(one.Rows) != 1 {
		t.Errorf("one environment: %+v", one)
	}
}
