# Publishing the Rust and Python SDKs

Both packages are called `kild-component`. Nothing is published yet: until it is, components use this repository as the source, which `kild components new` writes for them. The job `publish` in `.github/workflows/sdks.yml` runs only by hand and does nothing until step 4.

The names were free on 2026-12-22 and are not reserved until the first upload.

## Once

1. **PyPI.** Make an account on [pypi.org](https://pypi.org/account/register/) and one on [test.pypi.org](https://test.pypi.org/account/register/) (they are separate), both with two-factor sign-in. On each, open Account settings › Publishing and add a pending publisher: project `kild-component`, owner `lu2000luk`, repository `kild`, workflow `sdks.yml`, environment `publish-sdks`. No upload by hand is needed ([PyPI: creating a project through a publisher](https://docs.pypi.org/trusted-publishers/creating-a-project-through-oidc/)).
2. **crates.io.** Sign in on [crates.io](https://crates.io) with GitHub and confirm your email address. The first version has to be published by hand ([crates.io, July 2025](https://blog.rust-lang.org/2025/07/11/crates-io-development-update-2025-07)): make an API token with the scope `publish-new` under Account settings, then

   ```sh
   cd sdk/rust
   cargo publish --dry-run -p kild-component
   cargo publish -p kild-component --token <the token>
   ```

   and delete the token. Then open the crate's page › Settings › Trusted Publishing and add the same owner, repository, workflow and environment as above.
3. **GitHub.** Repository settings › Environments › New: `publish-sdks`. Add yourself as a required reviewer, so nothing is published without your click.
4. **GitHub.** Repository settings › Secrets and variables › Actions › Variables: `KILD_SDK_PUBLISH` = `yes`.

## Every release

1. Raise `version` in `sdk/rust/Cargo.toml` and `sdk/python/pyproject.toml`. A version can never be uploaded twice, not even after it was deleted.
2. Actions › sdks › Run workflow with `test`: the Python package goes to test.pypi.org, the crate is only checked (crates.io has no test index that anyone can use). Try it in an empty folder: `pip install --index-url https://test.pypi.org/simple/ --extra-index-url https://pypi.org/simple/ kild-component`.
3. The same with `real`. If one of the two fails after the other went through, fix it, raise only its version, and run it again: the other package's upload is then refused as a duplicate, so publish the fixed one alone from its folder.

After the first real release, let the projects of `kild components new` use the published packages: `source` in `cmd/kild/cli_components_new.go`.
