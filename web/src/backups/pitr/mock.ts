// The in-browser archive (?mock=1), faithful to core/pitr: Postgres in staging
// is protected, with a gap two days ago and a live end that grows. Try: turn it
// off and on again (it has a replication slot of its own, so the first time
// asks: 428), take a base backup, restore to before the last console write.
// Every other state: window.__kildMock.pitr("behind"), see SCENES below;
// "protected" goes back.
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import type { Result } from "@/data/types";
import { jsonBytes } from "@/live/frames";
import { createMockBackups } from "@/mock/backups";
import { createMockDatabase } from "@/mock/database";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { getSetting } from "@/settings/store";
import { engineOf } from "../logic";
import type { Backup, Restore } from "../types";
import type { LiveStatus, PitrApi, PitrStatus, PitrTimeline } from "./api";

interface Archive {
  enabled: boolean;
  /** 0: the default window. */
  windowMs: number;
  destinationId: string;
  /** The question about its own slot was answered. */
  accepted: boolean;
  chainId: string;
  windows: PitrTimeline["windows"];
  gaps: PitrTimeline["gaps"];
  bases: PitrTimeline["bases"];
  marks: PitrTimeline["marks"];
  /** A scene: what the server says about it, over what is worked out here. */
  says?: Partial<Pick<PitrStatus, "state" | "problem" | "warnings" | "estimate" | "nextBaseAt">>;
}

const H = 3_600_000;
const D = 24 * H;
const GB = 2 ** 30;
const FLUSH = 10_000;
const PREVIEW = H;
const iso = (t: number) => new Date(t).toISOString();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const fail = (status: number, what: string, why: string, fix: string, code: string) => new ApiError(status, what, `${why} Fix: ${fix}`, code);

function seed(now: number): Archive {
  const lost = now - 2 * D - 3 * H;
  const back = now - 2 * D + 2 * H;
  return {
    enabled: true,
    windowMs: 0,
    destinationId: "bdst_local",
    accepted: false,
    chainId: "chn_b",
    windows: [
      { chainId: "chn_a", from: iso(now - 7 * D), to: iso(lost), live: false },
      { chainId: "chn_b", from: iso(back), to: iso(now), live: true },
    ],
    gaps: [{ from: iso(lost), to: iso(back), code: "slot_lost", reason: "The destination was away for too long, so Postgres dropped the log it kept for the archive." }],
    bases: [7, 6, 5, 4, 3].map((n) => ({ backupId: `bkp_base${n}`, chainId: "chn_a", at: iso(now - n * D), pinned: n === 6 })).concat([{ backupId: "bkp_base2", chainId: "chn_b", at: iso(back), pinned: false }, { backupId: "bkp_base1", chainId: "chn_b", at: iso(back + D), pinned: false }]),
    marks: [
      { at: iso(now - 26 * 60_000), kind: "write", text: "Changed data in Postgres", detail: "DELETE FROM orders WHERE status = 'pending'" },
      { at: iso(now - 3 * H), kind: "deployment", text: "Deployed API", detail: "feat: Add rate limiting" },
      { at: iso(now - 4 * D), kind: "deployment", text: "Deployed Worker", detail: "fix: Retry webhook delivery" },
    ],
  };
}

const ago = (now: number, from: number, to = 0) => ({ from: iso(now - from), to: iso(now - to) });

