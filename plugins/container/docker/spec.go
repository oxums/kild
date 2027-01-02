package docker

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/image"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
)

// Labels on every object c/docker creates. They are the durable state:
// everything is re-read from the daemon after a restart.
const (
	labelManaged     = "kild.managed-by" // = ID
	labelInstance    = "kild.instance"   // the component instance: two instances on one daemon never adopt each other's objects
	labelWorkload    = "kild.workload-id"
	labelHash        = "kild.spec-hash"
	labelCreated     = "kild.created-ms"
	labelSpec        = "kild.spec"      // base64 protobuf, file contents stripped
	labelImageCmd    = "kild.image-cmd" // the image's entrypoint+cmd, JSON (Workload.image_command)
	labelUser        = "kild.label."
	labelEnvironment = "kild.environment" // also a spec label key (core/deploy)
	labelVolume      = "kild.volume-id"
)

var (
	userPattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,31})?$`)
	digestPattern   = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	nameGrammar     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	systemPaths     = []string{"/proc", "/sys", "/dev"}
)

// handleFor is the container name for a workload: readable when the id fits
// Docker's name grammar, a hash otherwise. Stable across restarts.
func handleFor(prefix, workloadID string) string {
	if len(workloadID) <= 58 && nameGrammar.MatchString(workloadID) {
		return prefix + workloadID
	}
	sum := sha256.Sum256([]byte(workloadID))
	return prefix + hex.EncodeToString(sum[:10])
}

func objName(prefix, kind, id string) string {
	if !nameGrammar.MatchString(id) || len(id) > 58 {
		sum := sha256.Sum256([]byte(id))
		id = hex.EncodeToString(sum[:10])
	}
	return prefix + kind + "-" + id
}

func specHash(s *containerv1.WorkloadSpec) string {
	if r := s.GetResources(); r != nil && r.MemorySwapBytes != nil || len(s.GetEnvDefaults()) > 0 {
		s = proto.CloneOf(s) // swap is changed while it runs (Update), and the other is only advice: neither makes another workload
		s.EnvDefaults = nil
		if s.Resources != nil {
			s.Resources.MemorySwapBytes = nil
		}
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// encodeSpec stores the spec in a label without file contents (those can be
// megabytes; the hash still covers them).
func encodeSpec(s *containerv1.WorkloadSpec) string {
	c := proto.Clone(s).(*containerv1.WorkloadSpec)
	for _, f := range c.Files {
		f.Content = nil
	}
	b, _ := proto.Marshal(c)
	return base64.StdEncoding.EncodeToString(b)
}

func decodeSpec(labels map[string]string) *containerv1.WorkloadSpec {
	s := &containerv1.WorkloadSpec{}
	if b, err := base64.StdEncoding.DecodeString(labels[labelSpec]); err == nil {
		_ = proto.Unmarshal(b, s)
	}
	if s.WorkloadId == "" {
		s.WorkloadId = labels[labelWorkload]
	}
	if s.Labels == nil {
		for k, v := range labels {
			if rest, ok := strings.CutPrefix(k, labelUser); ok {
				if s.Labels == nil {
					s.Labels = map[string]string{}
				}
				s.Labels[rest] = v
			}
		}
	}
	return s
}

func underSystemPath(p string) bool {
	for _, s := range systemPaths {
		if p == s || strings.HasPrefix(p, s+"/") {
			return true
		}
	}
	return false
}

// noGPU is what a service with a GPU is told here. This backend runs in the
// server, which has no rights on the machine: it can see neither the driver nor
// who else has which card (docs/36-p4b-build.md "gpu").
const noGPU = "c/docker cannot give GPUs to services. Run this service on c/container or c/gvisor, or take the GPU off"

// validate returns errors, warnings and ignored fields for spec.
func validate(spec *containerv1.WorkloadSpec, c Config, e engineInfo) *componentv1.Diagnostics {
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
	if a := spec.Architecture; a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED && e.Arch != "" && archName(a) != e.Arch && !slices.Contains(e.Emulated, a) {
		bad("/architecture", "unsupported", fmt.Sprintf("this daemon runs %s and has no %s emulation. Turn it on on the machine's page (Settings → Nodes), or install it on the daemon's host with "+
			"`docker run --privileged --rm tonistiigi/binfmt --install %s` (until its next restart; for good: apt-get install -y qemu-user-static, or qemu-user-binfmt) and, for a daemon on another machine, list %s in emulatedArchitectures; "+
			"or set the service's architecture to %s", e.Arch, archName(a), archName(a), archName(a), e.Arch))
	}
	if spec.RestoreFrom != "" { // P3 (D90): checkpoints are c/gvisor's
		bad("/restoreFrom", "unsupported", "c/docker cannot start a workload from a checkpoint (capabilities.checkpoint is NONE). Use c/gvisor for sandboxes")
	}

	p := spec.GetProcess()
	if u := p.GetUser(); u != "" && !userPattern.MatchString(u) {
		bad("/process/user", "pattern", "user must be a name or number, optionally with :group (\"1000\", \"app:app\")")
	}
	if w := p.GetWorkdir(); w != "" && !strings.HasPrefix(w, "/") {
		bad("/process/workdir", "pattern", "working directory must be absolute")
	}
	for _, k := range sortedKeys(spec.Env) {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			bad("/env/"+k, "pattern", "variable names cannot be empty or contain '=' or NUL")
		}
		if strings.ContainsRune(spec.Env[k], 0) {
			bad("/env/"+k, "pattern", "values cannot contain NUL")
		}
	}
	for _, k := range gpu.Ignored(spec.Env) {
		warn("/env/"+k, "ignored", gpu.IgnoredNote)
		d.Ignored = append(d.Ignored, "/env/"+k)
	}
	if len(spec.Secrets) > 0 {
		warn("/secrets", "unsupported", "secret references are not resolved by c/docker yet: pass resolved values in env")
		d.Ignored = append(d.Ignored, "/secrets")
	}

	r := spec.GetResources()
	if r.GetGpus() > 0 {
		bad("/resources/gpus", "unsupported", noGPU)
	}
	switch m := r.GetMemoryBytes(); {
	case m == 0:
		warn("/resources/memoryBytes", "unbounded", "no memory limit: the workload may use the whole host")
	case m < 6<<20:
		bad("/resources/memoryBytes", "range", "the smallest memory limit is 6 MiB")
	case m > 1<<50:
		bad("/resources/memoryBytes", "range", "memory limit is not realistic")
	}
	if cpu := r.GetCpuMillis(); e.NCPU > 0 && cpu > e.NCPU*1000 {
		warn("/resources/cpuMillis", "range", fmt.Sprintf("more CPU than the daemon's host has (%d cores): the limit has no effect", e.NCPU))
	}
	if w := r.GetIoWeight(); w != 0 && (w < 10 || w > 1000) {
		bad("/resources/ioWeight", "range", "IO weight is 10–1000")
	}
	validateMemory(r, bad)
	for _, l := range e.NoLimits {
		if l == "memory" && r.GetMemoryBytes() > 0 || l == "cpu" && r.GetCpuMillis() > 0 || l == "pids" {
			warn("/resources", "unenforced", strings.Join(e.Warnings, " "))
			break
		}
	}

	validateMounts(spec, c, bad)
	for i, m := range spec.Mounts {
		if m.Owner != "" { // D71: the daemon copies up paths the image has, owner included; it can't be told another owner
			warn(fmt.Sprintf("/mounts/%d/owner", i), "unsupported", "c/docker can't set a volume's owner: Docker gives a new volume the owner of the image's directory at the mount path "+
				"(root when the image has none). Use runAsUser, or Fix volume permissions on the volume after its first deploy")
		}
	}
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
			} else if strings.ContainsAny(pth, "'\"\\ \t\n;&|$`") {
				bad("/health/http/path", "pattern", "health path cannot contain quotes, spaces or shell characters")
			}
			warn("/health/http", "in-container", "the daemon runs HTTP health checks inside the workload with wget or curl; an image without either always reports unhealthy (use an exec check there)")
		}
		if !h.Continuous {
			warn("/health/continuous", "unsupported", "the daemon keeps checking health after the deploy; a deploy-time-only check runs continuously here")
		}
	}
	if sig := spec.GetStop().GetSignal(); sig != "" && !signalPattern.MatchString(sig) {
		bad("/stop/signal", "pattern", "unknown signal "+strconv.Quote(sig)+" (use a name like SIGTERM or a number)")
	}
	if n := spec.GetNetwork(); n != nil {
		if n.NetnsPath != "" {
			bad("/network/netnsPath", "unsupported", "c/docker attaches workloads to the daemon's own networks (one per environment) and cannot join a namespace prepared by net/*: leave netnsPath empty for this backend")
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
	for _, k := range sortedKeys(spec.RuntimeHints) {
		if strings.HasPrefix(k, "docker/") {
			warn("/runtimeHints/"+k, "unknown", "c/docker has no hint "+k)
		}
		d.Ignored = append(d.Ignored, "/runtimeHints/"+k)
	}
	for k, v := range spec.Labels {
		if len(k)+len(v) > 1024 {
			bad("/labels/"+k, "range", "a label's key and value together are limited to 1024 bytes")
		}
	}
	return d
}

var signalPattern = regexp.MustCompile(`^(SIG)?[A-Z0-9+-]{2,12}$|^[0-9]{1,2}$`)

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

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- the create request: an allowlist ----
//
// These structs are the only shape c/docker ever sends to /containers/create.
// Privileged, PidMode, IpcMode, NetworkMode=host, Devices, Binds and host-path
// mounts have no field here, so no spec can produce them.

type createBody struct {
	Hostname         string              `json:"Hostname,omitempty"`
	User             string              `json:"User,omitempty"`
	Env              []string            `json:"Env"`
	Cmd              []string            `json:"Cmd,omitempty"`
	Entrypoint       []string            `json:"Entrypoint,omitempty"`
	Image            string              `json:"Image"`
	WorkingDir       string              `json:"WorkingDir,omitempty"`
	Labels           map[string]string   `json:"Labels"`
	Tty              bool                `json:"Tty"`
	ExposedPorts     map[string]struct{} `json:"ExposedPorts,omitempty"`
	StopSignal       string              `json:"StopSignal,omitempty"`
	StopTimeout      *int                `json:"StopTimeout,omitempty"`
	Healthcheck      *healthConfig       `json:"Healthcheck,omitempty"`
	HostConfig       hostConfig          `json:"HostConfig"`
	NetworkingConfig *networkingConfig   `json:"NetworkingConfig,omitempty"`
}

type healthConfig struct {
	Test        []string `json:"Test"`
	Interval    int64    `json:"Interval"`
	Timeout     int64    `json:"Timeout"`
	Retries     int      `json:"Retries"`
	StartPeriod int64    `json:"StartPeriod"`
	// StartInterval is Engine API 1.44 (Docker 25): createPath.
	StartInterval int64 `json:"StartInterval,omitempty"`
	steady        int64 // Interval once it is healthy, for a daemon with StartInterval
}

type hostConfig struct {
	NanoCPUs          int64             `json:"NanoCpus,omitempty"`
	Memory            int64             `json:"Memory,omitempty"`
	MemorySwap        int64             `json:"MemorySwap,omitempty"`
	MemoryReservation int64             `json:"MemoryReservation,omitempty"` // P2b: memory.low (memory.go)
	OomScoreAdj       int               `json:"OomScoreAdj,omitempty"`       // P2b: kill priority (memory.go)
	PidsLimit         *int64            `json:"PidsLimit,omitempty"`
	BlkioWeight       uint16            `json:"BlkioWeight,omitempty"`
	CapDrop           []string          `json:"CapDrop"`
	CapAdd            []string          `json:"CapAdd"`
	SecurityOpt       []string          `json:"SecurityOpt"`
	Mounts            []mountSpec       `json:"Mounts,omitempty"`
	LogConfig         logConfig         `json:"LogConfig"`
	RestartPolicy     restartPolicy     `json:"RestartPolicy"`
	ShmSize           int64             `json:"ShmSize,omitempty"`
	Ulimits           []ulimit          `json:"Ulimits,omitempty"`
	DNS               []string          `json:"Dns,omitempty"`
	DNSSearch         []string          `json:"DnsSearch,omitempty"`
	Runtime           string            `json:"Runtime,omitempty"`
	NetworkMode       string            `json:"NetworkMode,omitempty"`
	Init              bool              `json:"Init"`
	ExtraHosts        []string          `json:"ExtraHosts,omitempty"`
	Tmpfs             map[string]string `json:"Tmpfs,omitempty"`
}

type mountSpec struct {
	Type          string         `json:"Type"` // always "volume"
	Source        string         `json:"Source"`
	Target        string         `json:"Target"`
	ReadOnly      bool           `json:"ReadOnly"`
	VolumeOptions *volumeOptions `json:"VolumeOptions,omitempty"`
}

// volumeOptions: NoCopy turns off Docker's copy-up into a new volume (Mount.no_copy, D71).
type volumeOptions struct {
	NoCopy bool `json:"NoCopy,omitempty"`
}

type logConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

type restartPolicy struct {
	Name string `json:"Name"`
}

type ulimit struct {
	Name string `json:"Name"`
	Soft int64  `json:"Soft"`
	Hard int64  `json:"Hard"`
}

type networkingConfig struct {
	EndpointsConfig map[string]endpointConfig `json:"EndpointsConfig"`
}

type endpointConfig struct {
	Aliases []string `json:"Aliases,omitempty"`
}

// plan is everything an apply needs besides the spec.
type plan struct {
	Instance string // component instance id
	Handle   string
	Image    string // normalized ref, digest-pinned when given
	Network  string // "" when networkPerEnvironment is off
	Volumes  map[string]string
	Hostname string
	Aliases  []string
	NoLimits []string // limits the daemon cannot enforce: left out instead of failing the start (Validate warns)
}

func hostnameOf(spec *containerv1.WorkloadSpec, handle string) string {
	if h := spec.GetNetwork().GetHostname(); h != "" {
		return h
	}
	h := strings.ToLower(handle)
	h = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(h, "-")
	if len(h) > 63 {
		h = h[:63]
	}
	return strings.Trim(h, "-")
}

// buildCreate translates a spec into the create request.
func buildCreate(spec *containerv1.WorkloadSpec, p plan, c Config, hash string, created time.Time) createBody {
	labels := map[string]string{labelManaged: ID, labelInstance: p.Instance, labelWorkload: spec.WorkloadId, labelHash: hash,
		labelCreated: strconv.FormatInt(created.UnixMilli(), 10), labelSpec: encodeSpec(spec)}
	for k, v := range spec.Labels {
		labels[labelUser+k] = v
		if strings.HasPrefix(k, "kild.") && k != labelManaged && k != labelInstance { // kild.environment, kild.resource…: filterable by the daemon
			labels[k] = v
		}
	}
	proc := spec.GetProcess()
	body := createBody{
		Hostname: p.Hostname, User: proc.GetUser(), Image: p.Image, WorkingDir: proc.GetWorkdir(), Labels: labels, Tty: proc.GetTty(),
		Entrypoint: proc.GetEntrypoint(), Cmd: proc.GetCommand(),
	}
	env := map[string]string{}
	for k, v := range volumeEnv(spec) {
		env[k] = v
	}
	for k, v := range spec.Env {
		env[k] = v
	}
	for _, k := range sortedKeys(env) {
		body.Env = append(body.Env, k+"="+env[k])
	}
	body.Env = gpu.CleanEnv(body.Env)
	for _, pt := range spec.Ports {
		proto := "tcp"
		if pt.Protocol == containerv1.Protocol_PROTOCOL_UDP {
			proto = "udp"
		}
		if body.ExposedPorts == nil {
			body.ExposedPorts = map[string]struct{}{}
		}
		body.ExposedPorts[fmt.Sprintf("%d/%s", pt.Port, proto)] = struct{}{}
	}
	if sig := spec.GetStop().GetSignal(); sig != "" {
		body.StopSignal = sig
	}
	grace := int((stopGrace(spec, c, 0) + time.Second - 1) / time.Second)
	body.StopTimeout = &grace
	body.Healthcheck = healthFor(spec.GetHealth(), c.HealthDefaults)

	r := spec.GetResources()
	pids := int64(c.DefaultPids)
	if r.GetPids() > 0 {
		pids = int64(r.GetPids())
	}
	caps := c.Capabilities
	if caps == nil {
		caps = defaultCaps
	}
	hc := hostConfig{
		NanoCPUs: int64(r.GetCpuMillis()) * 1_000_000, PidsLimit: &pids, BlkioWeight: uint16(r.GetIoWeight()), //nolint:gosec // validated 10–1000
		CapDrop: []string{"ALL"}, CapAdd: slices.Clone(caps), SecurityOpt: []string{"no-new-privileges"},
		LogConfig:     logConfig{Type: c.LogDriver},
		RestartPolicy: restartPolicy{Name: c.RestartPolicy},
		ShmSize:       int64(c.ShmSizeMiB) << 20,
		Runtime:       c.Runtime,
		DNS:           spec.GetNetwork().GetDnsServers(), DNSSearch: spec.GetNetwork().GetDnsSearch(),
	}
	if m := int64(r.GetMemoryBytes()); m > 0 { //nolint:gosec // bounded by validation
		hc.Memory, hc.MemorySwap = m, withSwap(r)
	}
	memoryPolicy(r, &hc)
	for _, l := range p.NoLimits {
		switch l {
		case "memory":
			hc.Memory, hc.MemorySwap = 0, 0
		case "cpu":
			hc.NanoCPUs = 0
		case "pids":
			hc.PidsLimit = nil
		}
	}
	if len(p.NoLimits) > 0 {
		hc.BlkioWeight = 0 // no io controller either
	}
	if c.NoFile > 0 {
		hc.Ulimits = []ulimit{{Name: "nofile", Soft: c.NoFile, Hard: c.NoFile}}
	}
	if c.LogDriver == "json-file" || c.LogDriver == "local" || c.LogDriver == "" {
		hc.LogConfig.Config = map[string]string{"max-size": fmt.Sprintf("%dk", int64(c.LogMaxMiB*1024)), "max-file": strconv.Itoa(c.LogFiles)}
	}
	if hc.LogConfig.Type == "" {
		hc.LogConfig.Type = "json-file"
	}
	for _, m := range spec.Mounts {
		ms := mountSpec{Type: "volume", Source: p.Volumes[m.VolumeId], Target: path.Clean(m.Path), ReadOnly: m.ReadOnly}
		if m.NoCopy {
			ms.VolumeOptions = &volumeOptions{NoCopy: true}
		}
		hc.Mounts = append(hc.Mounts, ms)
	}
	if p.Network != "" {
		hc.NetworkMode = p.Network
		body.NetworkingConfig = &networkingConfig{EndpointsConfig: map[string]endpointConfig{p.Network: {Aliases: p.Aliases}}}
	}
	body.HostConfig = hc
	return body
}

func stopGrace(spec *containerv1.WorkloadSpec, c Config, override uint32) time.Duration {
	for _, ms := range []uint32{override, spec.GetStop().GetGracePeriodMs(), c.StopGraceMs} {
		if ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 0
}

// healthFor maps a probe to the daemon's own health check, so health survives
// Kild restarts and shows in `docker ps`. HTTP probes run inside the workload.
func healthFor(h *containerv1.HealthCheck, d HealthDefaults) *healthConfig {
	if h == nil || h.Probe == nil {
		return nil
	}
	var test []string
	switch pr := h.Probe.(type) {
	case *containerv1.HealthCheck_Exec:
		test = []string{"CMD-SHELL", pr.Exec}
	case *containerv1.HealthCheck_Http:
		u := fmt.Sprintf("http://127.0.0.1:%d%s", pr.Http.GetPort(), pr.Http.GetPath())
		test = []string{"CMD-SHELL", fmt.Sprintf("wget -q -O /dev/null '%s' || curl -fsS -o /dev/null '%s'", u, u)}
	}
	ns := func(v, def uint32) int64 { return int64(max(cmp.Or(v, def), 1)) * int64(time.Millisecond) } // the default only fills a gap
	hc := &healthConfig{Test: test, Interval: ns(h.IntervalMs, d.IntervalMs), Timeout: ns(h.TimeoutMs, d.TimeoutMs),
		Retries: int(max(cmp.Or(h.Retries, d.Retries), 1)), StartPeriod: int64(cmp.Or(h.StartPeriodMs, d.StartPeriodMs)) * int64(time.Millisecond)}
	// The daemon checks at StartInterval until it is healthy, but only within the
	// start period: one interval is the least that has it.
	hc.StartPeriod = max(hc.StartPeriod, hc.Interval)
	hc.StartInterval = min(hc.Interval, ns(d.FirstMs, 500))
	hc.steady = hc.Interval
	if !h.Continuous { // nobody asks any more: each check starts a process
		hc.steady = max(hc.Interval, ns(0, d.IntervalMs))
	}
	return hc
}

// volumeEnv matches c/container: KILD_VOLUME_* and RAILWAY_VOLUME_* for the
// first volume, KILD_VOLUMES listing all.
func volumeEnv(s *containerv1.WorkloadSpec) map[string]string {
	if len(s.Mounts) == 0 {
		return nil
	}
	name := func(m *containerv1.Mount) string {
		if m.Name != "" {
			return m.Name
		}
		return m.VolumeId
	}
	var list []string
	for _, m := range s.Mounts {
		list = append(list, fmt.Sprintf(`{"name":%q,"mountPath":%q}`, name(m), path.Clean(m.Path)))
	}
	first := s.Mounts[0]
	return map[string]string{
		"KILD_VOLUME_NAME": name(first), "KILD_VOLUME_MOUNT_PATH": path.Clean(first.Path),
		"RAILWAY_VOLUME_NAME": name(first), "RAILWAY_VOLUME_MOUNT_PATH": path.Clean(first.Path),
		"KILD_VOLUMES": "[" + strings.Join(list, ",") + "]",
	}
}

// filesTar packs file mounts for the archive API (PUT /containers/{id}/archive):
// the daemon may be remote, so content travels in the request, never as a host path.
func filesTar(files []*containerv1.FileMount) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		// No directory entries: they would reset the owner and mode of existing
		// directories (/app owned by the image's user). The daemon creates
		// missing parents itself.
		p := strings.TrimPrefix(path.Clean(f.Path), "/")
		mode := int64(f.Mode & 0o7777)
		if mode == 0 {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Mode: mode, Size: int64(len(f.Content)), Uid: int(f.Uid), Gid: int(f.Gid)}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.Content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
