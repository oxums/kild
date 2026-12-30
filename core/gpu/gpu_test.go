package gpu

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

func gib(n float64) uint64 { return uint64(n * (1 << 30)) }

// What people write finds the card, and never a neighbour of it.
func TestModelNames(t *testing.T) {
	ti, super := Device{Model: "GeForce RTX 4070 Ti", Memory: gib(12)}, Device{Model: "GeForce RTX 4070 SUPER", Memory: gib(12)}
	small, big := Device{Model: "GeForce RTX 3060", Memory: gib(8)}, Device{Model: "GeForce RTX 3060", Memory: gib(12)}
	ecc := Device{Model: "RTX A6000", Memory: gib(47.5)} // sold as 48 GB
	part := Device{UUID: "MIG-1", Model: "A100-SXM4-40GB MIG 1g.5gb", Memory: gib(5)}
	xtx, mi, arc := Device{Model: "Radeon RX 7900 XTX", Memory: gib(24)}, Device{Model: "Instinct MI300X", Memory: gib(192)}, Device{Model: "Arc A770"}
	builtin := Device{Model: "UHD Graphics 770", Builtin: true}
	for _, c := range []struct {
		d    Device
		ask  string
		want bool
	}{
		{ti, "", true}, {ti, "RTX 4070 Ti", true}, {ti, "nvidia geforce rtx 4070ti", true}, {ti, "rtx-4070-ti", true}, {ti, "RTX 4070", false}, {super, "RTX 4070", false}, {ti, "RTX 4070 SUPER", false},
		{small, "RTX 3060", true}, {big, "RTX 3060 12 GB", true}, {small, "RTX 3060 12 GB", false}, {small, "rtx 3060 8g", true}, {big, "RTX 3060 (12 GB)", false},
		{ecc, "A6000", false}, {ecc, "RTX A6000 48GB", true}, {ecc, "RTX A6000 40 GB", false},
		{part, "", false}, {part, "A100-SXM4-40GB MIG 1g.5gb", true}, {part, "A100-SXM4-40GB", false},
		{xtx, "", true}, {xtx, "RX 7900 XTX", true}, {xtx, "AMD Radeon RX 7900 XTX", true}, {xtx, "rx7900xtx 24 GB", true}, {xtx, "RX 7900 XT", false}, {mi, "MI300X", true}, {mi, "MI300", false},
		{arc, "A770", true}, {arc, "Intel Arc A770", true}, {arc, "A750", false}, {builtin, "", false}, {builtin, "Intel UHD Graphics 770", true},
	} {
		if got := c.d.Is(c.ask); got != c.want {
			t.Errorf("%s is %q: %v, want %v", c.d, c.ask, got, c.want)
		}
	}
	// What Kild shows is what one may write.
	for _, d := range []Device{ti, small, big, ecc, part, xtx, mi, arc, builtin} {
		if show := strings.NewReplacer("(", "", ")", "").Replace(d.String()); !d.Is(show) {
			t.Errorf("%q does not find %s", show, d)
		}
	}
}

