---
page_title: "kild_bucket"
description: "An S3 bucket on your server."
---

# kild_bucket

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

## Import

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.
