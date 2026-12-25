# Publishing the Terraform provider

Nothing is published in a registry. Every Kild release has the provider's archives next to Kild's own (`scripts/package-terraform.sh`, in `release.yml`), and [the guide](../../site/src/content/docs/guides/terraform.mdx) says how to use them from there. The steps below are for later, and only you can do them: they need your accounts and a key in your name.

The registries take a provider only from a public repository called `terraform-provider-kild` with releases of its own ([HashiCorp: publish providers](https://developer.hashicorp.com/terraform/registry/providers/publishing)). Its owner becomes the name people write: `oxums/kild` for `github.com/oxums/terraform-provider-kild`. The files here say `oxums/kild`. For another owner, change `Address` in `internal/provider/provider.go`, `terraformSource` in `core/iac/terraform.go` and the examples (`grep -rn "oxums/kild\"" sdk/terraform site core`).

## Once

1. **A key.** On your own machine, not in CI: `gpg --full-generate-key`, choose *RSA and RSA* and 4096 bits. The registry does not take the default, ECC. Note its fingerprint (`gpg --list-secret-keys --keyid-format long`).
2. **The repository.** On GitHub, make a public repository `terraform-provider-kild` with a README that links here and a licence file. The source stays in Kild's repository; the job puts the documentation (`docs/`) there before each release, because the registries show the pages of a version as they are at its tag and never read them again. OpenTofu's registry shows none for a repository without an [OSI-approved licence](https://github.com/opentofu/registry-ui/blob/main/documentation/license-detection.md).
3. **Secrets.** In Kild's repository: Settings › Environments › New: `publish-terraform`, with yourself as a required reviewer, so nothing is published without your click. In that environment add
   - `TERRAFORM_GPG_KEY`: the output of `gpg --armor --export-secret-keys <fingerprint>`,
   - `TERRAFORM_GPG_PASSPHRASE`: its passphrase,
   - `TERRAFORM_REPO_TOKEN`: a fine-grained GitHub token for only `terraform-provider-kild`, with *Contents: read and write*.
4. **Switch it on.** In Kild's repository: Settings › Secrets and variables › Actions › Variables: `KILD_TERRAFORM_PUBLISH` = `owner/terraform-provider-kild`. Until then the job `terraform-registry` in `release.yml` is skipped.
5. **The first release.** Release Kild as usual and approve the job. It makes a release `vX.Y.Z` in `terraform-provider-kild` with eight archives, the manifest, `SHA256SUMS` and its signature.
6. **Terraform's registry.** Sign in on [registry.terraform.io](https://registry.terraform.io) with the GitHub account that owns the repository. User settings › Signing keys: add the output of `gpg --armor --export <fingerprint>`. Then Publish › Provider, and choose the repository. It adds a webhook, and later releases appear by themselves.
7. **OpenTofu's registry.** Open an issue "Submit new provider" at [github.com/opentofu/registry](https://github.com/opentofu/registry/issues/new/choose) with `owner/terraform-provider-kild`, and another "Submit new provider signing key" with the public key. Later releases appear within a day.

## Every release

Approve the job. Versions are Kild's. A version that is out can never be changed or replaced: the registries and everybody's lock file know its checksums. Fix a mistake with the next version.

A nightly or beta is published as a prerelease; Terraform installs one only when its exact version is asked for.

## Afterwards

In [the guide](../../site/src/content/docs/guides/terraform.mdx), shorten "Install the provider" to `terraform init`, and move the download further down, for machines without internet access.
