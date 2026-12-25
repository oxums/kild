---
page_title: "kild provider"
description: "Projects, environments, services, databases and everything else on your own [Kild](https://github.com/oxums/kild) server."
---

# kild provider

Projects, environments, services, databases and everything else on your own [Kild](https://github.com/oxums/kild) server.

```hcl
terraform {
  required_version = ">= 1.11"
  required_providers {
    kild = { source = "oxums/kild" }
  }
}

provider "kild" {
  url = "https://kild.example.com"
  # The token comes from the environment variable KILD_TOKEN.
}
```

| Attribute | | |
|---|---|---|
| `deploy` | optional | Deploy what changed. Default: `true`. With `false` changes are applied to the environment and wait for the next deployment. |
| `max_retries` | optional | How often a request is sent again when the connection breaks or the server is busy. A repeated change is never made twice. Default: `5`. |
| `poll_interval_ms` | optional | How often to ask how a deployment is doing, in milliseconds. Default: `2000`. |
| `request_timeout` | optional | How long one request may take, like `5m`. Default: `2m`. |
| `token` | optional, sensitive | An API token: `kild tokens create terraform --scope read,create,edit,deploy,manage` (`create` and `manage` only to make and delete projects and environments). Default: the environment variable `KILD_TOKEN`, which keeps it out of your files. |
| `url` | optional | Address of the Kild server, like `https://kild.example.com`. Default: the environment variable `KILD_URL`. |
| `wait_for_deploy` | optional | Wait until the deployment of a change serves, and fail with its message when it does not. Default: `true`. |
