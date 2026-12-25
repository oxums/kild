---
page_title: "kild_environment"
description: "An environment that is there already."
---

# kild_environment

An environment that is there already.

```hcl
data "kild_environment" "production" {
  project = "shop"
  name    = "production"
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name or id. |
| `project` | **required** | The name or id of its project. |
| `id` | read only | The id of the environment. |
| `protected` | read only | Only some people may change it. |
