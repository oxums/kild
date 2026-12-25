---
page_title: "kild_token"
description: "An API token for one run (Terraform 1.10, OpenTofu 1.11 or newer): never in a plan or a state, and revoked at the end. Making tokens needs a personal token with every scope in the provider, and a new one cannot live longer than that one."
---

# kild_token

An API token for one run (Terraform 1.10, OpenTofu 1.11 or newer): never in a plan or a state, and revoked at the end. Making tokens needs a personal token with every scope in the provider, and a new one cannot live longer than that one.

```hcl
ephemeral "kild_token" "run" {
  type        = "dep"
  name        = "terraform run"
  environment = kild_project.shop.environment_id
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | What it is for. |
| `environment` | optional | For `prj` and `dep`: the id of the environment. |
| `lifetime` | optional | How long it works if it is not revoked, like `2h`. Default: `1h`. |
| `project` | optional | For `prj`: the id of the project. |
| `scopes` | optional | What it may do. Default: everything its type allows. |
| `type` | optional | `pat`, `prj` or `dep`. Default: `pat`. |
| `id` | read only | Its id. |
| `secret` | read only, sensitive | The token itself. |
