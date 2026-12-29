# Architecture

## Processes

```mermaid
flowchart LR
    client["browser / CLI / MCP"] --> router["HTTPS (router)"]
    subgraph node [node]
        direction LR
        subgraph server ["kild server (unprivileged)"]
            core["API, auth, events<br/>reconcilers, jobs<br/>variable engine<br/>activator, router"]
            sc["b, bc, g, s, o,<br/>ai, n components"]
            core -- component contracts --> sc
        end
        subgraph agent ["kild agent (root)"]
            ag["network (net/*)<br/>image service<br/>workload supervision<br/>SSH gateway"]
            ac["c, net, v, e, f<br/>components"]
            ag -- component contracts --> ac
        end
        core <-- agent protocol --> ag
        db[("system DB<br/>SQLite or Postgres")]
        core --- db
    end
    router --> core
```

- **`kild server`** runs unprivileged under systemd with sandboxing options. It owns the API, the database, desired state and every decision.
- **`kild agent`** is the only root process. It exposes a narrow typed API on a unix socket and does what needs privilege: namespaces, nftables, the image store, starting workloads.
- **Components** are separate processes supervised by whichever of the two they belong to. Components that touch the host (`c`, `net`, `v`, `e`, most `f`) hang off the agent; the rest hang off the server.
- **Workloads** are never children of either. They run under containerd shims or their own systemd scopes, so the control plane can restart freely.

On one machine the server and agent talk over a unix socket. On many machines each remote agent dials out to the server over mutual TLS and receives assignments on that connection. The protocol is the same in both cases, so a single node is a cluster of one.

## Domain model

```
Instance
└─ Workspace (members, roles, quotas)
   └─ Project
      └─ Environment (production, staging, pr-123)
         └─ Resource: service | function | database | bucket | volume | sandbox | cron
            └─ Deployment (immutable)
```

- **Resource ids are stable across environments.** The same service has the same id in production and staging, which makes syncing and diffing a key-by-key comparison.
- **Groups** are labels used by the canvas. They carry no behaviour.
- **Connections on the canvas are derived**, not stored. An edge exists because one resource references another's variable or is allowed by network policy.
- **Component instance**: one configured copy of a component, optionally pinned to a node.
- **Binding**: per resource, which component instance is used for each aspect (`backend`, `builder`, `buildCache`, `ingress`, `egress`, `runner`, `storage`, `volumeDriver`, `source`, and `architecture` where the backend allows a choice). A binding that is not set is inherited from environment, then project, then workspace, then instance. The resolver records where each value came from so the UI can show "inherited from project".

## Environment documents

Each environment's desired state is **one JSON document**, stored as an append-only chain of revisions with increasing numbers.

- A **changeset** is a draft revision plus a list of per-resource patches. Applying it is a compare-and-swap on the revision number; if someone else applied first, patches are replayed on the newer revision.
- **Undo, history, diff, export, import and infrastructure-as-code** all operate on this document. Nothing else needs to be built for them.
- **Secrets are never in the document.** It holds references to the secret store.
- The document carries a `schemaVersion`, and upgrade code migrates old documents forward. Component config blocks carry their own `configVersion`.
- **Derived tables** (deployments, workload instances, nodes, events, jobs) are ordinary mutable rows, because the scheduler and the UI need to query them.

Changing a resource's backend is not a field edit. Volumes and network attachments have to move too, so the planner shows it as a migration step.

## Deployments

A deployment is an immutable snapshot: the fully resolved resource spec, resolved variables (secret values by reference), the image digest, the resolved bindings and the revision it came from. Rolling back creates a new deployment from an old snapshot. Nothing is ever mutated back.

### State machine

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Queued
    Queued --> Waiting
    Waiting --> Building
    Building --> Deploying
    Deploying --> Active
    Active --> Draining
    Draining --> Removed
    Removed --> [*]
    Active --> Sleeping
    Sleeping --> Active
    Active --> Paused
    Sleeping --> Paused
    Deploying --> Paused
    Paused --> Active
    Paused --> Draining
    state "Failed · Crashed · Skipped · Cancelled" as Ended
    Queued --> Ended
    Waiting --> Ended
    Building --> Ended
    Deploying --> Ended
    Active --> Ended
