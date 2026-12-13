# monorepo

Three services (API, web, worker) from one repository. Each builds from its own `rootDirectory` and deploys only when a push touches its `watchPaths`; the static web app gets the API's public domain as a build-time variable (`scope: build`).

- `LOG_LEVEL` is a shared variable attached to all three; `SENTRY_DSN` is a shared secret read from your environment at apply time (`fromEnv: SENTRY_DSN`).

```sh
export SENTRY_DSN=https://…@sentry.io/1
kild apply --create-project --create-environments
kild pull && kild plan                              # no changes
```

Without `SENTRY_DSN` set, the first apply stops with what to export; later applies keep the stored value and warn.
