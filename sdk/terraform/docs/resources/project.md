---
page_title: "kild_project"
description: "A project, with its first environment."
---

# kild_project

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

## Import

The import id is `shop` or `prj_…`.
