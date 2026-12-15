package container

import (
	"fmt"
	"net"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/image"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
)

var (
	userPattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,31})?$`)
	digestPattern   = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// systemPaths can never be mount targets: the runtime owns them.
	systemPaths = []string{"/proc", "/sys", "/dev"}
)

// hostArch is this node's architecture in contract terms.
func hostArch() containerv1.Architecture {
	switch runtime.GOARCH {
	case "amd64":
		return containerv1.Architecture_ARCHITECTURE_AMD64
	case "arm64":
		return containerv1.Architecture_ARCHITECTURE_ARM64
	case "riscv64":
		return containerv1.Architecture_ARCHITECTURE_RISCV64
	}
	return containerv1.Architecture_ARCHITECTURE_UNSPECIFIED
}

// ociArch is the OCI name of an architecture ("" for the host's).
func ociArch(a containerv1.Architecture) string {
	switch a {
	case containerv1.Architecture_ARCHITECTURE_AMD64:
		return "amd64"
	case containerv1.Architecture_ARCHITECTURE_ARM64:
		return "arm64"
	case containerv1.Architecture_ARCHITECTURE_RISCV64:
		return "riscv64"
	}
	return ""
}

func underSystemPath(p string) bool {
	for _, s := range systemPaths {
		if p == s || strings.HasPrefix(p, s+"/") {
			return true
		}
	}
	return false
}

// validate returns errors, warnings and ignored fields for spec.
func validate(spec *containerv1.WorkloadSpec, c Config) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	bad := func(p, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	warn := func(p, code, msg string) {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	if spec == nil {
		bad("", "required", "spec is required")
		return d
	}
	if spec.WorkloadId == "" {
		bad("/workloadId", "required", "workload id is required")
	}
	if ref := strings.TrimSpace(spec.GetImage().GetRef()); ref == "" {
		bad("/image/ref", "required", "an image is required")
	} else if _, err := image.Normalize(ref); err != nil {
		bad("/image/ref", "pattern", err.Error())
	}
	if dg := spec.GetImage().GetDigest(); dg != "" && !digestPattern.MatchString(dg) {
		bad("/image/digest", "pattern", "digest must be sha256:<64 hex characters>")
	}

	// Architecture (D12): native placement only until emulation lands in P3.
	if a := spec.Architecture; a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED && a != hostArch() {
		bad("/architecture", "unsupported", fmt.Sprintf("this node is %s and c/container runs only its own architecture for now (emulation comes in Phase 3). "+
			"Deploy to a %s node, or set the service's architecture to %s", ociArch(hostArch()), ociArch(a), ociArch(hostArch())))
	}

	p := spec.GetProcess()
	if u := p.GetUser(); u != "" && !userPattern.MatchString(u) {
		bad("/process/user", "pattern", "user must be a name or number, optionally with :group (\"1000\", \"app:app\")")
	}
	if w := p.GetWorkdir(); w != "" && !strings.HasPrefix(w, "/") {
		bad("/process/workdir", "pattern", "working directory must be absolute")
	}
	keys := sortedKeys(spec.Env)
	for _, k := range keys {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			bad("/env/"+k, "pattern", "variable names cannot be empty or contain '=' or NUL")
		}
		if strings.ContainsRune(spec.Env[k], 0) {
			bad("/env/"+k, "pattern", "values cannot contain NUL")
		}
	}
	if len(spec.Secrets) > 0 {
		warn("/secrets", "unsupported", "secret references are not resolved by c/container yet: pass resolved values in env")
		d.Ignored = append(d.Ignored, "/secrets")
	}

	r := spec.GetResources()
	if r.GetGpus() > 0 {
		bad("/resources/gpus", "unsupported", "c/container has no GPU support yet")
	}
	switch m := r.GetMemoryBytes(); {
	case m == 0:
		warn("/resources/memoryBytes", "unbounded", "no memory limit: the workload may use the whole node")
	case m < 6<<20:
		bad("/resources/memoryBytes", "range", "the smallest memory limit is 6 MiB")
	case m > 1<<50:
		bad("/resources/memoryBytes", "range", "memory limit is not realistic")
	}
	if cpu := r.GetCpuMillis(); cpu > uint32(runtime.NumCPU())*1000 {
		warn("/resources/cpuMillis", "range", fmt.Sprintf("more CPU than this node has (%d cores): the limit has no effect", runtime.NumCPU()))
	}
	if w := r.GetIoWeight(); w != 0 && (w < 10 || w > 1000) {
		bad("/resources/ioWeight", "range", "IO weight is 10–1000")
	}
	validateMemory(r, bad)

	validateMounts(spec, c, bad)
	validateFiles(spec, c, bad)

	names := map[string]bool{}
	for i, pt := range spec.Ports {
		if pt.Port == 0 || pt.Port > 65535 {
			bad(fmt.Sprintf("/ports/%d/port", i), "range", "port must be 1–65535")
		}
		if pt.Name != "" && names[pt.Name] {
			bad(fmt.Sprintf("/ports/%d/name", i), "duplicate", "port name "+pt.Name+" is used twice")
		}
		names[pt.Name] = true
	}
	if h := spec.GetHealth(); h != nil {
		switch pr := h.Probe.(type) {
		case *containerv1.HealthCheck_Exec:
			if strings.TrimSpace(pr.Exec) == "" {
				bad("/health/exec", "required", "the health command is empty")
			}
		case *containerv1.HealthCheck_Http:
			if pr.Http.GetPort() == 0 || pr.Http.GetPort() > 65535 {
				bad("/health/http/port", "range", "health port must be 1–65535")
			}
			if pth := pr.Http.GetPath(); pth != "" && !strings.HasPrefix(pth, "/") {
				bad("/health/http/path", "pattern", "health path must start with /")
			}
		}
	}
	if sig := spec.GetStop().GetSignal(); sig != "" {
		if _, ok := parseSignal(sig); !ok {
			bad("/stop/signal", "pattern", "unknown signal "+strconv.Quote(sig)+" (use a name like SIGTERM or a number)")
		}
	}
	validateNetwork(spec.GetNetwork(), c, bad)

	for _, k := range sortedKeys(spec.RuntimeHints) {
		v := spec.RuntimeHints[k]
		switch {
		case k == "container/runtime":
			if !contains(c.AllowedRuntimes, v) {
				bad("/runtimeHints/"+k, "unsupported", fmt.Sprintf("runtime %q is not allowed on this backend (allowed: %s; an admin can change allowedRuntimes)", v, strings.Join(c.AllowedRuntimes, ", ")))
			}
		case strings.HasPrefix(k, "container/"):
			warn("/runtimeHints/"+k, "unknown", "c/container has no hint "+k)
			d.Ignored = append(d.Ignored, "/runtimeHints/"+k)
		default:
			d.Ignored = append(d.Ignored, "/runtimeHints/"+k)
		}
	}
	for k, v := range spec.Labels {
		if len(k)+len(v) > 1024 {
			bad("/labels/"+k, "range", "a label's key and value together are limited to 1024 bytes")
		}
	}
	return d
}

// validateMounts applies the volume rules (D46) and the v/dir id allowlist.
func validateMounts(spec *containerv1.WorkloadSpec, c Config, bad func(p, code, msg string)) {
	if limit := max(1, c.MaxMounts); len(spec.Mounts) > limit {
		bad("/mounts", "limit", fmt.Sprintf("%d volumes requested; a workload can mount %d (raise limits.service.volumes and the backend's maxMounts)", len(spec.Mounts), limit))
	}
	paths, vols := map[string]bool{}, map[string]bool{}
	for i, m := range spec.Mounts {
		at := fmt.Sprintf("/mounts/%d", i)
		switch {
		case m.VolumeId == "":
			bad(at+"/volumeId", "required", "a mount needs a volume id")
		case !dir.ValidID(m.VolumeId):
			bad(at+"/volumeId", "pattern", "volume id "+strconv.Quote(m.VolumeId)+" is not a volume id")
		case vols[m.VolumeId]:
			bad(at+"/volumeId", "duplicate", "volume "+m.VolumeId+" is mounted twice")
		}
		vols[m.VolumeId] = true
		p := path.Clean(m.Path)
		switch {
		case !strings.HasPrefix(m.Path, "/"):
			bad(at+"/path", "pattern", "mount path "+strconv.Quote(m.Path)+" must be absolute (start with /)")
		case p == "/":
			bad(at+"/path", "pattern", "a volume can't be mounted at /")
		case paths[p]:
			bad(at+"/path", "duplicate", "mount path "+p+" is used twice")
		case underSystemPath(p):
			bad(at+"/path", "pattern", p+" belongs to the runtime (/proc, /sys, /dev); pick another mount path")
		}
		paths[p] = true
		if m.Owner != "" {
			if _, _, _, err := parseOwner(m.Owner); err != nil {
				bad(at+"/owner", "pattern", err.Error())
			}
		}
		if c.RequireLease && m.LeaseGeneration == 0 && m.VolumeId != "" {
			bad(at+"/leaseGeneration", "required", "attach volume "+m.VolumeId+" to this workload (kild.volume.v1 Attach) and pass the lease generation")
		}
	}
}

func validateFiles(spec *containerv1.WorkloadSpec, c Config, bad func(p, code, msg string)) {
	if len(spec.Files) > c.MaxFiles {
		bad("/files", "limit", fmt.Sprintf("%d file mounts; this backend allows %d (maxFiles)", len(spec.Files), c.MaxFiles))
	}
	seen := map[string]bool{}
	for i, f := range spec.Files {
		at := fmt.Sprintf("/files/%d", i)
		p := path.Clean(f.Path)
		switch {
		case !strings.HasPrefix(f.Path, "/") || p == "/":
			bad(at+"/path", "pattern", "a file mount needs an absolute path to a file")
		case underSystemPath(p):
			bad(at+"/path", "pattern", p+" belongs to the runtime (/proc, /sys, /dev)")
		case seen[p]:
			bad(at+"/path", "duplicate", p+" is mounted twice")
		}
		seen[p] = true
		for _, m := range spec.Mounts {
			if mp := path.Clean(m.Path); p == mp || strings.HasPrefix(p, mp+"/") {
				bad(at+"/path", "conflict", p+" is inside volume mount "+mp+"; write the file into the volume instead")
			}
		}
		if len(f.Content) > c.MaxFileKiB*1024 {
			bad(at+"/content", "range", fmt.Sprintf("file is %d KiB; the limit is %d KiB (maxFileKiB)", len(f.Content)/1024, c.MaxFileKiB))
		}
		if f.Mode > 0o7777 {
			bad(at+"/mode", "range", "mode must be an octal permission like 0644")
		}
	}
}

func validateNetwork(n *containerv1.NetworkJoin, c Config, bad func(p, code, msg string)) {
	if n == nil {
		return
	}
	if p := n.NetnsPath; p != "" {
		if _, ok := netnsAllowed(p, c.NetnsRoots); !ok {
			bad("/network/netnsPath", "pattern", fmt.Sprintf("network namespace %s is outside the allowed directories (%s)", p, strings.Join(c.NetnsRoots, ", ")))
		}
	}
	for i, s := range n.DnsServers {
		if net.ParseIP(s) == nil {
			bad(fmt.Sprintf("/network/dnsServers/%d", i), "pattern", strconv.Quote(s)+" is not an IP address")
		}
	}
	for i, s := range n.DnsSearch {
		if strings.ContainsAny(s, " \t\n") || s == "" {
			bad(fmt.Sprintf("/network/dnsSearch/%d", i), "pattern", "search domains cannot be empty or contain spaces")
		}
	}
	if h := n.Hostname; h != "" && !hostnamePattern.MatchString(h) {
		bad("/network/hostname", "pattern", "hostname must be lowercase letters, digits and '-', at most 63 characters")
	}
}

// netnsAllowed returns the cleaned path when it is directly inside one of roots.
func netnsAllowed(p string, roots []string) (string, bool) {
	clean := filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, r := range roots {
		r = strings.TrimSuffix(filepath.ToSlash(filepath.Clean(r)), "/")
		if r != "" && path.Dir(clean) == r && path.Base(clean) != ".." {
			return clean, true
		}
	}
	return "", false
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
