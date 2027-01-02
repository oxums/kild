package coding

import (
	"context"
	"encoding/json"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/store"
)

// A GPU for a dev box (D381), when its devcontainer.json asks for one
// (hostRequirements.gpu, https://containers.dev/implementors/json_reference/).
// Whoever can push to the repository writes that file, so it is a wish and
// nothing more: the project has to be allowed to use GPUs (gpu.allowed), a card
// has to be free, and the quota has to have room, each time it starts.

// What hostRequirements.gpu says.
const (
	gpuRequired = "required"
	gpuOptional = "optional"
)

// giveGPU decides whether the next sandbox of r gets a GPU, and says why it does
// not get the one that dc asks for. save stores r before anybody else is counted.
func (d *Devboxes) giveGPU(ctx context.Context, env DevEnv, r *devRecord, dc *Devcontainer, save func() error) (why string) {
	had := r.GPU
	r.GPU, r.Card = false, gpu.Request{}
	switch {
	case dc == nil || dc.GPU == "":
		return ""
	case r.OwnerID == "":
		return "a prebuild is saved with its memory, and what is in a GPU's memory cannot be saved"
	case d.GPU == nil:
		return "this server has none for dev boxes"
	}
	d.quota.Lock()
	defer d.quota.Unlock()
	card, err := d.GPU(ctx, env, r.Node, r.SandboxID, had)
	if err != nil {
		return err.Error()
	}
	r.GPU, r.Card = true, card
	if err := save(); err != nil {
		r.GPU, r.Card = false, gpu.Request{}
		return err.Error()
	}
	return ""
}

// hasGPU reports whether the dev box counts as having a GPU. Whatever ended its
// sandbox also ended that: it asks anew when it starts again.
func (r *devRecord) hasGPU() bool {
	return r.GPU && (r.running() || r.State == DevSetupFailed) // after a failed setup its sandbox goes on
}

// DevboxGPUs counts the GPUs of the dev boxes of projects, for their quotas.
func DevboxGPUs(ctx context.Context, ops store.Ops, projects []string) (map[string]float64, error) {
	out := map[string]float64{}
	for page := (store.Page{Limit: 500}); ; {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindDevbox, Scope: string(config.ScopeProject), ScopeIDs: projects}, page)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			var r devRecord
			if json.Unmarshal(rec.Data, &r) == nil && r.hasGPU() {
				out[r.ProjectID]++
			}
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}
