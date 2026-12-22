# Examples

Project files for `kild plan` / `kild apply` / `kild pull` (format: [docs/24-iac-file.md](../docs/24-iac-file.md)). Each folder has a `.kild/project.yaml` and a short README.

| Example | Shows |
|---|---|
| [web-db](web-db) | A web service, Postgres, two volumes, a `DATABASE_URL` reference, generated secrets |
| [monorepo](monorepo) | Three services from one repository with root directories and watch paths, shared variables, a `fromEnv` secret, a build-time variable |
| [cron-worker](cron-worker) | A cron job and a queue worker sharing Redis |
| [multi-env](multi-env) | One base, production and staging overrides (one removes a resource), and a `pr:` block |
| [typescript](typescript) | The same four as `.kild/project.ts`, with types from your server |
| [ci](ci) | Running plan and apply from CI without a stored token, also for a TypeScript file |

Every example is applied to a fresh project, pulled back and planned again in `cmd/kild/iac_test.go` (`TestExamplesRoundTrip`, and `TestPullPlanEmptyTS` as TypeScript): the plan after the pull must be empty and a second pull byte-identical.

Try one against your server (the `$schema` comment points at `localhost:7680`; `kild pull` rewrites it to your server):

```sh
cd examples/web-db
kild plan                                   # exit code 2: everything is new
kild apply --create-project --create-environments
kild pull                                   # rewrites the file in canonical form
kild plan                                   # exit code 0: no changes
```
