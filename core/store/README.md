# core/store, core/events, core/jobs

The system database and everything built directly on it. The rest of the core
never writes SQL: it calls `store.Store` operations.

| Package | What it is |
|---|---|
| `core/domain` | Types (users, workspaces, projects, environments, documents, deployments, components, events, jobs), ids, tokens, the deployment state machine, document patch/rebase/diff |
| `core/store` | The `Store` interface, filters, errors, page settings |
| `core/store/sqlite` | The SQLite engine (pure Go, `modernc.org/sqlite`) and its migrations |
| `core/store/storetest` | The shared suite every engine must pass |
| `core/events` | The in-process `Bus`: live pub/sub over the outbox, with replay |
| `core/jobs` | The durable job runner |

## Opening

```go
// Bootstrap settings (pool sizes, pragmas) come from instance.yaml/KILD_* only,
// because the stored overrides live in the database being opened.
boot := config.NewResolver(nil, fileValues)
st, err := sqlite.Open(ctx, sqlite.Options{Path: "/var/lib/kild/db/kild.db", Config: boot})
defer st.Close()

// The real resolver reads overrides from the store.
cfg := config.NewResolver(st.ConfigStore(), fileValues)

bus, _ := events.New(ctx, st, cfg)   // wired to st's commits
go bus.Run(ctx)                      // event retention
defer bus.Close()

runner := jobs.New(st, cfg)
runner.Handle("webhook.deliver", deliver)
runner.Start(ctx)
defer runner.Stop(context.Background())
```

`Open` runs the embedded migrations (goose, `sqlite/migrations/*.sql`) and creates
the single `instance` row on first start.

## Calling the store

Every `Ops` method on the `Store` runs in its own transaction: reads on the
reader pool, writes on the single writer connection. Group writes with `Tx`:

```go
ctx = store.WithActor(ctx, user.ID) // events and revisions record who did it

err := st.Tx(ctx, func(tx store.Tx) error {
	if err := tx.CreateProject(ctx, p); err != nil {
		return err
	}
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	if err := tx.CreateEnvironment(ctx, e, nil); err != nil {
		return err // rolls back the project too
	}
	_, err := jobs.Enqueue(ctx, tx, cfg, "provision", map[string]string{"env": e.ID})
	return err
})
```

**Inside `Tx`, use only `tx`.** Calling a writing `st.X` method there waits for
the writer connection your function already holds. `st.Read(ctx, fn)` gives a
consistent read snapshot across several reads.

Errors: `store.ErrNotFound`, `store.ErrConflict` (uniqueness, compare-and-swap,
lost lease), `store.ErrInvalid` (domain rule broken; the message says which),
and `*domain.ConflictError` from `ApplyChangeset`. Test with `errors.Is` / `errors.As`.

Lists take `store.Page{After, Limit}` and return `store.List[T]{Items, Next}`;
pass `Next` back as `After`. Limits default to `store.page.default_limit` and are
capped at `store.page.max_limit`.

### Writes always emit events

Every state-changing method writes its outbox event in the same transaction:
`project.created` on `workspace.<id>`, `revision.created` on `env.<id>`, and so on.
Your own events go through `tx.Emit(store.NewEvent(ctx, topic, kind, subjectID, payload))`.
Nothing reaches subscribers until the transaction commits.

