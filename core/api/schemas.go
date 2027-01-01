package api

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/insight"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/superuser"
	"github.com/lu2000luk/kild/core/timetravel"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/sdk/go/schema"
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
	"Egress":     x{"icon": "shield-check", "description": "Where it may connect to on the internet.", "docs": docs + "#egress", "order": 7.5},
	"Teardown":   x{"icon": "power", "description": "What happens to the old deployment when a new one starts.", "docs": docs + "#teardown", "order": 8},
	"Updates":    x{"icon": "refresh-ccw-dot", "description": "Follow the image's tag and pick up new versions (services deployed from an image).", "docs": docs + "#image-updates", "order": 9},
	"Superuser":  superuserGroup(10),
	"Simulation": simulationGroup,

	"Time travel": timeTravelGroup,
}

// superuserGroup is the Settings section of config.superuserSetup (D77).
func superuserGroup(order int) x {
	return x{"icon": "key-round", "description": "How to get into the app the first time: a setup link or the admin login.", "docs": "templates.md#superuser-setup", "order": order}
}

// superuserProperty is config.superuserSetup (core/superuser; checked in full by Server.checkConfig).
var superuserProperty = func() x {
	match := x{"regex": x{"type": "string", "maxLength": 1000}, "group": x{"type": []string{"integer", "string"}}, "rewrite": x{"type": "string", "enum": []string{"", "public"}}}
	with := func(m x, more x) x {
		out := x{}
		for k, v := range m {
			out[k] = v
		}
		for k, v := range more {
			out[k] = v
		}
		return out
	}
	return x{"x-kild-impact": "none", "type": "object", "title": "Superuser setup",
		"description": "Where the first admin's setup link or login comes from: the service's variables, the first matching log line, or a command run when you click Run. Shown on the service's Deployments tab.",
		"properties": x{
			"title": x{"type": "string", "maxLength": 500}, "hint": x{"type": "string", "maxLength": 500},
			"kind": x{"type": "string", "enum": []string{"url", "credentials"}},
			"from": x{"type": "array", "maxItems": 8, "items": x{"type": "object", "properties": x{
				"env":     x{"type": "object", "properties": x{"user": x{"type": "string"}, "password": x{"type": "string"}, "url": x{"type": "string"}}},
				"logs":    x{"type": "object", "properties": with(match, x{"stream": x{"type": "string", "enum": []string{"", "runtime", "build"}}})},
				"command": x{"type": "object", "properties": with(match, x{"title": x{"type": "string"}, "run": x{"type": "array", "items": x{"type": "string"}}})},
				"value":   x{"type": "object", "properties": x{"user": x{"type": "string"}, "password": x{"type": "string"}, "url": x{"type": "string"}}},
			}}},
		},
		"x-ui": x{"widget": "json", "group": "Superuser", "order": 1, "docs": "templates.md#superuser-setup",
			"placeholder": `{"kind": "credentials", "from": [{"env": {"user": "ADMIN_EMAIL", "password": "ADMIN_PASSWORD"}}]}`,
			"help":        "JSON. kind is url or credentials; from lists env (variable names), logs (stream, regex), command (run, regex) or value (fixed text) sources, tried in order. Templates set it from x-kild.superuser."}}
}()

// timeTravelProperty is config.timeTravel (core/timetravel, D379).
var (
	timeTravelGroup    = x{"icon": "history", "description": "What happens to it when the environment goes back in time.", "order": 50}
	timeTravelProperty = x{"x-kild-impact": "none", "type": "string", "title": "When going back in time", "enum": []string{"auto", timetravel.Stays}, "default": "auto",
		"x-ui": x{"widget": "richselect", "group": "Time travel", "options": []x{
			opt("auto", "Goes back too", "Its settings, version and data are as they were then. Without earlier data of it, the environment can't go back in place.", "Default", "accent"),
			opt(timetravel.Stays, "Stays as it is when going back", "It keeps the settings, version and data of today, and the plan names it every time. A copy has it without its data."),
		}}}
)

var simulationGroup = x{"icon": "flask-conical", "description": "Fake backend only: force failures to see how Kild reacts.", "order": 99}

var serviceSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": serviceGroups},
	"properties": map[string]any{
		// Source
		// repo, branch and image are the resource's source (spec.source), not config: the Settings tab maps them.
		// A service runs a repository or an image, so each hides while the other is set.
		"repo":          x{"x-kild-impact": "deploy", "type": "string", "title": "Repository", "x-ui": x{"widget": "connection", "icon": "svgl:github", "placeholder": "github.com/owner/repo", "group": "Source", "order": 1, "showIf": x{"image": false}}},
		"image":         x{"x-kild-impact": "deploy", "type": "string", "title": "Image", "description": "Any registry: Docker Hub, ghcr.io, your own. Pinned tags deploy the same image every time.", "x-ui": x{"widget": "connection", "icon": "svgl:docker", "placeholder": "nginx:1.27 or ghcr.io/owner/app:tag", "group": "Source", "order": 2, "showIf": x{"repo": false}}},
		"rootDirectory": x{"x-kild-impact": "deploy", "type": "string", "title": "Root directory", "description": "Used for build and deploy steps.", "x-ui": x{"addLabel": "Add root directory", "placeholder": "/apps/web", "group": "Source", "order": 2, "showIf": x{"repo": true}}},
		"branch":        x{"x-kild-impact": "deploy", "type": "string", "title": "Branch", "description": "Pushes to this branch deploy to this environment. Empty: the repository's default branch (its HEAD).", "x-ui": x{"widget": "connection", "icon": "git-branch", "placeholder": "Default branch", "group": "Source", "order": 3, "showIf": x{"repo": true}}},
		"autoDeploy":    x{"x-kild-impact": "none", "type": "boolean", "title": "Deploy on push", "description": "Deploy automatically when the branch gets a push.", "default": true, "x-ui": x{"group": "Source", "order": 4, "showIf": x{"repo": true, "branch": true}}},
		"waitForCi":     x{"x-kild-impact": "none", "type": "boolean", "title": "Wait for CI", "description": "Deploy a push only after its checks (GitHub Actions and others) pass.", "default": false, "x-ui": x{"group": "Source", "order": 5, "showIf": x{"repo": true, "branch": true, "autoDeploy": true}}},
		"ciChecks": x{"x-kild-impact": "none", "type": "string", "title": "Checks to wait for", "enum": []string{"all", "actions", "named"}, "default": "all", "x-ui": x{"widget": "richselect", "group": "Source", "order": 6, "showIf": x{"repo": true, "waitForCi": true}, "options": []x{
			opt("all", "Every check", "Waits for every check run and commit status on the commit.", "Default", "accent", ""),
			opt("actions", "GitHub Actions only", "Ignores other apps' checks and statuses, as Railway does.", "", "", ""),
			opt("named", "Named checks", "Waits only for the checks listed below.", "", "", ""),
		}}},
		"ciCheckNames": x{"x-kild-impact": "none", "type": "array", "items": x{"type": "string"}, "title": "Check names", "description": "Check run or status names, exactly as GitHub shows them. Failed checks skip the push; skipped or neutral ones never block.", "x-ui": x{"widget": "stringlist", "placeholder": "Add a check, e.g. test", "group": "Source", "order": 7, "showIf": x{"repo": true, "waitForCi": true, "ciChecks": "named"}}},
		// Build
		"builder": x{"x-kild-impact": "deploy", "type": "string", "title": "Builder", "enum": []string{"auto", "dockerfile", "buildpacks", "static", "actions", "gitlab", "forgejo", "nixpacks"}, "default": "auto", "x-ui": x{"widget": "richselect", "group": "Build", "order": 1, "options": []x{
			opt("auto", "Auto-detect", "Uses the Dockerfile if there is one, else buildpacks.", "Default", "accent", docs+"#builders", "sparkles"),
			opt("dockerfile", "Dockerfile", "Builds your Dockerfile with BuildKit.", "", "", docs+"#builders", "svgl:docker"),
			opt("buildpacks", "Buildpacks", "Detects the language and builds without a Dockerfile.", "", "", docs+"#builders", "layers"),
			opt("static", "Static site", "Serves a folder of files with a small web server.", "", "", docs+"#builders", "globe"),
			opt("actions", "GitHub Actions artifact", "Runs the executable your workflow uploaded; no build here (b/gh).", "", "", docs+"#builders", "svgl:github"),
			opt("gitlab", "GitLab CI artifact", "Runs the executable a GitLab CI job kept as artifacts; no build here (b/gl).", "", "", docs+"#builders", "svgl:gitlab"),
			opt("forgejo", "Forgejo Actions artifact", "Runs the executable a Forgejo or Gitea workflow uploaded (b/fj, behind builders.fj.enabled).", "Beta", "", docs+"#builders", "svgl:gitea"),
			opt("nixpacks", "Nixpacks", "For projects with a nixpacks.toml. Legacy: Railpack is its successor (b/nixpacks).", "Legacy", "", docs+"#builders", "snowflake"),
		}}},
		// Build: CI artifacts (b/gh, D9; b/gl and b/fj, D216)
		"ghWorkflow":     x{"x-kild-impact": "deploy", "type": "string", "title": "Workflow", "description": "Workflow file or name whose run uploads the artifact. A failed run skips the deploy.", "x-ui": x{"placeholder": "build.yml", "group": "Build", "order": 2, "showIf": x{"builder": []string{"actions", "forgejo"}}}},
		"glJob":          x{"x-kild-impact": "deploy", "type": "string", "title": "Job", "description": "The CI job whose artifacts hold the app; {arch} becomes amd64 or arm64. A failed pipeline skips the deploy.", "x-ui": x{"placeholder": "build", "group": "Build", "order": 2, "showIf": x{"builder": "gitlab"}}},
		"ghArtifact":     x{"x-kild-impact": "deploy", "type": "string", "title": "Artifact", "description": "Name of the uploaded artifact; {arch} becomes amd64 or arm64. Empty: the run's only artifact.", "x-ui": x{"placeholder": "app-linux-{arch}", "group": "Build", "order": 3, "showIf": x{"builder": []string{"actions", "forgejo"}}}},
		"ghExecutable":   x{"x-kild-impact": "deploy", "type": "string", "title": "Executable", "description": "Path of the program inside the artifact.", "x-ui": x{"placeholder": "bin/server", "group": "Build", "order": 4, "showIf": x{"builder": []string{"actions", "gitlab", "forgejo"}}}},
		"ghArgs":         x{"x-kild-impact": "deploy", "type": "string", "title": "Arguments", "description": "Passed to the executable.", "x-ui": x{"placeholder": "--port $PORT", "group": "Build", "order": 5, "showIf": x{"builder": []string{"actions", "gitlab", "forgejo"}}}},
		"ghBaseImage":    x{"x-kild-impact": "deploy", "type": "string", "title": "Base image", "description": "Empty: picked from the executable (static: distroless, glibc: Debian slim, musl: Alpine).", "x-ui": x{"placeholder": "debian:bookworm-slim", "group": "Build", "order": 6, "showIf": x{"builder": []string{"actions", "gitlab", "forgejo"}}}},
		"dockerfilePath": x{"x-kild-impact": "deploy", "type": "string", "title": "Dockerfile path", "description": "Relative to the root directory.", "default": "Dockerfile", "x-ui": x{"placeholder": "Dockerfile", "group": "Build", "order": 2, "showIf": x{"builder": "dockerfile", "dockerfileInline": false}}},
		// D72: Compose's build.dockerfile_inline; size bounded by deploy.build.dockerfile_inline_max_bytes (Server.checkConfig).
		"dockerfileInline": x{"x-kild-impact": "deploy", "type": "string", "title": "Inline Dockerfile", "default": "", "x-ui": x{"widget": "code", "placeholder": "FROM alpine:3.22\nRUN …", "group": "Build", "order": 2, "docs": docs + "#inline-dockerfile", "showIf": x{"builder": "dockerfile"}, "help": "Built instead of the repository's Dockerfile. Without a repository it builds with an empty context: a Dockerfile that downloads what it needs. Templates set it from Compose's build.dockerfile_inline."}},
		"staticDir":        x{"x-kild-impact": "deploy", "type": "string", "title": "Output directory", "description": "The folder to serve, after the build.", "default": "dist", "x-ui": x{"placeholder": "dist", "group": "Build", "order": 2, "showIf": x{"builder": "static"}}},
		"watchPaths":       x{"x-kild-impact": "none", "type": "array", "items": x{"type": "string"}, "title": "Watch paths", "description": "Gitignore-style patterns: a push deploys only when it changes a matching file. Empty deploys every push.", "x-ui": x{"widget": "stringlist", "placeholder": "Add pattern, e.g. /src/**", "docs": docs + "#watch-paths", "group": "Build", "order": 3}},
		"skipBuilds":       x{"x-kild-impact": "none", "type": "boolean", "title": "Skip unchanged builds", "description": "Reuse the image when the same source was already built.", "default": false, "x-ui": x{"docs": docs + "#skipped-builds", "group": "Build", "order": 4}},
		// Deploy
		"startCommand":       x{"x-kild-impact": "restart", "type": "string", "title": "Start command", "default": "", "x-ui": x{"widget": "code", "placeholder": "bun run start", "group": "Deploy", "order": 1, "help": "Leave empty to use the image's command."}},
		"healthcheckPath":    x{"x-kild-impact": "restart", "type": "string", "title": "Health check path", "default": "", "pattern": "^(/.*)?$", "examples": []string{"/health", "/healthz", "/api/health", "/ready", "/readyz", "/livez", "/status", "/ping", "/"}, "x-ui": x{"placeholder": "/health", "group": "Deploy", "order": 2, "help": "A new deployment takes traffic once this answers 200. Leave empty to take traffic as soon as the container is running."}},
		"healthcheckCommand": x{"x-kild-impact": "restart", "type": "string", "title": "Health check command", "default": "", "x-ui": x{"widget": "code", "placeholder": "pg_isready -U postgres", "group": "Deploy", "order": 2, "advanced": true, "help": "Without a path: a shell command run inside the container; the deployment takes traffic once it exits 0. Templates set it from Compose's healthcheck."}},
		"healthcheckTimeout": x{"x-kild-impact": "restart", "type": "integer", "title": "Health check timeout", "default": 300, "minimum": 1, "maximum": 3600, "x-ui": x{"unit": "s", "group": "Deploy", "order": 3, "help": "Give up on a deployment that isn't healthy by then. Without a health check: how long the service shows as Starting while nothing listens on its public port, before it says Not answering and what to check."}},
		"livenessChecks":     x{"x-kild-impact": "restart", "type": "boolean", "title": "Liveness checks", "description": "Keep calling the health check while it runs, and restart it when it stops answering.", "default": false, "x-ui": x{"docs": docs + "#liveness-checks", "group": "Deploy", "order": 4}},
		"livenessInterval":   x{"x-kild-impact": "restart", "type": "integer", "title": "Check every", "default": 30, "minimum": 5, "maximum": 3600, "x-ui": x{"unit": "s", "group": "Deploy", "order": 5, "showIf": x{"livenessChecks": true}}},
		"livenessThreshold":  x{"x-kild-impact": "restart", "type": "integer", "title": "Failures before a restart", "default": 3, "minimum": 1, "maximum": 10, "x-ui": x{"widget": "slider", "group": "Deploy", "order": 6, "showIf": x{"livenessChecks": true}}},
		"restartPolicy": x{"x-kild-impact": "restart", "type": "string", "title": "Restart policy", "enum": []string{"never", "on-failure", "always"}, "default": "on-failure", "x-ui": x{"widget": "richselect", "group": "Deploy", "order": 7, "options": []x{
			opt("never", "Never", "Leave it stopped when it exits."),
			opt("on-failure", "On failure", "Restart when it exits with an error.", "Default", "accent"),
			opt("always", "Always", "Restart whenever it exits."),
		}}},
		"restartMaxRetries": x{"x-kild-impact": "restart", "type": "integer", "title": "Max restarts", "default": 10, "minimum": 1, "maximum": 50, "x-ui": x{"widget": "slider", "group": "Deploy", "order": 8, "showIf": x{"restartPolicy": "on-failure"}}},
		"preDeployCommand":  x{"x-kild-impact": "restart", "type": "string", "title": "Pre-deploy command", "default": "", "x-ui": x{"widget": "code", "placeholder": "bun run migrate", "group": "Deploy", "order": 9, "docs": docs + "#pre-deploy-command", "help": "Runs once per deploy in the new image, before traffic moves (migrations). It has the variables and the private network, not volumes. If it fails, the deploy stops and the old one keeps serving."}},
		"preDeployTimeout":  x{"x-kild-impact": "restart", "type": "integer", "title": "Pre-deploy timeout", "minimum": 1, "maximum": 86400, "x-ui": x{"unit": "s", "group": "Deploy", "order": 10, "advanced": true, "placeholder": "600", "help": "Empty: deploy.predeploy.timeout (10 minutes).", "showIf": x{"preDeployCommand": true}}},
		// Volume ownership (D71)
		"runAsUser":   x{"x-kild-impact": "restart", "type": "string", "title": "Run as user", "default": "", "pattern": `^([A-Za-z0-9_][A-Za-z0-9_.-]{0,31}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,31})?)?$`, "examples": []string{"1000", "1000:1000", "node", "app:app"}, "x-ui": x{"placeholder": "1000:1000", "group": "Deploy", "order": 11, "advanced": true, "docs": docs + "#volume-permissions", "help": "The user the process runs as instead of the image's USER: a name or uid, optionally :group (Compose's user:). Empty: the image's."}},
		"volumeOwner": x{"x-kild-impact": "restart", "type": "string", "title": "Volume owner", "default": "", "pattern": `^([0-9]{1,10}(:[0-9]{1,10})?)?$`, "examples": []string{"1000", "1000:1000"}, "x-ui": x{"placeholder": "1000:1000", "group": "Deploy", "order": 12, "advanced": true, "docs": docs + "#volume-permissions", "help": "uid or uid:gid that owns a new volume's files. Empty: the owner of the image's files at the mount path, else the user it runs as. Existing volumes: Fix volume permissions in the volume's menu."}},
		// Updates: added by ops_updates_schema.go (core/autoupdate)
		// Schedule
		"cronSchedule": x{"x-kild-impact": "restart", "type": "string", "title": "Cron schedule", "description": "Empty keeps it always on. Times are UTC.", "x-ui": x{"widget": "cron", "placeholder": "0 3 * * *", "docs": docs + "#schedule", "group": "Schedule", "order": 1}},
		"cronOverlap": x{"x-kild-impact": "restart", "type": "string", "title": "When a run is still going", "enum": []string{"skip", "allow", "replace"}, "default": "skip", "x-ui": x{"widget": "richselect", "group": "Schedule", "order": 2, "showIf": x{"cronSchedule": true}, "options": []x{
			opt("skip", "Skip the new run", "The running one finishes; the firing is recorded as skipped.", "Default", "accent"),
			opt("allow", "Run both", "Runs overlap (up to deploy.cron.max_concurrent)."),
			opt("replace", "Replace it", "Stops the running one and starts the new one.", "", "warn"),
		}}},
		"cronTimeout": x{"x-kild-impact": "restart", "type": "integer", "title": "Run timeout", "minimum": 1, "maximum": 604800, "x-ui": x{"unit": "s", "group": "Schedule", "order": 3, "showIf": x{"cronSchedule": true}, "placeholder": "3600", "help": "A run still going after this long is stopped. Empty: deploy.cron.max_runtime (1 hour)."}},
		// Resources
		"replicas":          x{"x-kild-impact": "restart", "type": "integer", "title": "Replicas", "minimum": 1, "maximum": maxReplicas, "default": 1, "x-ui": x{"widget": "slider", "group": "Resources", "order": 1}},
		"cpuLimit":          x{"x-kild-impact": "restart", "type": "number", "title": "CPU limit", "minimum": 0.25, "maximum": 32, "multipleOf": 0.25, "default": 2, "x-ui": x{"widget": "slider", "unit": "vCPU", "group": "Resources", "order": 2}},
		"memoryLimit":       x{"x-kild-impact": "restart", "type": "integer", "title": "Memory limit", "default": 1 * gib, "minimum": 64 * mib, "maximum": 16 * gib, "x-ui": x{"widget": "bytes", "group": "Resources", "order": 3}},
		"sleepWhenIdle":     x{"x-kild-impact": "restart", "type": "boolean", "title": "Sleep when idle", "description": "Stop after a while without traffic; wake on the next request.", "default": false, "x-ui": x{"group": "Resources", "order": 4}},
		"sleepAfter":        x{"x-kild-impact": "restart", "type": "integer", "title": "Sleep after", "minimum": 10, "maximum": 604800, "x-ui": x{"unit": "s", "group": "Resources", "order": 5, "showIf": x{"sleepWhenIdle": true}, "placeholder": "600", "help": "Without traffic this long, it stops. The next request wakes it and waits while it starts. Empty: deploy.sleep.idle_timeout (10 minutes)."}},
		"pauseWhenSleeping": x{"x-kild-impact": "none", "type": "boolean", "title": "Pause when sleeping", "description": "Wakes in milliseconds. Keeps its memory while it sleeps.", "default": false, "x-ui": x{"group": "Resources", "order": 6, "docs": docs + "#pause-when-sleeping"}},
		"stickySessions":    x{"x-kild-impact": "restart", "type": "boolean", "title": "Sticky sessions", "description": "With several replicas, keep each client on the same replica (a cookie).", "default": false, "x-ui": x{"group": "Resources", "order": 7, "advanced": true}},
		// Bandwidth
		"ingressLimit": x{"x-kild-impact": "restart", "type": "integer", "title": "Inbound speed", "default": 0, "minimum": 0, "maximum": 1_250_000_000, "x-ui": x{"widget": "rate", "group": "Bandwidth", "order": 1}},
		"egressLimit":  x{"x-kild-impact": "restart", "type": "integer", "title": "Outbound speed", "default": 0, "minimum": 0, "maximum": 1_250_000_000, "x-ui": x{"widget": "rate", "group": "Bandwidth", "order": 2}},
		"quotaPeriod": x{"x-kild-impact": "restart", "type": "string", "title": "Traffic quota", "enum": []string{"off", "hourly", "daily", "weekly", "monthly"}, "default": "off", "x-ui": x{"widget": "richselect", "group": "Bandwidth", "order": 3, "options": []x{
			opt("off", "No quota", ""), opt("hourly", "Per hour", ""), opt("daily", "Per day", ""), opt("weekly", "Per week", ""), opt("monthly", "Per month", ""),
		}}},
		"quotaInbound":  x{"x-kild-impact": "restart", "type": "integer", "title": "Inbound allowance", "default": 100_000_000_000, "minimum": 0, "maximum": 10_000_000_000_000, "x-ui": x{"widget": "bytes", "group": "Bandwidth", "order": 4, "help": "0 means no limit this way.", "showIf": x{"quotaPeriod": []string{"hourly", "daily", "weekly", "monthly"}}}},
		"quotaOutbound": x{"x-kild-impact": "restart", "type": "integer", "title": "Outbound allowance", "default": 100_000_000_000, "minimum": 0, "maximum": 10_000_000_000_000, "x-ui": x{"widget": "bytes", "group": "Bandwidth", "order": 5, "help": "0 means no limit this way.", "showIf": x{"quotaPeriod": []string{"hourly", "daily", "weekly", "monthly"}}}},
		"quotaAction": x{"x-kild-impact": "restart", "type": "string", "title": "When it runs out", "enum": []string{"throttle", "block", "notify"}, "default": "notify", "x-ui": x{"widget": "richselect", "group": "Bandwidth", "order": 6, "showIf": x{"quotaPeriod": []string{"hourly", "daily", "weekly", "monthly"}}, "options": []x{
			opt("notify", "Notify only", "Keep serving and tell the project's members.", "Default", "accent"),
			opt("throttle", "Throttle", "Slow traffic down until the period ends."),
			opt("block", "Block", "Refuse traffic until the period ends.", "Strict", "warn"),
		}}},
		// Networking
		"domains": x{"x-kild-impact": "restart", "type": "array", "title": "Public domains", "items": x{"type": "object", "properties": x{
			"kind": x{"type": "string", "enum": []string{"generated", "custom", "tcp", "udp", "tunnel"}}, "host": x{"type": "string"}, "exposure": x{"type": "string", "description": "Tunnel domains (D88): the exposure instance (n/cf or n/ts) that publishes host, with no public port."},
			"via":  x{"type": "string", "description": "Generated domains (D126): the publisher the name was made for: router, or an n/cf or n/ts instance id. Staged with no host, the name is made under that publisher's base (default net.publish.via). Where it is served follows from the host: names one label under an n/cf's wildcard or an n/ts's tailnet go through it. TCP and UDP ports (D436): the server the port opens on instead of this one, which sends the traffic on to where the service runs: a node's id, or its name in a project file. Absent or server: here."},
			"port": x{"type": "integer", "minimum": 1, "maximum": 65535}, "publicPort": x{"type": "integer", "minimum": 1, "maximum": 65535},
			"targetPort":    x{"type": "integer", "minimum": 0, "maximum": 65535, "description": "Generated and custom domains: the port inside the service this domain reaches. 0 or absent: the service's PORT (D73)."},
			"proxyProtocol": x{"type": "boolean", "description": "TCP ports: each connection reaches the app with a PROXY protocol v2 header carrying the client's address (D98). The app must expect it (Minecraft via Velocity/BungeeCord or a proxy-protocol plugin, nginx `proxy_protocol`, HAProxy `accept-proxy`)."},
			"closed":        x{"type": "boolean", "description": "TCP ports: the router does not listen on the public port, which stays this service's. Only the service's HTTP addresses (kild-tcp) reach it."},
		}}, "x-ui": x{"widget": "domains", "group": "Networking", "order": 1}},
		// Egress (D89, core/egress)
		"egressMode": x{"x-kild-impact": "restart", "type": "string", "title": "Outbound connections", "enum": []string{"inherit", "open", "allowlist"}, "default": "inherit", "x-ui": x{"widget": "richselect", "group": "Egress", "order": 1, "options": []x{
			opt("inherit", "Project's policy", "Follow egress.mode of the project (Project → Egress).", "Default", "accent"),
			opt("open", "Anywhere public", "Any public address; private ranges and cloud metadata stay blocked. Not above a project allow-list: that is a hard limit."),
			opt("allowlist", "Allow-list only", "Only the names and ranges below. Under a project allow-list, only those inside it.", "Strict", "warn"),
		}}},
		"egressAllow": x{"x-kild-impact": "restart", "type": "array", "items": x{"type": "string", "maxLength": 253}, "maxItems": 256, "title": "Allowed destinations", "description": "Names (api.stripe.com, *.github.com) and address ranges (203.0.113.0/24). Under a project allow-list they can only narrow it: entries outside it are ignored.", "x-ui": x{"widget": "stringlist", "placeholder": "Add a name or range, e.g. api.stripe.com", "group": "Egress", "order": 2, "showIf": x{"egressMode": []string{"inherit", "allowlist"}}, "help": "Used while an allow-list applies: this service's mode is Allow-list only, or it follows a project whose mode is."}},
		"timeTravel":  timeTravelProperty,
		// Teardown
		"teardownEnabled": x{"x-kild-impact": "restart", "type": "boolean", "title": "Drain the old deployment", "description": "Keep the old deployment serving for a while after the new one is healthy, then stop it.", "default": false, "x-ui": x{"group": "Teardown", "order": 1}},
		"drainingSeconds": x{"x-kild-impact": "restart", "type": "integer", "title": "Draining", "default": 10, "minimum": 0, "maximum": 3600, "x-ui": x{"unit": "s", "group": "Teardown", "order": 2, "help": "Old and new serve together this long.", "showIf": x{"teardownEnabled": true}}},
		"superuserSetup":  superuserProperty,
		// Fake backend
		"simulateCrash":        x{"x-kild-impact": "restart", "type": "boolean", "title": "Simulate a crash", "description": "Fake backend only: the next deployment crashes after starting.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
		"simulateBuildFailure": x{"x-kild-impact": "deploy", "type": "boolean", "title": "Simulate a failed deploy", "description": "Fake backend only: deployments fail during the build (or the image pull); the running one keeps serving.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
	},
})

var databaseSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{
		"Resources":  x{"icon": "cpu", "description": "CPU, memory and connections.", "docs": docs + "#resources", "order": 1},
		"Backups":    x{"icon": "archive", "description": "Automatic snapshots of the data.", "docs": docs + "#backups", "order": 2},
		"Health":     x{"icon": "heart-pulse", "description": "When it counts as ready for the services that wait on it.", "order": 3},
		"Superuser":  superuserGroup(4),
		"Simulation": simulationGroup,

		"Time travel": timeTravelGroup,
	}},
	"properties": map[string]any{
		"memoryLimit":          x{"x-kild-impact": "restart", "type": "integer", "title": "Memory limit", "default": 512 * mib, "minimum": 64 * mib, "maximum": 16 * gib, "x-ui": x{"widget": "bytes", "group": "Resources", "order": 1}},
		"cpuLimit":             x{"x-kild-impact": "restart", "type": "number", "title": "CPU limit", "minimum": 0.25, "maximum": 32, "multipleOf": 0.25, "default": 1, "x-ui": x{"widget": "slider", "unit": "vCPU", "group": "Resources", "order": 2}},
		"maxConnections":       x{"x-kild-impact": "restart", "type": "integer", "title": "Max connections", "minimum": 10, "maximum": 1000, "default": 100, "x-ui": x{"widget": "slider", "group": "Resources", "order": 3, "advanced": true}},
		"backups":              x{"x-kild-impact": "none", "type": "string", "title": "Backups", "enum": []string{"off", "daily", "hourly"}, "default": "daily", "x-ui": x{"widget": "segmented", "group": "Backups"}},
		"timeTravel":           timeTravelProperty,
		"superuserSetup":       superuserProperty,
		"healthcheckCommand":   x{"x-kild-impact": "restart", "type": "string", "title": "Ready check", "default": "", "x-ui": x{"widget": "code", "placeholder": "mysqladmin ping -h 127.0.0.1", "group": "Health", "advanced": true, "help": "A shell command run inside the container; the database counts as healthy (for services that wait on it) once it exits 0."}},
		"simulateCrash":        x{"x-kild-impact": "restart", "type": "boolean", "title": "Simulate a crash", "description": "Fake backend only: the next deployment crashes after starting.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
		"simulateBuildFailure": x{"x-kild-impact": "deploy", "type": "boolean", "title": "Simulate a failed deploy", "description": "Fake backend only: deployments fail during the image pull; the running one keeps serving.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
	},
})

var volumeSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{"Storage": x{"icon": "hard-drive", "description": "How much the volume can hold.", "docs": docs + "#storage", "order": 1}}},
	"properties": map[string]any{
		"sizeBytes": x{"x-kild-impact": "deploy", "type": "integer", "title": "Size", "default": 5 * gib, "minimum": 256 * mib, "maximum": 2048 * gib, "x-ui": x{"widget": "bytes", "group": "Storage"}},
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
	case domain.KindStatic:
		return staticSchema // ops_static.go (D208)
	case domain.KindQueue:
		return queueSchema // ops_queues.go
	case domain.KindKV:
		return kvSchema // ops_kv.go (D271)
	case domain.KindVM:
		return vmSchema // vm_schema.go (D368)
	}
	return serviceSchema
}

// configRange is what a number field of a kind's config accepts.
func configRange(k domain.ResourceKind, key string) insight.Range {
	sc, err := schema.Compile(configSchemaFor(k))
	if err != nil {
		return insight.Range{}
	}
	f := schemaAt(sc.Doc(), "/"+key)
	num := func(name string) float64 { v, _ := f[name].(float64); return v }
	r := insight.Range{Min: num("minimum"), Max: num("maximum"), Step: num("multipleOf")}
	if r.Step == 0 && f["type"] == "integer" {
		r.Step = 1
	}
	return r
}

