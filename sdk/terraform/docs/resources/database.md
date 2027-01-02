---
page_title: "kild_database"
description: "A database. Its data is on the volume you attach."
---

# kild_database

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

## Import

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.
