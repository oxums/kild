---
page_title: "kild_shared_variable"
description: "A variable that several services of an environment can use."
---

# kild_shared_variable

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

## Import

The import id is `shop/production/API_URL` or `env_…/API_URL`.
