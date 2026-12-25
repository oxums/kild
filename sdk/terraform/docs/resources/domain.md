---
page_title: "kild_domain"
description: "A domain of a service or a static site. Do not list the domains of the same service in its `settings` as well."
---

# kild_domain

A domain of a service or a static site. Do not list the domains of the same service in its `settings` as well.

```hcl
resource "kild_domain" "shop" {
  environment = kild_project.shop.environment_id
  service     = kild_service.api.key
  host        = "shop.example.com"
  port        = 8080
}
```

| Attribute | | |
|---|---|---|
| `environment` | **required** | The id of its environment (`env_…`). |
| `host` | **required** | The host name. Another one makes a new domain. |
| `service` | **required** | The key of the service or static site, like `kild_service.api.key`. |
| `exposure` | optional | For `tunnel`: the id of the tunnel's component instance. |
| `kind` | optional | `custom`, or `tunnel` for a domain that a tunnel publishes. Default: `custom`. |
| `port` | optional | The port inside the service it leads to. Default: the service's `PORT`. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | `<environment>/<service>/<host>`. |

## Import

The import id is `shop/production/web/shop.example.com` or `env_…/web/shop.example.com`.
