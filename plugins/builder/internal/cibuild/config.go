// Package cibuild is the flow b/gl and b/fj share (D216): wait for the CI
// run of a commit on a forge, skip the deployment when it did not succeed,
// download the artifact it kept and wrap it in an image with the shared
// artifact package. Each forge's API is a Forge; b/gh predates this package
// and keeps its own flow.
package cibuild

import (
	"crypto/x509"
	"errors"
	"strings"
)

// Config is the instance config both builders share; each declares the
// fields in its own schema (Schema).
type Config struct {
	APIURL                 string   `json:"apiURL"`
	Token                  string   `json:"token"`
	CACert                 string   `json:"caCert"`
	CancelOnAbort          bool     `json:"cancelOnAbort"`
	StreamLogs             bool     `json:"streamLogs"`
	LogMaxKB               int      `json:"logMaxKB"`
	PollIntervalSeconds    int      `json:"pollIntervalSeconds"`
	PollMaxSeconds         int      `json:"pollMaxSeconds"`
	RunAppearSeconds       int      `json:"runAppearSeconds"`
	WaitTimeoutSeconds     int      `json:"waitTimeoutSeconds"`
	RequestTimeoutSeconds  int      `json:"requestTimeoutSeconds"`
	RetryLimit             int      `json:"retryLimit"`
	RateLimitMaxWaitSecs   int      `json:"rateLimitMaxWaitSeconds"`
	PipelinesConsidered    int      `json:"pipelinesConsidered"`
	DownloadTimeoutSeconds int      `json:"downloadTimeoutSeconds"`
	BuildTimeoutSeconds    int      `json:"buildTimeoutSeconds"`
	MaxArtifactMB          int      `json:"maxArtifactMB"`
	MaxExtractedMB         int      `json:"maxExtractedMB"`
	MaxFiles               int      `json:"maxFiles"`
	DetectDownloadMB       int      `json:"detectDownloadMB"`
	MinVersion             string   `json:"minVersion"`
	MinGiteaVersion        string   `json:"minGiteaVersion"`
	StaticBase             string   `json:"staticBase"`
	GlibcBase              string   `json:"glibcBase"`
	MuslBase               string   `json:"muslBase"`
	AppDir                 string   `json:"appDir"`
	BaseViaMirror          bool     `json:"baseViaMirror"`
	MirrorPrefix           string   `json:"mirrorPrefix"`
	InsecureRegistries     []string `json:"insecureRegistries"`
	Registry               string   `json:"registry"`
	RegistryInsecure       bool     `json:"registryInsecure"`
	RegistryUsername       string   `json:"registryUsername"`
	RegistryPassword       string   `json:"registryPassword"`
	Platforms              []string `json:"platforms"`
	WorkDir                string   `json:"workDir"`
	KeepResultsHours       int      `json:"keepResultsHours"`
	DetachGraceSeconds     int      `json:"detachGraceSeconds"`
}

