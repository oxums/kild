package monitors

import (
	"encoding/json"
	"testing"
)

// enabled and notify default to true only when left out: an explicit false stays false.
func TestMonitorBoolDefaults(t *testing.T) {
	var m Monitor
	if err := json.Unmarshal([]byte(`{"name":"x"}`), &m); err != nil || !m.Enabled || !m.Notify {
		t.Fatalf("left out: %+v %v", m, err)
	}
	m = Monitor{}
	if err := json.Unmarshal([]byte(`{"enabled":false,"notify":false}`), &m); err != nil || m.Enabled || m.Notify {
		t.Fatalf("explicit false: %+v %v", m, err)
	}
}
