---
page_title: "kild_queue"
description: "A message queue."
---

# kild_queue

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

## Import

The import id is `shop/production/db` or `env_…/<key>` or `res_…`.
