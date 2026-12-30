package gvisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// GPUs (D381). gVisor's kernel takes the calls to NVIDIA's driver, checks them
// and passes them on (nvproxy). It does so by itself for a sandbox that has
// NVIDIA's device, so there is no flag to set. It knows those calls for the
// driver versions it lists, and for no other.

// gpuRelease is the first that keeps a sandbox from every other device by its
// cgroup, too (runsc/container/devices.go): what breaks out of the sandbox gets
// no further than to its own card.
const gpuRelease = "20261116.0"

var releaseLine = regexp.MustCompile(`release-(\d{8}\.\d+)`)

// gpuFlags are the runsc flags that open a way around Kild's choice of GPUs,
// unless they have the value fine.
var gpuFlags = map[string]struct{ fine, why string }{
	"--nvproxy-docker":                   {"false", "lets an image ask for every GPU of this machine with a variable"},
	"--nvproxy-allow-unsupported-driver": {"false", "passes calls on to a driver that gVisor does not know"},
	"--ignore-cgroups":                   {"false", "hides from Kild which sandbox runs, so it could not tell which GPU is free"},
	"--device-cgroup":                    {"enforce", "takes away the wall between a program that breaks out of its sandbox and the other GPUs"},
}

// noGPU is why a sandbox cannot get such a device.
func noGPU(d gpu.Device) string {
	switch {
	case d.Vendor != gpu.NVIDIA.Name:
		return "gVisor can only pass NVIDIA's cards on to a sandbox. Run the service on c/container"
	case d.Part():
		return "gVisor cannot give a part of a card (MIG) to a sandbox. Run the service on c/container, or give the card out as a whole"
	}
	return ""
}

// gpuCheck adds gVisor's part to the checklist.
func (g *gv) gpuCheck(ctx context.Context, raw json.RawMessage, s *gpu.State) {
	said, err := gpuSupport(ctx, raw, s.Driver)
	s.Add("gpu-gvisor", "gVisor and the driver", said, err)
}

func gpuSupport(ctx context.Context, raw json.RawMessage, driver string) (string, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return "", err
	}
	for _, f := range c.RunscFlags {
		name, value, _ := strings.Cut(strings.TrimSpace(f), "=")
		if x, ok := gpuFlags[name]; ok && value != x.fine {
			return "", &gpu.Problem{What: name + " " + x.why, Fix: "Take it out of More runsc flags in this backend's settings, or turn GPUs off"}
		}
	}
	runsc, err := exec.LookPath(firstOf(c.Runsc, "runsc"))
	if err != nil {
		return "", gpu.Install(hostreq.Runsc, "runsc (gVisor) is not installed or not on PATH", "Install it, or set runsc to its absolute path")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(firstInt(c.VersionTimeout, 10_000))*time.Millisecond)
	defer cancel()
	ask := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, runsc, args...).CombinedOutput() //nolint:gosec // the configured runsc with fixed arguments
		return strings.TrimSpace(string(out)), err
	}
	out, _ := ask("--version")
	m := releaseLine.FindStringSubmatch(out)
	if m == nil {
		return "", gpu.Install(hostreq.Runsc, fmt.Sprintf("%s does not say which release it is (%s), so Kild cannot tell whether it can pass GPUs on", runsc, firstOf(firstLine(out), "it prints nothing")), "Install a release of gVisor")
	}
	if m[1] < gpuRelease {
		return "", gpu.Install(hostreq.Runsc, "gVisor keeps a sandbox to its own GPU from release "+gpuRelease+" on, and this one is "+m[1], "Update it")
	}
	if driver == "" {
		return "Release " + m[1], nil
	}
	out, err = ask("nvproxy", "list-supported-drivers")
	if err != nil {
		return "", gpu.Install(hostreq.Runsc, "this gVisor was built without support for GPUs ("+firstOf(firstLine(out), err.Error())+")", "Install an official release")
	}
	known := strings.Fields(out)
	if !slices.Contains(known, driver) {
		branch, _, _ := strings.Cut(driver, ".")
		near := slices.DeleteFunc(slices.Clone(known), func(v string) bool { return !strings.HasPrefix(v, branch+".") })
		if len(near) == 0 {
			near = known
		}
		return "", gpu.Install(hostreq.Runsc, fmt.Sprintf("gVisor %s does not know the driver %s. It knows %s", m[1], driver, strings.Join(near, ", ")),
			"Install one of these drivers, or a newer gVisor that knows yours, or give GPUs to services on c/container instead. To update gVisor")
	}
	return "Release " + m[1] + " knows the driver " + driver, nil
}