| Topic | Kinds |
|---|---|
| `instance` | `instance.updated`, `user.created/updated/deleted`, `component.*` |
| `workspace.<id>` | `workspace.*`, `project.created/updated/deleted`, `membership.*` |
| `project.<id>` | `project.updated/deleted`, `environment.*`, `layout.updated`, project `membership.*` |
| `env.<id>` | `environment.updated/deleted`, `revision.created`, `changeset.*`, `deployment.created/state/progress` |
| `component.<id>` | `component.*` for that instance |
| `user.<userId>` | `session.*`, `token.*`, `membership.*` of that user (the hub maps a client's `user` topic to this) |
| `config.<scope>[.<id>]` | `config.changed` (secret values are never included) |

`revision.created` carries `{revision, patches}`: the canonical patches from the
previous head, so clients update their cached document without refetching it.
Deployment events leave out the (possibly large) snapshot.

### Main operations

- **People**: `CreateUser`, `GetUserByEmail` (case-insensitive), `GetUsers(ids)` (batch),
  sessions by token hash (`GetSessionByHash` ignores expired), `TouchSession` for sliding
  expiry, tokens by hash (`GetTokenByHash` ignores revoked and expired). Secrets are made
  with `domain.NewSecret(type)` → `kild_<type>_<random>_<checksum>` plus the hash to store;
  `domain.ParseSecret` checks the checksum before any lookup.
- **Tenancy**: `CreateWorkspace(w, ownerID)` makes the owner workspace admin.
  `PutMembership` upserts a workspace or project role. `Roles(user, workspace, project)`
  returns instance, workspace and project roles in **one query**: everything `can()` needs.
  `ListProjects{UserID}` / `ListWorkspaces{UserID}` return only what the user can see,
  in one query (pass no `UserID` for instance admins).
- **Environments**: `CreateEnvironment` makes revision 1. `ListEnvironments(projectIDs...)`
  and `HeadDocuments(envIDs)` batch across projects/environments.
- **Revision chain**: `GetRevision(env, 0)` is the head. `AppendRevision(env, expectHead, doc, msg)`
  is the compare-and-swap (for imports, IaC apply, undo = append an old document).
  `ListRevisions` pages history newest first, without documents.
- **Changesets (staged changes)**: `OpenChangeset(env, author)` returns the author's one
  draft. `AddPatch` composes each edit into one canonical patch per resource (a new
  resource is a `put`, an edit a minimal RFC 7386 merge patch, an undone edit disappears).
  `DraftDocument` returns the draft and its diff for Review; `DiscardPatch` drops one
  resource's change. `ApplyChangeset` appends a revision; if the head moved it replays
  the patches on the new head and returns `*domain.ConflictError` (each clashing JSON
  Pointer with base, head and mine values) only when both sides changed the same value.
- **Canvas layout**: `Layout(project)` / `SetPositions(project, map)`. Positions live per
  project, outside the document, so dragging never creates revisions and every
  environment shows the same layout (resource ids are stable across environments).
- **Deployments**: `CreateDeployment`, `TransitionDeployment(id, from, to, step, msg)` (checks
  `domain.CanTransition` and compare-and-swaps on `from`; records the transition),
  `UpdateDeploymentProgress` (step, attempt, lease), `ListDeployments{Unfinished}` (what
  to resume after a restart), `LatestDeployments(env)` (newest per resource, one query).
- **Components**: instances, `SetDefaultComponentInstance(kind, id)` (one default per kind),
  grants (`ListComponentGrants(ids...)` batches; no grants = everyone may use it).
- **Config**: `st.ConfigStore()` implements `config.Store`; `ListOverrides` answers a
  whole chain in one query.
- **Secrets at rest** (`core/secrets`): `sqlite.Options.Secrets` is the sealer (the server
  passes a `secrets.Keyring` built from the master key). Secret settings (`config.IsSecret`)
  are sealed on `SetOverride` and opened on `ListOverrides`; `st.Sealer()` with the store or
  a `Tx` as key store seals anything else (component configs: `api.ComponentStore`). Data
  keys live in `data_keys` (one per project, one for the instance, wrapped by the master
  key). `SealPlaintextSettings` seals rows written before encryption existed. Component
  events never carry the config.
- **Idempotency keys** (no events): `ClaimIdempotencyKey` is one atomic upsert that also
  takes over rows past their `ExpiresAt` (old answers, abandoned runs); `FinishIdempotencyKey`
  stores the answer only if the claim still holds the row; `ReleaseIdempotencyKey` frees it
  (5xx answers); `PruneIdempotencyKeys` deletes expired rows.

## Event bus

```go
sub, err := bus.Subscribe(ctx, []string{domain.TopicEnv(envID)}, fromSeq) // 0 = only new
defer sub.Close()
for ev := range sub.C {
	send(ev) // ev.Seq > 0 for logged events, 0 for ephemeral
}
if r := sub.Resync(); r != nil {
	// slow_consumer, gap, ahead or shutdown: the client refetches r.Topics
	// over REST and resubscribes from r.HeadSeq.
}
```

- `bus.Publish(ctx, events...)` stores and then delivers (outside a transaction).
- `bus.PublishEphemeral(ev)` delivers metrics/wires to live subscribers, never stored;
  put the typed payload (e.g. `*livev1.MetricsSample`) in `ev.Data`.
- `bus.HeadSeq()` for `Hello.head_seq`. `sub.Remove(topics...)` for `Unsubscribe`.
- A resumed subscription replays stored events after `fromSeq`, then switches to live
  without gaps or duplicates. A subscriber that falls `events.subscriber.buffer` events
  behind is closed with a `slow_consumer` Resync; publishers never block.
- `bus.Run(ctx)` deletes events older than `events.retention.age`, always keeping the
  newest `events.retention.keep`.

## Jobs

```go
jobs.Enqueue(ctx, tx, cfg, "build", args,
	jobs.UniqueKey("build:"+resID), // at most one unfinished job per key; the existing one is returned
	jobs.After(30*time.Second), jobs.Priority(-1), jobs.MaxAttempts(5))
```

Handlers return `nil`, an error (retried with exponential backoff and jitter), or
`jobs.Permanent(err)`. A panic is caught and counts as a failed attempt. The handler's
context is cancelled when the job is cancelled (`st.CancelJob`), its lease is lost, or
the server stops. After a crash, the job is claimed again once its lease
(`jobs.lease.duration`) expires; a stale runner's late result is refused because
finishing requires holding the lease. `runner.Stop` waits `jobs.shutdown.timeout`, then
cancels and requeues what is left. The jobs admin page uses `ListJobs`, `GetJob`,
`CancelJob`, `RetryJob`.

## Settings registered here

| Key | Default | Notes |
|---|---|---|
| `store.sqlite.busy_timeout` | 5 s | restart |
| `store.sqlite.readers` | 0 (= CPUs, ≥ 4) | restart |
| `store.sqlite.synchronous` | NORMAL | NORMAL or FULL; restart |
| `store.sqlite.cache_size` | 16384 KiB | per connection; restart |
| `store.sqlite.mmap_size` | 128 MiB | restart |
| `store.sqlite.journal_size_limit` | 64 MiB | restart |
| `store.sqlite.wal_autocheckpoint` | 1000 pages | restart |
| `store.sqlite.optimize_interval` | 6 h | `PRAGMA optimize`; 0 = off |
| `store.page.default_limit` / `max_limit` | 50 / 500 | |
| `events.subscriber.buffer` | 1024 | |
| `events.replay.max_pending` | 10000 | |
| `events.replay.page_size` | 500 | |
| `events.retention.age` / `keep` | 7 d / 100000 | |
| `events.compaction.interval` | 10 min | |
| `jobs.workers` | 8 | restart |
| `jobs.poll.interval` | 1 s | commits on this server wake the runner at once |
| `jobs.lease.duration` / `heartbeat` | 60 s / 20 s | |
| `jobs.retry.max_attempts` / `base` / `max` / `jitter` | 25 / 1 s / 1 h / 0.2 | |
| `jobs.shutdown.timeout` | 30 s | |
| `jobs.retention.finished` / `jobs.prune.interval` | 7 d / 1 h | |

## Adding an engine

Implement `store.Store`, then:

```go
func TestStore(t *testing.T) { storetest.Run(t, openFreshStore) }
```

Postgres notes for later: job claiming should use `FOR UPDATE SKIP LOCKED`; the outbox
needs a commit-order watermark (sequences are allocated before commit, so a reader can
see seq 12 before seq 11 commits), for example filtering on
`xid < pg_snapshot_xmin(pg_current_snapshot())`; SQLite does not need this because it
has one writer.

## Migrations

Plain SQL files in `sqlite/migrations`, numbered, with `-- +goose Up` / `-- +goose Down`.
Expand-then-contract: add tables and columns in one release and drop them only in a
later one, so the previous binary still runs against the new schema after a rollback.