func TestChoose(t *testing.T) {
	devices := []Device{{UUID: "GPU-1", Model: "RTX 1", Memory: gib(8)}, {UUID: "GPU-2", Model: "RTX 1", Memory: gib(8), Reason: "it is broken"}, {UUID: "GPU-3", Model: "RTX 2", Memory: gib(16)}, {UUID: "MIG-4", Model: "A100 MIG 1g.5gb", Memory: gib(5)}}
	for i := range devices {
		devices[i].Vendor = "nvidia"
	}
	for _, c := range []struct {
		r    Request
		held []string
		want string // the devices, or part of the error
	}{
		{Request{Count: 1}, nil, "GPU-1"},
		{Request{Count: 1}, []string{"GPU-1"}, "GPU-3"},
		{Request{Count: 2}, nil, "GPU-1 GPU-3"},
		{Request{Count: 1, Model: "rtx 2"}, nil, "GPU-3"},
		{Request{Count: 1, Model: "A100 MIG 1g.5gb", Vendor: "NVIDIA"}, nil, "MIG-4"},
		{Request{Count: 1, Model: "RTX 1"}, []string{"GPU-1"}, "0 of 2 here can be given to it: 1 in use by other services; 1 cannot be used: it is broken"},
		{Request{Count: 3}, nil, "2 of 3 here"},
		{Request{Count: 1, Model: "RTX 9"}, nil, "It has: RTX 1 (8 GB), RTX 2 (16 GB), A100 MIG 1g.5gb (5 GB)"},
		{Request{Count: 1, Vendor: "amd"}, nil, "asks for 1 GPU (amd), and this machine has none. It has: RTX 1"},
	} {
		held := map[string]bool{}
		for _, id := range c.held {
			held[id] = true
		}
		got, err := Choose(devices, held, c.r)
		if err != nil {
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("%+v: %v, want %q", c.r, err, c.want)
			}
			continue
		}
		var ids []string
		for _, d := range got {
			ids = append(ids, d.UUID)
		}
		if strings.Join(ids, " ") != c.want {
			t.Errorf("%+v got %v, want %s", c.r, ids, c.want)
		}
	}
	if _, err := Choose(nil, nil, Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "has no GPU") {
		t.Errorf("a machine without cards: %v", err)
	}
	if r := RequestOf(&containerv1.Resources{Gpus: 2, GpuRequest: &containerv1.GpuRequest{Vendor: "nvidia", Model: " RTX 1 "}}); r != (Request{Count: 2, Vendor: "nvidia", Model: "RTX 1"}) {
		t.Errorf("the request read is %+v", r)
	}
}

// A program is made for the cards of one maker, so with two of them nobody
// guesses. Graphics that are part of the processor are nobody's by chance.
func TestTwoVendors(t *testing.T) {
	rtx, rx := Device{Vendor: "nvidia", UUID: "GPU-1", Model: "RTX 1"}, Device{Vendor: "amd", UUID: "GPU-2", Model: "RX 1"}
	uhd, broken := Device{Vendor: "intel", UUID: "0000:00:02.0", Model: "UHD 1", Builtin: true}, Device{Vendor: "amd", UUID: "GPU-3", Model: "RX 2", Reason: "it is broken"}
	for name, c := range map[string]struct {
		has  []Device
		r    Request
		held string
		want string
	}{
		"two makers":              {[]Device{rtx, rx, uhd}, Request{Count: 1}, "", "more than one maker: nvidia, amd"},
		"also when one is in use": {[]Device{rtx, rx}, Request{Count: 1}, "GPU-1", "more than one maker"},
		"by maker":                {[]Device{rtx, rx, uhd}, Request{Count: 1, Vendor: "AMD"}, "", "GPU-2"},
		"by model":                {[]Device{rtx, rx, uhd}, Request{Count: 1, Model: "RX 1"}, "", "GPU-2"},
		"one of them is broken":   {[]Device{rtx, broken}, Request{Count: 1}, "", "GPU-1"},
		"beside built-in ones":    {[]Device{uhd, rx}, Request{Count: 1}, "", "GPU-2"},
		"built-in, by name":       {[]Device{uhd, rx}, Request{Count: 1, Model: "UHD 1"}, "", "0000:00:02.0"},
		"only built-in":           {[]Device{uhd}, Request{Count: 1}, "", "only has UHD 1. A part of a card, and graphics that are built into a processor"},
	} {
		got, err := Choose(c.has, map[string]bool{c.held: true}, c.r)
		said := fmt.Sprint(err)
		if err == nil {
			said = got[0].UUID
		}
		if !strings.Contains(said, c.want) {
			t.Errorf("%s: %q, want %q", name, said, c.want)
		}
	}
}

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

