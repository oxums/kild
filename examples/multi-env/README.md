# multi-env

One base description and two environments. Each environment block is an RFC 7386 merge patch over the base: only what differs, `null` removes.

- production: three replicas and more CPU for `web`.
- staging: `web` follows the `develop` branch with one replica and a feature flag on; `analytics: null` leaves analytics out of staging.
- `pr:` applies to PR environments (validated by plan and apply; see docs/24-iac-file.md › Open).

```sh
kild plan                                           # shows production and staging as new environments
kild apply --create-project --create-environments
kild pull && kild plan                              # no changes; staging stays a minimal patch
kild plan --env staging                             # one environment only
```

`kild pull` writes production (the `iac.pull.base_environment` setting) as the base and staging as its differences, and keeps your `pr:` block.