/** States that need a broken destination, a sleeping database or a long wait. The texts are core/pitr's. */
export const SCENES: Record<string, (now: number) => Archive> = {
  protected: seed,
  off: (now) => ({ ...seed(now), enabled: false, chainId: "", windows: [], gaps: [], bases: [] }),
  ended: (now) => ({ ...seed(now), enabled: false, chainId: "", windows: [{ chainId: "chn_a", ...ago(now, 6 * D, 2 * D), live: false }], gaps: [] }),
  starting: (now) => ({ ...seed(now), windows: [], gaps: [], bases: [], says: { state: "starting", nextBaseAt: null } }),
  behind: (now) => ({
    ...seed(now),
    windows: [{ chainId: "chn_b", ...ago(now, 7 * D, 42 * 60_000), live: true }],
    gaps: [],
    says: {
      state: "behind",
      problem: { code: "destination", what: "The archive can't be written to offsite", why: "Get \"https://s3.eu-central-1.example.com/kild-backups-production/pitr/res_pg/chn_b/000000010000000A000000FF.lz4?x-id=PutObject\": dial tcp 203.0.113.17:443: connect: connection refused", fix: "Test the destination (`kild backup destinations test offsite`). Until it works again Postgres keeps the log, up to the limit." },
    },
  }),
  asleep: (now) => ({ ...seed(now), windows: [{ chainId: "chn_b", ...ago(now, 5 * D, 9 * H), live: true }], gaps: [], says: { state: "asleep" } }),
  stopped: (now) => ({ ...seed(now), windows: [{ chainId: "chn_b", ...ago(now, 5 * D, 9 * H), live: true }], gaps: [], says: { state: "stopped" } }),
  attention: (now) => ({
    ...seed(now),
    chainId: "",
    windows: [{ chainId: "chn_b", ...ago(now, 7 * D, 2 * H), live: false }],
    gaps: [],
    says: {
      state: "attention",
      nextBaseAt: null,
      problem: { code: "replication_refused", what: "Postgres refuses replication connections", why: 'Its pg_hba.conf has no line for them: FATAL: no pg_hba.conf entry for replication connection from host "127.0.0.1", user "a_database_user_with_a_rather_long_name_for_production", no encryption.', fix: 'Add this line to the file that "SHOW hba_file;" names: `host replication a_database_user_with_a_rather_long_name_for_production 127.0.0.1/32 scram-sha-256`. Then run `SELECT pg_reload_conf();`' },
      warnings: ["The archive ended, and its replication slot is still in the database, which keeps log for it. Kild removes it as soon as the database runs and lets Kild log in. By hand: SELECT pg_drop_replication_slot('kild_pitr_01jfa7x2v9c4e8w3n5q6t0r1ys');"],
    },
  }),
  gaps: (now) => {
    const at = [7 * D, 6 * D, 5.8 * D, 4 * D, 3 * D, 2.2 * D, 2 * D, 5 * H, 4 * H, 0];
    const why: [string, string][] = [
      ["slot_lost", "The destination was away for too long, so Postgres dropped the log it kept for the archive."],
      ["clock_back", "The database's clock was set back, so the same moment would exist twice."],
      ["objects_missing", "Parts of the archive are missing at the destination."],
      ["turned_off", "Point-in-time recovery was turned off."],
    ];
    const windows = [0, 2, 4, 6, 8].map((i) => ({ chainId: `chn_${i}`, ...ago(now, at[i]!, at[i + 1]), live: i === 8 }));
    return { ...seed(now), chainId: "chn_8", windows, gaps: why.map(([code, reason], i) => ({ from: windows[i]!.to, to: windows[i + 1]!.from, code, reason })) };
  },
  minutes: (now) => ({ ...seed(now), windows: [{ chainId: "chn_b", ...ago(now, 6 * 60_000), live: true }], gaps: [], bases: [{ backupId: "bkp_base1", chainId: "chn_b", at: iso(now - 6 * 60_000), pinned: false }] }),
  year: (now) => ({ ...seed(now), windowMs: 366 * D, windows: [{ chainId: "chn_b", ...ago(now, 366 * D), live: true }], gaps: [], bases: Array.from({ length: 366 }, (_, i) => ({ backupId: `bkp_${i}`, chainId: "chn_b", at: iso(now - (366 - i) * D), pinned: i % 90 === 0 })) }),
  pinned: (now) => {
    const bases = [40, 21].map((n) => ({ backupId: `bkp_pin${n}`, chainId: `chn_${n}`, at: iso(now - n * D - 400), pinned: true }));
    return { ...seed(now), enabled: false, chainId: "", gaps: [], bases, windows: bases.map((b) => ({ chainId: b.chainId, from: b.at, to: b.at, live: false })) };
  },
};

export function mockPitr(): PitrApi {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return createMockPitr(server);
}

