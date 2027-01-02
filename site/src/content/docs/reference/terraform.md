---
title: Terraform provider
description: Every resource, data source and setting of the Terraform and OpenTofu provider for Kild.
---

This page is generated from the provider. How to install and use it: [Terraform and OpenTofu](/guides/terraform/).

## Provider settings

Projects, environments, services, databases and everything else on your own [Kild](https://github.com/oxums/kild) server.

```hcl
terraform {
  required_version = ">= 1.11"
  required_providers {
    kild = { source = "oxums/kild" }
  }
}

provider "kild" {
  url = "https://kild.example.com"
  # The token comes from the environment variable KILD_TOKEN.
}
```

| Attribute | | |
|---|---|---|
| `deploy` | optional | Deploy what changed. Default: `true`. With `false` changes are applied to the environment and wait for the next deployment. |
| `max_retries` | optional | How often a request is sent again when the connection breaks or the server is busy. A repeated change is never made twice. Default: `5`. |
| `poll_interval_ms` | optional | How often to ask how a deployment is doing, in milliseconds. Default: `2000`. |
| `request_timeout` | optional | How long one request may take, like `5m`. Default: `2m`. |
| `token` | optional, sensitive | An API token: `kild tokens create terraform --scope read,create,edit,deploy,manage` (`create` and `manage` only to make and delete projects and environments). Default: the environment variable `KILD_TOKEN`, which keeps it out of your files. |
| `url` | optional | Address of the Kild server, like `https://kild.example.com`. Default: the environment variable `KILD_URL`. |
| `wait_for_deploy` | optional | Wait until the deployment of a change serves, and fail with its message when it does not. Default: `true`. |

## kild_project

A project, with its first environment.

```hcl
resource "kild_project" "shop" {
  name = "shop"
}

# kild_project.shop.environment_id is its production environment.
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name. |
| `allow_data_loss` | optional | Allow Terraform to delete it while something is still in it. Has to be applied before the step that deletes it. Default: `false`. |
| `description` | optional | What it is. |
| `environment` | optional | The name of its first environment. Default: `production`. Changing it renames that environment. |
| `protected` | optional | Only some people may change its first environment. Default: `false`. Protection that was turned on in the dashboard and is not written here stays. |
| `protection` | optional | Who may change it while it is protected: `{ roles = ["editor"], users = [], requireApproval = true }`. With `requireApproval`, a token whose owner cannot approve gets its changes only after somebody did. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `workspace` | optional | The id of its workspace. Default: your personal one. Another workspace makes a new project. |
| `environment_id` | read only | The id of its first environment (`env_…`). More of them are `kild_environment`. |
| `id` | read only | The id Kild gave it (`prj_…`). |

### Import kild_project

The import id is `shop` or `prj_…`.

## kild_environment

Another environment of a project. The first one comes with `kild_project`.

```hcl
resource "kild_environment" "staging" {
  project = kild_project.shop.id
  name    = "staging"
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name. |
| `project` | **required** | The id of its project (`prj_…`). Another project makes a new environment there. |
| `allow_data_loss` | optional | Allow Terraform to delete it while something is still in it. Has to be applied before the step that deletes it. Default: `false`. |
| `protected` | optional | Only some people may change it. Default: `false`. Protection that was turned on in the dashboard and is not written here stays. |
| `protection` | optional | Who may change it while it is protected: `{ roles = ["editor"], users = [], requireApproval = true }`. With `requireApproval`, a token whose owner cannot approve gets its changes only after somebody did. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | The id Kild gave it (`env_…`). |

### Import kild_environment

The import id is `shop/staging` or `env_…`.

## kild_service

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
| `replicas` | optional | Replicas. From 1 to 10. Default: `1`. |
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
| `workflows` | optional | Workflows. Kild asks this app which workflows it has and runs them: a run goes on after a crash, a deployment or a week of waiting. The app needs the handler of @kild/workflows. Default: `false`. |
| `hosts` | read only | The public host names it has, generated ones too. |
| `id` | read only | The id Kild gave it (`res_…`). |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

### Import kild_service

The import id is `shop/production/web` or `env_…/<key>` or `res_…`.

## kild_function

A function: code Kild starts when a request comes.

```hcl
resource "kild_function" "resize" {
  environment = kild_project.shop.environment_id
  key         = "resize"
  repo        = "acme/resize"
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
| `replicas` | optional | Replicas. From 1 to 10. Default: `1`. |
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
| `workflows` | optional | Workflows. Kild asks this app which workflows it has and runs them: a run goes on after a crash, a deployment or a week of waiting. The app needs the handler of @kild/workflows. Default: `false`. |
| `hosts` | read only | The public host names it has, generated ones too. |
| `id` | read only | The id Kild gave it (`res_…`). |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

### Import kild_function

The import id is `shop/production/web` or `env_…/<key>` or `res_…`.

## kild_cron

A cron job: a container that runs on a schedule and ends.

```hcl
resource "kild_cron" "report" {
  environment   = kild_project.shop.environment_id
  key           = "report"
  image         = "ghcr.io/acme/report:3"
  cron_schedule = "0 6 * * *"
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
| `replicas` | optional | Replicas. From 1 to 10. Default: `1`. |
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
| `workflows` | optional | Workflows. Kild asks this app which workflows it has and runs them: a run goes on after a crash, a deployment or a week of waiting. The app needs the handler of @kild/workflows. Default: `false`. |
| `hosts` | read only | The public host names it has, generated ones too. |
| `id` | read only | The id Kild gave it (`res_…`). |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

### Import kild_cron

The import id is `shop/production/web` or `env_…/<key>` or `res_…`.

## kild_static

A static site, built from a repository and served without a container.

```hcl
resource "kild_static" "docs" {
  environment      = kild_project.shop.environment_id
  key              = "docs"
  repo             = "acme/docs"
  build_command    = "npm run build"
  output_directory = "dist"
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `auto_deploy` | optional | Deploy on push. Default: `true`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `branch` | optional | The branch. Default: the repository's own default. |
| `build_command` | optional | Build command. Run after installing dependencies. Empty: no build, the output folder is served as it is in the repository. |
| `build_image` | optional | Build image. The image the build runs in. Empty: static.build.image (Node). |
| `clean_urls` | optional | Clean URLs. /about serves about.html; /about.html and /about/ redirect to /about. Default: `true`. |
| `group` | optional | A label on the canvas. |
| `icon` | optional | Its icon. |
| `icon.kind` | **required** | `emoji`, `lucide`, `svgl` or `upload`. |
| `icon.value` | **required** | The emoji, or the icon's name. |
| `icon.color` | optional | Its color, like `#7c5cff`. |
| `image` | optional | The container image. Set this or `repo`. |
| `install_command` | optional | Install command. Empty: Kild picks npm, pnpm, yarn or bun from the lock file. |
| `name` | optional | Display name. Default: the key. |
| `not_found` | optional | Not-found page. A file of the site shown with status 404. Empty: Kild's page. Default: `404.html`. |
| `output_directory` | optional | Output directory. The folder the build writes, relative to the root directory (. for the root). Default: `dist`. |
| `public_source_maps` | optional | Public source maps. Off: the .map files of scripts and styles answer 404, because they hold your source code. Kild itself uses them for errors in browsers either way. Default: `false`. |
| `repo` | optional | The repository it is built from, like `acme/api` or a Git address. |
| `root_directory` | optional | Root directory. The folder the build runs in (monorepos). |
| `secrets` | optional, never stored | Secret variables. Sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11). `null` keeps the value Kild has; `$${{ secret(32) }}` makes one up once. A name taken out of here is deleted in Kild. |
| `secrets_version` | optional | Raise this number when a secret's value changes: Terraform cannot see that by itself. New names are sent without it. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `shared_variables` | optional | The names of the environment's shared variables it gets. |
| `spa` | optional | Single-page app. Page addresses that are not files get index.html (the app's router takes over). Missing files with an extension stay 404. Default: `false`. |
| `time_travel` | optional | When going back in time. One of `auto`, `stays`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `variable_scopes` | optional | Variables and secrets that exist only while building (`build`) or only while running (`run`), by name. Default: both. |
| `variables` | optional | Variables, in clear in the state. Write a reference as `$${{ db.DATABASE_URL }}`. Variables that are not here are left alone, so others can be set in the dashboard. |
| `watch_paths` | optional | Watch paths. Gitignore-style patterns: a push deploys only when it changes a matching file. |
| `hosts` | read only | The public host names it has, generated ones too. |
| `id` | read only | The id Kild gave it (`res_…`). |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

### Import kild_static

The import id is `shop/production/web` or `env_…/<key>` or `res_…`.

## kild_database

A database. Its data is on the volume you attach.

```hcl
resource "kild_volume" "db" {
  environment = kild_project.shop.environment_id
  key         = "db-data"
  size_bytes  = 10 * 1024 * 1024 * 1024
}

resource "kild_database" "db" {
  environment = kild_project.shop.environment_id
  key         = "db"
  template    = "postgres" # its image, variables and a generated password
  volumes     = [{ volume = kild_volume.db.key, mount_path = "/var/lib/postgresql/data" }]
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `allow_data_loss` | optional | Allow Terraform to delete this, with the database, with everything in it that is not on a volume of its own. Has to be applied before the step that deletes it. Default: `false`. |
| `backups` | optional | Backups. One of `off`, `daily`, `hourly`. Default: `daily`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `branch` | optional | The branch. Default: the repository's own default. |
| `cpu_limit` | optional | CPU limit. From 0.25 to 32. Default: `1`. |
| `files` | optional | Single files put into the container. |
| `files[].path` | **required** | Where the service sees it. |
| `files[].content` | optional | What is in it, in clear in the state. |
| `files[].encoding` | optional | `base64` for content that is not text. |
| `files[].mode` | optional | Its permissions as a decimal number: `parseint("600", 8)`. |
| `files[].secret` | optional | Instead of `content`: the name in `secrets` that holds what is in it. It is encrypted and is not a variable. |
| `files[].shared` | optional | Instead of `content`: the name of a shared file of the environment. |
| `files[].template` | optional | Fill in `$${{ … }}` references. Default: `true`. |
| `files[].variable` | optional | Instead of `content`: the variable that holds what is in it. |
| `group` | optional | A label on the canvas. |
| `healthcheck_command` | optional | Ready check. |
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
| `max_connections` | optional | Max connections. From 10 to 1000. Default: `100`. |
| `memory_kill_at` | optional | Kill at. |
| `memory_kill_threshold` | optional | OOM kill threshold. Hold the service to its memory limit by slowing it down instead of killing it; kill it only past a higher kill line. Needs cgroup v2 (not Docker). Default: `false`. |
| `memory_limit` | optional | Memory limit. From 67108864 to 17179869184. Default: `536870912`. |
| `memory_priority` | optional | Memory priority. One of `auto`, `critical`, `normal`, `low`. Default: `auto`. |
| `memory_size_runtimes` | optional | Size runtimes to the limit. Tell Go, Node, Java and .NET how large their heap may grow: GOMEMLIMIT, NODE_OPTIONS, JAVA_TOOL_OPTIONS and DOTNET_GCHeapHardLimit, from the memory limit. Without a limit, Go is told what the machine can spare. Variables you or the image set win. Default: `true`. |
| `memory_swap` | optional | Swap. How much of its memory each replica may move to the machine's swap when memory runs low. Default: `auto`. |
| `name` | optional | Display name. Default: the key. |
| `repo` | optional | The repository it is built from, like `acme/api` or a Git address. |
| `secrets` | optional, never stored | Secret variables. Sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11). `null` keeps the value Kild has; `$${{ secret(32) }}` makes one up once. A name taken out of here is deleted in Kild. |
| `secrets_version` | optional | Raise this number when a secret's value changes: Terraform cannot see that by itself. New names are sent without it. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `shared_variables` | optional | The names of the environment's shared variables it gets. |
| `template` | optional | Start from one of Kild's database templates, like `postgres`: its image, settings, variables and a generated password. Used once, when it is made; what you set yourself wins. |
| `time_travel` | optional | When going back in time. One of `auto`, `stays`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `variable_scopes` | optional | Variables and secrets that exist only while building (`build`) or only while running (`run`), by name. Default: both. |
| `variables` | optional | Variables, in clear in the state. Write a reference as `$${{ db.DATABASE_URL }}`. Variables that are not here are left alone, so others can be set in the dashboard. |
| `volumes` | optional | The volumes it uses. |
| `volumes[].mount_path` | **required** | Where the service sees it. |
| `volumes[].volume` | **required** | The volume's key, like `kild_volume.data.key`. |
| `volumes[].read_only` | optional | It can only be read there. |
| `hosts` | read only | The public host names it has, generated ones too. |
| `id` | read only | The id Kild gave it (`res_…`). |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

### Import kild_database

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.

## kild_volume

A volume: disk space that outlives the services using it.

```hcl
resource "kild_volume" "uploads" {
  environment = kild_project.shop.environment_id
  key         = "uploads"
  size_bytes  = 20 * 1024 * 1024 * 1024
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `allow_data_loss` | optional | Allow Terraform to delete this, with every file on the volume. Has to be applied before the step that deletes it. Default: `false`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `group` | optional | A label on the canvas. |
| `icon` | optional | Its icon. |
| `icon.kind` | **required** | `emoji`, `lucide`, `svgl` or `upload`. |
| `icon.value` | **required** | The emoji, or the icon's name. |
| `icon.color` | optional | Its color, like `#7c5cff`. |
| `name` | optional | Display name. Default: the key. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `size_bytes` | optional | Size. From 268435456 to 2199023255552. Default: `5368709120`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | The id Kild gave it (`res_…`). |

### Import kild_volume

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.

## kild_bucket

An S3 bucket on your server.

```hcl
resource "kild_bucket" "assets" {
  environment = kild_project.shop.environment_id
  key         = "assets"
  public_read = true
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `allow_data_loss` | optional | Allow Terraform to delete this, with every object in the bucket. Has to be applied before the step that deletes it. Default: `false`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `group` | optional | A label on the canvas. |
| `icon` | optional | Its icon. |
| `icon.kind` | **required** | `emoji`, `lucide`, `svgl` or `upload`. |
| `icon.value` | **required** | The emoji, or the icon's name. |
| `icon.color` | optional | Its color, like `#7c5cff`. |
| `max_bytes` | optional | Max size. Uploads past this are refused. 0: no limit of its own (s3.buckets.default_max_bytes and quotas still apply). From 0 to 1125899906842624. Default: `0`. |
| `name` | optional | Display name. Default: the key. |
| `public_list` | optional | Public listing. With Public read, anyone can also list the keys (ListObjects). Off: only someone who knows a key can fetch it. Default: `false`. |
| `public_prefixes` | optional | Public folders. With Public read, only keys under these prefixes are public (e.g. assets/). Empty: the whole bucket. |
| `public_read` | optional | Public read. Anyone with an object's URL can download it, without a key. Listing and writing still need a key. Default: `false`. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `time_travel` | optional | When going back in time. One of `auto`, `stays`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | The id Kild gave it (`res_…`). |

### Import kild_bucket

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.

## kild_queue

A message queue.

```hcl
resource "kild_queue" "mail" {
  environment  = kild_project.shop.environment_id
  key          = "mail"
  max_attempts = 5
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `allow_data_loss` | optional | Allow Terraform to delete this, with every message in the queue. Has to be applied before the step that deletes it. Default: `false`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `dedup_window` | optional | Deduplication window. A message whose deduplication id was seen within this is not stored again. 0: queue.dedup.window. From 0 to 604800000. Default: `0`. |
| `delay` | optional | Delivery delay. Every message waits this long before its first delivery, unless it sets its own. From 0 to 86400000. Default: `0`. |
| `group` | optional | A label on the canvas. |
| `icon` | optional | Its icon. |
| `icon.kind` | **required** | `emoji`, `lucide`, `svgl` or `upload`. |
| `icon.value` | **required** | The emoji, or the icon's name. |
| `icon.color` | optional | Its color, like `#7c5cff`. |
| `max_attempts` | optional | Delivery attempts. Deliveries before a message moves to the dead letters. 0: queue.default.max_attempts. From 0 to 1000. Default: `0`. |
| `max_bytes` | optional | Largest message. Bigger messages are refused (400). 0: queue.message.max_bytes. From 0 to 16777216. Default: `0`. |
| `name` | optional | Display name. Default: the key. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `time_travel` | optional | When going back in time. One of `auto`, `stays`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `visibility` | optional | Visibility timeout. How long a pulled message stays hidden. Not acknowledged by then, it is delivered again. 0: queue.default.visibility_timeout. From 0 to 43200000. Default: `0`. |
| `id` | read only | The id Kild gave it (`res_…`). |

### Import kild_queue

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.

## kild_kv

A key-value store.

```hcl
resource "kild_kv" "sessions" {
  environment = kild_project.shop.environment_id
  key         = "sessions"
  default_ttl = 86400
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`), like `kild_project.shop.environment_id`. Another environment makes a new resource there. |
| `key` | **required** | Its key: other services reach it at `<key>.internal`. Can be changed: the resource stays and gets the new hostname. |
| `allow_data_loss` | optional | Allow Terraform to delete this, with every key in the store. Has to be applied before the step that deletes it. Default: `false`. |
| `bindings` | optional | What runs it, when that is not the usual: `{ backend = kild_component.gvisor.id }`, and for a function `{ runner = … }`. Default: inherited. |
| `default_ttl` | optional | Default expiry. A key written without a ttl expires after this. 0: keys never expire unless a write says so. From 0 to 315360000000. Default: `0`. |
| `group` | optional | A label on the canvas. |
| `icon` | optional | Its icon. |
| `icon.kind` | **required** | `emoji`, `lucide`, `svgl` or `upload`. |
| `icon.value` | **required** | The emoji, or the icon's name. |
| `icon.color` | optional | Its color, like `#7c5cff`. |
| `name` | optional | Display name. Default: the key. |
| `settings` | optional | Every other setting, with the names of the [project file](https://github.com/oxums/kild/blob/master/docs/24-iac-file.md): `settings = { release = { strategy = "canary" } }`. Only what is written here is managed. |
| `time_travel` | optional | When going back in time. One of `auto`, `stays`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `value_max_bytes` | optional | Largest value. Bigger values are refused (413). 0: kv.value.max_bytes (1 MiB). From 0 to 67108864. Default: `0`. |
| `id` | read only | The id Kild gave it (`res_…`). |

### Import kild_kv

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.

## kild_domain

A domain of a service or a static site. Do not list the domains of the same service in its `settings` as well.

```hcl
resource "kild_domain" "shop" {
  environment = kild_project.shop.environment_id
  service     = kild_service.api.key
  host        = "shop.example.com"
  port        = 8080
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`). |
| `host` | **required** | The host name. Another one makes a new domain. |
| `service` | **required** | The key of the service or static site, like `kild_service.api.key`. |
| `exposure` | optional | For `tunnel`: the id of the tunnel's component instance. |
| `kind` | optional | `custom`, or `tunnel` for a domain that a tunnel publishes. Default: `custom`. |
| `port` | optional | The port inside the service it leads to. Default: the service's `PORT`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | `<environment>/<service>/<host>`. |

### Import kild_domain

The import id is `shop/production/web/shop.example.com` or `env_…/web/shop.example.com`.

## kild_shared_variable

A variable that several services of an environment can use.

```hcl
resource "kild_shared_variable" "region" {
  environment = kild_project.shop.environment_id
  name        = "REGION"
  value       = "eu"
}

resource "kild_shared_variable" "stripe" {
  environment    = kild_project.shop.environment_id
  name           = "STRIPE_KEY"
  secret         = true
  secret_value   = var.stripe_key # never in the state
  secret_version = 1              # raise it when the value changes
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`). |
| `name` | **required** | Its name. Another name makes a new variable. |
| `scope` | optional | `build` or `run`: exists only then. Default: both. |
| `secret` | optional | Encrypt it. Set `secret_value` and not `value` then. |
| `secret_value` | optional, never stored | The value of a secret: sent to Kild and never written to the plan or the state (needs Terraform or OpenTofu 1.11). |
| `secret_version` | optional | Raise this number when `secret_value` changes: Terraform cannot see that by itself. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `value` | optional | Its value, in clear in the state. |
| `id` | read only | `<environment>/<name>`. |

### Import kild_shared_variable

The import id is `shop/production/API_URL` or `env_…/API_URL`.

## kild_component

An instance of a component: a proxy, a DNS provider, a volume driver and so on. Needs a token of an instance admin.

```hcl
resource "kild_component" "dns" {
  component       = "dns/cloudflare"
  name            = "Cloudflare"
  secrets         = { apiToken = var.cloudflare_token } # never in the state
  secrets_version = 1
}
```

| Attribute | | |
|---|---|---|
| `component` | **required** | The component, like `dns/cloudflare`: Settings › Components › Add shows them all. Another component makes a new instance. |
| `name` | **required** | Its name. The kild agent names the ones it runs (`c/gvisor`, `v/zfs` and others that need root) itself. |
| `config` | optional | Its settings, as an object, in clear in the state. Only what is written here is managed. |
| `secrets` | optional, never stored | Its secret settings by name (`auth/password` for one inside an object): sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11). |
| `secrets_version` | optional | Raise this number when a secret's value changes. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | Its id, for `bindings`. |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

### Import kild_component

The import id is its id, the last part of its page's address in Settings › Components.

## kild_build_list

A build list: which machines build, how the next one is picked, and who builds when none of them can. Needs a token with the scope `manage`, and for a list of everybody one of an instance admin.

```hcl
resource "kild_build_list" "fast" {
  name      = "Fast"
  pool      = ["forge", "ampere-1"]
  fallbacks = ["server"]
  cache     = "share"
}

resource "kild_service" "web" {
  environment = kild_project.shop.environment_id
  key         = "web"
  repo        = "acme/shop"
  build_list  = kild_build_list.fast.id
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name. |
| `cache` | optional | The build cache of services: `keep` (each machine has its own), `share` (the others get it too) or `clear` (deleted after each build). Default: `share` when the list is made with two machines or more, else `keep`. |
| `fallbacks` | optional | The machines that build when none of the pool can, in this order. |
| `pool` | optional | The machines that share the builds, by name or id. `server` is the one Kild runs on. With `round_robin` in the order of their turns. Default: every machine that may build, also those that join later. |
| `strategy` | optional | How the next machine is picked: `auto`, `resources`, `round_robin` or `spare_server`. Default: `auto`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `workspace` | optional | The id of the workspace it is for. Default: everybody on this Kild. Another workspace makes a new list. |
| `id` | read only | Its id, for the `build_list` of a service. |

### Import kild_build_list

The import id is `fast` or `list_…` or `ws_…/fast`.

## kild_token

An API token that stays. Its secret is in the state: whoever reads the state can use it. For a token that only this run needs, use the ephemeral resource of the same name. Making tokens needs a personal token with every scope in the provider, and a new one cannot live longer than that one.

```hcl
resource "kild_token" "ci" {
  type        = "dep"
  name        = "ci"
  environment = kild_project.shop.environment_id
  expires_at  = "2027-06-01T00:00:00Z"
}
```

| Attribute | | |
|---|---|---|
| `expires_at` | **required** | When it ends, like `2027-06-01T00:00:00Z`. Another time makes a new token. |
| `name` | **required** | What it is for. |
| `environment` | optional | For `prj` and `dep`: the id of the environment. |
| `project` | optional | For `prj`: the id of the project. |
| `scopes` | optional | What it may do, like `["read", "deploy"]`. Default: everything its type allows. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `type` | optional | `pat`: a personal token. `prj`: of a project or one of its environments. `dep`: may only read and deploy one environment. Default: `pat`. |
| `id` | read only | Its id (`tok_…`). |
| `secret` | read only, sensitive | The token itself. **It is in the state in clear.** |

### Import kild_token

The import id is nothing: the secret of a token is shown only once.

## Data source kild_project

A project that is there already.

```hcl
data "kild_project" "shop" {
  name = "shop"
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name or id. |
| `environments` | read only | The ids of its environments by name. |
| `id` | read only | The id of the project. |
| `workspace` | read only | The id of the workspace. |

## Data source kild_environment

An environment that is there already.

```hcl
data "kild_environment" "production" {
  project = "shop"
  name    = "production"
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name or id. |
| `project` | **required** | The name or id of its project. |
| `id` | read only | The id of the environment. |
| `protected` | read only | Only some people may change it. |

## Ephemeral resource kild_token

An API token for one run (Terraform 1.10, OpenTofu 1.11 or newer): never in a plan or a state, and revoked at the end. Making tokens needs a personal token with every scope in the provider, and a new one cannot live longer than that one.

```hcl
ephemeral "kild_token" "run" {
  type        = "dep"
  name        = "terraform run"
  environment = kild_project.shop.environment_id
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | What it is for. |
| `environment` | optional | For `prj` and `dep`: the id of the environment. |
| `lifetime` | optional | How long it works if it is not revoked, like `2h`. Default: `1h`. |
| `project` | optional | For `prj`: the id of the project. |
| `scopes` | optional | What it may do. Default: everything its type allows. |
| `type` | optional | `pat`, `prj` or `dep`. Default: `pat`. |
| `id` | read only | Its id. |
| `secret` | read only, sensitive | The token itself. |
