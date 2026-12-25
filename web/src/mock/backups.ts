// The in-browser backup backend (?mock=1), faithful to the server
// (core/api/ops_backup*.go, core/backup, core/dr; types in
// web/src/backups/types.ts): destinations, policies, backups with live
// progress and logs, staged restores with core/backup's steps, instance
// exports and the system store. State lives in the MockServer's persisted
// state; events go out on env.<id> and instance with the server's kinds and
// payloads (core/store/sqlite/backups.go, core/dr/service.go).
//
// Try the failure paths: a backup whose note contains "fail" runs out of disk;
// restoring a backup whose note contains "bad key" stops at the restore step
// (Resume then works, as if the key was loaded).
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import type { BackupsApi, BackupQuery } from "@/backups/api";
import { engineOf, explainSchedule, nextRunsIn, targetMismatch } from "@/backups/logic";
import type { Backup, BackupDestination, BackupPolicy, DestinationTest, InstanceExport, PolicyInput, PolicyRow, Problem, Restore, RestoreStep } from "@/backups/types";
import { formatBytes } from "@/forms/validate";
import { jsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { DELETES } from "@/ui/confirm-deletes";
import { mockServer } from "./index";
import type { MockServer } from "./server";

interface State {
  destinations: BackupDestination[];
  policies: Record<string, PolicyInput>;
  backups: Backup[];
  logs: Record<string, string[]>;
  restores: Restore[];
  exports: InstanceExport[];
}

const MB = 2 ** 20;
const GB = 2 ** 30;
const H = 3_600_000;
const D = 24 * H;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const hex = (n: number) => Array.from({ length: n }, () => Math.floor(Math.random() * 16).toString(16)).join("");
const speed = () => Math.max(0.1, getSetting("ui.backups.mock_speed"));
/** core/backup problems reach clients as title = what, detail = "why Fix: fix" (Problem.Problem). */
const fail = (status: number, what: string, why: string, fix: string, code?: string) => new ApiError(status, what, fix ? `${why} Fix: ${fix}` : why, code);
/** core/api confirmRequired. */
const confirmRequired = (what: string, how: string) => new ApiError(428, "Confirmation required", `${what} cannot be undone. Repeat the request with ${how} to confirm.`, "confirmation_required");
const shortId = (id: string) => id.slice(-6);
const SECRET_FIELDS: Record<string, string[]> = { s3: ["secretAccessKey", "sessionToken"] };

const DEFAULT_RETENTION = { keepLast: 7, hourly: 0, daily: 7, weekly: 4, monthly: 6 };

function seed(server: MockServer): State {
  const now = Date.now();
  const destinations: BackupDestination[] = [
    { id: "bdst_local", name: "local", kind: "local", config: { path: "" }, isDefault: true, usage: { bytes: 0, count: 0 }, createdAt: iso(now - 30 * D), updatedAt: iso(now - 30 * D) },
    {
      id: "bdst_offsite",
      name: "offsite",
      kind: "s3",
      config: { endpoint: "https://minio.example.com", region: "eu-west-1", bucket: "kild-backups", prefix: "prod/", accessKeyId: "AKIAEXAMPLE", secretAccessKey: "set", sessionToken: "unset" },
      isDefault: false,
      usage: { bytes: 0, count: 0 },
      createdAt: iso(now - 12 * D),
      updatedAt: iso(now - 2 * D),
    },
  ];
  const s: State = { destinations, policies: {}, backups: [], logs: {}, restores: [], exports: [] };
  const add = (rid: string, envId: string, at: number, o: Partial<Backup> = {}) => {
    const r = server.headResource(rid);
    const engine = engineOf(r) ?? "";
    const size = o.sizeBytes ?? Math.round((engine === "redis" ? 180 : 1100) * MB * (0.9 + Math.random() * 0.2));
    const b: Backup = {
      id: `bkp_${hex(10)}`,
      projectId: "",
      environmentId: envId,
      resourceId: rid,
      resourceName: r?.name ?? rid,
      method: r?.kind === "database" ? "dump" : "archive",
      engine,
      state: "succeeded",
      trigger: "schedule",
      note: "",
      sizeBytes: size,
      storedBytes: Math.round(size * 0.38),
      destinationId: "bdst_local",
      keyId: "k_2026",
      sha256: hex(64),
      tiers: [],
      pinned: false,
      startedAt: iso(at),
      finishedAt: iso(at + 42_000),
      durationMs: 42_000,
      error: null,
      restoreTest: null,
      createdAt: iso(at),
      updatedAt: iso(at + 42_000),
      ...o,
    };
    s.backups.push(b);
    s.logs[b.id] = logFor(b);
  };
  const day3 = (n: number) => new Date(new Date(now - n * D).setUTCHours(3, 0, 0, 0)).getTime();
  for (let i = 0; i < 16; i++) {
    const at = day3(i + 1);
    const tiers = ["daily", ...(i % 7 === 0 ? ["weekly"] : []), ...(i === 12 ? ["monthly"] : []), ...(i < 7 ? ["last"] : [])];
    if (i === 4) {
      add("res_pg", "env_staging", at, {
        state: "failed",
        sizeBytes: 0,
        storedBytes: 0,
        sha256: "",
        tiers: [],
        durationMs: 9000,
        finishedAt: iso(at + 9000),
        error: { code: "disk_full", what: "The destination ran out of space", why: "local (/var/lib/kild/backups) had 120mb free; this dump needed about 1.1gb.", fix: "Free space on the host (df -h /var/lib/kild/backups), or lower retention so old backups are pruned, then press Back up now." },
      });
      continue;
    }
    add("res_pg", "env_staging", at, {
      tiers,
      pinned: i === 12,
      note: i === 12 ? "Before the v2 schema migration" : "",
      restoreTest: i % 7 === 0 ? { state: i === 7 ? "failed" : "passed", at: iso(at + 2 * H), durationMs: 31_000, message: i === 7 ? "Postgres started but the users table was empty" : "Started and answered SELECT 1 in 31s" } : null,
    });
  }
  add("res_pg", "env_staging", now - 3 * H, { trigger: "manual", note: "bad key: made before the key rotation", keyId: "k_2024", tiers: ["last"] });
  // The base backups of its archive (src/backups/pitr/mock.ts seed()).
  for (const [n, at] of [7, 6, 5, 4, 3].map((n) => [n, now - n * D]).concat([[2, now - 2 * D + 2 * H], [1, now - D + 2 * H]]) as [number, number][])
    add("res_pg", "env_staging", at, { id: `bkp_base${n}`, method: "base", trigger: "manual", pinned: n === 6, meta: { chain: n > 2 ? "chn_a" : "chn_b", end_time: iso(at) } });
  for (let i = 0; i < 5; i++) add("res_redis", "env_prod", day3(i + 1), { tiers: ["daily", ...(i < 3 ? ["last"] : [])], destinationId: "bdst_offsite" });
  add("vol_redis", "env_prod", day3(2), { method: "archive", engine: "", trigger: "manual", tiers: ["last"] });
  s.backups.sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
  s.policies["env_staging|res_pg"] = { enabled: true, schedule: "0 3 * * *", timezone: "UTC", retention: DEFAULT_RETENTION, destinationId: "bdst_local", method: "auto", restoreTest: { enabled: true, schedule: "0 5 * * 0" } };
  s.policies["env_prod|res_redis"] = { enabled: true, schedule: "0 3 * * *", timezone: "UTC", retention: { ...DEFAULT_RETENTION, monthly: 0 }, destinationId: "bdst_offsite", method: "auto", restoreTest: { enabled: false, schedule: "0 5 * * 0" } };
  s.exports.push({
    id: `iexp_${hex(8)}`,
    state: "succeeded",
    trigger: "manual",
    includeVolumes: false,
    includeConfigSecrets: false,
    hasPassphrase: false,
    sizeBytes: 48 * MB,
    sha256: hex(64),
    keyId: "k_2026",
    fileName: "/var/lib/kild/exports/kild-export-20261201-030000.kildx",
    createdAt: iso(now - 12 * D),
    finishedAt: iso(now - 12 * D + 20_000),
    importCommand: "kild import kild-export-20261201-030000.kildx --recovery-key kild-recovery-key-k_2026.txt",
  });
  return s;
}

/** core/backup's log stamp: "2006-01-02 15:04:05", UTC. */
const stamp = (t: number) => iso(t).slice(0, 19).replace("T", " ");

function logFor(b: Backup): string[] {
  const t = Date.parse(b.startedAt ?? b.createdAt);
  const at = (ms: number, level: string, text: string) => `${stamp(t + ms)}  ${level === "ERROR" ? "FAILED: " : ""}${text}`;
  const tool = b.method === "dump" ? (b.engine === "redis" ? "redis-cli --rdb" : b.engine === "postgres" ? "pg_dump --format=custom" : `${b.engine} dump`) : "restic backup";
  const lines = [
    at(0, "INFO", `backup ${b.id} of ${b.resourceName} (${b.method}${b.engine ? `, ${b.engine}` : ""}) to ${b.destinationId}`),
    at(400, "INFO", `running ${tool}`),
    at(9000, "INFO", "streaming, compressing with zstd -3, encrypting with key " + b.keyId),
  ];
  if (b.state === "failed" && b.error) return [...lines, at(9200, "ERROR", `${b.error.what} — ${b.error.why} Fix: ${b.error.fix}`)];
  if (b.state !== "succeeded") return lines;
  return [...lines, at(38_000, "INFO", `wrote ${Math.round(b.storedBytes / MB)}mb (${Math.round(b.sizeBytes / MB)}mb before compression)`), at(41_000, "INFO", `sha256 ${b.sha256}`), at(42_000, "INFO", "done")];
}

let instance: BackupsApi | null = null;

/** The mock BackupsApi over the running MockServer. */
export function mockBackups(): BackupsApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockBackups(server));
}

