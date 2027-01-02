package coding

import (
	"context"
	"errors"
	"testing"

	"github.com/lu2000luk/kild/core/gpu"
)

// The project may have one GPU. A dev box that has it stops, another one gets it
// meanwhile, and the first one starts again: it goes without.
func TestStoppedDevBoxAndGPUQuota(t *testing.T) {
	w := newDevWorld(t)
	w.boxes.noPause = true // nothing with a GPU can be saved
	w.config("web", `{"image": "x", "hostRequirements": {"gpu": "optional"}}`)
	count := func() float64 {
		n, err := DevboxGPUs(w.ctx, w.st, []string{w.env.ProjectID})
		must(t, err)
		return n[w.env.ProjectID]
	}
	w.d.GPU = func(_ context.Context, _ DevEnv, _, _ string, had bool) (gpu.Request, error) { // as core/api asks the quota
		if !had && count() >= 1 {
			return gpu.Request{}, errors.New("GPUs quota exceeded")
		}
		return gpu.Request{Count: 1}, nil
	}
	a := w.wait(w.create("usr_a", DevboxCreate{}).ID, DevRunning)
	if !a.GPU {
		t.Fatalf("the first one has no GPU: %+v", a)
	}
	_, err := w.d.Stop(w.ctx, w.env, a.ID)
	must(t, err)
	b := w.wait(w.create("usr_b", DevboxCreate{}).ID, DevRunning)
	if !b.GPU {
		t.Fatalf("the first one stopped, and the second one has no GPU: %+v", b)
	}
	_, err = w.d.Start(w.ctx, w.env, a.ID)
	must(t, err)
	if a = w.wait(a.ID, DevRunning); a.GPU || count() != 1 {
		t.Fatalf("%v GPUs where the quota is one: %+v", count(), a)
	}
}
