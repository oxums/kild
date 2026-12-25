---
page_title: "kild_token"
description: "An API token that stays. Its secret is in the state: whoever reads the state can use it. For a token that only this run needs, use the ephemeral resource of the same name. Making tokens needs a personal token with every scope in the provider, and a new one cannot live longer than that one."
---

# kild_token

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

## Import

The import id is nothing: the secret of a token is shown only once.
