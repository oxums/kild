package templates

// GPUs in a template (D381): x-kild.gpu, and Compose's own ways to ask for one.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// GPUExt is x-kild.gpu: what each replica gets for itself. Text, since an input may fill it in.
type GPUExt struct {
	Count  string `yaml:"count" json:"count,omitempty" doc:"How many GPUs each replica gets. Empty: 1."`
	Vendor string `yaml:"vendor" json:"vendor,omitempty" doc:"nvidia, amd or intel. Empty: any."`
	Model  string `yaml:"model" json:"model,omitempty" doc:"A model, such as RTX 4090. Empty: any."`
	When   string `yaml:"when" json:"when,omitempty" doc:"Only when this condition holds."`
}

// GPURequest is a service's config.gpu, as core/gpu reads it. Not its type: the command line program reads
// templates too, and core/gpu is the server's (scripts/check-usercli.sh).
type GPURequest struct {
	Count  int    `json:"count,omitempty"`
	Vendor string `json:"vendor,omitempty"` // "": any
	Model  string `json:"model,omitempty"`  // "": any
}

var gpuVendors = []string{"nvidia", "amd", "intel"}

func (x *GPUExt) request(key string) (*GPURequest, error) {
	q := GPURequest{Count: 1, Vendor: strings.ToLower(strings.TrimSpace(x.Vendor)), Model: strings.TrimSpace(x.Model)}
	if c := strings.TrimSpace(x.Count); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("services.%s.x-kild.gpu.count %q: write how many GPUs each replica gets, such as 1", key, c)
		}
		q.Count = n
	}
	if q.Vendor != "" && !slices.Contains(gpuVendors, q.Vendor) {
		return nil, fmt.Errorf("services.%s.x-kild.gpu.vendor %q: use nvidia, amd or intel, or leave it out", key, x.Vendor)
	}
	if q.Count == 0 {
		return nil, nil
	}
	return &q, nil
}

// composeDevices is Compose's gpus: ("all", a number or a list) and its
// deploy.resources.reservations.devices. What cannot be read asks for nothing:
// Kild took such files before it knew of GPUs.
type composeDevices []composeDevice

type composeDevice struct {
	Driver string   `yaml:"driver"`
	Count  string   `yaml:"count"` // a number or all
	IDs    []string `yaml:"device_ids"`
	Caps   []string `yaml:"capabilities"`
}

func (c *composeDevices) UnmarshalYAML(n *yaml.Node) error {
	var l []composeDevice
	if n.Kind == yaml.ScalarNode {
		l = []composeDevice{{Count: n.Value}}
	} else if n.Decode(&l) != nil {
		l = nil
	}
	*c = l
	return nil
}

// composeGPU is what a Compose service asks for with gpus:, a reserved device,
// runtime: nvidia, or the two device files that AMD's programs need. all: it
// wants every GPU of the machine, which a service cannot have.
func composeGPU(gpus, reserved composeDevices, runtime string, devices []string) (q *GPURequest, all bool) {
	for i, d := range slices.Concat(gpus, reserved) {
		vendor := ""
		for _, s := range append([]string{d.Driver}, d.IDs...) { // the CDI driver names the maker in its ids: nvidia.com/gpu=0
			if v, _, _ := strings.Cut(strings.ToLower(s), "."); vendor == "" && slices.Contains(gpuVendors, v) {
				vendor = v
			}
		}
		if i >= len(gpus) && vendor == "" && !slices.Contains(d.Caps, "gpu") {
			continue // a reserved device of another kind, such as a TPU
		}
		n, err := strconv.Atoi(d.Count)
		switch {
		case err == nil && n <= 0:
			continue
		case err != nil && len(d.IDs) > 0:
			n = len(d.IDs)
		case err != nil: // all, which is also what no count means
			n, all = 1, true
		}
		if q == nil {
			q = &GPURequest{}
		}
		q.Count += n
		if q.Vendor == "" {
			q.Vendor = vendor
		}
	}
	switch {
	case q != nil:
	case runtime == "nvidia":
		return &GPURequest{Count: 1, Vendor: "nvidia"}, true
	case slices.ContainsFunc(devices, func(d string) bool { return strings.HasPrefix(d, "/dev/kfd") }):
		return &GPURequest{Count: 1, Vendor: "amd"}, true
	}
	return q, all
}

// gpuNode is x-kild.gpu of a service with the setting v, nil when it asks for none.
func gpuNode(v any) *yaml.Node {
	m, _ := v.(map[string]any)
	count := int(num(m["count"]))
	if count <= 0 {
		return nil
	}
	n := mapping("count", intNode(count))
	for _, k := range []string{"vendor", "model"} {
		if s, _ := m[k].(string); s != "" {
			add(n, k, lit(s))
		}
	}
	return n
}
