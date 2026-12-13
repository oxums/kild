# Feature ideas

Brainstormed features beyond the brief and beyond Railway that are **not** in the plan. Each has a suggested phase if adopted later and a size (S, M, L).

The owner reviewed the full list on 2026-12-09. Everything adopted moved to [17-adopted-features.md](17-adopted-features.md); what is left here was either passed over or not asked about.

## Deploying

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Adopt what is already running | Scan the host for existing Docker containers and Compose stacks and import them as Kild resources, keeping their volumes | L | P2 |
| One-off tasks | Run a command once in a service's image with its variables (`kild task run`), with logs kept | S | P2 |
| Init steps and sidecars per service | Small helper containers next to a service | M | P3 |
| "Deploy on Kild" button | A link for READMEs that asks for the user's instance URL and opens the template there | S | P3 |
| Backend migration wizard | Move a service from a container to gVisor or a microVM, carrying its volume and network | M | P4 |
| Import from Coolify and Dokploy | Railway, Heroku and CapRover importers were chosen first (D20) | L each | P3 |

## Environments and data

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Clone production with masking | Copy production data to staging through an anonymising hook. Database branching already has a post-clone hook that covers part of this | M | P3 |
| Standby instance | A second Kild instance continuously receiving the first one's backups, ready to take over | L | P4 |
| Move a project to another instance | Export and import with volumes | M | P3 |

## Networking and access

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Request inspector and replay | Browse recent requests to a service and resend one, built on the HTTP logs. The adopted webhook inspector covers chosen paths only | M | P3 |
| Service-to-service mutual TLS | An internal certificate authority for workloads that want it | M | P4 |

## Observability and operations

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Showback | Split the server's monthly cost across projects by usage | S | P3 |

## Security and maintenance

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Guardrail policies | Admin rules such as "no public database ports" and "production needs a healthcheck", checked at plan time | M | P3 |
| Secret import | From `.env` files, 1Password, Doppler and others | S | P3 |
| Disaster-recovery drill | A command that restores the instance into a sandbox and reports whether it worked | M | P3 |

## Developer experience

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Mail catcher per environment | Capture outgoing mail in non-production environments, with a viewer | S | P2 |
| Read-only share links | Share a project view or a log query with someone who has no account | S | P3 |

## Workloads

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Game and UDP server templates | UDP port mapping and console attach are already in the design | S | P3 |
| Air-gapped mode | Mirrors for images, templates and components | M | P4 |

## Ecosystem

| Idea | Notes | Size | Phase |
|---|---|---|---|
| Remote template index | Templates published and installed from outside a release, with verified publishers. The adopted template browser is deliberately bundled-only (D23) | L | P4 |
