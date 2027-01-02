package kubernetes

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/lu2000luk/kild/core/gpu"
	"github.com/lu2000luk/kild/core/image"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
)

const (
	container    = "app"
	names        = "internal" // the headless Service, so that <service>.internal is a name
	pullSecret   = "kild-registry"
	loginSuffix  = "-login" // of a workload's own pull secret
	policyName   = "kild"
	annHash      = "kild.dev/spec-hash"
	annSecret    = "kild.dev/secret"
	annStop      = "kild.dev/stopped"
	annWorkload  = "kild.dev/workload-id"
	annEmpty     = "kild.dev/empty-since"
	annLabels    = "kild.dev/labels"
	annStart     = "kild.dev/start-period"
	maxSecret    = 1000 << 10 // a Secret holds 1 MiB with its names
	never        = 1 << 30    // failures of a probe that must not kill the process
	specKey      = "spec"
	archLabel    = corev1.LabelArchStable
	hostLabel    = corev1.LabelHostname
	hintLost     = "kubernetes/lost" // a spec that List made up, because the Secret with the real one is gone
	jobNameLabel = batchv1.JobNameLabel
)

var (
	digestPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	signalPattern   = regexp.MustCompile(`^(SIG)?[A-Z][A-Z0-9+-]{1,12}$|^[1-9][0-9]?$`)
)

// jobName fits a pod's label and leaves the Job controller its suffix.
func jobName(workload string) string { return strings.ReplaceAll(named(workload, 57), ".", "-") }

func handleOf(ns, job string) string { return ns + "." + job }

func splitHandle(h string) (ns, job string, ok bool) {
	ns, job, ok = strings.Cut(h, ".")
	return ns, job, ok && ns != "" && job != ""
}

