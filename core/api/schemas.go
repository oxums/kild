package api

import (
	"encoding/json"

	"github.com/lu2000luk/kild/core/domain"
)

// Config schemas of the P0 resource kinds (the Settings tab's form). Defaults
// fill a new resource's config. "simulateCrash" and "simulateBuildFailure" are read by the fake pipeline.
//
// shortcut: fixed per kind until resource kinds come from the runtime
// component's binding schema (P1); then these move to the c/* components.

const gib = 1 << 30
const mib = 1 << 20

// x builds an x-ui hint object.
type x = map[string]any

// opt is one richselect option (x-ui.options).
func opt(value, label, description string, extra ...string) x {
	o := x{"value": value, "label": label}
	if description != "" {
		o["description"] = description
	}
	if len(extra) > 0 && extra[0] != "" {
		o["badge"] = extra[0]
	}
	if len(extra) > 1 && extra[1] != "" {
		o["badgeTone"] = extra[1]
	}
	if len(extra) > 2 && extra[2] != "" {
		o["docs"] = extra[2]
	}
	if len(extra) > 3 && extra[3] != "" {
		o["icon"] = extra[3] // a Lucide name, or "svgl:<slug>" for a logo
	}
	return o
}

const docs = "20-service-settings.md"

// The service form's sections (x-ui.groups): icon, one line, docs, order.
var serviceGroups = x{
	"Source":     x{"icon": "code-xml", "description": "Where the code comes from and when it deploys.", "docs": docs + "#source", "order": 1},
	"Build":      x{"icon": "hammer", "description": "How the image is built.", "docs": docs + "#build", "order": 2},
	"Deploy":     x{"icon": "rocket", "description": "How it starts, and how Kild knows it is healthy.", "docs": docs + "#deploy", "order": 3},
	"Schedule":   x{"icon": "calendar-clock", "description": "Run on a schedule instead of always on.", "docs": docs + "#schedule", "order": 4},
	"Resources":  x{"icon": "cpu", "description": "Replicas, CPU and memory.", "docs": docs + "#resources", "order": 5},
	"Bandwidth":  x{"icon": "arrow-down-up", "description": "Speed limits and a traffic quota.", "docs": docs + "#bandwidth", "order": 6},
	"Networking": x{"icon": "globe", "description": "Private hostname, public domains, TCP and UDP ports.", "docs": docs + "#networking", "order": 7},
	"Teardown":   x{"icon": "power", "description": "What happens to the old deployment when a new one starts.", "docs": docs + "#teardown", "order": 8},
	"Updates":    x{"icon": "refresh-ccw-dot", "description": "Follow the image's tag and pick up new versions (services deployed from an image).", "docs": docs + "#image-updates", "order": 9},
	"Simulation": simulationGroup,
}

var simulationGroup = x{"icon": "flask-conical", "description": "Fake backend only: force failures to see how Kild reacts.", "order": 99}

var serviceSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": serviceGroups},
	"properties": map[string]any{
		// Source
		// repo, branch and image are the resource's source (spec.source), not config: the Settings tab maps them.
		// A service runs a repository or an image, so each hides while the other is set.
		"repo":          x{"type": "string", "title": "Repository", "x-ui": x{"widget": "connection", "icon": "svgl:github", "placeholder": "github.com/owner/repo", "group": "Source", "order": 1, "showIf": x{"image": false}}},
		"image":         x{"type": "string", "title": "Image", "description": "Any registry: Docker Hub, ghcr.io, your own. Pinned tags deploy the same image every time.", "x-ui": x{"widget": "connection", "icon": "svgl:docker", "placeholder": "nginx:1.27 or ghcr.io/owner/app:tag", "group": "Source", "order": 2, "showIf": x{"repo": false}}},
		"rootDirectory": x{"type": "string", "title": "Root directory", "description": "Used for build and deploy steps.", "x-ui": x{"addLabel": "Add root directory", "placeholder": "/apps/web", "group": "Source", "order": 2, "showIf": x{"repo": true}}},
		"branch":        x{"type": "string", "title": "Branch", "description": "Pushes to this branch deploy to this environment.", "x-ui": x{"widget": "connection", "icon": "git-branch", "placeholder": "main", "group": "Source", "order": 3, "showIf": x{"repo": true}}},
		"autoDeploy":    x{"type": "boolean", "title": "Deploy on push", "description": "Deploy automatically when the branch gets a push.", "default": true, "x-ui": x{"group": "Source", "order": 4, "showIf": x{"repo": true, "branch": true}}},
		"waitForCi":     x{"type": "boolean", "title": "Wait for CI", "description": "Deploy a push only after its checks (GitHub Actions and others) pass.", "default": false, "x-ui": x{"group": "Source", "order": 5, "showIf": x{"repo": true, "branch": true, "autoDeploy": true}}},
		"ciChecks": x{"type": "string", "title": "Checks to wait for", "enum": []string{"all", "actions", "named"}, "default": "all", "x-ui": x{"widget": "richselect", "group": "Source", "order": 6, "showIf": x{"repo": true, "waitForCi": true}, "options": []x{
			opt("all", "Every check", "Waits for every check run and commit status on the commit (D17).", "Default", "accent", ""),
			opt("actions", "GitHub Actions only", "Ignores other apps' checks and statuses, as Railway does.", "", "", ""),
			opt("named", "Named checks", "Waits only for the checks listed below.", "", "", ""),
		}}},
		"ciCheckNames": x{"type": "array", "items": x{"type": "string"}, "title": "Check names", "description": "Check run or status names, exactly as GitHub shows them. Failed checks skip the push; skipped or neutral ones never block.", "x-ui": x{"widget": "stringlist", "placeholder": "Add a check, e.g. test", "group": "Source", "order": 7, "showIf": x{"repo": true, "waitForCi": true, "ciChecks": "named"}}},
		// Build
		"builder": x{"type": "string", "title": "Builder", "enum": []string{"auto", "dockerfile", "buildpacks", "static", "actions"}, "default": "auto", "x-ui": x{"widget": "richselect", "group": "Build", "order": 1, "options": []x{
			opt("auto", "Auto-detect", "Uses the Dockerfile if there is one, else buildpacks.", "Default", "accent", docs+"#builders", "sparkles"),
			opt("dockerfile", "Dockerfile", "Builds your Dockerfile with BuildKit.", "", "", docs+"#builders", "svgl:docker"),
			opt("buildpacks", "Buildpacks", "Detects the language and builds without a Dockerfile.", "", "", docs+"#builders", "layers"),
			opt("static", "Static site", "Serves a folder of files with a small web server.", "", "", docs+"#builders", "globe"),
			opt("actions", "GitHub Actions artifact", "Runs the executable your workflow uploaded; no build here (b/gh).", "", "", docs+"#builders", "svgl:github"),
		}}},
		// Build: GitHub Actions artifact (b/gh, D9)
		"ghWorkflow":     x{"type": "string", "title": "Workflow", "description": "Workflow file or name whose run uploads the artifact. A failed run skips the deploy.", "x-ui": x{"placeholder": "build.yml", "group": "Build", "order": 2, "showIf": x{"builder": "actions"}}},
		"ghArtifact":     x{"type": "string", "title": "Artifact", "description": "Name of the uploaded artifact; {arch} becomes amd64 or arm64. Empty: the run's only artifact.", "x-ui": x{"placeholder": "app-linux-{arch}", "group": "Build", "order": 3, "showIf": x{"builder": "actions"}}},
		"ghExecutable":   x{"type": "string", "title": "Executable", "description": "Path of the program inside the artifact.", "x-ui": x{"placeholder": "bin/server", "group": "Build", "order": 4, "showIf": x{"builder": "actions"}}},
		"ghArgs":         x{"type": "string", "title": "Arguments", "description": "Passed to the executable.", "x-ui": x{"placeholder": "--port $PORT", "group": "Build", "order": 5, "showIf": x{"builder": "actions"}}},
		"ghBaseImage":    x{"type": "string", "title": "Base image", "description": "Empty: picked from the executable (static: distroless, glibc: Debian slim, musl: Alpine).", "x-ui": x{"placeholder": "debian:bookworm-slim", "group": "Build", "order": 6, "showIf": x{"builder": "actions"}}},
		"dockerfilePath": x{"type": "string", "title": "Dockerfile path", "description": "Relative to the root directory.", "default": "Dockerfile", "x-ui": x{"placeholder": "Dockerfile", "group": "Build", "order": 2, "showIf": x{"builder": "dockerfile"}}},
		"staticDir":      x{"type": "string", "title": "Output directory", "description": "The folder to serve, after the build.", "default": "dist", "x-ui": x{"placeholder": "dist", "group": "Build", "order": 2, "showIf": x{"builder": "static"}}},
		"watchPaths":     x{"type": "array", "items": x{"type": "string"}, "title": "Watch paths", "description": "Gitignore-style patterns: a push deploys only when it changes a matching file. Empty deploys every push.", "x-ui": x{"widget": "stringlist", "placeholder": "Add pattern, e.g. /src/**", "docs": docs + "#watch-paths", "group": "Build", "order": 3}},
		"skipBuilds":     x{"type": "boolean", "title": "Skip unchanged builds", "description": "Reuse the image when the same source was already built.", "default": false, "x-ui": x{"docs": docs + "#skipped-builds", "group": "Build", "order": 4}},
		// Deploy
		"startCommand":       x{"type": "string", "title": "Start command", "default": "", "x-ui": x{"widget": "code", "placeholder": "bun run start", "group": "Deploy", "order": 1, "help": "Leave empty to use the image's command."}},
		"healthcheckPath":    x{"type": "string", "title": "Health check path", "default": "", "pattern": "^(/.*)?$", "examples": []string{"/health", "/healthz", "/api/health", "/ready", "/readyz", "/livez", "/status", "/ping", "/"}, "x-ui": x{"placeholder": "/health", "group": "Deploy", "order": 2, "help": "A new deployment takes traffic once this answers 200. Leave empty to take traffic as soon as the container is running."}},
		"healthcheckTimeout": x{"type": "integer", "title": "Health check timeout", "default": 300, "minimum": 1, "maximum": 3600, "x-ui": x{"unit": "s", "group": "Deploy", "order": 3, "help": "Give up on a deployment that isn't healthy by then."}},
		"livenessChecks":     x{"type": "boolean", "title": "Liveness checks", "description": "Keep calling the health check while it runs, and restart it when it stops answering.", "default": false, "x-ui": x{"docs": docs + "#liveness-checks", "group": "Deploy", "order": 4}},
		"livenessInterval":   x{"type": "integer", "title": "Check every", "default": 30, "minimum": 5, "maximum": 3600, "x-ui": x{"unit": "s", "group": "Deploy", "order": 5, "showIf": x{"livenessChecks": true}}},
		"livenessThreshold":  x{"type": "integer", "title": "Failures before a restart", "default": 3, "minimum": 1, "maximum": 10, "x-ui": x{"widget": "slider", "group": "Deploy", "order": 6, "showIf": x{"livenessChecks": true}}},
		"restartPolicy": x{"type": "string", "title": "Restart policy", "enum": []string{"never", "on-failure", "always"}, "default": "on-failure", "x-ui": x{"widget": "richselect", "group": "Deploy", "order": 7, "options": []x{
			opt("never", "Never", "Leave it stopped when it exits."),
			opt("on-failure", "On failure", "Restart when it exits with an error.", "Default", "accent"),
			opt("always", "Always", "Restart whenever it exits."),
		}}},
		"restartMaxRetries": x{"type": "integer", "title": "Max restarts", "default": 10, "minimum": 1, "maximum": 50, "x-ui": x{"widget": "slider", "group": "Deploy", "order": 8, "showIf": x{"restartPolicy": "on-failure"}}},
		"preDeployCommand":  x{"type": "string", "title": "Pre-deploy command", "default": "", "x-ui": x{"widget": "code", "placeholder": "bun run migrate", "group": "Deploy", "order": 9, "docs": docs + "#pre-deploy-command", "help": "Runs once per deploy in the new image, before traffic moves (migrations). It has the variables and the private network, not volumes. If it fails, the deploy stops and the old one keeps serving."}},
		"preDeployTimeout":  x{"type": "integer", "title": "Pre-deploy timeout", "minimum": 1, "maximum": 86400, "x-ui": x{"unit": "s", "group": "Deploy", "order": 10, "advanced": true, "placeholder": "600", "help": "Empty: deploy.predeploy.timeout (10 minutes).", "showIf": x{"preDeployCommand": true}}},
		// Updates (image auto-update, core/autoupdate)
		"imageUpdates": x{"type": "string", "title": "Image updates", "enum": []string{"off", "notify", "stage", "auto"}, "default": "off", "x-ui": x{"widget": "richselect", "group": "Updates", "order": 1, "options": []x{
			opt("off", "Off", "Keep the digest it was deployed with until you redeploy.", "Default", "accent", docs+"#image-updates", "circle-off"),
			opt("notify", "Notify", "Check the tag and say when it points to a new image.", "", "", docs+"#image-updates", "bell"),
			opt("stage", "Stage", "Also download the new image, ready to deploy with one click.", "", "", docs+"#image-updates", "package-check"),
			opt("auto", "Deploy automatically", "Deploy new images, watch them through a soak period, roll back if they fail.", "", "", docs+"#image-updates", "rocket"),
		}}},
		"imageUpdateSchedule": x{"type": "string", "title": "Check schedule", "description": "When to check (UTC); also the window automatic updates deploy in. Empty: every autoupdate.interval (6 h).", "x-ui": x{"widget": "cron", "placeholder": "0 4 * * *", "group": "Updates", "order": 2, "showIf": x{"imageUpdates": []string{"notify", "stage", "auto"}}}},
		"imageUpdateSoak":     x{"type": "integer", "title": "Soak time", "description": "How long a new image must stay healthy before the update counts. 0: autoupdate.soak.", "default": 300, "minimum": 0, "maximum": 86400, "x-ui": x{"unit": "s", "group": "Updates", "order": 3, "showIf": x{"imageUpdates": "auto"}}},
		"imageUpdateRollback": x{"type": "boolean", "title": "Roll back on failure", "description": "If the new image crashes during the soak time, redeploy the previous one and skip that version.", "default": true, "x-ui": x{"group": "Updates", "order": 4, "showIf": x{"imageUpdates": "auto"}}},
		// Schedule
		"cronSchedule": x{"type": "string", "title": "Cron schedule", "description": "Empty keeps it always on. Times are UTC.", "x-ui": x{"widget": "cron", "placeholder": "0 3 * * *", "docs": docs + "#schedule", "group": "Schedule", "order": 1}},
		"cronOverlap": x{"type": "string", "title": "When a run is still going", "enum": []string{"skip", "allow", "replace"}, "default": "skip", "x-ui": x{"widget": "richselect", "group": "Schedule", "order": 2, "showIf": x{"cronSchedule": true}, "options": []x{
			opt("skip", "Skip the new run", "The running one finishes; the firing is recorded as skipped.", "Default", "accent"),
			opt("allow", "Run both", "Runs overlap (up to deploy.cron.max_concurrent)."),
			opt("replace", "Replace it", "Stops the running one and starts the new one.", "", "warn"),
		}}},
		"cronTimeout": x{"type": "integer", "title": "Run timeout", "minimum": 1, "maximum": 604800, "x-ui": x{"unit": "s", "group": "Schedule", "order": 3, "showIf": x{"cronSchedule": true}, "placeholder": "3600", "help": "A run still going after this long is stopped. Empty: deploy.cron.max_runtime (1 hour)."}},
		// Resources
		"replicas":       x{"type": "integer", "title": "Replicas", "minimum": 1, "maximum": 10, "default": 1, "x-ui": x{"widget": "slider", "group": "Resources", "order": 1}},
		"cpuLimit":       x{"type": "number", "title": "CPU limit", "minimum": 0.25, "maximum": 32, "multipleOf": 0.25, "default": 2, "x-ui": x{"widget": "slider", "unit": "vCPU", "group": "Resources", "order": 2}},
		"memoryLimit":    x{"type": "integer", "title": "Memory limit", "default": 1 * gib, "minimum": 64 * mib, "maximum": 16 * gib, "x-ui": x{"widget": "bytes", "group": "Resources", "order": 3}},
		"sleepWhenIdle":  x{"type": "boolean", "title": "Sleep when idle", "description": "Stop after a while without traffic; wake on the next request.", "default": false, "x-ui": x{"group": "Resources", "order": 4}},
		"sleepAfter":     x{"type": "integer", "title": "Sleep after", "minimum": 10, "maximum": 604800, "x-ui": x{"unit": "s", "group": "Resources", "order": 5, "showIf": x{"sleepWhenIdle": true}, "placeholder": "600", "help": "Without traffic this long, it stops. The next request wakes it and waits while it starts. Empty: deploy.sleep.idle_timeout (10 minutes)."}},
		"stickySessions": x{"type": "boolean", "title": "Sticky sessions", "description": "With several replicas, keep each client on the same replica (a cookie).", "default": false, "x-ui": x{"group": "Resources", "order": 6, "advanced": true}},
		// Bandwidth
		"ingressLimit": x{"type": "integer", "title": "Inbound speed", "default": 0, "minimum": 0, "maximum": 1_250_000_000, "x-ui": x{"widget": "rate", "group": "Bandwidth", "order": 1}},
		"egressLimit":  x{"type": "integer", "title": "Outbound speed", "default": 0, "minimum": 0, "maximum": 1_250_000_000, "x-ui": x{"widget": "rate", "group": "Bandwidth", "order": 2}},
		"quotaPeriod": x{"type": "string", "title": "Traffic quota", "enum": []string{"off", "hourly", "daily", "weekly", "monthly"}, "default": "off", "x-ui": x{"widget": "richselect", "group": "Bandwidth", "order": 3, "options": []x{
			opt("off", "No quota", ""), opt("hourly", "Per hour", ""), opt("daily", "Per day", ""), opt("weekly", "Per week", ""), opt("monthly", "Per month", ""),
		}}},
		"quotaInbound":  x{"type": "integer", "title": "Inbound allowance", "default": 100_000_000_000, "minimum": 0, "maximum": 10_000_000_000_000, "x-ui": x{"widget": "bytes", "group": "Bandwidth", "order": 4, "help": "0 means no limit this way.", "showIf": x{"quotaPeriod": []string{"hourly", "daily", "weekly", "monthly"}}}},
		"quotaOutbound": x{"type": "integer", "title": "Outbound allowance", "default": 100_000_000_000, "minimum": 0, "maximum": 10_000_000_000_000, "x-ui": x{"widget": "bytes", "group": "Bandwidth", "order": 5, "help": "0 means no limit this way.", "showIf": x{"quotaPeriod": []string{"hourly", "daily", "weekly", "monthly"}}}},
		"quotaAction": x{"type": "string", "title": "When it runs out", "enum": []string{"throttle", "block", "notify"}, "default": "notify", "x-ui": x{"widget": "richselect", "group": "Bandwidth", "order": 6, "showIf": x{"quotaPeriod": []string{"hourly", "daily", "weekly", "monthly"}}, "options": []x{
			opt("notify", "Notify only", "Keep serving and tell the project's members.", "Default", "accent"),
			opt("throttle", "Throttle", "Slow traffic down until the period ends."),
			opt("block", "Block", "Refuse traffic until the period ends.", "Strict", "warn"),
		}}},
		// Networking
		"domains": x{"type": "array", "title": "Public domains", "items": x{"type": "object", "properties": x{
			"kind": x{"type": "string", "enum": []string{"generated", "custom", "tcp", "udp"}}, "host": x{"type": "string"},
			"port": x{"type": "integer", "minimum": 1, "maximum": 65535}, "publicPort": x{"type": "integer", "minimum": 1, "maximum": 65535},
		}}, "x-ui": x{"widget": "domains", "group": "Networking", "order": 1}},
		// Teardown
		"teardownEnabled": x{"type": "boolean", "title": "Drain the old deployment", "description": "Keep the old deployment serving for a while after the new one is healthy, then stop it.", "default": false, "x-ui": x{"group": "Teardown", "order": 1}},
		"drainingSeconds": x{"type": "integer", "title": "Draining", "default": 10, "minimum": 0, "maximum": 3600, "x-ui": x{"unit": "s", "group": "Teardown", "order": 2, "help": "Old and new serve together this long.", "showIf": x{"teardownEnabled": true}}},
		// Fake backend
		"simulateCrash":        x{"type": "boolean", "title": "Simulate a crash", "description": "Fake backend only: the next deployment crashes after starting.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
		"simulateBuildFailure": x{"type": "boolean", "title": "Simulate a failed deploy", "description": "Fake backend only: deployments fail during the build (or the image pull); the running one keeps serving.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
	},
})

var databaseSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{
		"Resources":  x{"icon": "cpu", "description": "CPU, memory and connections.", "docs": docs + "#resources", "order": 1},
		"Backups":    x{"icon": "archive", "description": "Automatic snapshots of the data.", "docs": docs + "#backups", "order": 2},
		"Simulation": simulationGroup,
	}},
	"properties": map[string]any{
		"memoryLimit":          x{"type": "integer", "title": "Memory limit", "default": 512 * mib, "minimum": 64 * mib, "maximum": 16 * gib, "x-ui": x{"widget": "bytes", "group": "Resources", "order": 1}},
		"cpuLimit":             x{"type": "number", "title": "CPU limit", "minimum": 0.25, "maximum": 32, "multipleOf": 0.25, "default": 1, "x-ui": x{"widget": "slider", "unit": "vCPU", "group": "Resources", "order": 2}},
		"maxConnections":       x{"type": "integer", "title": "Max connections", "minimum": 10, "maximum": 1000, "default": 100, "x-ui": x{"widget": "slider", "group": "Resources", "order": 3, "advanced": true}},
		"backups":              x{"type": "string", "title": "Backups", "enum": []string{"off", "daily", "hourly"}, "default": "daily", "x-ui": x{"widget": "segmented", "group": "Backups"}},
		"simulateCrash":        x{"type": "boolean", "title": "Simulate a crash", "description": "Fake backend only: the next deployment crashes after starting.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
		"simulateBuildFailure": x{"type": "boolean", "title": "Simulate a failed deploy", "description": "Fake backend only: deployments fail during the image pull; the running one keeps serving.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
	},
})

var volumeSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{"Storage": x{"icon": "hard-drive", "description": "How much the volume can hold.", "docs": docs + "#storage", "order": 1}}},
	"properties": map[string]any{
		"sizeBytes": x{"type": "integer", "title": "Size", "default": 5 * gib, "minimum": 256 * mib, "maximum": 2048 * gib, "x-ui": x{"widget": "bytes", "group": "Storage"}},
	},
})

func configSchemaFor(k domain.ResourceKind) json.RawMessage {
	switch k {
	case domain.KindDatabase:
		return databaseSchema
	case domain.KindBucket:
		return bucketSchema // ops_buckets.go
	case domain.KindVolume:
		return volumeSchema
	}
	return serviceSchema
}

// defaultConfig returns the schema defaults for a kind.
func defaultConfig(k domain.ResourceKind) map[string]any {
	var s struct {
		Properties map[string]struct {
			Default any `json:"default"`
		} `json:"properties"`
	}
	_ = json.Unmarshal(configSchemaFor(k), &s)
	out := map[string]any{}
	for name, p := range s.Properties {
		if p.Default != nil {
			out[name] = p.Default
		}
	}
	return out
}

func deployable(k domain.ResourceKind) bool {
	return k != domain.KindVolume && k != domain.KindBucket
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
