// Package bk is what b/dockerfile and b/railpack share: the BuildKit daemon
// pool (started on demand, helper binaries downloaded and verified on first
// use), source checkout (hardened git, verified archives), buildctl runs with
// their progress turned into builder.v1 step events, and image inspection in
// the registry after the push.
//
// BuildKit is driven through buildctl (from the same pinned release as
// buildkitd) rather than the moby/buildkit Go client: the CLI is BuildKit's
// stable interface, it is exactly how Railpack documents production use
// (https://railpack.com/platforms/running-railpack-in-production), and it
// keeps BuildKit's large dependency tree out of the single Kild binary.
package bk

import (
	"encoding/json"
	"fmt"
	"github.com/lu2000luk/kild/core/slowhost"
	"github.com/lu2000luk/kild/sdk/go/schema"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the instance config both builders share.
type Config struct {
	BuildkitAddress        string   `json:"buildkitAddress"`
	WorkDir                string   `json:"workDir"`
	SecretDir              string   `json:"secretDir"`
	Rootless               string   `json:"rootless"`
	Registry               string   `json:"registry"`
	RegistryInsecure       bool     `json:"registryInsecure"`
	Platforms              []string `json:"platforms"`
	MaxParallel            int      `json:"maxParallel"`
	BuildTimeoutSeconds    int      `json:"buildTimeoutSeconds"`
	GitTimeoutSeconds      int      `json:"gitTimeoutSeconds"`
	GitSubmodules          bool     `json:"gitSubmodules"`
	GitLFS                 bool     `json:"gitLfs"`
	AllowLocalSources      bool     `json:"allowLocalSources"`
	MaxSourceMB            int      `json:"maxSourceMB"`
	KeepResultsHours       int      `json:"keepResultsHours"`
	DetachGraceSeconds     int      `json:"detachGraceSeconds"`
	DaemonStartSeconds     int      `json:"daemonStartSeconds"`
	EmulatorHangSeconds    int      `json:"emulatorHangSeconds"`
	DaemonKeepStorageMB    int      `json:"daemonKeepStorageMB"`
	DaemonExtraArgs        []string `json:"daemonExtraArgs"`
	LayerListSeconds       int      `json:"layerListSeconds"`
	LayerServices          int      `json:"layerServices"`
	CompareSourceMB        int      `json:"compareSourceMB"`
	CompareSourceFiles     int      `json:"compareSourceFiles"`
	HelperMirror           string   `json:"helperMirror"`
	DownloadTimeoutSeconds int      `json:"downloadTimeoutSeconds"`
	StatusLines            bool     `json:"statusLines"`
	Mirrors                bool     `json:"mirrors"`
	MirrorPrefix           string   `json:"mirrorPrefix"`
	MirrorUpstreams        []string `json:"mirrorUpstreams"`
}

// SharedSchema is the JSON Schema properties every BuildKit builder accepts,
// to splice into a builder's instance schema.
const SharedSchema = `
    "registry": {"type": "string", "default": "127.0.0.1:5100", "minLength": 1, "title": "Registry",
      "description": "host:port images are pushed to when a build names no image. Default: the embedded registry (registry.listen).", "x-ui": {"group": "Output", "order": 1}},
    "registryInsecure": {"type": "boolean", "default": true, "title": "Plain HTTP registry",
      "description": "Push over HTTP. Right for the embedded registry on loopback; turn off for a registry with TLS.", "x-ui": {"group": "Output", "order": 2}},
    "platforms": {"type": "array", "items": {"type": "string", "pattern": "^linux/(amd64|arm64|riscv64)$"}, "default": [], "uniqueItems": true,
      "title": "Platforms", "description": "What this builder builds for. Empty: this machine's processor, and the others with emulation, which comes with BuildKit. A list only takes some away. With a BuildKit daemon of your own it says what that one can build.", "x-ui": {"group": "Output", "order": 3, "widget": "tags"}},
    "buildkitAddress": {"type": "string", "default": "", "title": "BuildKit daemon",
      "description": "unix:///path or tcp://host:port of an existing daemon. Empty: start one on this host when the first build needs it (shared by every builder here).",
      "x-ui": {"group": "Daemon", "order": 10}},
    "rootless": {"type": "string", "enum": ["auto", "always", "never"], "default": "auto", "title": "Rootless",
      "description": "auto: rootful when kild runs as root, rootless otherwise (needs newuidmap/newgidmap and a /etc/subuid entry).",
      "x-ui": {"group": "Daemon", "order": 11, "widget": "radio"}},
    "workDir": {"type": "string", "default": "", "title": "Work directory",
      "description": "BuildKit's state, downloaded helpers and checkouts. Empty: a _buildkit folder next to the component state directories.",
      "x-ui": {"group": "Daemon", "order": 12, "advanced": true}},
    "secretDir": {"type": "string", "default": "", "title": "Folder for registry logins",
      "description": "Where a build's registry logins are while it runs. A folder in memory, such as one in /run, keeps them off the disk. Empty: in the work directory. They are deleted with the build.",
      "x-ui": {"group": "Daemon", "order": 12, "advanced": true}},
    "daemonKeepStorageMB": {"type": "integer", "default": 10240, "minimum": 512, "maximum": 10485760, "title": "Daemon cache limit",
      "description": "BuildKit garbage-collects its own cache above this size.", "x-ui": {"group": "Daemon", "order": 13, "unit": "MB", "advanced": true}},
    "emulatorHangSeconds": {"type": "integer", "default": 120, "minimum": 0, "maximum": 3600, "title": "Wait after an emulator crash",
      "description": "When a program crashes under emulation, its step sometimes never ends. If the step says nothing more for this long, the build is stopped with the reason. 0: never.",
      "x-ui": {"group": "Daemon", "order": 13, "advanced": true, "unit": "s"}},
    "daemonStartSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Daemon start timeout",
      "x-ui": {"group": "Daemon", "order": 14, "unit": "s", "advanced": true}},
    "daemonExtraArgs": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Extra daemon flags",
      "description": "Appended to buildkitd's command line, e.g. --oci-worker-no-process-sandbox for rootless hosts without a usable /proc.",
      "x-ui": {"group": "Daemon", "order": 15, "widget": "tags", "advanced": true}},
    "layerListSeconds": {"type": "integer", "default": 120, "minimum": 1, "maximum": 1800, "title": "Layer list timeout",
      "description": "How long BuildKit may take to list its layers after a build. Without the list the build's layers show as shared.",
      "x-ui": {"group": "Daemon", "order": 15, "unit": "s", "advanced": true}},
    "layerServices": {"type": "integer", "default": 50, "minimum": 1, "maximum": 1000, "title": "Services remembered for a layer",
      "description": "The build cache page names at most this many services for one layer, the last ones that used it.",
      "x-ui": {"group": "Daemon", "order": 15, "advanced": true}},
    "helperMirror": {"type": "string", "default": "https://github.com", "minLength": 1, "title": "Download mirror",
      "description": "Base URL the pinned BuildKit, Railpack and RootlessKit releases are downloaded from (GitHub release paths). Downloads are checked against pinned sha256 digests.",
      "x-ui": {"group": "Daemon", "order": 16, "advanced": true}},
    "downloadTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 10, "maximum": 7200, "title": "Download timeout",
      "x-ui": {"group": "Daemon", "order": 17, "unit": "s", "advanced": true}},
    "mirrors": {"type": "boolean", "default": true, "title": "Pull through Kild's cache",
      "description": "The daemon Kild starts pulls base images through the registry's pull-through cache (registry.mirror.*), and from the upstream when the cache cannot answer. A change restarts the daemon once no build runs.",
      "x-ui": {"group": "Daemon", "order": 18}},
    "mirrorPrefix": {"type": "string", "default": "mirror", "minLength": 1, "pattern": "^[a-z0-9]+([._-][a-z0-9]+)*$", "title": "Cache path",
      "description": "registry.mirror.prefix of the registry: images are pulled from <registry>/<prefix>/<upstream>/<name>.", "x-ui": {"group": "Daemon", "order": 19, "advanced": true}},
    "mirrorUpstreams": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "uniqueItems": true, "title": "Cached upstreams",
      "description": "Registries pulled through the cache (docker.io, ghcr.io…). Empty: the registry's default list (registry.mirror.upstreams).", "x-ui": {"group": "Daemon", "order": 20, "widget": "tags", "advanced": true}},
    "maxParallel": {"type": "integer", "default": 2, "minimum": 1, "maximum": 64, "title": "Parallel builds",
      "description": "Builds beyond this wait for a slot. How much CPU and memory one build may use is builder.limits.cpu and builder.limits.memory in Settings, for the server or a project.", "x-ui": {"group": "Limits", "order": 20}},
    "buildTimeoutSeconds": {"type": "integer", "default": 3600, "minimum": 30, "maximum": 86400, "title": "Build timeout",
      "description": "Default when a build request sets none.", "x-ui": {"group": "Limits", "order": 21, "unit": "s"}},
    "gitTimeoutSeconds": {"type": "integer", "default": 300, "minimum": 10, "maximum": 7200, "title": "Clone timeout", "x-ui": {"group": "Limits", "order": 22, "unit": "s"}},
    "maxSourceMB": {"type": "integer", "default": 2048, "minimum": 1, "maximum": 1048576, "title": "Largest source",
      "description": "Archives and checkouts larger than this are refused.", "x-ui": {"group": "Limits", "order": 23, "unit": "MB"}},
    "keepResultsHours": {"type": "integer", "default": 24, "minimum": 1, "maximum": 8760, "title": "Keep finished builds",
      "description": "How long a finished build's result is kept, so a caller can reattach after a restart.", "x-ui": {"group": "Limits", "order": 24, "unit": "h", "advanced": true}},
    "detachGraceSeconds": {"type": "integer", "default": 120, "minimum": 1, "maximum": 86400, "title": "Unwatched build grace",
      "description": "A build nobody is attached to is cancelled after this.", "x-ui": {"group": "Limits", "order": 25, "unit": "s", "advanced": true}},
    "gitSubmodules": {"type": "boolean", "default": false, "title": "Clone submodules", "x-ui": {"group": "Source", "order": 30}},
    "gitLfs": {"type": "boolean", "default": false, "title": "Fetch Git LFS files", "description": "Needs git-lfs on the build host.", "x-ui": {"group": "Source", "order": 31}},
    "allowLocalSources": {"type": "boolean", "default": false, "title": "Allow file:// git sources",
      "description": "Lets builds clone repositories from this host's filesystem. Off: only https and http.", "x-ui": {"group": "Source", "order": 32, "advanced": true}},
    "compareSourceMB": {"type": "integer", "default": 256, "minimum": 0, "maximum": 1048576, "title": "Largest source to compare",
      "description": "Kild compares the files of a build with those of the one before, to say why a step ran again. The build waits for it, so larger sources are not compared. 0: never.",
      "x-ui": {"group": "Source", "order": 34, "unit": "MB", "advanced": true}},
    "compareSourceFiles": {"type": "integer", "default": 50000, "minimum": 1, "maximum": 10000000, "title": "Most files to compare",
      "description": "Sources with more files are not compared either.", "x-ui": {"group": "Source", "order": 35, "advanced": true}},
    "statusLines": {"type": "boolean", "default": true, "title": "Progress lines in logs",
      "description": "Log BuildKit's finished transfer lines (pulls, pushes, context uploads).", "x-ui": {"group": "Source", "order": 33, "advanced": true}}`

// Schema builds a builder's instance schema from its own properties and the shared ones.
func Schema(title, own string) []byte {
	props := SharedSchema
	if strings.TrimSpace(own) != "" {
		props = own + "," + props
	}
	return []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "` + title + `",
  "properties": {` + props + `
  }
}`)
}

// workDir resolves the shared work directory: by default a _buildkit folder
// next to the component instance state directories, so every builder on this
// host shares one daemon and one download of each helper.
func (c *Config) workDir(stateDir string) string {
	if c.WorkDir != "" {
		return c.WorkDir
	}
	if stateDir != "" {
		return filepath.Join(filepath.Dir(stateDir), "_buildkit")
	}
	return filepath.Join(os.TempDir(), "kild-buildkit")
}

// rootless says whether the daemon Kild starts runs without root.
func (c *Config) rootless() bool {
	return c.Rootless == "always" || (c.Rootless != "never" && !isRoot())
}

// daemonStart is daemonStartSeconds, longer on a slow server.
func (c *Config) daemonStart() time.Duration {
	return slowhost.Stretch(nil, time.Duration(max(1, c.DaemonStartSeconds))*time.Second)
}

func (c *Config) buildTimeout(ms uint32) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return time.Duration(max(30, c.BuildTimeoutSeconds)) * time.Second
}

// WithDefaults lays raw over the schema's defaults (top level), so a partial
// config never leaves a field at its zero value.
// shortcut: copied in bc/local and g/upload too; move into sdk.Config.Set once the SDK applies defaults itself.
func WithDefaults(schemaJSON []byte, raw json.RawMessage) (json.RawMessage, error) {
	s, err := schema.Compile(schemaJSON)
	if err != nil {
		return nil, err
	}
	m := s.Defaults()
	if m == nil {
		m = map[string]any{}
	}
	if len(raw) > 0 && string(raw) != "null" {
		var over map[string]any
		if err := json.Unmarshal(raw, &over); err != nil {
			return nil, fmt.Errorf("config is not a JSON object: %w", err)
		}
		for k, v := range over {
			m[k] = v
		}
	}
	return json.Marshal(m)
}