func specHash(s *containerv1.WorkloadSpec) string {
	if len(s.GetEnvDefaults()) > 0 { // left out: nobody knows here what the image sets
		s = proto.CloneOf(s)
		s.EnvDefaults = nil
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func archName(a containerv1.Architecture) string {
	return strings.ToLower(strings.TrimPrefix(a.String(), "ARCHITECTURE_"))
}

func archOf(name string) containerv1.Architecture {
	return containerv1.Architecture(containerv1.Architecture_value["ARCHITECTURE_"+strings.ToUpper(name)])
}

// nodes is what a check needs to know of the cluster's machines.
type nodes struct {
	archs  []string
	ready  int
	total  int
	cpu    uint32
	memory uint64
	kernel string
	known  bool
}

const rootFix = "Set Run as user on the service to a number that is not 0, for example 1000 (the image must be able to run as it), or set Pod security of the Kubernetes component to baseline"

func validate(spec *containerv1.WorkloadSpec, c Config, n nodes, f imageFacts) *componentv1.Diagnostics {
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
	} else if _, err := c.ref(ref, ""); err != nil {
		bad("/image/ref", "unreachable", err.Error())
	}
	if dg := spec.GetImage().GetDigest(); dg != "" && !digestPattern.MatchString(dg) {
		bad("/image/digest", "pattern", "digest must be sha256:<64 hex characters>")
	}
	if a := spec.Architecture; a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
		if n.known && !slices.Contains(n.archs, archName(a)) {
			bad("/architecture", "unsupported", fmt.Sprintf("no node of the cluster is %s: it has %s. Build the image for one of those, or add such a node", archName(a), strings.Join(n.archs, ", ")))
		}
	} else if n.known && len(f.archs) > 0 && len(both(f.archs, n.archs)) == 0 {
		bad("/image/ref", "architecture", fmt.Sprintf("the image is built for %s, and the cluster's nodes are %s. Build it for one of those", strings.Join(f.archs, ", "), strings.Join(n.archs, ", ")))
	}
	if spec.RestoreFrom != "" {
		bad("/restoreFrom", "unsupported", "a cluster cannot start from a checkpoint. Use gVisor or Kata Containers for sandboxes")
	}

	p := spec.GetProcess()
	user, from := p.GetUser(), "/process/user"
	if user == "" {
		user, from = f.user, "/image/ref"
		if f.err != nil && c.PodSecurity == rootless {
			warn("/image/ref", "unknown-user", "Kild could not ask the registry which user this image runs as ("+f.err.Error()+"). If it is root the pod does not start. "+rootFix)
		}
	}
	uid, _, number := uidOf(user)
	switch {
	case c.PodSecurity == rootless && f.err == nil && user == "", c.PodSecurity == rootless && (number && uid == 0 || user == "root" || strings.HasPrefix(user, "root:")):
		bad(from, "root", "this image runs as root, and the cluster's namespaces allow no root (Pod security: restricted). "+rootFix)
	case user != "" && !number && p.GetUser() != "":
		bad(from, "pattern", fmt.Sprintf("Kubernetes takes a user only as a number, and Run as user is %q. To see its number: docker run --rm --entrypoint id %s %s", user, spec.GetImage().GetRef(), clip(user, 64)))
	case user != "" && !number && c.PodSecurity == rootless:
		bad(from, "root", fmt.Sprintf("this image runs as the user %q, and a cluster that allows no root only believes a number. Set Run as user on the service. To see the number: docker run --rm --entrypoint id %s", user, spec.GetImage().GetRef()))
	}
	if w := p.GetWorkdir(); w != "" && !strings.HasPrefix(w, "/") {
		bad("/process/workdir", "pattern", "working directory must be absolute")
	}
	size := 0
	for _, k := range keys(spec.Env) {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			bad("/env/"+k, "pattern", "variable names cannot be empty or contain '=' or NUL")
		}
		if strings.ContainsRune(spec.Env[k], 0) {
			bad("/env/"+k, "pattern", "values cannot contain NUL")
		}
		size += len(k) + len(spec.Env[k])
	}
	for _, k := range gpu.Ignored(spec.Env) {
		warn("/env/"+k, "ignored", gpu.IgnoredNote)
		d.Ignored = append(d.Ignored, "/env/"+k)
	}
	if len(spec.Secrets) > 0 {
		warn("/secrets", "unsupported", "secret references are not resolved: pass resolved values in env")
		d.Ignored = append(d.Ignored, "/secrets")
	}

	r := spec.GetResources()
	if r.GetGpus() > 0 {
		bad("/resources/gpus", "unsupported", "Kild hands out no GPUs of a cluster yet")
	}
	switch m := r.GetMemoryBytes(); {
	case m == 0:
		warn("/resources/memoryBytes", "unbounded", "no memory limit: the workload may use the whole node")
	case m < 6<<20:
		bad("/resources/memoryBytes", "range", "the smallest memory limit is 6 MiB")
	case m > 1<<50:
		bad("/resources/memoryBytes", "range", "memory limit is not realistic")
	}
	for f, set := range map[string]bool{"pids": r.GetPids() > 0, "ioWeight": r.GetIoWeight() > 0, "memoryHighBytes": r.GetMemoryHighBytes() > 0,
		"memoryLowBytes": r.GetMemoryLowBytes() > 0, "memoryOomGroup": r.GetMemoryOomGroup(), "oomScoreAdj": r.GetOomScoreAdj() != 0, "memorySwapBytes": r != nil && r.MemorySwapBytes != nil} {
		if set { // a pod cannot say it
			d.Ignored = append(d.Ignored, "/resources/"+f)
		}
	}
	slices.Sort(d.Ignored)

	mounts(spec, c, bad)
	for i, m := range spec.Mounts {
		if m.Owner != "" {
			warn(fmt.Sprintf("/mounts/%d/owner", i), "unsupported", fmt.Sprintf("the cluster gives volumes to the group %d (Volume group), which every service is in, and keeps no owner", c.FSGroup))
		}
	}
	files(spec, bad)
	for _, f := range spec.Files {
		size += len(f.Path) + len(f.Content)
	}
	if size > maxSecret {
		bad("/env", "range", fmt.Sprintf("the variables and files of this service are %d KiB together, and a cluster stores at most %d KiB for one. Put large files into the image or into a volume", size>>10, maxSecret>>10))
	}

	seen := map[string]bool{}
	for i, pt := range spec.Ports {
		if pt.Port == 0 || pt.Port > 65535 {
			bad(fmt.Sprintf("/ports/%d/port", i), "range", "port must be 1 to 65535")
		}
		if pt.Name != "" && seen[pt.Name] {
			bad(fmt.Sprintf("/ports/%d/name", i), "duplicate", "port name "+pt.Name+" is used twice")
		}
		seen[pt.Name] = true
	}
	if h := spec.GetHealth(); h != nil {
		switch pr := h.Probe.(type) {
		case *containerv1.HealthCheck_Exec:
			if strings.TrimSpace(pr.Exec) == "" {
				bad("/health/exec", "required", "the health command is empty")
			}
		case *containerv1.HealthCheck_Http:
			if pr.Http.GetPort() == 0 || pr.Http.GetPort() > 65535 {
				bad("/health/http/port", "range", "health port must be 1 to 65535")
			}
			if pth := pr.Http.GetPath(); pth != "" && !strings.HasPrefix(pth, "/") {
				bad("/health/http/path", "pattern", "health path must start with /")
			}
		}
	}
	if sig := spec.GetStop().GetSignal(); sig != "" && !signalPattern.MatchString(sig) {
		bad("/stop/signal", "pattern", "unknown signal "+strconv.Quote(sig)+" (use a name like SIGTERM or a number)")
	} else if sig != "" && sig != "SIGTERM" && sig != "TERM" && sig != "15" {
		warn("/stop/signal", "unsupported", "a cluster stops a process with the signal its image names (STOPSIGNAL), or SIGTERM. Put STOPSIGNAL "+sig+" into the Dockerfile")
	}
	if nw := spec.GetNetwork(); nw != nil {
		if nw.NetnsPath != "" {
			bad("/network/netnsPath", "unsupported", "the cluster has a network of its own: a service there cannot join one of this server. Sandboxes and other isolated work need a backend on Kild's own machines")
		}
		for i, s := range nw.DnsServers {
			if net.ParseIP(s) == nil {
				bad(fmt.Sprintf("/network/dnsServers/%d", i), "pattern", strconv.Quote(s)+" is not an IP address")
			}
		}
		if h := nw.Hostname; h != "" && !hostnamePattern.MatchString(h) {
			bad("/network/hostname", "pattern", "hostname must be lowercase letters, digits and '-', at most 63 characters")
		}
	}
	for _, k := range keys(spec.RuntimeHints) {
		d.Ignored = append(d.Ignored, "/runtimeHints/"+k)
	}
	if len(spec.GetNested().GetScratch()) > 0 {
		bad("/nested", "unsupported", "containers inside a service are not possible in a cluster: a pod would need rights over its node")
	}
	return d
}

