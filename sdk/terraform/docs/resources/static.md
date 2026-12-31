---
page_title: "kild_static"
description: "A static site, built from a repository and served without a container."
---

# kild_static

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

## Import

The import id is `shop/production/web` or `env_…/<key>` or `res_…`.