// schemaAt is the schema of the field a JSON pointer names (nil: unknown).
func schemaAt(doc map[string]any, ptr string) map[string]any {
	for _, part := range strings.Split(ptr, "/")[1:] {
		if props, ok := doc["properties"].(map[string]any); ok {
			doc, _ = props[part].(map[string]any)
		} else {
			doc, _ = doc["items"].(map[string]any)
		}
	}
	return doc
}

// checkConfig validates the keys a create or update sets (null resets are
// skipped) against the kind's config schema, so the API refuses what the
// settings form would.
func checkConfig(k domain.ResourceKind, cfg map[string]any) error {
	set := map[string]any{}
	for key, v := range cfg {
		if v != nil {
			set[key] = v
		}
	}
	if len(set) == 0 {
		return nil
	}
	if err := checkEgressConfig(set); err != nil { // egressAllow (ops_egress.go, D89)
		return err
	}
	if checkRouterConfig != nil { // routerRules and errorPages (ops_router.go)
		if err := checkRouterConfig(k, set); err != nil {
			return err
		}
	}
	if list, ok := set["domains"].([]any); ok {
		hosts := map[string]int{} // web hosts: any number may share a port (D75), but each host once
		for i, raw := range list {
			m, _ := raw.(map[string]any)
			kind, _ := m["kind"].(string)
			if (kind == "tcp" || kind == "udp") && cfgNum(m, "targetPort") != 0 {
				return fmt.Errorf("%w: config.domains.%d.targetPort: a %s port forwards to its port; set port (the port inside the service) and leave targetPort out, it is for web domains only", store.ErrInvalid, i, kind)
			}
			host, _ := m["host"].(string)
			if exp, _ := m["exposure"].(string); kind == "tunnel" && (host == "" || exp == "") { // D88
				return fmt.Errorf("%w: config.domains.%d: a tunnel domain needs host (the public name) and exposure (the Cloudflare Tunnel or Tailscale instance that publishes it); pick both in Networking → Add domain → Through a tunnel", store.ErrInvalid, i)
			}
			if kind != "generated" && kind != "custom" && kind != "tunnel" || host == "" {
				continue
			}
			host = strings.ToLower(host)
			if j, dup := hosts[host]; dup {
				return fmt.Errorf("%w: config.domains.%d: %s is listed twice (also config.domains.%d); remove one (a host routes to one port; several hosts may share a port)", store.ErrInvalid, i, host, j)
			}
			hosts[host] = i
		}
	}
	sc, err := schema.Compile(configSchemaFor(k))
	if err != nil {
		return err
	}
	errs := sc.Validate(mustJSON(set))
	if len(errs) == 0 {
		return nil
	}
	out := &configError{}
	seen := map[string]bool{}
	for _, e := range errs {
		if seen[e.Path] { // one sentence says all a field accepts
			continue
		}
		seen[e.Path] = true
		v := valueAt(set, e.Path)
		out.fields = append(out.fields, &huma.ErrorDetail{Location: "config" + strings.ReplaceAll(e.Path, "/", "."), Message: fieldText(schemaAt(sc.Doc(), e.Path), e, v), Value: v})
	}
	return out
}