// A split card is not listed itself, its parts are, each by its own name.
func TestMIGListed(t *testing.T) {
	driver, cards := parseCards("GPU-aaaa, NVIDIA A100-SXM4-40GB, 40960, 580.65.06, Enabled, 00000000:07:00.0\nGPU-bbbb, NVIDIA H100 PCIe, 81559, 580.65.06, Disabled, 00010000:0A:00.0\n")
	if len(cards) != 2 || !cards[0].split || cards[1].split || cards[1].String() != "H100 PCIe (80 GB)" || driver != "580.65.06" || address(cards[0].bus) != "0000:07:00.0" || address(cards[1].bus) != "10000:0a:00.0" {
		t.Fatalf("the cards are %+v, their driver %s", cards, driver)
	}
	parts := parseParts("GPU 0: NVIDIA A100-SXM4-40GB (UUID: GPU-aaaa)\n  MIG 1g.5gb      Device  0: (UUID: MIG-c6d4f1ef-42e4-5de3-91c7-45d71c87eb3f)\n"+
		"  MIG 3g.20gb     Device  1: (UUID: MIG-2)\n  MIG 1g.10gb+me  Device  2: (UUID: MIG-3)\nGPU 1: NVIDIA H100 PCIe (UUID: GPU-bbbb)\n", "", "", map[string]card{"GPU-aaaa": cards[0]})
	want := []Device{{UUID: "MIG-c6d4f1ef-42e4-5de3-91c7-45d71c87eb3f", Model: "A100-SXM4-40GB MIG 1g.5gb", Memory: gib(5)},
		{UUID: "MIG-2", Model: "A100-SXM4-40GB MIG 3g.20gb", Memory: gib(20)}, {UUID: "MIG-3", Model: "A100-SXM4-40GB MIG 1g.10gb+me", Memory: gib(10)}}
	if len(parts) != len(want) {
		t.Fatalf("the parts are %+v", parts)
	}
	for i, d := range parts {
		if w := want[i]; d.UUID != w.UUID || d.Model != w.Model || d.Memory != w.Memory || d.card != "GPU-aaaa" || d.bus != "0000:07:00.0" || !strings.Contains(d.Reason, "which devices open this part") { // nothing said which
			t.Errorf("a part is %+v, want %+v", d, w)
		}
	}
	// A card that does not answer leaves a line of its own and takes no other with it.
	_, cards = parseCards("Unable to determine the device handle for GPU0000:01:00.0: Unknown Error\nGPU-bbbb, NVIDIA GeForce RTX 4090, 24564, 565.57.01, [N/A], 00000000:02:00.0\n")
	if len(cards) != 1 || cards[0].String() != "GeForce RTX 4090 (24 GB)" {
		t.Fatalf("the cards are %+v", cards)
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

// A card that is taken out of use stays that, by whatever it is called now.
func TestExcluded(t *testing.T) {
	h := &Host{Vendors: Vendors, Refuse: func(d Device) string { return map[string]string{"intel": "not here"}[d.Vendor] }}
	card, part := Device{Vendor: "nvidia", UUID: "GPU-1", bus: "0000:0a:00.0"}, Device{Vendor: "nvidia", UUID: "MIG-2", card: "GPU-1", bus: "0000:0a:00.0"}
	for x, want := range map[string][2]bool{"GPU-1": {true, true}, "nvidia.com/gpu=GPU-1": {true, true}, "amd.com/gpu=GPU-1": {}, "0000:0a:00.0": {true, true}, "00000000:0A:00.0": {true, true}, "MIG-2": {false, true}, "GPU-10": {}, "0000:0b:00.0": {}} {
		h.Settings.GPUExclude = []string{"GPU-9", x}
		if got := [2]bool{h.kept(card) != "", h.kept(part) != ""}; got != want {
			t.Errorf("without %s, the card and a part of it are kept: %v, want %v", x, got, want)
		}
	}
	if h.kept(Device{Vendor: "intel", UUID: "0000:03:00.0", bus: "0000:03:00.0"}) != "not here" || h.kept(Device{Vendor: "amd", UUID: "GPU-1a"}) != "" {
		t.Error("the backend's own reason does not count, or counts for others")
	}
}

// Everybody has to be able to open a card, and only to read the right to a part of one.
func TestOpenable(t *testing.T) {
	for _, c := range []struct {
		name string
		mode fs.FileMode
		want bool
	}{{"/dev/nvidia0", 0o666, true}, {"/dev/nvidia0", 0o660, false}, {"/dev/nvidia0", 0o664, false}, {"/dev/nvidia-caps/nvidia-cap12", 0o444, true}, {"/dev/nvidia-caps/nvidia-cap1", 0o400, false}} {
		if got := openable(c.name, c.mode); got != c.want {
			t.Errorf("%s with %#o: %v", c.name, c.mode, got)
		}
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
