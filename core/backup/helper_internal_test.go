package backup

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// The helper of a restore in a cluster runs as the service whose files it writes (D365).
func TestRunsAs(t *testing.T) {
	db := &domain.Resource{Kind: domain.KindDatabase, Spec: json.RawMessage(`{"config":{"runAsUser":" 999 "}}`), Volumes: []domain.VolumeAttachment{{Volume: "vol"}}}
	vol := &domain.Resource{Kind: domain.KindVolume}
	doc := &domain.Document{Resources: map[string]*domain.Resource{"db": db, "vol": vol, "web": {Kind: domain.KindService}, "alone": vol}}
	for id, want := range map[string]string{"db": "999", "vol": "999", "web": "", "alone": ""} {
		if got := runsAs(&target{doc: doc, resID: id, res: doc.Resources[id]}); got != want {
			t.Errorf("%s runs as %q, want %q", id, got, want)
		}
	}
}
