// Package kubernetes is c/kubernetes and v/csi (D365, docs/05): an existing
// Kubernetes cluster as one place services run, and its storage classes as
// their volumes. It is a module of its own: client-go is several times the size
// of what Kild needs, and must never reach the kild binary.
//
// One workload is one Job with one pod. A Deployment or a StatefulSet would
// restart a process that ended, forget its exit code and its output, and fight
// the restart policy the core keeps. A Job leaves an ended pod where it is, and
// its pod failure policy starts another one, and only then, when the cluster
// itself took the pod away (a drain, an eviction, a node that went), also while
// Kild is off.
//
// Every environment is a namespace. Kild changes and deletes only what has its
// label, and refuses a namespace of its name that does not. Objects several
// workloads share are server-side applied under one field manager: a field
// somebody else changed is a conflict, which is told and not overwritten.
//
// Sources: Jobs and pod failure policies (kubernetes.io/docs/tasks/job/pod-failure-policy),
// server-side apply (kubernetes.io/docs/reference/using-api/server-side-apply),
// Strimzi on conflicts (strimzi.io/blog/2026/01/26/server-side-apply-in-strimzi),
// pod security standards (kubernetes.io/docs/concepts/security/pod-security-standards),
// names of pods (kubernetes.io/docs/concepts/services-networking/dns-pod-service).
package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ID and CSI are the two components of this module.
const (
	ID      = "c/kubernetes"
	CSI     = "v/csi"
	Version = "0.1.0"
	docsURL = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/kubernetes.mdx"
)

// Config is the settings of both components; each shows the ones it uses.
type Config struct {
	Kubeconfig      string `json:"kubeconfig"`
	Context         string `json:"context"`
	NamespacePrefix string `json:"namespacePrefix"`
	FieldManager    string `json:"fieldManager"`
	OnDrift         string `json:"onDrift"` // report | overwrite
	QPS             int    `json:"requestsPerSecond"`
	RequestSeconds  int    `json:"requestTimeoutSeconds"`
	CheckSeconds    int    `json:"apiCheckSeconds"`
	ExpiryWarnDays  int    `json:"expiryWarnDays"`
	InsideSecs      int    `json:"insideTimeoutSeconds"`

	// c/kubernetes
	ResyncMinutes    int            `json:"resyncMinutes"`
	NetworkPolicy    bool           `json:"networkPolicy"`
	PodSecurity      string         `json:"podSecurity"` // restricted | baseline
	FSGroup          int64          `json:"fsGroup"`
	RegistryAddress  string         `json:"registryAddress"`
	RegistryAuth     string         `json:"registryAuth"`
	ImageCheckSecs   int            `json:"imageCheckSeconds"`
	PullGraceSecs    int            `json:"pullGraceSeconds"`
	NodeLostSecs     int            `json:"nodeLostSeconds"`
	NamespaceMinutes int            `json:"namespaceGraceMinutes"`
	CPURequest       int64          `json:"cpuRequestMillis"`
	MemoryRequestMiB int64          `json:"memoryRequestMiB"`
	StopGraceMs      uint32         `json:"stopGraceMs"`
	MaxMounts        int            `json:"maxMounts"`
	StatsSeconds     int            `json:"statsSeconds"`
	StuckSecs        int            `json:"stuckPodSeconds"`
	Health           HealthDefaults `json:"healthDefaults"`

	// v/csi
	StorageClass  string `json:"storageClass"`
	SnapshotClass string `json:"snapshotClass"`
	DefaultGiB    int    `json:"defaultSizeGiB"`
	WaitSeconds   int    `json:"waitSeconds"`
	UsageSeconds  int    `json:"usageCacheSeconds"`
}

// HealthDefaults fill probe fields a spec leaves at zero.
type HealthDefaults struct {
	IntervalMs    uint32 `json:"intervalMs"`
	TimeoutMs     uint32 `json:"timeoutMs"`
	Retries       uint32 `json:"retries"`
	StartPeriodMs uint32 `json:"startPeriodMs"`
	FirstMs       uint32 `json:"firstMs"` // the checks while a workload starts; 0: a config saved before it
}

