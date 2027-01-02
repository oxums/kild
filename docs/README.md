# Kild implementation plan

Kild is a modular, self-hosted platform in the style of Railway. Every subsystem is a swappable component, and several components of the same kind can be mounted at once and chosen per project or per resource.

This folder is the plan. Nothing here is built yet.

## Status

- Research: done on 2026-12-09 (24 parallel research passes, one per subsystem).
- Decisions: D1 to D28 settled with the owner on 2026-12-09, D29 to D34 (UI) on 2026-12-12. Four small questions remain open. See [01-decisions.md](01-decisions.md).
- Code: none.
- Tracking: milestones and issues in the Linear project Kild (team OXU).

## How to read this

| File | What it covers |
|---|---|
| [00-vision-and-scope.md](00-vision-and-scope.md) | What Kild is, design principles, trust model, non-goals, glossary |
| [01-decisions.md](01-decisions.md) | Decision log, where the plan departs from the original brief and why, open questions, facts still to verify |
| [02-tech-stack.md](02-tech-stack.md) | Stack, language per module, libraries, repo layout, toolchain |
| [03-architecture.md](03-architecture.md) | Processes, domain model, environment documents, deploy state machine, events, multi-node readiness |
| [04-component-system.md](04-component-system.md) | Component kinds, run modes, manifest, contracts, config schemas, lifecycle, SDKs, conformance kit |
| [05-runtime-backends.md](05-runtime-backends.md) | Workload spec, `c/*` backends, image service, `v/*` volumes |
| [06-networking.md](06-networking.md) | `net/*`, ingress `n/*`, egress `e/*`, DNS, domains, TCP ports, wake-on-request, SSH gateway |
| [07-build-and-source.md](07-build-and-source.md) | Builders `b/*`, build cache `bc/*`, registry, source providers `g/*`, CI gate, PR environments |
| [08-data-and-storage.md](08-data-and-storage.md) | Buckets `s/*`, backups, system database, database templates, explorer, HA |
| [09-observability.md](09-observability.md) | Telemetry store `o/*`, logs, metrics, traces, alerts, audit log |
| [10-functions-sandboxes-ai.md](10-functions-sandboxes-ai.md) | Function runners `f/*`, triggers, sandboxes, MCP server, assistant, cloud coding VMs |
| [11-platform-core.md](11-platform-core.md) | Variables, environments, staged changes, IaC, auth, permissions, secrets, API, tokens, webhooks, CLI |
| [12-ui-ux.md](12-ui-ux.md) | Frontend stack, realtime model, canvas, quality-of-life catalogue, onboarding |
| [13-security.md](13-security.md) | Threat model, baseline defaults, plugin trust |
| [14-dev-release.md](14-dev-release.md) | Dev workflow on Windows, testing, install, upgrades, release, licence |
| [15-roadmap.md](15-roadmap.md) | Phases, deliverables, exit criteria, risks |
| [16-feature-ideas.md](16-feature-ideas.md) | Brainstormed features that are not committed to a phase |
| [17-adopted-features.md](17-adopted-features.md) | Features the owner adopted from the ideas list: what each does, its settings and its phase |
| [19-p0-build.md](19-p0-build.md) | How the P0 build is split between agents, and the interfaces fixed first |
| [20-service-settings.md](20-service-settings.md) | Every field of a service's Settings tab, its schema hints, and what enforces it |
| [18-ui-design.md](18-ui-design.md) | The owner's dashboard design: top bar, canvas, nodes, wires, context menus, service panel, icon picker |
| [30-p3b-build.md](30-p3b-build.md) | The P3b second wave: audit of what exists, owner questions, shared seams, waves and one builder brief per package with its research and edge cases |
| [32-kv-queue-compat-plan.md](32-kv-queue-compat-plan.md) | P3c, built: optional connection strings for KV (Redis protocol) and queues (SQS API) as compatibility adapters over the Kild resources; owner answers, design and edge cases |
| [31-tcp-over-http-plan.md](31-tcp-over-http-plan.md) | P4x: kild-tcp-over-http, a generated HTTPS address per forwarded TCP port and the small Rust client (CLI and `fltk` GUI) that opens it as a localhost port; built: the wire protocol, owner answers and the edge cases with their tests |
| [33-p4-build.md](33-p4-build.md) | The rest of Phase 4: audit of what exists, owner questions, what each check can prove (unit, CI, real machines), shared seams, seven waves and one builder brief per package with its research and edge cases |
| [34-function-services-security.md](34-function-services-security.md) | Function tokens and SQL over HTTP: threat model, the attack list with its tests, the security review and its findings, what stays open. Read it before turning on `dataapi.sql.enabled` |
| [35-microvm-security.md](35-microvm-security.md) | `c/microvm`: threat model, each attack with what stops it and its test, what stays open, what to do before strangers run code on it |
| [36-p4b-build.md](36-p4b-build.md) | The second wave of Phase 4 (P4b): audit of what exists, nine owner questions with defaults, what each check can prove without GPU or riscv64 machines, three waves, reserved numbers, seams with the P4c builders and one builder brief per package with its edge cases and sources |
| [37-share-terminal.md](37-share-terminal.md) | Share terminal: a guest in a shell through a link or `kild join`. Records, routes, settings, events, and each threat with the test that pins it |
| [38-kild-dev.md](38-kild-dev.md) | Plan: `kild dev`, run a program that uses Kild on your own computer |
| [39-several-nodes.md](39-several-nodes.md) | Plan, waits for the owner's yes: one service on several nodes. Numbers, router rules, what a machine needs to have, steps, crons, volumes and variables per node |

## Conventions

- **Phase tags** `P0` to `P4` refer to the phases in [15-roadmap.md](15-roadmap.md). `P2b`, `P3b` and `P4b` are the second wave of a phase: adopted features that start only after that phase's exit criteria pass. `P3c` (KV and queue connection strings) is a small milestone between P3b and P4, and `P4x` (kild-tcp-over-http) one between P4 and P4b.
- **Component ids** are `kind/name`, for example `c/container` or `n/cf`. Third-party components use `vendor.kind/name`.
- **"Core"** means code compiled into the `kild` binary. **"Component"** means a plugin behind a versioned contract.
- Version numbers, licences and CVE ids quoted from research were gathered on 2026-12-09 and were not all independently confirmed. Check each one before pinning a dependency. The ones that matter most are listed at the end of [01-decisions.md](01-decisions.md).
