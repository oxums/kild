---
page_title: "kild_build_list"
description: "A build list: which machines build, how the next one is picked, and who builds when none of them can. Needs a token with the scope `manage`, and for a list of everybody one of an instance admin."
---

# kild_build_list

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

## Import

The import id is `fast` or `list_…` or `ws_…/fast`.