const connectionProps = `
    "kubeconfig": {"type": "string", "writeOnly": true, "x-secret": true, "maxLength": 262144, "title": "Kubeconfig", "x-action": "test",
      "description": "Paste the output of kubectl config view --raw --minify --flatten. Encrypted, and never shown again. Kild runs no program and reads no file it names, so it must have the token or the certificate in it. Empty: the service account of the pod Kild runs in.", "x-ui": {"group": "Cluster", "order": 1, "widget": "textarea"}},
    "context": {"type": "string", "default": "", "maxLength": 253, "title": "Context", "description": "Which context of the kubeconfig to use. Empty: its current one.", "x-ui": {"group": "Cluster", "order": 2, "advanced": true}},
    "namespacePrefix": {"type": "string", "default": "kild-", "pattern": "^[a-z][a-z0-9-]{0,30}$", "title": "Namespace prefix",
      "description": "Every environment gets a namespace of its own, named with this and its id. The volumes component must have the same prefix. Changing it moves nothing: what runs stays where it is until it is deployed again.", "x-ui": {"group": "Cluster", "order": 3}},
    "fieldManager": {"type": "string", "default": "kild", "pattern": "^[a-z0-9][a-z0-9-]{0,60}$", "title": "Field manager", "description": "The name the cluster notes beside every field Kild sets.", "x-ui": {"group": "Changes", "order": 21, "advanced": true}},
    "onDrift": {"type": "string", "default": "report", "enum": ["report", "overwrite"], "title": "Changes by others",
      "description": "What Kild does when somebody changes a field it has set. report: leave it, and say what differs in Test connection and in the log. overwrite: put Kild's value back.", "x-ui": {"group": "Changes", "order": 20, "widget": "radio"}},
    "requestsPerSecond": {"type": "integer", "default": 50, "minimum": 1, "maximum": 1000, "title": "Requests per second", "description": "The most Kild asks of the cluster's API; short bursts may be twice that.", "x-ui": {"group": "Cluster", "order": 8, "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "description": "Kild gives a request up after this long without an answer. Logs, shells and the traffic of services are never cut.", "x-ui": {"group": "Cluster", "order": 9, "unit": "s", "advanced": true}},
    "apiCheckSeconds": {"type": "integer", "default": 10, "minimum": 1, "maximum": 600, "title": "Check the cluster every", "description": "While the cluster does not answer, nothing is restarted or removed.", "x-ui": {"group": "Cluster", "order": 10, "unit": "s", "advanced": true}},
    "expiryWarnDays": {"type": "integer", "default": 14, "minimum": 0, "maximum": 365, "title": "Warn before the credentials end", "description": "Test connection says it.", "x-ui": {"group": "Cluster", "order": 11, "unit": "days"}},
    "insideTimeoutSeconds": {"type": "integer", "default": 10, "minimum": 1, "maximum": 600, "title": "Measure inside a container for at most", "description": "How long the commands may take that read the size of a volume, the CPU and the memory in a container.", "x-ui": {"group": "Cluster", "order": 12, "unit": "s", "advanced": true}}`

var containerSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Kubernetes",
  "description": "Runs services, databases and cron jobs in namespaces of a cluster you already have. Test connection says what the cluster is, and which rights are missing.",
  "properties": {` + connectionProps + `,
    "resyncMinutes": {"type": "integer", "default": 10, "minimum": 1, "maximum": 1440, "title": "Compare with the cluster every", "description": "How often the shared objects of every environment are looked at again. Changes of services are seen at once.", "x-ui": {"group": "Changes", "order": 22, "unit": "min"}},
    "networkPolicy": {"type": "boolean", "default": true, "title": "Keep environments apart", "description": "A network policy per environment lets its services reach each other and nothing else reach them. It holds only when the cluster's network plugin enforces policies: Test connection says so.", "x-ui": {"group": "Security", "order": 30}},
    "podSecurity": {"type": "string", "default": "restricted", "enum": ["restricted", "baseline"], "title": "Pod security",
      "description": "restricted: no process runs as root, so an image that does needs Run as user on its service. baseline: root in the container is allowed, privileged pods are not.", "x-ui": {"group": "Security", "order": 31, "widget": "radio"}},
    "fsGroup": {"type": "integer", "default": 10001, "minimum": 1, "maximum": 2147483647, "title": "Volume group", "description": "The group that may write the volumes, whatever user a service runs as.", "x-ui": {"group": "Security", "order": 32, "advanced": true}},
    "registryAddress": {"type": "string", "default": "", "maxLength": 253, "pattern": "^([A-Za-z0-9.-]+(:[0-9]{1,5})?)?$", "title": "Address of Kild's registry", "description": "How the cluster's nodes reach the registry with the images Kild builds, for example registry.example.com. Needed for services built from a repository.", "x-ui": {"group": "Images", "order": 40}},
    "registryAuth": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Registry logins", "description": "The old place for logins, as a Docker config.json. Settings, Registries is easier: it checks each login, and works for workspaces and projects too. A login there wins over one here. Encrypted, and given to the cluster as a pull secret.", "x-ui": {"group": "Images", "order": 41, "widget": "textarea"}},
    "imageCheckSeconds": {"type": "integer", "default": 10, "minimum": 0, "maximum": 300, "title": "Look at an image for at most", "description": "Before a deployment Kild asks the registry which user an image runs as. 0: it does not.", "x-ui": {"group": "Images", "order": 42, "unit": "s", "advanced": true}},
    "pullGraceSeconds": {"type": "integer", "default": 60, "minimum": 0, "maximum": 3600, "title": "Keep trying a pull for", "description": "The cluster repeats a failed pull. After this long the deployment fails with its reason.", "x-ui": {"group": "Images", "order": 43, "unit": "s", "advanced": true}},
    "cpuRequestMillis": {"type": "integer", "default": 50, "minimum": 0, "maximum": 100000, "title": "CPU set aside", "description": "What a node must have free for each replica (or its limit, if that is less). 1000 is one core.", "x-ui": {"group": "Limits", "order": 50}},
    "memoryRequestMiB": {"type": "integer", "default": 128, "minimum": 0, "maximum": 1048576, "title": "Memory set aside", "description": "What a node must have free for each replica (or its limit, if that is less).", "x-ui": {"group": "Limits", "order": 51, "unit": "MiB"}},
    "maxMounts": {"type": "integer", "default": 3, "minimum": 1, "maximum": 16, "title": "Volumes per service", "description": "Keep in step with limits.service.volumes.", "x-ui": {"group": "Limits", "order": 52, "advanced": true}},
    "stopGraceMs": {"type": "integer", "default": 10000, "minimum": 1000, "maximum": 3600000, "title": "Default stop grace period", "x-ui": {"group": "Limits", "order": 53, "unit": "ms"}},
    "nodeLostSeconds": {"type": "integer", "default": 300, "minimum": 10, "maximum": 86400, "title": "Give a silent node up after", "description": "A service without a volume then starts on another node. One with a volume waits, because the silent node may still write it.", "x-ui": {"group": "Limits", "order": 54, "unit": "s"}},
    "stuckPodSeconds": {"type": "integer", "default": 60, "minimum": 1, "maximum": 86400, "title": "Wait for an ended pod for", "description": "How long after a pod should have ended Kild still waits for its node to confirm it.", "x-ui": {"group": "Limits", "order": 56, "unit": "s", "advanced": true}},
    "namespaceGraceMinutes": {"type": "integer", "default": 60, "minimum": 1, "maximum": 525600, "title": "Remove an empty namespace after", "description": "Only one Kild made, and only when nothing is in it: no service, no volume or snapshot, and nothing of anybody else. Kild looks for pods, jobs, cron jobs, deployments, stateful and daemon sets, services, ingresses, secrets and config maps; it cannot see other kinds, for example those of an operator.", "x-ui": {"group": "Changes", "order": 23, "unit": "min"}},
    "statsSeconds": {"type": "integer", "default": 5, "minimum": 1, "maximum": 600, "title": "Measure at most every", "description": "CPU and memory come from the cluster's metrics API. Without one Kild reads them inside the container.", "x-ui": {"group": "Limits", "order": 55, "unit": "s", "advanced": true}},
    "healthDefaults": {"type": "object", "title": "Health check defaults", "x-ui": {"group": "Health", "order": 60},
      "properties": {
        "intervalMs": {"type": "integer", "default": 10000, "minimum": 1000, "maximum": 3600000, "title": "Interval", "x-ui": {"unit": "ms"}},
        "timeoutMs": {"type": "integer", "default": 5000, "minimum": 1000, "maximum": 600000, "title": "Timeout", "x-ui": {"unit": "ms"}},
        "retries": {"type": "integer", "default": 3, "minimum": 1, "maximum": 100, "title": "Failures before unhealthy"},
        "startPeriodMs": {"type": "integer", "default": 0, "minimum": 0, "maximum": 3600000, "title": "Start period", "x-ui": {"unit": "ms"}},
        "firstMs": {"type": "integer", "default": 1000, "minimum": 1000, "maximum": 3600000, "title": "First checks", "description": "How often a service is checked while it starts, until it passes once. Kubernetes counts in whole seconds.", "x-ui": {"unit": "ms"}}}}
  }
}`)

var volumeSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Kubernetes volumes",
  "description": "Volumes for services that run on Kubernetes: a claim each, from a storage class of the cluster.",
  "properties": {` + connectionProps + `,
    "storageClass": {"type": "string", "default": "", "maxLength": 253, "title": "Storage class", "description": "Where new volumes come from. Empty: the cluster's default class. Volumes that exist keep theirs.", "x-options": {"rpc": "storageClass", "dependsOn": ["kubeconfig", "context"]}, "x-ui": {"group": "Volumes", "order": 12}},
    "snapshotClass": {"type": "string", "default": "", "maxLength": 253, "title": "Snapshot class", "description": "Needed for snapshots. Empty: volumes have none. It must be of the same driver as the storage class.", "x-options": {"rpc": "snapshotClass", "dependsOn": ["kubeconfig", "context"]}, "x-ui": {"group": "Volumes", "order": 13}},
    "defaultSizeGiB": {"type": "integer", "default": 10, "minimum": 1, "maximum": 65536, "title": "Default size", "x-ui": {"group": "Volumes", "order": 14, "unit": "GiB"}},
    "waitSeconds": {"type": "integer", "default": 120, "minimum": 5, "maximum": 3600, "title": "Wait for the storage", "description": "How long a snapshot may take to be ready.", "x-ui": {"group": "Volumes", "order": 15, "unit": "s", "advanced": true}},
    "usageCacheSeconds": {"type": "integer", "default": 60, "minimum": 1, "maximum": 3600, "title": "Measure at most every", "x-ui": {"group": "Volumes", "order": 16, "unit": "s", "advanced": true}}
  }
}`)