// caPool is the system roots plus caCert; nil when caCert is empty.
func caPool(pem string) (*x509.CertPool, error) {
	if strings.TrimSpace(pem) == "" {
		return nil, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM([]byte(pem)) {
		return nil, errors.New("caCert holds no PEM certificate: paste the CA's certificate, from -----BEGIN CERTIFICATE----- to -----END CERTIFICATE-----, or clear the field")
	}
	return pool, nil
}

// Schema is a builder's instance schema: its forge fields (apiURL, token and
// anything of its own, as JSON properties without braces) then the shared ones.
func Schema(title, forgeGroup, forgeProps string) []byte {
	return []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "` + title + `",
  "properties": {
    ` + forgeProps + `,
    "caCert": {"type": "string", "default": "", "title": "CA certificate",
      "description": "For a self-hosted server whose TLS certificate comes from your own CA: the CA's certificate in PEM. Trusted in addition to the system's roots, for this builder only.", "x-ui": {"group": "` + forgeGroup + `", "order": 3, "widget": "textarea", "placeholder": "-----BEGIN CERTIFICATE-----", "advanced": true}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "x-ui": {"group": "` + forgeGroup + `", "order": 4, "unit": "s", "advanced": true}},
    "retryLimit": {"type": "integer", "default": 5, "minimum": 0, "maximum": 100, "title": "Retries while waiting",
      "description": "Failed requests in a row tolerated while waiting (network blips, server errors) before the build fails.", "x-ui": {"group": "` + forgeGroup + `", "order": 5, "advanced": true}},
    "rateLimitMaxWaitSeconds": {"type": "integer", "default": 300, "minimum": 1, "maximum": 3600, "title": "Longest rate limit pause",
      "description": "A 429 answer pauses polling for its Retry-After, at most this long at a time.", "x-ui": {"group": "` + forgeGroup + `", "order": 6, "unit": "s", "advanced": true}},
    "cancelOnAbort": {"type": "boolean", "default": false, "title": "Cancel CI when the deployment is cancelled",
      "description": "Cancelling the deployment while it waits also cancels the CI run. Needs a token that may write (GitLab: api scope and the Developer role; Forgejo: write:repository).", "x-ui": {"group": "Waiting for CI", "order": 9}},
    "pollIntervalSeconds": {"type": "integer", "default": 10, "minimum": 1, "maximum": 3600, "title": "Poll interval",
      "description": "How often Kild asks about the run it waits for, at first. It backs off while nothing changes.", "x-ui": {"group": "Waiting for CI", "order": 10, "unit": "s"}},
    "pollMaxSeconds": {"type": "integer", "default": 60, "minimum": 1, "maximum": 3600, "title": "Longest poll interval",
      "description": "The interval grows by half each time nothing changed, up to this.", "x-ui": {"group": "Waiting for CI", "order": 11, "unit": "s", "advanced": true}},
    "runAppearSeconds": {"type": "integer", "default": 600, "minimum": 1, "maximum": 86400, "title": "Wait for the run to start",
      "description": "A commit with no CI run after this fails the build (CI may not run on this branch).", "x-ui": {"group": "Waiting for CI", "order": 12, "unit": "s"}},
    "waitTimeoutSeconds": {"type": "integer", "default": 7200, "minimum": 1, "maximum": 604800, "title": "Wait for the run to finish",
      "description": "Longest Kild waits for a CI run to complete.", "x-ui": {"group": "Waiting for CI", "order": 13, "unit": "s"}},
    "pipelinesConsidered": {"type": "integer", "default": 5, "minimum": 1, "maximum": 100, "title": "Runs considered per commit",
      "description": "A commit can have several runs (retries, schedules); Kild looks at this many, newest first, and takes the newest successful one.", "x-ui": {"group": "Waiting for CI", "order": 14, "advanced": true}},
    "streamLogs": {"type": "boolean", "default": true, "title": "Show the CI log", "description": "Copy the CI job's log into the deployment's build log while it runs.", "x-ui": {"group": "Waiting for CI", "order": 15}},
    "logMaxKB": {"type": "integer", "default": 1024, "minimum": 1, "maximum": 1048576, "title": "CI log kept", "description": "The most of the CI log copied into the build log; the rest stays on the forge.", "x-ui": {"group": "Waiting for CI", "order": 16, "unit": "KB", "advanced": true}},
    "maxArtifactMB": {"type": "integer", "default": 2048, "minimum": 1, "maximum": 1048576, "title": "Largest artifact", "x-ui": {"group": "Artifact", "order": 20, "unit": "MB"}},
    "maxExtractedMB": {"type": "integer", "default": 8192, "minimum": 1, "maximum": 1048576, "title": "Largest unpacked artifact",
      "description": "Protects the disk from archives that unpack to far more than they weigh.", "x-ui": {"group": "Artifact", "order": 21, "unit": "MB"}},
    "maxFiles": {"type": "integer", "default": 100000, "minimum": 1, "maximum": 10000000, "title": "Most files in an artifact", "x-ui": {"group": "Artifact", "order": 22, "advanced": true}},
    "downloadTimeoutSeconds": {"type": "integer", "default": 1800, "minimum": 1, "maximum": 86400, "title": "Download timeout", "x-ui": {"group": "Artifact", "order": 23, "unit": "s", "advanced": true}},
    "detectDownloadMB": {"type": "integer", "default": 256, "minimum": 0, "maximum": 1048576, "title": "Detect download limit",
      "description": "Detect downloads the latest artifact up to this size to propose the executable. 0: never.", "x-ui": {"group": "Artifact", "order": 24, "unit": "MB", "advanced": true}},
    "staticBase": {"type": "string", "default": "gcr.io/distroless/static-debian12", "minLength": 1, "title": "Base for static executables",
      "description": "For riscv64 the default is the Debian 13 one, as Debian 12 has no riscv64 build.", "x-ui": {"group": "Image", "order": 30}},
    "glibcBase": {"type": "string", "default": "debian:bookworm-slim", "minLength": 1, "title": "Base for glibc executables",
      "description": "For riscv64 the default is the Debian 13 one, as Debian 12 has no riscv64 build.", "x-ui": {"group": "Image", "order": 31}},
    "muslBase": {"type": "string", "default": "alpine:3", "minLength": 1, "title": "Base for musl executables", "x-ui": {"group": "Image", "order": 32}},
    "appDir": {"type": "string", "default": "/app", "pattern": "^/[^\\s]+$", "title": "App folder",
      "description": "Where the artifact's files go in the image; also the working directory.", "x-ui": {"group": "Image", "order": 33, "advanced": true}},
    "baseViaMirror": {"type": "boolean", "default": true, "title": "Pull bases through Kild's mirror",
      "description": "Take base images from the registry's pull-through mirror, falling back to the upstream registry.", "x-ui": {"group": "Image", "order": 34}},
    "mirrorPrefix": {"type": "string", "default": "mirror", "minLength": 1, "title": "Mirror path", "description": "Repository prefix of the pull-through mirror: <registry>/<prefix>/<upstream host>/<name>.", "x-ui": {"group": "Image", "order": 35, "advanced": true}},
    "insecureRegistries": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "uniqueItems": true, "title": "Plain HTTP registries",
      "description": "Base image registries (host:port) reached over HTTP instead of HTTPS.", "x-ui": {"group": "Image", "order": 36, "widget": "tags", "advanced": true}},
    "registry": {"type": "string", "default": "127.0.0.1:5100", "minLength": 1, "title": "Registry",
      "description": "host:port images are pushed to when a build names no image. Default: the embedded registry (registry.listen).", "x-ui": {"group": "Output", "order": 40}},
    "registryInsecure": {"type": "boolean", "default": true, "title": "Plain HTTP registry",
      "description": "Push over HTTP. Right for the embedded registry on loopback; turn off for a registry with TLS.", "x-ui": {"group": "Output", "order": 41}},
    "registryUsername": {"type": "string", "default": "", "title": "Registry username", "description": "When the registry needs a login (registry.auth.username).", "x-ui": {"group": "Output", "order": 42, "advanced": true}},
    "registryPassword": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Registry password", "x-ui": {"group": "Output", "order": 43, "widget": "password", "advanced": true}},
    "platforms": {"type": "array", "items": {"type": "string", "pattern": "^linux/(amd64|arm64|riscv64)$"}, "default": ["linux/amd64", "linux/arm64", "linux/riscv64"], "minItems": 1, "uniqueItems": true,
      "title": "Platforms", "description": "Platforms this builder accepts; a build without one targets this host's when listed, else the first.", "x-ui": {"group": "Output", "order": 44, "widget": "tags"}},
    "buildTimeoutSeconds": {"type": "integer", "default": 1800, "minimum": 30, "maximum": 86400, "title": "Build timeout",
      "description": "Download and image assembly, after the run finished. Default when a build request sets none.", "x-ui": {"group": "Limits", "order": 50, "unit": "s"}},
    "workDir": {"type": "string", "default": "", "title": "Work directory", "description": "Downloads and unpacked artifacts. Empty: the component's state directory.", "x-ui": {"group": "Limits", "order": 51, "advanced": true}},
    "keepResultsHours": {"type": "integer", "default": 24, "minimum": 1, "maximum": 8760, "title": "Keep finished builds",
      "description": "How long a finished build's result is kept, so a caller can reattach after a restart.", "x-ui": {"group": "Limits", "order": 52, "unit": "h", "advanced": true}},
    "detachGraceSeconds": {"type": "integer", "default": 120, "minimum": 1, "maximum": 86400, "title": "Unwatched build grace",
      "description": "A build nobody is attached to is cancelled after this.", "x-ui": {"group": "Limits", "order": 53, "unit": "s", "advanced": true}}
  }
}`)
}
