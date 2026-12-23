# Kild provider for Terraform and OpenTofu

Manages projects, environments, services, databases, volumes and the rest on a [Kild](https://github.com/oxums/kild) server. Works from Pulumi too.

- Guide: [site/src/content/docs/guides/terraform.mdx](../../site/src/content/docs/guides/terraform.mdx)
- Every resource and setting: [docs/](docs/index.md) (generated)
- How it reaches the registries: [PUBLISHING.md](PUBLISHING.md)

## Working on it

This is a Go module of its own, so nothing of it is in the `kild` binary.

| | |
|---|---|
| `just test-terraform-provider` | The provider's tests against Kild's API in memory. No Terraform needed |
| `just test-terraform` | The real OpenTofu, Terraform and Pulumi against `kild dev` (Linux; CI job `terraform`) |
| `just terraform-docs` | After a change of Kild's settings, or of an attribute: writes `internal/provider/kinds.json`, `docs/` and the page in Kild's documentation |

The resources of an environment (`kild_service`, `kild_database`, …) share one implementation, `internal/provider/kinds.go`. Their attributes come from Kild's settings schemas in `kinds.json`: a new setting needs `just terraform-docs` and no code. Projects, environments, domains, shared variables, components and tokens are in `simple.go`.

To use a build of your own (`go build -o terraform-provider-kild .` in this folder), put this into `~/.terraformrc` (`~/.tofurc`, or a file named by `TF_CLI_CONFIG_FILE`) and skip `terraform init`:

```hcl
provider_installation {
  dev_overrides { "oxums/kild" = "/path/to/kild/sdk/terraform" }
  direct {}
}
```