// configError is a config its schema refuses: sentences for people, and each
// field's path and value for programs (problem.errors, Server.fail).
type configError struct{ fields []*huma.ErrorDetail }

func (e *configError) Unwrap() error { return store.ErrInvalid }
func (e *configError) Error() string {
	var sb strings.Builder
	for _, f := range e.fields {
		sb.WriteString(f.Message + " ")
	}
	return sb.String() + "Change the value and stage it again."
}

// valueAt is the value a JSON pointer names (nil: none).
func valueAt(v any, ptr string) any {
	for _, part := range strings.Split(ptr, "/")[1:] {
		switch t := v.(type) {
		case map[string]any:
			v = t[part]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(t) {
				return nil
			}
			v = t[i]
		default:
			return nil
		}
	}
	return v
}

// fieldText says what a field was given and what it takes: "CPU limit is 0.05
// vCPU. It goes from 0.25 to 32 in steps of 0.25."
func fieldText(f map[string]any, e *componentv1.FieldError, v any) string {
	name, _ := f["title"].(string)
	if name == "" {
		name = strings.ReplaceAll(strings.TrimPrefix(e.Path, "/"), "/", ".")
	}
	ui, _ := f["x-ui"].(map[string]any)
	unit, _ := ui["unit"].(string)
	size := func(v any) string { // a number as the form shows it, without a unit of its own
		n, ok := v.(float64)
		if !ok {
			return shortJSON(v)
		}
		switch ui["widget"] {
		case "bytes":
			return exactBytes(n)
		case "rate":
			return exactBytes(n) + "/s"
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	given := name + " is " + shortJSON(v)
	switch e.Code {
	case "minimum", "maximum", "multipleOf":
		given = name + " is " + size(jsonNumber(v))
		if unit != "" {
			given += " " + unit
		}
		lo, hi, step := f["minimum"], f["maximum"], f["multipleOf"]
		takes := "It "
		switch {
		case lo != nil && hi != nil:
			takes += "goes from " + size(lo) + " to " + size(hi)
		case lo != nil:
			takes += "must be at least " + size(lo)
		case hi != nil:
			takes += "can be at most " + size(hi)
		default:
			takes += "goes"
		}
		if step != nil {
			takes += " in steps of " + size(step)
		}
		return given + ". " + takes + "."
	case "enum":
		list, _ := f["enum"].([]any)
		words := make([]string, len(list))
		for i, o := range list {
			words[i] = shortJSON(o)
		}
		return given + ". It can be " + strings.Join(words, ", ") + "."
	case "type":
		if want, ok := map[any]string{"integer": "a whole number", "number": "a number", "string": "text", "boolean": "true or false", "array": "a list", "object": "a group of fields"}[f["type"]]; ok {
			return given + ". It must be " + want + "."
		}
	case "pattern":
		like, _ := ui["placeholder"].(string)
		if ex, ok := f["examples"].([]any); ok && len(ex) > 0 {
			like, _ = ex[0].(string)
		}
		if like != "" {
			return given + ". It must look like " + strconv.Quote(like) + "."
		}
	case "minLength", "maxLength", "minItems", "maxItems":
		what, most := "characters", "at most"
		if strings.HasSuffix(e.Code, "Items") {
			what = "entries"
		}
		if strings.HasPrefix(e.Code, "min") {
			most = "at least"
		}
		if f[e.Code] == 1.0 {
			what = map[string]string{"characters": "character", "entries": "entry"}[what]
		}
		return fmt.Sprintf("%s must have %s %v %s.", name, most, f[e.Code], what)
	}
	if name == "" {
		name = "The configuration"
	}
	return name + ": " + e.Message + "."
}

// jsonNumber is v as JSON would read it: Go callers give ints too.
func jsonNumber(v any) any {
	var out any
	if json.Unmarshal(mustJSON(v), &out) != nil {
		return v
	}
	return out
}

func shortJSON(v any) string {
	r := []rune(string(mustJSON(v)))
	if len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return string(r)
}

// exactBytes is a size in the largest unit that does not round it.
func exactBytes(n float64) string {
	if n >= 0 {
		for _, f := range []func(uint64) string{humanize.IBytes, humanize.Bytes} {
			if s := strings.Replace(f(uint64(n)), ".0 ", " ", 1); n == math.Trunc(n) {
				if back, err := humanize.ParseBytes(s); err == nil && float64(back) == n {
					return s
				}
			}
		}
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + " bytes"
}

// checkConfig is checkConfig plus the limits that are settings: an inline
// Dockerfile over deploy.build.dockerfile_inline_max_bytes (D72).
func (s *Server) checkConfig(k domain.ResourceKind, cfg map[string]any) error {
	if err := checkConfig(k, cfg); err != nil {
		return err
	}
	if k == domain.KindBucket {
		if err := s.checkBucketAccess(cfg); err != nil { // public access and CORS (ops_buckets_access.go)
			return err
		}
	}
	if raw := cfg["superuserSetup"]; raw != nil {
		var su superuser.Setup
		if err := remarshal(raw, &su); err != nil {
			return fmt.Errorf("%w: config.superuserSetup: %v. Write it as in the docs (templates.md, Superuser setup)", store.ErrInvalid, err)
		}
		if err := su.Check("config.superuserSetup"); err != nil {
			return fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
	}
	if err := s.checkPlacementConfig(cfg); err != nil { // config.placement (ops_placement.go, D356)
		return err
	}
	if err := s.checkReleaseConfig(cfg); err != nil { // config.release (ops_release.go, D196)
		return err
	}
	if err := s.checkAnalyticsConfig(cfg); err != nil { // config.analytics (ops_analytics.go, D202)
		return err
	}
	if err := s.checkAccessConfig(k, cfg); err != nil { // config.access (ops_access.go, D199)
		return err
	}
	if err := s.checkCaptureConfig(k, cfg); err != nil { // config.capture (ops_inspector.go, D210)
		return err
	}
	if err := s.checkWAFConfig(k, cfg); err != nil { // config.waf (ops_waf.go, D217)
		return err
	}
	if err := s.checkStaticConfig(k, cfg); err != nil { // a static site's build and serving settings (ops_static.go, D208)
		return err
	}
	text, _ := cfg["dockerfileInline"].(string)
	if limit := deploy.SetInlineMax.Get(s.cfg, config.Instance); len(text) > limit {
		return fmt.Errorf("%w: config.dockerfileInline is %d bytes, over the %d-byte limit (deploy.build.dockerfile_inline_max_bytes). "+
			"Commit the Dockerfile to the repository and set the Dockerfile path instead, or raise that setting", store.ErrInvalid, len(text), limit)
	}
	return nil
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
	return k != domain.KindVolume && k != domain.KindBucket && k != domain.KindQueue && k != domain.KindKV
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
