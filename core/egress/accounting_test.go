package egress

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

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
