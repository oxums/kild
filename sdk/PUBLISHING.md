# Publishing the packages

| Registry | Packages | From |
|---|---|---|
| npm | `@kild/kv`, `@kild/queue`, `@kild/workflows`, `@kild/component-sdk` | `sdk/kv/ts`, `sdk/queue/ts`, `sdk/workflows/ts`, `sdk/ts` |
| PyPI | `kild-kv`, `kild-queue`, `kild-workflows`, `kild-component` | `sdk/kv/python`, `sdk/queue/python`, `sdk/workflows/python`, `sdk/python` |
| crates.io | `kild-component` | `sdk/rust` |

[`packages.yml`](../.github/workflows/packages.yml) does all of it. On every change it builds the packages and uses each one from its file in an empty folder, on the oldest Node, Python and Rust it says it works with and on a current one. Uploading is the same run started by hand, for one package at a time, after a person has approved it. Each registry trusts that workflow, so no token is kept anywhere.

Go needs no upload: `go get github.com/oxums/kild/sdk/kv@master` reads this repository. `sdk/workflows/go` is a module of its own, and its versions are tags (below). The sandbox clients (`sdk/clients`) are not published. The Terraform provider has [its own page](terraform/PUBLISHING.md).

**An upload cannot be undone.** A version can never be uploaded twice, not even after it was deleted, and a name should be taken for given away.

## The next version

1. Raise the version where the package says it: `package.json`, `pyproject.toml` or `Cargo.toml` (then `cargo update -p kild-component` in `sdk/rust`). For the workflows packages also `VERSION` in `src/index.ts` and in `kild_workflows/__init__.py`.
2. When that is on master: Actions › packages › Run workflow, and choose the package.
3. Open the run. Its summary shows the version and the checksums. Approve the upload.
4. The run then installs the package from the registry and uses it.

**`sdk/workflows/go`.** Raise `Version` in its `workflow.go`. When that is on master and its `ci` run is green, tag that commit with the same number. The first `go get` copies a version for good, so a tag is never moved:

```sh
git tag sdk/workflows/go/v0.1.0 <commit> && git push origin sdk/workflows/go/v0.1.0
```

**Which version.** Every package has its own number and is uploaded only when it changed. The numbers follow [SemVer](https://semver.org). Below 1.0.0, a change that breaks somebody's code raises the middle number, everything else the last one. The packages say nothing about the version of Kild: what they speak with it has a number of its own (`PROTOCOL.md`, the contracts).

## Once

**GitHub.** Repository settings › Environments. Make `npm`, `pypi-kild-kv`, `pypi-kild-queue`, `pypi-kild-workflows`, `pypi-kild-component` and `crates.io`. In each one add yourself under *Required reviewers*, and under *Deployment branches* allow only `master`. Turn off *Allow administrators to bypass configured protection rules*. Without a reviewer the run refuses to upload.

**npm.** The organization `kild` owns the names. npm trusts a workflow only for a package that exists, and forgets the trust when nothing was uploaded within two days ([npm: trusted publishing](https://docs.npmjs.com/trusted-publishers)). So do this on the day of the first upload, signed in with `npm login` (two-factor sign-in has to be on) and npm 11.15 or newer, for each package:

```sh
mkdir empty && cd empty
echo '{ "name": "@kild/kv", "version": "0.0.0", "publishConfig": { "access": "public" } }' > package.json
npm stage publish                # makes the name, with an empty version 0.0.0-stage
npm stage list @kild/kv          # shows the id of what now waits for an approval
npm stage reject <id>            # it is not needed
npm trust github @kild/kv --repo oxums/kild --file packages.yml --env npm --allow-publish
```

After the first upload, set on the package's page › Settings › Publishing access: *Require two-factor authentication and disallow tokens*.

**PyPI.** On [pypi.org](https://pypi.org/manage/account/publishing/) add a pending publisher for each package: its name, owner `oxums`, repository `kild`, workflow `packages.yml`, environment `pypi-` and the name. Each one needs an environment of its own, because PyPI takes the same publisher for a second new project only after the first one exists. An account can have three that wait, so add the fourth after the first upload ([PyPI: creating a project through a publisher](https://docs.pypi.org/trusted-publishers/creating-a-project-through-oidc/)).

**crates.io.** The first version needs a token ([crates.io: trusted publishing](https://crates.io/docs/trusted-publishing)). Sign in with GitHub, confirm your email address, and make one under Account settings › API tokens: scope `publish-new`, crate `kild-component`, valid for one day. Put it into the environment `crates.io` as the secret `CRATES_IO_FIRST_TOKEN` and upload. Then delete it in both places, and add on the crate's page › Settings › Trusted publishing: `oxums`, `kild`, `packages.yml`, `crates.io`.

## When something goes wrong

| | |
|---|---|
| `ENEEDAUTH`, or 404 on `npm publish` | npm does not trust the run. Owner, repository, `packages.yml` and `npm` have to be exactly that on the package's page, and the trust may be older than two days without an upload: remove it and add it again |
| `invalid-publisher`, `invalid-pending-publisher` (PyPI) | The same for PyPI. The run prints what it said about itself: compare it with the publisher |
| … is already on … | Raise the version |
| A broken version is out | Upload the next one. Then `npm deprecate @kild/kv@0.1.0 "Use 0.1.1"`, *Yank* on PyPI's page, `cargo yank --version 0.1.0 kild-component` |

## Places that follow

- A new middle number of `kild-component`: `rustSDK` and `pythonSDK` in `cmd/kild/cli_components_new.go`, which `kild components new` writes into projects.
- The workflows packages are not uploaded yet, and these say so: `sdk/workflows/README.md`, `site/src/content/docs/guides/workflows.mdx`, `web/src/workflows/Empty.tsx`
