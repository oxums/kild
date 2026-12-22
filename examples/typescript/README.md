# TypeScript project files

The four examples beside this folder, written as `.kild/project.ts`. Each one gives the same plan as its YAML version (`TestTypeScriptExamples` in `cmd/kild/iac_ts_test.go` compares them).

| Example | Shows |
|---|---|
| [web-db](web-db/.kild/project.ts) | Resources as constants, `db.ref("DATABASE_URL")`, volumes, sizes as arithmetic |
| [monorepo](monorepo/.kild/project.ts) | A function for what three services share, shared variables, `fromEnv`, a build-time variable |
| [cron-worker](cron-worker/.kild/project.ts) | One image for a worker and a cron job |
| [multi-env](multi-env/.kild/project.ts) | `env.pick`, `env.is` and PR environments |

You need Node.js 22.18 or newer, Bun 1.1 or Deno 2.0 on the machine that runs `kild`.

```sh
cd examples/typescript/web-db
kild plan                                   # writes .kild/kild.gen.ts for your server, then plans
kild apply --create-project --create-environments
kild pull --ts                              # refused: the file is written by hand
kild pull --ts -o -                         # prints the live project as TypeScript
```

`kild.gen.ts`, `tsconfig.json` and `package.json` are ignored by git here because they belong to your server. In your own repository commit them.

`kild plan` runs the project file on your machine, like any other program in the folder: plan only files you trust. [ci/github-actions-typescript.yml](../ci/github-actions-typescript.yml) plans and applies on the main branch only. Guide: [Project file in TypeScript](../../site/src/content/docs/guides/project-file-in-typescript.mdx).
