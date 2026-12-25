---
page_title: "kild_project"
description: "A project that is there already."
---

# kild_project

A project that is there already.

```hcl
data "kild_project" "shop" {
  name = "shop"
}
```

| Attribute | | |
|---|---|---|
| `name` | **required** | Its name or id. |
| `environments` | read only | The ids of its environments by name. |
| `id` | read only | The id of the project. |
| `workspace` | read only | The id of the workspace. |