export function createMockPitr(server: MockServer): PitrApi {
  const holder = server.state as typeof server.state & { pitr?: Record<string, Archive>; backups?: { backups: Backup[]; restores: Restore[] } }; // backups: src/mock/backups.ts
  const all = () => (holder.pitr ??= { "env_staging|res_pg": seed(Date.now()) });
  const backups = createMockBackups(server);
  const speed = () => Math.max(0.1, getSetting("ui.backups.mock_speed"));
  const emit = (envId: string, kind: string, id: string, body: unknown, logged = true) => server.publish(`env.${envId}`, kind, id, { case: "json", value: jsonBytes(body) }, logged);

  async function call<T>(fn: () => T): Promise<T> {
    if (!holder.backups) await backups.restores(""); // seeds them
    const lo = getSetting("ui.mock.latency_min");
    await sleep(lo + Math.random() * Math.max(0, getSetting("ui.mock.latency_max") - lo));
    return JSON.parse(JSON.stringify(fn())) as T;
  }
  const db = (envId: string, rid: string) => {
    const r = server.draftResources(envId).find((x) => x.id === rid);
    if (!r) throw fail(404, "Resource not found", `No resource with id ${rid}.`, "It may have been deleted; reload the canvas.", "not_found");
    return r;
  };
  const none: Archive = { enabled: false, windowMs: 0, destinationId: "", accepted: false, chainId: "", windows: [], gaps: [], bases: [], marks: [] };
  const get = (envId: string, rid: string) => all()[`${envId}|${rid}`] ?? none;

  /** Moves the live end: a piece is archived every flush, two seconds late. */
  const grow = (a: Archive) => {
    const w = a.windows.find((x) => x.live);
    if (w && !a.says?.state) w.to = iso(Math.max(Date.parse(w.to), Math.floor(Date.now() / FLUSH) * FLUSH - 2000));
    return a;
  };
  const live = (rid: string, a: Archive): LiveStatus => {
    const w = a.windows.find((x) => x.live);
    return { resourceId: rid, state: a.says?.state ?? (!a.enabled ? "off" : w ? "protected" : "starting"), chainId: a.chainId || undefined, coveredAt: w?.to ?? null, earliest: null, problem: a.says?.problem ?? null };
  };
  const status = (envId: string, rid: string): PitrStatus => {
    const a = grow(get(envId, rid));
    const pg = engineOf(db(envId, rid)) === "postgres";
    const windowMs = a.windowMs || 7 * D;
    const ends = a.windows.map((w) => w.to).sort();
    const last = a.bases.at(-1);
    return {
      ...live(rid, a),
      coveredAt: ends.at(-1) ?? null,
      earliest: a.windows[0]?.from ?? null,
      enabled: a.enabled,
      available: pg,
      windowMs,
      destinationId: a.destinationId || "bdst_local",
      destination: a.destinationId === "bdst_offsite" ? "offsite" : "local",
      keep: a.enabled ? { bytes: GB, source: "kild" } : null,
      storedBytes: a.windows.reduce((n, w) => n + ((Date.parse(w.to) - Date.parse(w.from)) / D) * 1.2 * GB, 0) + a.bases.length * 0.4 * GB,
      estimate: pg ? { logPerDay: 1.2 * GB, baseBytes: 1.1 * GB, perDay: 2.3 * GB, total: 1.1 * GB * (windowMs / D + 2) + 1.2 * GB * (windowMs / D + 1) } : null,
      warnings: [],
      nextBaseAt: a.enabled && last ? iso(Date.parse(last.at) + D) : null,
      ...a.says,
    };
  };

  const beat = () => {
    if (mockServer() !== server) return; // stopped
    for (const [k, a] of Object.entries(all())) {
      const [envId, rid] = k.split("|") as [string, string];
      if (a.enabled && server.watched(`env.${envId}`)) emit(envId, "pitr.status", rid, live(rid, grow(a)), false);
    }
    setTimeout(beat, 5000);
  };
  setTimeout(beat, 5000);

  // oxlint-disable-next-line no-underscore-dangle -- the documented dev hook name
  const hooks = typeof window === "undefined" ? undefined : window.__kildMock;
  if (hooks)
    hooks.pitr = (scene, envId = "env_staging", rid = "res_pg") => {
      const make = SCENES[scene];
      if (!make) throw new Error(`No such scene. There are: ${Object.keys(SCENES).join(", ")}`);
      const a = (all()[`${envId}|${rid}`] = make(Date.now()));
      server.persist();
      emit(envId, "pitr.status", rid, live(rid, a), false);
      void queryClient.invalidateQueries({ queryKey: ["backups"] });
    };

  function takeBase(envId: string, rid: string): Backup {
    const list = holder.backups!.backups;
    const open = list.find((b) => b.resourceId === rid && b.method === "base" && (b.state === "queued" || b.state === "running"));
    if (open) return open;
    const a = get(envId, rid);
    const chain = a.chainId;
    const at = iso(Date.now());
    const b: Backup = { id: server.newId("bkp"), projectId: "", environmentId: envId, resourceId: rid, resourceName: db(envId, rid).name, method: "base", engine: "postgres", state: "running", trigger: "manual", note: "", sizeBytes: 0, storedBytes: 0, destinationId: a.destinationId || "bdst_local", keyId: "k_2026", sha256: "", tiers: [], pinned: false, startedAt: at, finishedAt: null, durationMs: 0, error: null, restoreTest: null, createdAt: at, updatedAt: at, meta: { chain } };
    list.unshift(b);
    emit(envId, "backup.created", b.id, b);
    setTimeout(() => {
      const end = iso(Date.now());
      Object.assign(b, { state: "succeeded", sizeBytes: 1.1 * GB, storedBytes: 0.4 * GB, sha256: "0".repeat(64), finishedAt: end, updatedAt: end, durationMs: Date.now() - Date.parse(at), meta: { chain, end_time: end } });
      if (a.enabled && a.chainId === chain) {
        a.bases.push({ backupId: b.id, chainId: chain, at: end, pinned: false });
        if (!a.windows.some((w) => w.live)) {
          const prev = a.windows.at(-1);
          if (prev) a.gaps.push({ from: prev.to, to: end, code: "turned_off", reason: "Point-in-time recovery was turned off." });
          a.windows.push({ chainId: chain, from: end, to: end, live: true });
        }
      }
      emit(envId, "backup.updated", b.id, b);
      emit(envId, "pitr.status", rid, live(rid, a), false);
      server.persist();
    }, 4000 / speed());
    return b;
  }

  return {
    status: (envId, rid) => call(() => status(envId, rid)),
    timeline: (envId, rid) =>
      call(() => {
        const { windows, gaps, bases, marks } = grow(get(envId, rid));
        return { windows, gaps, bases, marks, now: iso(Date.now()) };
      }),
    put: (envId, rid, body) =>
      call(() => {
        const r = db(envId, rid);
        const a = (all()[`${envId}|${rid}`] ??= structuredClone(none));
        grow(a);
        const end = () => a.windows.forEach((w) => (w.live = false));
        delete a.says;
        if (body.enabled) {
          if (engineOf(r) !== "postgres") throw fail(422, `${r.name} is not a Postgres database`, "Point-in-time recovery replays Postgres' write-ahead log; other engines have none that Kild can read.", "Use scheduled backups for it: they can run every hour (its Backups setting).", "not_postgres");
          if (server.headResource(rid)?.status?.state !== "active") throw fail(422, `${r.name} is not running`, "Kild checks the running database before it starts an archive.", "Deploy it, or wake it by connecting to it, then turn this on.", "not_running");
          if (body.windowMs && body.windowMs < H) throw fail(422, "That window is too short", "A window under an hour holds less than one base backup.", "Choose an hour or more.", "bad_window");
          if (!a.enabled && !a.accepted && !body.confirm)
            throw new ApiError(428, "This database has replication slots of its own", 'To keep an outage from filling the disk, Kild sets max_slot_wal_keep_size, and Postgres applies that to every slot: replica_1. A replica that is away for longer than that has to be set up again. If you set max_slot_wal_keep_size yourself first, Kild leaves it alone. Confirm to accept the limit.', "confirmation_required");
          const dest = body.destinationId || a.destinationId || "bdst_local";
          const fresh = !a.enabled || dest !== a.destinationId;
          if (fresh) end();
          Object.assign(a, { enabled: true, accepted: true, windowMs: body.windowMs ?? a.windowMs, destinationId: dest });
          if (fresh) {
            a.chainId = server.newId("chn");
            takeBase(envId, rid);
          }
        } else {
          end();
          Object.assign(a, { enabled: false, chainId: "" });
        }
        emit(envId, "pitr.status", rid, live(rid, a), false);
        server.persist();
        return status(envId, rid);
      }),
    base: (envId, rid) =>
      call(() => {
        if (!get(envId, rid).enabled) throw fail(409, "There is no archive to take a base backup for", "Point-in-time recovery is off for this database, or its archive is only starting.", "Turn it on; it takes one by itself. For a backup without an archive, press Back up now.", "no_archive");
        return takeBase(envId, rid);
      }),
    query: async (id, query): Promise<Result> => (await createMockDatabase(server).query(id, { query })).result,
    startPreview: async (id) => {
      await backups.restore(id); // 404 when it is gone
      return call(() => {
        const r = holder.backups!.restores.find((x) => x.id === id)!;
        if (r.state !== "ready") throw fail(409, "There is no copy to look at", `The restore is ${r.state}.`, "Start a new restore to that moment.", "copy_not_ready");
        Object.assign(r, { previewUntil: iso(Date.now() + PREVIEW), updatedAt: iso(Date.now()) });
        emit(r.targetEnvironmentId, "restore.updated", r.id, r);
        server.persist();
        return r;
      });
    },
  };
}
