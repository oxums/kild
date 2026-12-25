---
page_title: "kild_component"
description: "An instance of a component: a proxy, a DNS provider, a volume driver and so on. Needs a token of an instance admin."
---

# kild_component

An instance of a component: a proxy, a DNS provider, a volume driver and so on. Needs a token of an instance admin.

```hcl
resource "kild_component" "dns" {
  component       = "dns/cloudflare"
  name            = "Cloudflare"
  secrets         = { apiToken = var.cloudflare_token } # never in the state
  secrets_version = 1
}
```

| Attribute | | |
|---|---|---|
| `component` | **required** | The component, like `dns/cloudflare`: Settings › Components › Add shows them all. Another component makes a new instance. |
| `name` | **required** | Its name. The kild agent names the ones it runs (`c/gvisor`, `v/zfs` and others that need root) itself. |
| `config` | optional | Its settings, as an object, in clear in the state. Only what is written here is managed. |
| `secrets` | optional, never stored | Its secret settings by name (`auth/password` for one inside an object): sent to Kild, which encrypts them, and never written to the plan or the state (needs Terraform or OpenTofu 1.11). |
| `secrets_version` | optional | Raise this number when a secret's value changes. |
| `timeouts` | optional | How long each step may take, deployment included, like `30m`. |
| `timeouts.create` | optional | Making it. Default: `20m`. |
| `timeouts.delete` | optional | Deleting it. Default: `10m`. |
| `timeouts.update` | optional | Changing it. Default: `20m`. |
| `id` | read only | Its id, for `bindings`. |
| `secret_names` | read only | The names in `secrets` that Kild has a value for. |

## Import

The import id is its id, the last part of its page's address in Settings › Components.
