---
page_title: "kild_kv"
description: "A key-value store."
---

# kild_kv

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

## Import

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.