```

| State | Meaning |
|---|---|
| Queued | Waiting for a build or deploy slot |
| Waiting | Held by a gate: CI checks, an approval, a deploy window |
| Building | The builder is producing an image |
| Deploying | Pre-deploy command, start, healthcheck |
| Active | Serving |
| Sleeping | Scaled to zero; wakes on request |
| Paused | Stopped by hand until resumed (D128): routes stay and answer the Paused page, nothing wakes it on a request, function schedules are skipped and queue messages wait. A new deploy of a paused service builds, then goes Deploying → Paused instead of starting, and replaces the old paused one. Survives restarts |
| Draining | No new requests; finishing in-flight ones |
| Skipped | Superseded by a newer deployment, or its CI failed |

Each transition is stored in the database with the current step, attempt count, lease owner and deadline. Every step is idempotent and keyed by deployment id. After a restart, the server reads every unfinished deployment and continues from the recorded step.

### Rules

- **One deployment in flight per resource per environment.** A newer one marks older queued ones Skipped and can cancel a build that is still running.
- **Health-gated cutover.** The new deployment must pass its healthcheck before it receives traffic. If it fails, the old one keeps serving.
- **Overlap and drain.** After cutover the old deployment keeps running for `overlapSeconds`, then gets the stop signal, then is killed after `drainingSeconds`.
- **Volumes force stop-before-start.** A volume cannot be mounted twice, so a resource with a volume has a short gap on redeploy. The UI says so before the user deploys. The deployment that adds the first volume has none: the version before it uses no volume.
- **Pre-deploy commands** run once before cutover. A failure fails the deployment and leaves the old one serving.
- **Restart policy** (`on-failure` with a retry count, `always`, `never`) is enforced by the agent, not the backend, so it behaves the same everywhere and still works when the server is down. Backoff is exponential with a cap, and a crash loop marks the deployment Crashed and raises an event.
- **Image retention.** Images referenced by the last N deployments are kept so rollback always works. Garbage collection counts references before deleting.
- **Every workload is labelled with its deployment id** so reconcilers can clean up orphans after a crash.

## Reconciliation

Reconcilers are level-triggered: each one compares the desired revision with what agents report and keeps converging, rather than reacting to single events. The deployment pipeline is the explicit state machine above. No external workflow engine is used.

Durable jobs (builds, cron firings, webhook deliveries, backups, garbage collection) live in a job table in the same database, so a job and the state change that created it commit together.

## Events

Every state change writes an event to an append-only table in the same transaction (the outbox pattern). Events have increasing sequence numbers. Consumers:

- the UI, through one resumable event stream;
- outgoing webhooks, as jobs with retries;
- notifications;
- the audit log and activity feed;
- the MCP server and the assistant.

In-process pub/sub wakes consumers on SQLite. On Postgres, `LISTEN/NOTIFY` does the same across processes.

## Scheduling and multi-node readiness

- The agent pulls assignments over a connection it opens, and keeps enough local state to keep workloads running and restart them if the server is unreachable.
- Nodes (P4, D350): a second machine runs `kild agent` and joins with a one-time command. Its components appear with ids such as `agent@nd_…:gvisor`. It runs sandboxes, coding tasks and dev boxes, and with placement (D356) services, databases and crons. It connects over TCP to the node port, or over HTTP through the dashboard's own address where no port is open; an admin picks which (D425, D426). With the second machine a WireGuard network connects them all (D353, docs/06). A replica is on the server unless a row in `placements` names a node; its workload and attachment ids then start with `@<node>/`. Functions and builds stay on the server.
- Placement in P1 is trivial (one node). The data model already has nodes, per-node component instances and per-node address prefixes.
- Clusters that schedule their own work (Kubernetes, an Incus cluster) are modelled as one opaque target, not as nodes Kild schedules onto.
- A volume pins its resource to a node. A lease with a generation number stops two nodes ever mounting the same volume.

## Data directory

```
/etc/kild/config.toml        bootstrap only: database location, listen address, data directory, release channel
/etc/kild/agent.yaml         the agent's settings (optional)
/etc/kild/agent.token        agent socket token (root:kild 0640; D51)
/var/lib/kild-agent/         the root agent's state (root 0700, outside the kild user's tree; D51)
  components.json            host-side component instances (c/container, v/dir, net/bridge)
  components/<id>/           their state
  volumes/                   v/dir volumes
/var/lib/kild/               owned by the unprivileged kild user
  db/                        SQLite database and its backups
  keys/                      instance master key (0600, never inside the database)
  components/<id>@<version>/ installed components
  components/drop-in/        watched folder for drop-in packages
  registry/                  image blobs
  buildcache/                bc/local
  telemetry/                 default telemetry store data
  backups/                   local backup destination
  certs/                     ACME certificates
```

Every setting can be overridden with a `KILD_*` environment variable. An optional `instance.yaml` applied at boot lets admins manage instance configuration declaratively.