func both(a, b []string) (out []string) {
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func system(p string) bool {
	return slices.ContainsFunc([]string{"/proc", "/sys", "/dev"}, func(s string) bool { return p == s || strings.HasPrefix(p, s+"/") })
}

func mounts(spec *containerv1.WorkloadSpec, c Config, bad func(p, code, msg string)) {
	if limit := max(1, c.MaxMounts); len(spec.Mounts) > limit {
		bad("/mounts", "limit", fmt.Sprintf("%d volumes requested; a workload can mount %d (raise limits.service.volumes and Volumes per service of the Kubernetes component)", len(spec.Mounts), limit))
	}
	paths, vols := map[string]bool{}, map[string]bool{}
	for i, m := range spec.Mounts {
		at := fmt.Sprintf("/mounts/%d", i)
		switch {
		case !dir.ValidID(m.VolumeId):
			bad(at+"/volumeId", "pattern", strconv.Quote(m.VolumeId)+" is not a volume id")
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
		case system(p) || strings.Contains(p, ":"):
			bad(at+"/path", "pattern", p+" cannot be a mount path; pick another")
		}
		paths[p] = true
	}
}

func files(spec *containerv1.WorkloadSpec, bad func(p, code, msg string)) {
	seen := map[string]bool{}
	for i, f := range spec.Files {
		at, p := fmt.Sprintf("/files/%d", i), path.Clean(f.Path)
		switch {
		case !strings.HasPrefix(f.Path, "/") || p == "/":
			bad(at+"/path", "pattern", "a file mount needs an absolute path to a file")
		case system(p) || strings.Contains(p, ":"):
			bad(at+"/path", "pattern", p+" cannot be the path of a file mount")
		case seen[p]:
			bad(at+"/path", "duplicate", p+" is mounted twice")
		}
		seen[p] = true
		for _, m := range spec.Mounts {
			if mp := path.Clean(m.Path); p == mp || strings.HasPrefix(p, mp+"/") {
				bad(at+"/path", "conflict", p+" is inside volume mount "+mp+"; write the file into the volume instead")
			}
		}
	}
}

// plan is what a spec needs that is not in it.
type plan struct {
	namespace, name, secret, image string
	archs                          []string
	claims                         map[string]string // volume id → claim
	labels                         map[string]string
	hash                           string
	login                          bool // the image has a login of its own (its Secret: secret + loginSuffix)
}

func quantity(n int64) resource.Quantity { return *resource.NewQuantity(n, resource.BinarySI) }

// build is the Job of a workload. It starts suspended: the Secret needs its
// uid to be removed with it, and the pod needs the Secret.
func build(s *containerv1.WorkloadSpec, p plan, c Config) *batchv1.Job {
	labels := map[string]string{labelWorkload: p.name}
	for k, v := range p.labels {
		labels[k] = v
	}
	pod := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: ptr.To(false), EnableServiceLinks: ptr.To(false),
		Subdomain: names, TerminationGracePeriodSeconds: ptr.To(int64((stopGrace(s, c, 0) + time.Second - 1) / time.Second)),
		SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(c.FSGroup), FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			// As on Kild's own machines: a process that is not root may still listen on port 80.
			Sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: "0"}}},
		// A silent node is given up after this long, which is also how a pod on it moves.
		Tolerations: []corev1.Toleration{
			{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To(int64(c.NodeLostSecs))},
			{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To(int64(c.NodeLostSecs))}},
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: hostLabel, WhenUnsatisfiable: corev1.ScheduleAnyway,
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kild.dev/resource": resourceLabel(s)}}}},
	}
	labels["kild.dev/resource"] = resourceLabel(s)
	pod.NodeSelector = map[string]string{corev1.LabelOSStable: "linux"}
	moved := batchv1.PodFailurePolicyActionIgnore
	if s.Labels["kild.task"] != "" { // a cron run or a migration: to do half of it twice is for its owner to decide
		moved = batchv1.PodFailurePolicyActionFailJob
	}
	if p.login { // the core's login for this image; it wins over the settings'
		pod.ImagePullSecrets = []corev1.LocalObjectReference{{Name: p.secret + loginSuffix}}
	}
	if c.RegistryAuth != "" {
		pod.ImagePullSecrets = append(pod.ImagePullSecrets, corev1.LocalObjectReference{Name: pullSecret})
	}
	if len(p.archs) > 0 {
		pod.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: archLabel, Operator: corev1.NodeSelectorOpIn, Values: p.archs}}}}}}}
	}
	if n := s.GetNetwork(); n != nil {
		pod.Hostname = n.Hostname
		if len(n.DnsServers) > 0 {
			pod.DNSPolicy, pod.DNSConfig = corev1.DNSNone, &corev1.PodDNSConfig{Nameservers: n.DnsServers, Searches: n.DnsSearch}
		}
	}
	proc := s.GetProcess()
	ct := corev1.Container{Name: container, Image: p.image, ImagePullPolicy: corev1.PullIfNotPresent, Command: literal(proc.GetEntrypoint()), Args: literal(proc.GetCommand()),
		WorkingDir: proc.GetWorkdir(), TTY: proc.GetTty(), Stdin: proc.GetTty(),
		SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(false)}}
	if c.PodSecurity == rootless {
		ct.SecurityContext.RunAsNonRoot = ptr.To(true)
		ct.SecurityContext.AllowPrivilegeEscalation = ptr.To(false)
		ct.SecurityContext.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	}
	if uid, gid, ok := uidOf(proc.GetUser()); ok {
		ct.SecurityContext.RunAsUser, ct.SecurityContext.RunAsGroup = &uid, gid
	}
	r := s.GetResources()
	ct.Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{}, Requests: corev1.ResourceList{}}
	set := func(name corev1.ResourceName, limit, request int64, q func(int64) resource.Quantity) {
		if limit > 0 {
			ct.Resources.Limits[name], request = q(limit), min(limit, request)
		}
		// Said also when it is 0: a limit alone would be taken as the request.
		ct.Resources.Requests[name] = q(request)
	}
	set(corev1.ResourceCPU, int64(r.GetCpuMillis()), c.CPURequest, func(n int64) resource.Quantity { return *resource.NewMilliQuantity(n, resource.DecimalSI) })
	set(corev1.ResourceMemory, int64(r.GetMemoryBytes()), c.MemoryRequestMiB<<20, quantity) //nolint:gosec // Validate caps it at 1 PiB
	for i, k := range keys(environment(s)) {
		ct.Env = append(ct.Env, corev1.EnvVar{Name: k, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: p.secret}, Key: "env-" + strconv.Itoa(i)}}})
	}
	for _, m := range s.Mounts {
		v := "volume-" + strconv.Itoa(len(pod.Volumes))
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: v, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: p.claims[m.VolumeId], ReadOnly: m.ReadOnly}}})
		// A folder of the volume, because its root holds lost+found, and databases want an empty folder.
		ct.VolumeMounts = append(ct.VolumeMounts, corev1.VolumeMount{Name: v, MountPath: path.Clean(m.Path), SubPath: "data", ReadOnly: m.ReadOnly})
	}
	if len(s.Files) > 0 {
		var items []corev1.KeyToPath
		for i, f := range s.Files {
			key := "file-" + strconv.Itoa(i)
			mode := int32(0o444)
			if f.Mode != 0 {
				mode = int32(f.Mode&0o777) | 0o440 //nolint:gosec // the files are root's: the service reads them through its group
			}
			items = append(items, corev1.KeyToPath{Key: key, Path: key, Mode: &mode})
			ct.VolumeMounts = append(ct.VolumeMounts, corev1.VolumeMount{Name: "files", MountPath: path.Clean(f.Path), SubPath: key, ReadOnly: true})
		}
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "files", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: p.secret, Items: items}}})
	}
	probe(&ct, s.GetHealth(), c.Health)
	pod.Containers = []corev1.Container{ct}
	core, _ := json.Marshal(s.Labels)
	start := time.Duration(cmp.Or(s.GetHealth().GetStartPeriodMs(), c.Health.StartPeriodMs)) * time.Millisecond
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.namespace, Name: p.name, Labels: labels,
			Annotations: map[string]string{annHash: p.hash, annSecret: p.secret, annWorkload: s.WorkloadId, annLabels: string(core), annStart: start.String()}},
		Spec: batchv1.JobSpec{Suspend: ptr.To(true), Parallelism: ptr.To(int32(1)), Completions: ptr.To(int32(1)), BackoffLimit: ptr.To(int32(0)),
			PodReplacementPolicy: ptr.To(batchv1.Failed), // never two pods of one workload
			PodFailurePolicy: &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{Action: moved,
				OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}}}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod}},
	}
}