/** For tests. */
export function resetMockBackups() {
  instance = null;
}

export function createMockBackups(server: MockServer): BackupsApi {
  const holder = server.state as typeof server.state & { backups?: State };
  const st = (): State => (holder.backups ??= seed(server));
  const save = () => server.persist();
  const emit = (topic: string, kind: string, id: string, body: unknown) => server.publish(topic, kind, id, body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) });

  async function call<T>(fn: () => T): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    return clone(fn());
  }

  const resource = (rid: string): { envId: string; r: Resource } => {
    for (const e of server.state.environments) {
      const r = server.draftResources(e.id).find((x) => x.id === rid);
      if (r) return { envId: e.id, r };
    }
    throw fail(404, "Resource not found", `No resource with id ${rid}.`, "It may have been deleted; reload the canvas.", "not_found");
  };
  const backupOf = (id: string) => st().backups.find((b) => b.id === id) ?? (() => { throw fail(404, "Backup not found", `No backup with id ${id}.`, "It was deleted or pruned by retention.", "not_found"); })();
  const destOf = (id: string) => st().destinations.find((d) => d.id === id);
  const defaultDest = () => st().destinations.find((d) => d.isDefault) ?? st().destinations[0];

  /** A destination as views show it (with usage); events carry it without (core/store destEvent). */
  const light = (d: BackupDestination) => {
    const { usage: _, ...rest } = d;
    return rest;
  };
  const usage = (d: BackupDestination): BackupDestination => {
    const mine = st().backups.filter((b) => b.destinationId === d.id && b.state === "succeeded");
    return { ...d, usage: { bytes: mine.reduce((n, b) => n + b.storedBytes, 0), count: mine.length } };
  };

  function detected(r: Resource): BackupPolicy["detected"] {
    const engine = engineOf(r);
    if (r.kind === "database" && engine)
      return { engine, method: "dump", reason: `${engine} detected from ${r.source?.image ?? r.name}: a logical dump is consistent while the database keeps running.` };
    if (r.kind === "vm") return { engine: "", method: "machine", reason: "A virtual machine: its whole disk, from a snapshot, while it runs on." };
    if (r.kind === "bucket") return { engine: "", method: "archive", reason: "Objects are copied to the destination with restic, deduplicated." };
    return { engine: "", method: "archive", reason: "v/local has no snapshots: files are archived with restic. Stop writers during the backup for a consistent copy, or move the volume to v/btrfs." };
  }

  function policyOf(envId: string, rid: string): BackupPolicy {
    const { r } = resource(rid);
    const own = st().policies[`${envId}|${rid}`];
    const base: PolicyInput = own ?? {
      enabled: r.kind === "database",
      schedule: "0 3 * * *",
      timezone: "UTC",
      retention: DEFAULT_RETENTION,
      destinationId: defaultDest()?.id ?? "",
      method: "auto",
      restoreTest: { enabled: false, schedule: "0 5 * * 0" },
    };
    const c = explainSchedule(base.schedule, base.timezone);
    const next = base.enabled && c.ok ? nextRunsIn(c.cron, new Date(), 1, base.timezone)[0] : undefined;
    return { ...clone(base), inherited: !own, nextRunAt: next ? next.toISOString() : null, detected: detected(r) };
  }

  const putB = (b: Backup, kind: "backup.created" | "backup.updated") => {
    emit(`env.${b.environmentId}`, kind, b.id, b);
    save();
  };

  function runBackup(b: Backup) {
    const k = 1 / speed();
    const log = (text: string, level = "INFO") => (st().logs[b.id] ??= []).push(`${stamp(Date.now())}  ${level === "ERROR" ? "FAILED: " : ""}${text}`);
    setTimeout(() => {
      const cur = st().backups.find((x) => x.id === b.id);
      if (!cur) return;
      Object.assign(cur, { state: "running", startedAt: iso(Date.now()), updatedAt: iso(Date.now()) });
      log(`backup ${cur.id} of ${cur.resourceName} (${cur.method}${cur.engine ? `, ${cur.engine}` : ""}) to ${cur.destinationId}`);
      log(cur.method === "dump" ? `running ${cur.engine === "redis" ? "redis-cli --rdb -" : cur.engine === "postgres" ? "pg_dump --format=custom" : `${cur.engine} dump`}` : "running restic backup");
      putB(cur, "backup.updated");
    }, 700 * k);
    for (const [i, t] of [1800, 2800, 3600].entries())
      setTimeout(() => st().backups.some((x) => x.id === b.id && x.state === "running") && log(["streaming, compressing with zstd -3", `encrypting with key ${b.keyId}`, "uploading parts 1-4 of 4"][i]!), t * k);
    setTimeout(() => {
      const cur = st().backups.find((x) => x.id === b.id);
      if (!cur || cur.state !== "running") return;
      const end = Date.now();
      if (/fail/i.test(cur.note)) {
        const error: Problem = {
          code: "disk_full",
          what: "The destination ran out of space",
          why: `${cur.destinationId} had 120mb free; this backup needed about ${Math.round(cur.sizeBytes / MB) || 1100}mb.`,
          fix: "Free space on the host (df -h /var/lib/kild/backups), or lower retention so old backups are pruned, then press Back up now.",
        };
        Object.assign(cur, { state: "failed", error, finishedAt: iso(end), updatedAt: iso(end), durationMs: end - Date.parse(cur.startedAt!) });
        log(`${error.what} — ${error.why} Fix: ${error.fix}`, "ERROR");
      } else {
        const size = Math.round((cur.engine === "redis" ? 180 : 1100) * MB * (0.9 + Math.random() * 0.2));
        Object.assign(cur, { state: "succeeded", sizeBytes: size, storedBytes: Math.round(size * 0.38), sha256: hex(64), tiers: ["last"], finishedAt: iso(end), updatedAt: iso(end), durationMs: end - Date.parse(cur.startedAt!) });
        log(`wrote ${Math.round(cur.storedBytes / MB)}mb (${Math.round(size / MB)}mb before compression)`);
        log(`sha256 ${cur.sha256}`);
        log("done");
      }
      putB(cur, "backup.updated");
    }, 4600 * k);
  }

  function newBackup(envId: string, r: Resource, trigger: Backup["trigger"], note = ""): Backup {
    const p = policyOf(envId, r.id);
    const engine = engineOf(r) ?? "";
    const method = (p.method === "auto" ? p.detected.method : p.method) as Backup["method"];
    const b: Backup = {
      id: server.newId("bkp"),
      projectId: "",
      environmentId: envId,
      resourceId: r.id,
      resourceName: r.name,
      method,
      engine: method === "dump" ? engine : "",
      state: "queued",
      trigger,
      note,
      sizeBytes: 0,
      storedBytes: 0,
      destinationId: p.destinationId || defaultDest()?.id || "",
      keyId: "k_2026",
      sha256: "",
      tiers: [],
      pinned: false,
      startedAt: null,
      finishedAt: null,
      durationMs: 0,
      error: null,
      restoreTest: null,
      createdAt: iso(Date.now()),
      updatedAt: iso(Date.now()),
    };
    st().backups.unshift(b);
    putB(b, "backup.created");
    runBackup(b);
    return b;
  }

  // ---- restores ----

  const STEP_DONE: Record<string, string> = {
    check: "The backup fits the target and the key is here.",
    pre_restore_backup: "The current data was backed up first.",
    volume: "A new volume was created next to the current one.",
    workload: "A throwaway workload mounts the new volume.",
    restore: "Data written.",
    verify: "Started and answered a health check.",
    cleanup: "The throwaway workload was removed; the new volume stays for the swap.",
  };

  const putR = (r: Restore, kind = "restore.updated") => {
    r.updatedAt = iso(Date.now());
    emit(`env.${r.targetEnvironmentId}`, kind, r.id, r);
    save();
  };

  /** core/backup's restore pipeline: each step runs in order (skipped ones stay skipped), then the restore stops at ready. */
  function runRestore(id: string, from = 0) {
    const k = 1 / speed();
    const tick = (i: number) => {
      const r = st().restores.find((x) => x.id === id);
      if (!r?.steps || r.state === "aborted" || r.state === "failed") return;
      const now = iso(Date.now());
      const prev = r.steps[i - 1];
      if (prev?.state === "running") Object.assign(prev, { state: "done", finishedAt: now, message: r.targetTime && prev.name === "cleanup" ? "The copy keeps running so you can look at it." : (STEP_DONE[prev.name] ?? "") });
      const step = r.steps[i];
      if (!step) {
        r.state = "ready";
        if (r.targetTime) r.previewUntil = iso(Date.now() + H); // the copy stays up (pitr.preview.ttl)
        return putR(r);
      }
      if (step.state === "skipped" || step.state === "done") return tick(i + 1);
      Object.assign(step, { state: "running", startedAt: now, finishedAt: null, message: "" });
      r.state = step.name === "verify" ? "verifying" : step.name === "restore" ? "restoring" : "preparing";
      r.error = null;
      const b = st().backups.find((x) => x.id === r.backupId);
      if (step.name === "restore" && b && /bad key/i.test(b.note) && from === 0) {
        Object.assign(step, { state: "failed", finishedAt: now });
        r.state = "failed";
        r.resumable = true;
        r.error = {
          code: "wrong_key",
          what: "This backup needs another master key",
          why: `It was encrypted with master key ${b.keyId}, which this server does not have (its key is k_2026). Backups never contain the master key.`,
          fix: `Load key ${b.keyId}: put its recovery code in <data dir>/keys/previous/<any name>.key on this server and retry (it stays usable next to the current key).`,
        };
        return putR(r);
      }
      putR(r);
      setTimeout(() => tick(i + 1), (step.name === "restore" ? 2600 : 900) * k);
    };
    tick(from);
  }

  // ---- exports ----

  function runExport(id: string) {
    const k = 1 / speed();
    const put = (e: InstanceExport, kind: string) => {
      emit("instance", `instance_export.${kind}`, e.id, e);
      save();
    };
    setTimeout(() => {
      const e = st().exports.find((x) => x.id === id);
      if (!e) return;
      Object.assign(e, { state: "running", progress: { phase: "database" } });
      put(e, "started");
    }, 600 * k);
    setTimeout(() => {
      const e = st().exports.find((x) => x.id === id);
      if (!e || e.state !== "running") return;
      e.progress = { phase: "certificates" };
      put(e, "progress");
    }, 2200 * k);
    setTimeout(() => {
      const e = st().exports.find((x) => x.id === id);
      if (!e || e.state !== "running") return;
      Object.assign(e, { state: "succeeded", progress: undefined, sizeBytes: (e.includeVolumes ? 2.6 * GB : 51 * MB) | 0, sha256: hex(64), finishedAt: iso(Date.now()) });
      put(e, "succeeded");
    }, 3800 * k);
  }

  const saveBlob = (name: string, text: string) => {
    const url = URL.createObjectURL(new Blob([text], { type: "application/octet-stream" }));
    const a = document.createElement("a");
    a.href = url;
    a.download = name;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  return {
    destinations: () => call(() => st().destinations.map(usage)),
    createDestination: (input) =>
      call(() => {
        if (!input.name.trim()) throw fail(422, "Name the destination", "A destination needs a name.", "Type a short name like offsite.");
        if (st().destinations.some((d) => d.name === input.name.trim())) throw fail(409, "Name taken", `A destination is already called ${input.name}.`, "Pick another name.", "name_taken");
        const d: BackupDestination = { id: server.newId("bdst"), name: input.name.trim(), kind: input.kind, config: redact(input.kind, input.config), isDefault: !!input.isDefault || !st().destinations.length, usage: { bytes: 0, count: 0 }, createdAt: iso(Date.now()), updatedAt: iso(Date.now()) };
        if (d.isDefault) st().destinations.forEach((x) => (x.isDefault = false));
        st().destinations.push(d);
        emit("instance", "backup_destination.created", d.id, light(d));
        save();
        return usage(d);
      }),
    updateDestination: (id, patch) =>
      call(() => {
        const d = destOf(id);
        if (!d) throw fail(404, "Destination not found", `No destination ${id}.`, "Reload the page.", "not_found");
        if (patch.isDefault) st().destinations.forEach((x) => (x.isDefault = false));
        Object.assign(d, { ...patch, kind: d.kind, config: patch.config ? redact(d.kind, patch.config, d.config) : d.config, updatedAt: iso(Date.now()) });
        emit("instance", "backup_destination.updated", d.id, light(d));
        save();
        return usage(d);
      }),
    deleteDestination: (id, confirm) =>
      call(() => {
        const d = destOf(id);
        if (!d) throw fail(404, "Not found", `No backup destination ${id}.`, "", "not_found");
        if (confirm !== d.name) throw confirmRequired(`Removing destination ${d.name}`, `{"confirm": "${d.name}"}`);
        const n = st().backups.filter((b) => b.destinationId === id).length;
        if (n) throw new ApiError(409, "Conflict", `${n} backups are stored at this destination; delete them first (or keep the destination so they stay restorable)`, "conflict");
        st().destinations = st().destinations.filter((x) => x.id !== id);
        emit("instance", "backup_destination.deleted", id, { id });
        save();
      }),
    testDestination: async (id): Promise<DestinationTest> => {
      const d = await call(() => destOf(id));
      await sleep(500 / speed());
      if (!d) throw fail(404, "Not found", `No backup destination ${id}.`, "", "not_found");
      const ms = d.kind === "local" ? 2 : 40;
      if (d.kind === "s3" && /invalid|bad/i.test(String(d.config.endpoint)))
        return { ok: false, checks: [{ name: "Open", ok: false, durationMs: 30_000, error: { code: "timeout", what: "Open timed out", why: "No answer within 30s.", fix: "Check the endpoint is reachable from the Kild server (firewall, proxy), or raise backup.destination.test_timeout." } }] };
      return { ok: true, checks: ["Open", "Write", "Stat", "Read", "List", "Delete", "Free space"].map((name) => ({ name, ok: true, durationMs: ms, error: null })) };
    },

    policy: (envId, rid) => call(() => policyOf(envId, rid)),
    setPolicy: (envId, rid, input, confirmDelete) =>
      call(() => {
        const c = explainSchedule(input.schedule, input.timezone);
        if (!c.ok) throw fail(422, "That schedule doesn't parse", c.text + ".", "Use five cron fields, e.g. 0 3 * * * for every day at 03:00.", "invalid_schedule");
        if (input.restoreTest.enabled && !explainSchedule(input.restoreTest.schedule, input.timezone).ok) throw fail(422, "The restore test schedule doesn't parse", "Restore tests need their own cron schedule.", "Use e.g. 0 5 * * 0 for Sundays at 05:00.", "invalid_schedule");
        if (input.destinationId && !destOf(input.destinationId)) throw fail(422, "Unknown destination", `No destination ${input.destinationId}.`, "Pick one from the list, or add one in Settings › Backups.");
        const { r } = resource(rid);
        if (input.method === "archive" && r.kind === "database") throw fail(422, "A file copy of a running database is corrupt", `${r.name} keeps writing while its files are copied.`, "Use Logical dump (or Automatic), which is consistent while it runs.", "unsafe_method");
        // The real server applies every rule; here the newest that all rules together can hold stay.
        const holds = (x: PolicyInput["retention"]) => (x.keepLast + x.hourly + x.daily + x.weekly + x.monthly || Infinity);
        const old = policyOf(envId, rid).retention;
        const gone = holds(input.retention) < holds(old) ? st().backups.filter((b) => b.environmentId === envId && b.resourceId === rid && b.state === "succeeded" && !b.pinned).slice(holds(input.retention)) : [];
        if (gone.length && !confirmDelete)
          throw new ApiError(428, DELETES, `This deletes ${gone.length} ${gone.length === 1 ? "backup" : "backups"} of ${r.name} (${formatBytes(gone.reduce((n, b) => n + b.storedBytes, 0))}, the oldest from ${gone.at(-1)!.createdAt.slice(0, 10)}). That can't be undone. Repeat the request with "confirmDelete": true to confirm.`, "confirmation_required");
        st().backups = st().backups.filter((b) => !gone.includes(b));
        st().policies[`${envId}|${rid}`] = clone(input);
        const p = policyOf(envId, rid);
        // The event carries the stored policy (store.BackupPolicy), not the view.
        emit(`env.${envId}`, "backup_policy.updated", rid, { environmentId: envId, resourceId: rid, ...input, updatedAt: iso(Date.now()) });
        save();
        return p;
      }),
    policies: (envId) =>
      call(() =>
        server
          .draftResources(envId)
          .filter((r) => r.kind === "database" || r.kind === "volume" || r.kind === "bucket" || r.kind === "vm")
          .map((r): PolicyRow => ({ resourceId: r.id, resourceName: r.name, kind: r.kind, policy: policyOf(envId, r.id), lastBackup: st().backups.find((b) => b.environmentId === envId && b.resourceId === r.id && b.state === "succeeded") ?? null })),
      ),

    backups: (q: BackupQuery) =>
      call(() => {
        let list = st().backups.filter((b) => (!q.environmentId || b.environmentId === q.environmentId) && (!q.resourceId || b.resourceId === q.resourceId) && (!q.state || b.state === q.state));
        if (q.after) {
          const i = list.findIndex((b) => b.id === q.after);
          list = i >= 0 ? list.slice(i + 1) : [];
        }
        const limit = q.limit ?? 30;
        const items = list.slice(0, limit);
        return { items, next: list.length > limit ? items.at(-1)!.id : null };
      }),
    backup: (id) => call(() => backupOf(id)),
    createBackup: (input) =>
      call(() => {
        const { envId, r } = resource(input.resourceId);
        if (envId !== input.environmentId) throw fail(422, "Wrong environment", `${r.name} isn't in that environment.`, "Reload the page.");
        if (r.kind === "function" || r.kind === "cron" || r.kind === "sandbox") throw fail(422, `A ${r.kind} has no data to back up`, `${r.name} keeps nothing on disk.`, "Back up the database or volume it writes to.", "not_backupable");
        // Never two at once: the one already queued or running is returned.
        const open = st().backups.find((b) => b.environmentId === envId && b.resourceId === r.id && (b.state === "queued" || b.state === "running"));
        if (open) return open;
        return newBackup(envId, r, "manual", input.note?.trim() ?? "");
      }),
    deleteBackup: (id, confirm) =>
      call(() => {
        const b = backupOf(id);
        if (b.pinned) throw new ApiError(409, "This backup is pinned", `Pinned backups are protected. Unpin it first: kild backup pin ${b.id} --off.`, "backup_pinned");
        if (b.state === "queued" || b.state === "running") throw new ApiError(409, "This backup is still running", `Wait for it to finish (kild backup logs ${b.id} -f), then delete it.`, "backup_running");
        if (b.state !== "failed" && confirm !== shortId(b.id)) throw confirmRequired(`Deleting backup ${b.id}`, `{"confirm": "${shortId(b.id)}"}`);
        st().backups = st().backups.filter((x) => x.id !== id);
        delete st().logs[id];
        emit(`env.${b.environmentId}`, "backup.deleted", id, { id, environmentId: b.environmentId, resourceId: b.resourceId });
        save();
      }),
    pinBackup: (id, pinned) =>
      call(() => {
        const b = backupOf(id);
        b.pinned = pinned;
        putB(b, "backup.updated");
        return b;
      }),
    verifyBackup: (id) =>
      call(() => {
        const b = backupOf(id);
        if (b.state !== "succeeded") throw fail(409, "This backup cannot be restored", `Its state is ${b.state}; only succeeded backups hold data.`, "Pick a succeeded backup.", "backup_not_restorable");
        b.restoreTest = { state: "queued", at: iso(Date.now()), durationMs: 0, message: "" };
        putB(b, "backup.updated");
        const t0 = Date.now();
        setTimeout(() => {
          const cur = st().backups.find((x) => x.id === id);
          if (!cur) return;
          cur.restoreTest = { state: "running", at: iso(Date.now()), durationMs: 0, message: "Restoring into a scratch volume through a throwaway workload" };
          putB(cur, "backup.updated");
        }, 500 / speed());
        setTimeout(() => {
          const cur = st().backups.find((x) => x.id === id);
          if (!cur) return;
          const ok = !/bad key/i.test(cur.note);
          cur.restoreTest = { state: ok ? "passed" : "failed", at: iso(Date.now()), durationMs: Date.now() - t0, message: ok ? "Started and answered a health check" : `This backup needs another master key (${cur.keyId})` };
          putB(cur, "backup.updated");
        }, 3000 / speed());
        return b;
      }),
    download: async (id) => {
      const b = await call(() => backupOf(id));
      if (b.state !== "succeeded") throw fail(409, "This backup has no data", `Its state is ${b.state}; only succeeded backups can be downloaded.`, "", "backup_not_ready");
      saveBlob(`${b.resourceName.toLowerCase().replace(/[^a-z0-9-]/g, "-")}-${b.createdAt.slice(0, 19).replace(/[-:]/g, "").replace("T", "-")}.kbk`, `mock backup ${b.id}\nsha256 ${b.sha256}\n`);
    },
    async logs(id, onText, signal) {
      await call(() => backupOf(id));
      let sent = 0;
      for (;;) {
        if (signal.aborted) return;
        const lines = st().logs[id] ?? [];
        if (lines.length > sent) {
          onText(lines.slice(sent).join("\n") + "\n");
          sent = lines.length;
        }
        const b = st().backups.find((x) => x.id === id);
        if (!b || (b.state !== "queued" && b.state !== "running")) return;
        await sleep(250);
      }
    },

    restores: (envId) => call(() => st().restores.filter((r) => r.targetEnvironmentId === envId && r.purpose === "restore").sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))),
    restore: (id) => call(() => st().restores.find((r) => r.id === id) ?? (() => { throw fail(404, "Restore not found", `No restore ${id}.`, "Start a new one."); })()),
    createRestore: (input) =>
      call(() => {
        // To a moment (src/backups/pitr/mock.ts): the server picks the base backup, and the archive holds the current data already.
        const at = input.targetTime;
        if (at && Date.parse(at) > Date.now()) throw fail(422, "That moment is in the future", `You asked for ${at} and it is ${iso(Date.now())} now.`, "Pick a moment in the past.", "target_in_future");
        if (at && (input.backupId || !input.sourceEnvironmentId || !input.sourceResourceId)) throw new ApiError(422, "Say either which backup or which moment", "With targetTime send sourceEnvironmentId and sourceResourceId and no backupId: Kild picks the base backup itself.", "bad_restore");
        const b = at
          ? { id: "bkp_base1", environmentId: input.sourceEnvironmentId!, resourceId: input.sourceResourceId!, resourceName: resource(input.sourceResourceId!).r.name, method: "base" as const, engine: "postgres", state: "succeeded" as const, createdAt: at }
          : backupOf(input.backupId ?? "");
        if (b.state !== "succeeded") throw fail(409, "That backup can't be restored", `It ${b.state === "failed" ? "failed" : "hasn't finished"}, so it holds no complete data.`, "Pick a backup with a green dot.", "backup_unusable");
        const { envId, r: target } = resource(input.targetResourceId ?? b.resourceId);
        if (envId !== (input.targetEnvironmentId ?? b.environmentId)) throw fail(422, "Wrong environment", `${target.name} isn't in that environment.`, "Pick the target again.");
        const mismatch = targetMismatch(b, target);
        if (mismatch) throw fail(422, "That target doesn't fit this backup", mismatch, "", "target_mismatch");
        if (st().restores.some((x) => x.targetResourceId === target.id && (x.state === "preparing" || x.state === "restoring" || x.state === "verifying" || x.state === "ready")))
          throw fail(409, `${target.name} already has a restore in progress`, "One restore at a time per target.", "Finish it (Swap in) or abort it from its badge first.", "restore_running");
        const steps: RestoreStep[] = ["check", "pre_restore_backup", "volume", "workload", "restore", "verify", "cleanup"].map((name) => ({ name, state: "pending", startedAt: null, finishedAt: null, message: "" }));
        const now = iso(Date.now());
        const held = at && target.id === b.resourceId;
        if (held) Object.assign(steps[1]!, { state: "skipped", message: "Not needed: the continuous archive holds the current data" });
        const pre = held ? null : newBackup(envId, target, "pre_restore", `Before restoring ${b.resourceName} from ${b.createdAt.slice(0, 10)}`);
        const r: Restore = {
          id: server.newId("rst"),
          purpose: "restore",
          backupId: b.id,
          sourceEnvironmentId: b.environmentId,
          sourceResourceId: b.resourceId,
          targetEnvironmentId: envId,
          targetResourceId: target.id,
          targetResourceName: target.name,
          state: "preparing",
          steps,
          stagedVolumeId: server.newId("vol"),
          preRestoreBackupId: pre?.id ?? "",
          targetTime: at,
          chainId: input.chainId,
          changesetId: "",
          error: null,
          resumable: true,
          createdAt: now,
          updatedAt: now,
        };
        st().restores.unshift(r);
        putR(r, "restore.created");
        runRestore(r.id);
        return r;
      }),
    swapRestore: (id, confirm) =>
      call(() => {
        const r = st().restores.find((x) => x.id === id);
        if (!r) throw fail(404, "Restore not found", `No restore ${id}.`, "Start a new one.");
        if (confirm !== r.targetResourceName) throw confirmRequired(`Swapping the data of ${r.targetResourceName}`, `{"confirm": "${r.targetResourceName}"}`);
        if (r.state !== "ready") throw fail(409, "Not ready to swap", `The restore is ${r.state}.`, r.state === "failed" ? "Resume it or abort it." : "Wait for the Ready step.", "restore_not_ready");
        const from = r.targetTime ? iso(Date.parse(r.targetTime)) : backupOf(r.backupId).createdAt;
        server.mutateEnv(r.targetEnvironmentId, () =>
          server.stage(r.targetEnvironmentId, {
            resourceId: r.targetResourceId,
            resourceName: r.targetResourceName,
            op: "update",
            path: "data",
            before: { volume: "current" },
            after: { volume: r.stagedVolumeId, backup: r.backupId },
            summary: r.targetTime ? `Restore ${r.targetResourceName} to ${from.slice(0, 19).replace("T", " ")} UTC` : `Restore ${r.targetResourceName} from the backup of ${from.slice(0, 16).replace("T", " ")}`,
          }),
        );
        r.state = "swapped";
        r.resumable = false;
        delete r.previewUntil;
        r.changesetId = server.state.changesets[r.targetEnvironmentId]?.id ?? "";
        putR(r);
        return { restore: r, changesetId: r.changesetId };
      }),
    resumeRestore: (id) =>
      call(() => {
        const r = st().restores.find((x) => x.id === id);
        if (!r) throw fail(404, "Restore not found", `No restore ${id}.`, "Start a new one.");
        if (!r.resumable) throw fail(409, "This restore can't resume", `It is ${r.state}.`, "Start a new restore from the backup.");
        const steps = r.steps ?? [];
        const at = steps.findIndex((s) => s.state === "failed" || s.state === "running");
        if (at >= 0) Object.assign(steps[at]!, { state: "pending", message: "" });
        Object.assign(r, { error: null, state: "preparing" }); // runRestore stops on "failed"
        runRestore(r.id, Math.max(0, at));
        return r;
      }),
    abortRestore: (id) =>
      call(() => {
        const r = st().restores.find((x) => x.id === id);
        if (!r) throw fail(404, "Restore not found", `No restore ${id}.`, "Start a new one.");
        if (r.state === "swapped") throw fail(409, "Already swapped in", "The change is staged in the changeset bar.", "Discard it there instead (Review › Discard).");
        r.state = "aborted";
        r.resumable = false;
        delete r.previewUntil;
        for (const s of r.steps ?? []) if (s.state === "running" || s.state === "pending") s.state = "skipped";
        putR(r);
        return r;
      }),

    exports: () => call(() => st().exports),
    createExport: (input) =>
      call(() => {
        if (st().exports.some((e) => e.state === "queued" || e.state === "running")) throw fail(409, "An export is already running", "One instance export runs at a time.", "Wait for it to finish; it shows at the top of the list.", "export_running");
        if (input.includeVolumes) throw fail(422, "Volumes cannot be included in instance exports yet", "Volume backups come from the backup service, which this server does not run.", "Export without includeVolumes and back volumes up from Settings › Backups.", "volumes_unavailable");
        const name = `kild-export-${new Date().toISOString().slice(0, 19).replace(/[-:]/g, "").replace("T", "-")}.kildx`;
        const e: InstanceExport = {
          id: server.newId("iexp"),
          state: "queued",
          trigger: "manual",
          includeVolumes: input.includeVolumes,
          includeConfigSecrets: input.includeConfigSecrets,
          hasPassphrase: false,
          sizeBytes: 0,
          keyId: "k_2026",
          fileName: `/var/lib/kild/exports/${name}`,
          createdAt: iso(Date.now()),
          importCommand: `kild import ${name} --recovery-key kild-recovery-key-k_2026.txt`,
        };
        st().exports.unshift(e);
        emit("instance", "instance_export.queued", e.id, e);
        save();
        runExport(e.id);
        return e;
      }),
    deleteExport: (id) =>
      call(() => {
        st().exports = st().exports.filter((e) => e.id !== id);
        emit("instance", "instance_export.deleted", id, undefined);
        save();
      }),
    downloadExport: async (id) => {
      const e = await call(() => st().exports.find((x) => x.id === id));
      if (!e) throw fail(404, "Export not found", `No export ${id}.`, "It was deleted.");
      saveBlob(e.fileName.split("/").pop()!, `mock kild export ${e.id}\n`);
    },
    store: () => call(() => ({ engine: "sqlite" as const, serverVersion: "3.47.2", schemaVersion: 6, sizeBytes: 48 * MB })),
  };
}

/**
 * Secrets never come back: they read "set" or "unset" (backup.RedactConfig).
 * On update the whole config is sent; a secret sent as "set" (or left out)
 * keeps the stored one, "" or "unset" removes it (backup.SealConfig).
 */
function redact(kind: string, config: Record<string, unknown>, prev: Record<string, unknown> = {}): Record<string, unknown> {
  const out = { ...config };
  for (const f of SECRET_FIELDS[kind] ?? []) {
    const v = out[f];
    out[f] = typeof v !== "string" || v === "set" ? (prev[f] === "set" ? "set" : "unset") : v === "" || v === "unset" ? "unset" : "set";
  }
  return out;
}
