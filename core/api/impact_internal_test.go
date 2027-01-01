package api

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// Every config setting of every kind declares its impact (D74).
func TestEveryConfigSettingHasAnImpact(t *testing.T) {
	for _, k := range []domain.ResourceKind{domain.KindService, domain.KindDatabase, domain.KindBucket, domain.KindVolume} {
		var s struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(configSchemaFor(k), &s); err != nil {
			t.Fatal(err)
		}
		for name, p := range s.Properties {
			switch p["x-kild-impact"] {
			case "none", "restart", "deploy":
			default:
				t.Errorf("%s.%s: x-kild-impact is %v, want none, restart or deploy", k, name, p["x-kild-impact"])
			}
		}
	}
}
