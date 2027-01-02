---
page_title: "kild_service"
description: "A service: a container from an image or a repository."
---

# kild_service

A service: a container from an image or a repository.

```hcl
resource "kild_service" "api" {
  environment = kild_project.shop.environment_id
  key         = "api"
  repo        = "acme/api"
  replicas    = 2

  variables = {
    LOG_LEVEL    = "info"
    DATABASE_URL = "$${{ db.DATABASE_URL }}" # Kild fills it in; $$ keeps Terraform out of it
  }
  secrets         = { STRIPE_KEY = var.stripe_key } # never in the state
  secrets_version = 1                               # raise it when a secret changes

  volumes    = [{ volume = kild_volume.uploads.key, mount_path = "/data" }]
  depends_on = [kild_database.db] # a reference inside a text is no dependency for Terraform
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `architecture` | optional | Architecture. One of `default`, `amd64`, `arm64`, `riscv64`. Default: `default`. |
| `auto_deploy` | optional | Deploy on push. Deploy automatically when the branch gets a push. Default: `true`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `branch` | optional | The branch. Default: the repository's own default. |
| `build_cache` | optional | Use the build cache. One of `default`, `on`, `off`. Default: `default`. |
| `build_list` | optional | Build list. Which machines build this service: the id or the name of a build list. Empty: as the environment (the setting build.list). |
| `builder` | optional | Builder. One of `auto`, `dockerfile`, `buildpacks`, `static`, `actions`, `gitlab`, `forgejo`, `nixpacks`. Default: `auto`. |
| `ci_check_names` | optional | Check names. Check run or status names, exactly as GitHub shows them. Failed checks skip the push; skipped or neutral ones never block. |
| `ci_checks` | optional | Checks to wait for. One of `all`, `actions`, `named`. Default: `all`. |
| `cpu_limit` | optional | CPU limit. From 0.25 to 32. Default: `2`. |
| `cron_overlap` | optional | When a run is still going. One of `skip`, `allow`, `replace`. Default: `skip`. |
| `cron_schedule` | optional | Cron schedule. Empty keeps it always on. Times are UTC. |
| `cron_timeout` | optional | Run timeout. From 1 to 604800. |
| `dockerfile_inline` | optional | Inline Dockerfile. |
| `dockerfile_path` | optional | Dockerfile path. Relative to the root directory. Default: `Dockerfile`. |
| `draining_seconds` | optional | Draining. From 0 to 3600. Default: `10`. |
| `egress_allow` | optional | Allowed destinations. Names (api.stripe.com, *.github.com) and address ranges (203.0.113.0/24). Under a project allow-list they can only narrow it: entries outside it are ignored. |
| `egress_limit` | optional | Outbound speed. From 0 to 1250000000. Default: `0`. |
| `egress_mode` | optional | Outbound connections. One of `inherit`, `open`, `allowlist`. Default: `inherit`. |
| `files` | optional | Single files put into the container. |
| `files[].path` | **required** | Where the service sees it. |
| `files[].content` | optional | What is in it, in clear in the state. |
| `files[].encoding` | optional | `base64` for content that is not text. |
| `files[].mode` | optional | Its permissions as a decimal number: `parseint("600", 8)`. |
| `files[].secret` | optional | Instead of `content`: the name in `secrets` that holds what is in it. It is encrypted and is not a variable. |
| `files[].shared` | optional | Instead of `content`: the name of a shared file of the environment. |
| `files[].template` | optional | Fill in `$${{ … }}` references. Default: `true`. |
| `files[].variable` | optional | Instead of `content`: the variable that holds what is in it. |
| `gh_args` | optional | Arguments. Passed to the executable. |
| `gh_artifact` | optional | Artifact. Name of the uploaded artifact; {arch} becomes amd64 or arm64. Empty: the run's only artifact. |
| `gh_base_image` | optional | Base image. Empty: picked from the executable (static: distroless, glibc: Debian slim, musl: Alpine). |
| `gh_executable` | optional | Executable. Path of the program inside the artifact. |
| `gh_workflow` | optional | Workflow. Workflow file or name whose run uploads the artifact. A failed run skips the deploy. |
| `gl_job` | optional | Job. The CI job whose artifacts hold the app; {arch} becomes amd64 or arm64. A failed pipeline skips the deploy. |
| `group` | optional | A label on the canvas. |
| `healthcheck_command` | optional | Health check command. |
| `healthcheck_path` | optional | Health check path. |
| `healthcheck_timeout` | optional | Health check timeout. From 1 to 3600. Default: `300`. |
| `icon` | optional | Its icon. |
| `icon.kind` | **required** | `emoji`, `lucide`, `svgl` or `upload`. |
| `icon.value` | **required** | The emoji, or the icon's name. |
| `icon.color` | optional | Its color, like `#7c5cff`. |
| `image` | optional | The container image. Set this or `repo`. |
| `image_update_before` | optional | Before updating. One of `default`, `none`, `snapshot`, `backup`, `both`. Default: `default`. |
| `image_update_pattern` | optional | Tag pattern. |
| `image_update_restore` | optional | Also restore the data. On failure, also restore what was saved before updating: backups restore through the backup pipeline (you swap them in); snapshots wait for you on the Updates screen. Default: `false`. |
| `image_update_rollback` | optional | Roll back on failure. If the new version crashes during the soak time, redeploy the previous one and skip that version. Default: `true`. |
| `image_update_schedule` | optional | Check schedule. When to check (UTC). Empty: every autoupdate.interval (6 h). |
| `image_update_skip` | optional | Skip versions. |
| `image_update_soak` | optional | Soak time. How long a new version must stay healthy before the update counts. 0: autoupdate.soak. From 0 to 86400. Default: `300`. |
| `image_update_source` | optional | Source. One of `image`, `template`. Default: `image`. |
| `image_update_track` | optional | Track. One of `default`, `digest`, `patch`, `minor`, `major`, `pattern`. Default: `default`. |
| `image_update_window` | optional | Maintenance window. When the window opens (UTC). Automatic updates deploy only inside it. Empty: the project default (autoupdate.default.window), else any time. |
| `image_update_window_length` | optional | Window length. From 0 to 10080. |
| `image_updates` | optional | Updates. One of `default`, `off`, `notify`, `stage`, `auto`. Default: `default`. |
| `ingress_limit` | optional | Inbound speed. From 0 to 1250000000. Default: `0`. |
| `liveness_checks` | optional | Liveness checks. Keep calling the health check while it runs, and restart it when it stops answering. Default: `false`. |
| `liveness_interval` | optional | Check every. From 5 to 3600. Default: `30`. |
| `liveness_threshold` | optional | Failures before a restart. From 1 to 10. Default: `3`. |
| `memory_kill_at` | optional | Kill at. |
| `memory_kill_threshold` | optional | OOM kill threshold. Hold the service to its memory limit by slowing it down instead of killing it; kill it only past a higher kill line. Needs cgroup v2 (not Docker). Default: `false`. |
| `memory_limit` | optional | Memory limit. From 67108864 to 17179869184. Default: `1073741824`. |
| `memory_priority` | optional | Memory priority. One of `auto`, `critical`, `normal`, `low`. Default: `auto`. |
| `memory_size_runtimes` | optional | Size runtimes to the limit. Tell Go, Node, Java and .NET how large their heap may grow: GOMEMLIMIT, NODE_OPTIONS, JAVA_TOOL_OPTIONS and DOTNET_GCHeapHardLimit, from the memory limit. Without a limit, Go is told what the machine can spare. Variables you or the image set win. Default: `true`. |
| `memory_swap` | optional | Swap. How much of its memory each replica may move to the machine's swap when memory runs low. Default: `auto`. |
| `name` | optional | Display name. Default: the key. |
| `pause_when_sleeping` | optional | Pause when sleeping. Wakes in milliseconds. Keeps its memory while it sleeps. Default: `false`. |
| `pre_deploy_command` | optional | Pre-deploy command. |
| `pre_deploy_timeout` | optional | Pre-deploy timeout. From 1 to 86400. |
| `quota_action` | optional | When it runs out. One of `throttle`, `block`, `notify`. Default: `notify`. |
| `quota_inbound` | optional | Inbound allowance. From 0 to 10000000000000. Default: `100000000000`. |
| `quota_outbound` | optional | Outbound allowance. From 0 to 10000000000000. Default: `100000000000`. |
| `quota_period` | optional | Traffic quota. One of `off`, `hourly`, `daily`, `weekly`, `monthly`. Default: `off`. |
| `replicas` | optional | Replicas. How many there are in all, at most placement.replicas.max. Where they run: config.placement. From 1 to 10000. Default: `1`. |
| `repo` | optional | The repository it is built from, like `acme/api` or a Git address. |
| `restart_max_retries` | optional | Max restarts. From 1 to 50. Default: `10`. |
| `restart_policy` | optional | Restart policy. One of `never`, `on-failure`, `always`. Default: `on-failure`. |
| `root_directory` | optional | Root directory. Used for build and deploy steps. |
| `run_as_user` | optional | Run as user. |
| `secrets` | optional, never stored | Secret variables. Sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11). `null` keeps the value Kild has; `$${{ secret(32) }}` makes one up once. A name taken out of here is deleted in Kild. |
| `secrets_version` | optional | Raise this number when a secret's value changes: Terraform cannot see that by itself. New names are sent without it. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `shared_variables` | optional | The names of the environment's shared variables it gets. |
| `skip_builds` | optional | Skip unchanged builds. Reuse the image when the same source was already built. Default: `false`. |
| `sleep_after` | optional | Sleep after. From 10 to 604800. |
| `sleep_when_idle` | optional | Sleep when idle. Stop after a while without traffic; wake on the next request. Default: `false`. |
| `start_command` | optional | Start command. |
| `static_dir` | optional | Output directory. The folder to serve, after the build. Default: `dist`. |
| `sticky_sessions` | optional | Sticky sessions. With several replicas, keep each client on the same replica (a cookie). Default: `false`. |
| `teardown_enabled` | optional | Drain the old deployment. Keep the old deployment serving for a while after the new one is healthy, then stop it. Default: `false`. |
| `time_travel` | optional | When going back in time. One of `auto`, `stays`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `variable_scopes` | optional | Variables and secrets that exist only while building (`build`) or only while running (`run`), by name. Default: both. |
| `variables` | optional | Variables, in clear in the state. Write a reference as `$${{ db.DATABASE_URL }}`. Variables that are not here are left alone, so others can be set in the dashboard. |
| `volume_owner` | optional | Volume owner. |
| `volumes` | optional | The volumes it uses. |
| `volumes[].mount_path` | **required** | Where the service sees it. |
| `volumes[].volume` | **required** | The volume's key, like `kild_volume.data.key`. |
| `volumes[].read_only` | optional | It can only be read there. |
| `wait_for_ci` | optional | Wait for CI. Deploy a push only after its checks (GitHub Actions and others) pass. Default: `false`. |
| `watch_paths` | optional | Watch paths. Gitignore-style patterns: a push deploys only when it changes a matching file. Empty deploys every push. |
| `workflows` | optional | Workflows. Kild asks this app which workflows it has and runs them: a run goes on after a crash, a deployment or a week of waiting. The app needs the handler of the Workflows SDK. Default: `false`. |
| `hosts` | read only | The public host names it has, generated ones too. |
| `id` | read only | The id Kild gave it (`res_…`). |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

## Import

The import id is `shop/production/web` or `env_…/<key>` or `res_…`.
