package gpu

import (
	"slices"
	"strings"
	"testing"
)

// Neither an image nor a service gets a card by asking a maker's toolkit for it.
func TestVisibleDevicesIgnored(t *testing.T) {
	got := CleanEnv([]string{"PATH=/bin", "NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_DRIVER_CAPABILITIES=all", "NVIDIA_CTK_LIBCUDA_DIR=/x", "NVIDIA_VISIBLE_DEVICES=0", "NVIDIA_GPU_MEMORY_LIMIT=bad"})
	if want := []string{"PATH=/bin", "NVIDIA_DRIVER_CAPABILITIES=all", "NVIDIA_VISIBLE_DEVICES=void"}; !slices.Equal(got, want) {
		t.Errorf("the variables are %q, want %q", got, want)
	}
	if plain := []string{"PATH=/bin", "NVIDIA_REQUIRE_CUDA=cuda>=12.0"}; !slices.Equal(CleanEnv(plain), plain) {
		t.Errorf("a container that asked for nothing was changed: %q", CleanEnv(plain))
	}
	for image, want := range map[string][]string{
		"NVIDIA_VISIBLE_DEVICES=all":             {"NVIDIA_VISIBLE_DEVICES=void"},
		"NVIDIA_VISIBLE_DEVICES=":                {"NVIDIA_VISIBLE_DEVICES=void"},
		"CUDA_VERSION=9.0.176":                   {"NVIDIA_VISIBLE_DEVICES=void"}, // from before that variable: it gets every card
		"DOCKER_RESOURCE_GPU=all":                {"DOCKER_RESOURCE_GPU=void"},
		"AMD_VISIBLE_DEVICES=all":                {"AMD_VISIBLE_DEVICES=void"},
		"CUDA_VERSION=13.0 NVIDIA_IMEX_CHANNELS": {"NVIDIA_VISIBLE_DEVICES=void", "NVIDIA_IMEX_CHANNELS=void"},
		"PATH=/bin CUDA_HOME=/usr/local/cuda":    nil,
	} {
		env := strings.Fields(image)
		if got := Void(env); !slices.Equal(got, want) {
			t.Errorf("an image with %q gets %q, want %q", image, got, want)
		}
		if clean := CleanEnv(env); slices.Contains(clean, "NVIDIA_VISIBLE_DEVICES=void") != (want != nil) || strings.Contains(strings.Join(clean, " "), "=all") {
			t.Errorf("the variables %q become %q", image, clean)
		}
	}
	if got := Ignored(map[string]string{"A": "1", "NVIDIA_VISIBLE_DEVICES": "all", "NVIDIA_MIG_CONFIG_DEVICES": "all"}); !slices.Equal(got, []string{"NVIDIA_MIG_CONFIG_DEVICES", "NVIDIA_VISIBLE_DEVICES"}) {
		t.Errorf("a service is told about %q", got)
	}
}

// A container has device nodes, whatever the cards behind them are called by now.
func TestReaches(t *testing.T) {
	card := Device{UUID: "GPU-1", Nodes: []string{"/dev/nvidia0", "/dev/dri/renderD128"}}
	part := func(uuid, right string) Device {
		return Device{UUID: uuid, Nodes: []string{"/dev/nvidia0", "/dev/nvidia-caps/nvidia-cap12", "/dev/nvidia-caps/nvidia-cap" + right}}
	}
	amd := Device{UUID: "GPU-7", Nodes: []string{"/dev/dri/renderD128"}}
	for name, c := range map[string]struct {
		has, other Device
		want       bool
	}{
		"another maker's card has its old number": {amd, card, true},
		"another maker's card":                    {amd, Device{UUID: "GPU-2", Nodes: []string{"/dev/nvidia1", "/dev/dri/renderD129"}}, false},
		"its own":                                 {card, card, true},
		"its own, gone":                           {card, Device{UUID: "GPU-1"}, true},
		"another one":                             {card, Device{UUID: "GPU-2", Nodes: []string{"/dev/nvidia1", "/dev/dri/renderD129"}}, false},
		"another one, gone":                       {card, Device{UUID: "GPU-2"}, false},
		"the cards were numbered anew":            {card, Device{UUID: "GPU-2", Nodes: []string{"/dev/nvidia0"}}, true},
		"the card was split":                      {card, part("MIG-a", "13"), true},
		"the card was put together":               {part("MIG-a", "13"), card, true},
		"another part":                            {part("MIG-a", "13"), part("MIG-b", "14"), false},
		"the part was made again":                 {part("MIG-a", "13"), part("MIG-c", "13"), true},
		"a part of a card further down":           {part("MIG-a", "13"), Device{UUID: "MIG-d", Nodes: []string{"/dev/nvidia1", "/dev/nvidia-caps/nvidia-cap147", "/dev/nvidia-caps/nvidia-cap148"}}, false},
	} {
		if got := (claim{GPUs: []string{c.has.UUID}, Nodes: c.has.Nodes}).reaches(c.other); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// What a container can open is read from what it was made with, whoever's cards it has.
func TestReadSpec(t *testing.T) {
	var c Container
	err := c.ReadSpec([]byte(`{"ociVersion":"1.2.0","mounts":[{"destination":"/dev","type":"tmpfs","source":"tmpfs"},{"destination":"/dev/dri/renderD128","type":"bind","source":"/dev/kild-gpus/226-128","options":["bind"]},{"destination":"/x","source":"/dev/kild-gpus-of-mine/1"}],"linux":{"cgroupsPath":"/kild/k-1","devices":[{"path":"/dev/nvidia0","type":"c","major":195,"minor":0}]}}`))
	if want := []string{"/dev/nvidia0", "/dev/dri/renderD128"}; err != nil || !slices.Equal(c.Nodes, want) || c.Cgroup != "/kild/k-1" {
		t.Errorf("it is %+v, %v, with the devices %q wanted", c, err, want)
	}
	if err := c.ReadSpec(nil); err == nil {
		t.Error("a container without a spec has no devices")
	}
}

func TestSettings(t *testing.T) {
	for set, want := range map[string]string{"": MinToolkit, "1.17.8": MinToolkit, "1.20.3": "1.20.3"} {
		if got := (Settings{GPUMinToolkit: set}).minToolkit(); got != want {
			t.Errorf("gpuMinToolkit %q: %s counts, want %s", set, got, want)
		}
	}
	if s := (Settings{}); s.Timeout() == 0 || s.refresh() == 0 || s.TestImage() == "" { // a config from before this
		t.Error("a config without the settings has no defaults")
	}
}