// New is the Factory of c/kubernetes.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	b := newBackend(env)
	return &sdk.Plugin{
		Info: sdk.Info{ID: ID, Kind: "container", Version: Version, DisplayName: "Kubernetes", Icon: "ship-wheel", DocsURL: docsURL,
			Description:    "Runs services in namespaces of a cluster you already have.",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: containerSchema, ConfigVersion: 1, Stability: "beta",
			Provides: []string{"exec.tty", "restart-survival", "volume.claim", "network.foreign"}},
		Configure: b.configure, Test: b.test, Health: b.health, Close: b.close,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(containerv1connect.NewContainerServiceHandler(b, opts...))
		},
	}, nil
}

// NewCSI is the Factory of v/csi.
func NewCSI(env *sdk.Env) (*sdk.Plugin, error) {
	d := &driver{env: env, used: map[string]usage{}}
	return &sdk.Plugin{
		Info: sdk.Info{ID: CSI, Kind: "volume", Version: Version, DisplayName: "Kubernetes volumes", Icon: "hard-drive", DocsURL: docsURL,
			Description:    "Volumes from a storage class of your cluster, for services on Kubernetes.",
			Contracts:      map[string][]string{"volume": {"1.0"}},
			InstanceSchema: volumeSchema, ConfigVersion: 1, Stability: "beta", Provides: []string{"volume.claim"}},
		Configure: d.configure, Test: d.test, Health: d.health, ResolveOptions: d.options, Close: d.close,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(volumev1connect.NewVolumeServiceHandler(d, opts...))
		},
	}, nil
}

func decode(raw json.RawMessage) (Config, error) { return sdk.Decode[Config](raw) }

func done(ctx context.Context) bool { return ctx.Err() != nil }