func resourceLabel(s *containerv1.WorkloadSpec) string {
	return labelValue(cmp.Or(s.Labels["kild.resource"], s.WorkloadId))
}

// literal keeps Kubernetes from expanding $(NAME) in a command, which no other backend does.
func literal(args []string) (out []string) {
	for _, a := range args {
		out = append(out, strings.ReplaceAll(a, "$", "$$"))
	}
	return out
}

// environment is the workload's variables with those every backend adds for volumes.
func environment(s *containerv1.WorkloadSpec) map[string]string {
	out := map[string]string{}
	var list []string
	for i, m := range s.Mounts {
		name, at := cmp.Or(m.Name, m.VolumeId), path.Clean(m.Path)
		if i == 0 {
			for _, p := range []string{"KILD", "RAILWAY"} {
				out[p+"_VOLUME_NAME"], out[p+"_VOLUME_MOUNT_PATH"] = name, at
			}
		}
		list = append(list, fmt.Sprintf(`{"name":%q,"mountPath":%q}`, name, at))
	}
	if list != nil {
		out["KILD_VOLUMES"] = "[" + strings.Join(list, ",") + "]"
	}
	for k, v := range s.Env {
		out[k] = v
	}
	for _, kv := range gpu.Void(keys(s.Env)) { // an image's own variables are the cluster's to refuse (docs/05)
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

// payload is the workload's Secret: values are there once, and the spec beside them without values.
func payload(s *containerv1.WorkloadSpec) (map[string][]byte, error) {
	out := map[string][]byte{}
	env := environment(s)
	for i, k := range keys(env) {
		out["env-"+strconv.Itoa(i)] = []byte(env[k])
	}
	bare := proto.CloneOf(s)
	for k := range bare.Env {
		bare.Env[k] = ""
	}
	for i, f := range bare.Files {
		out["file-"+strconv.Itoa(i)], f.Content = f.Content, nil
	}
	b, err := proto.Marshal(bare)
	out[specKey] = b
	return out, err
}

// unpack is the way back.
func unpack(data map[string][]byte) (*containerv1.WorkloadSpec, error) {
	s := &containerv1.WorkloadSpec{}
	if err := proto.Unmarshal(data[specKey], s); err != nil {
		return nil, err
	}
	for i, k := range keys(environment(s)) {
		if _, own := s.Env[k]; own {
			s.Env[k] = string(data["env-"+strconv.Itoa(i)])
		}
	}
	for i, f := range s.Files {
		f.Content = data["file-"+strconv.Itoa(i)]
	}
	return s, nil
}

func stopGrace(s *containerv1.WorkloadSpec, c Config, override uint32) time.Duration {
	ms := c.StopGraceMs
	if g := s.GetStop().GetGracePeriodMs(); g > 0 {
		ms = g
	}
	if override > 0 {
		ms = override
	}
	return time.Duration(ms) * time.Millisecond
}

func seconds(ms, fallback uint32) int32 {
	if ms == 0 {
		ms = fallback
	}
	return int32(max(1, (ms+999)/1000)) //nolint:gosec // milliseconds of a uint32
}

// probe sets the health check. Failing it never kills the process: the core
// decides about restarts, so the kubelet only says whether the check passes.
func probe(ct *corev1.Container, h *containerv1.HealthCheck, d HealthDefaults) {
	if h.GetProbe() == nil {
		return
	}
	p := &corev1.Probe{PeriodSeconds: seconds(h.IntervalMs, d.IntervalMs), TimeoutSeconds: seconds(h.TimeoutMs, d.TimeoutMs), SuccessThreshold: 1}
	switch pr := h.Probe.(type) {
	case *containerv1.HealthCheck_Exec:
		p.Exec = &corev1.ExecAction{Command: []string{"/bin/sh", "-c", pr.Exec}}
	case *containerv1.HealthCheck_Http:
		p.HTTPGet = &corev1.HTTPGetAction{Path: cmp.Or(pr.Http.GetPath(), "/"), Port: intstr.FromInt32(int32(pr.Http.GetPort()))} //nolint:gosec // Validate: a port
	}
	// Until it passed once it is asked more often. The kubelet then runs the readiness check at once (prober_manager.go, manualTriggerCh).
	start := *p
	start.PeriodSeconds, start.FailureThreshold = min(p.PeriodSeconds, seconds(d.FirstMs, 1000)), never
	ct.StartupProbe = &start
	if !h.Continuous { // and never again
		return
	}
	p.FailureThreshold = int32(retries(h, d)) //nolint:gosec // a small count
	ct.ReadinessProbe = p
}

func retries(h *containerv1.HealthCheck, d HealthDefaults) uint32 {
	return max(1, min(1000, cmp.Or(h.GetRetries(), d.Retries)))
}
