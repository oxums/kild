---
page_title: "kild_environment"
description: "Another environment of a project. The first one comes with `kild_project`."
---

# kild_environment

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

## Import

The import id is `shop/staging` or `env_…`.
