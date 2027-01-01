package api

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// Every field's own default must pass validation: a new service is staged with them.
func TestConfigDefaultsValidate(t *testing.T) {
	for _, k := range []domain.ResourceKind{domain.KindService, domain.KindDatabase, domain.KindBucket, domain.KindVolume} {
		var s struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(configSchemaFor(k), &s); err != nil {
			t.Fatal(err)
		}
		cfg := map[string]any{}
		for name, p := range s.Properties {
			if p.Default != nil {
				cfg[name] = p.Default
			}
		}
		if err := checkConfig(k, cfg); err != nil {
			t.Errorf("%s defaults refused: %v", k, err)
		}
	}
}
