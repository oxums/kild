// The in-browser past of the demo environments (?mock=1), faithful to
// core/timetravel: staging has Postgres with an archive (every second, with a
// gap), production has Redis with points. Try: take a point, go back, watch it,
// undo it; open a copy. Every other state: window.__kildMock.travel("blocked"),
// see SCENES below; "usual" goes back.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { engineOf } from "@/backups/logic";
import type { Problem } from "@/backups/types";
import { localZone } from "@/gates/time";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { getSetting } from "@/settings/store";
import { DELETES } from "@/ui/confirm-deletes";
import type { DocumentDiff, ResourceDiff } from "../api";
import type { HistoryApi, HistoryEntry, HistoryPoint, VarMark } from "../life/api";
import type { Ability, Ask, Plan, Point, Row, Run, Schedule, Since, State, TravelApi } from "./api";
import { copyName, holds, openRun } from "./logic";

const S = 1000;
const MIN = 60 * S;
const H = 60 * MIN;
const D = 24 * H;
const MB = 2 ** 20;
const iso = (t: number) => new Date(t).toISOString();
/** As the server writes a time in a sentence. */
const rfc = (t: number) => iso(t).replace(/\.\d+/, "");
const ms = (t: string) => Date.parse(t);
const sleep = (n: number) => new Promise((r) => setTimeout(r, n));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const problem = (code: string, what: string, why: string, fix: string): Problem => ({ code, what, why, fix });
const refuse = (status: number, p: Problem) => new ApiError(status, p.what, `${p.why} Fix: ${p.fix}`, p.code);

/** One revision and what it changed: [resource, how, paths]. */
interface Change {
  entry: HistoryEntry;
  touch: [string, ResourceDiff["change"], string[]][];
}
type Window = { from: number; to: number; live: boolean; chain: string };
interface Past {
  made: number;
  enabled: boolean;
  changes: Change[];
  points: Point[];
  runs: Run[];
  schedule: Schedule;
  paused: Problem | null;
  failed: Problem | null;
  windows: Record<string, Window[]>;
  /** Marked "stays as it is" in the demo from the start. */
  stays: string[];
  /** Whose data can't be in a point, and why. */
  cannot: Record<string, [why: string, fix: string]>;
  /** Of these, those with backups: when each was done, newest first. */
  backups: Record<string, number[]>;
  /** What was deleted: its row when everything goes back. gone: when; for an hour after that a plan names it. */
  deleted: (Pick<Row, "resourceId" | "name" | "kind" | "engine" | "does" | "why"> & { gone?: number })[];
  /** What did not run by then, and why. */
  idle: Record<string, string>;
  /** What this person may do. */
  may: Pick<State, "canEdit" | "canGoBack" | "canCopy">;
  /** What the next start says. */
  stale?: boolean;
  /** The state can't be read. */
  broken?: Problem;
  /** Why an undo is refused now. */
  noUndo?: Problem;
  /** Every copy of the next run but this one works. */
  breaks?: Problem;
}

const NO_SNAPSHOTS: [string, string] = ["It is on a volume without snapshots (local).", "Move it to btrfs or ZFS, or mark it in its Settings: stays as it is when going back."];
const NO_FILES: [string, string] = ["Kild has no earlier versions of the files in a bucket.", "Mark it in its Settings: stays as it is when going back."];
const NO_DISK: [string, string] = ["Kild can't take a virtual machine's disk back yet.", "Mark it in its Settings: stays as it is when going back."];

const history = (now: number, l: [ago: number, message: string, author: string, touch: Change["touch"]][]): Change[] =>
  l.map(([ago, message, author, touch], i) => ({ entry: { number: i + 1, message, author, authorId: author === "Ada Lovelace" ? "usr_ada" : "usr_grace", createdAt: iso(now - ago) }, touch }));

const ADA = "Ada Lovelace";
const GRACE = "Grace Hopper";
const CHANGES: Record<string, (now: number) => Change[]> = {
  env_staging: (now) =>
    history(now, [
      [12 * D, "Create Postgres", ADA, [["res_pg", "added", []]]],
      [11 * D, "More memory for Postgres", ADA, [["res_pg", "changed", ["/config/memoryLimit"]]]],
      [2 * D + H, "Add API", GRACE, [["res_api", "added", []]]],
      [2 * D, "Add Worker", GRACE, [["res_worker", "added", []]]],
      [28 * H, "Cache headers for the API", ADA, [["res_api", "changed", ["/variables/CACHE_SECONDS"]]]],
      [5 * H, "Four jobs at once", GRACE, [["res_worker", "changed", ["/variables/JOBS", "/config/cpuLimit"]]]],
      [50 * MIN, "More memory for the API", ADA, [["res_api", "changed", ["/config/memoryLimit"]]]],
    ]),
  env_prod: (now) =>
    history(now, [
      [20 * D, "Create Redis", ADA, [["res_redis", "added", []]]],
      [19 * D, "Add Web app", ADA, [["res_web", "added", []]]],
      [14 * D, "Add example.com", ADA, [["res_web", "changed", ["/config/domains"]]]],
      [9 * D, "Add the bucket Media", GRACE, [["bkt_media", "added", []]]],
      [6 * D + H, "Redis 7.4", ADA, [["res_redis", "changed", ["/source/image"]]]],
      [5 * D, "Keep pages for ten minutes", GRACE, [["res_web", "changed", ["/variables/CACHE_SECONDS"]]]],
      [4 * D, "Check /healthz", ADA, [["res_web", "changed", ["/config/healthcheckPath"]]]],
      [3 * D, "Two copies of Web app", ADA, [["res_web", "changed", ["/config/replicas"]]]],
      [2 * D, "Turn off debug output", GRACE, [["res_web", "changed", ["/variables/LOG_LEVEL"]]]],
      [26 * H, "Save Redis every minute", ADA, [["res_redis", "changed", ["/config/command"]]]],
      [5 * H, "Limit requests to 100 a minute", GRACE, [["res_web", "changed", ["/config/rateLimit"]]]],
      [70 * MIN, "More memory for Web app", ADA, [["res_web", "changed", ["/config/memoryLimit"]]]],
    ]),
};

const SCHEDULE: Schedule = { schedule: "hourly", resources: [], keepLast: 10, keepHourly: 24, keepDaily: 7, keepWeekly: 4, beforeDeploy: true, undoKeepMs: 7 * D, timeZone: "Europe/Rome" };

function point(envId: string, seq: number, at: number, revision: number, o: Partial<Point> & { of?: [id: string, name: string, bytes: number][] } = {}): Point {
  const { of = [], ...rest } = o;
  return {
    id: `tpt_${envId}_${seq}`, seq, projectId: "prj_example", environmentId: envId, at: iso(at), revision, reason: "schedule", name: "", kept: false, state: "done", spreadMs: 300, wide: false, missed: [], empty: [], stray: [],
    parts: of.map(([resourceId, name, bytes]) => ({ resourceId, name, volumeId: `vol_${resourceId}`, volumeName: `${name.toLowerCase()}-data`, driver: "btrfs", snapshotId: `snp_${seq}`, at: iso(at + 200), bytes })),
    ...rest,
  };
}

/** Hourly for a day, daily for a week, and those before deployments. */
function usualPoints(envId: string, now: number, changes: Change[], of: [string, string, number][]): Point[] {
  const hour = Math.floor(now / H) * H;
  const at = [...Array.from({ length: 24 }, (_, i) => hour - i * H), ...Array.from({ length: 6 }, (_, i) => hour - (i + 2) * D)];
  const revision = (t: number) => changes.findLast((c) => ms(c.entry.createdAt) <= t)?.entry.number ?? 1;
  const some = (n: number): [string, string, number][] => of.map(([id, name, b]) => [id, name, Math.round((b * (3 + (n % 5))) / 20)]);
  const list = at.filter((t) => t < now && t > ms(changes[0]!.entry.createdAt)).map((t, i) => point(envId, 100 - i, t, revision(t), { of: some(i) }));
  const more = [
    { ago: 5 * H + 4 * MIN, o: { reason: "manual" as const, name: "Before the big migration", kept: true, by: "usr_ada" } },
    // Once its build was done, right before it ran.
    envId === "env_prod" ? { ago: 2 * H, o: { reason: "deploy" as const, deploymentId: "dep_web_5" } } : { ago: 3 * H - 60 * S, o: { reason: "deploy" as const, deploymentId: "dep_api_2" } },
    { ago: 3 * D + 90 * MIN, o: { reason: "manual" as const, name: "Release 2.4", kept: true, by: "usr_ada" } },
  ].map(({ ago, o }, i) => point(envId, 200 + i, now - ago, revision(now - ago), { ...o, of: some(i) }));
  return [...list, ...more].sort((a, b) => ms(b.at) - ms(a.at));
}

function usual(envId: string, now: number, headResources: Resource[]): Past {
  const changes = CHANGES[envId]?.(now) ?? history(now, [[9 * D, "Create the project", ADA, []], [4 * D, "Add a schedule", ADA, []], [2 * D, "Add Bot", ADA, []]]);
  const data = headResources.filter((r) => r.kind !== "volume" && r.volumes.length > 0);
  const pg = envId === "env_staging" && data.some((r) => r.id === "res_pg");
  return {
    made: ms(changes[0]!.entry.createdAt),
    enabled: true,
    changes,
    points: data.length ? usualPoints(envId, now, changes, data.map((r) => [r.id, r.name, r.volumes[0]!.usedBytes || 40 * MB])) : [],
    runs: [],
    schedule: { ...SCHEDULE, schedule: data.length ? "hourly" : "" },
    paused: null,
    failed: null,
    windows: pg ? { res_pg: [{ from: now - 7 * D, to: now - 2 * D - 3 * H, live: false, chain: "chn_a" }, { from: now - 2 * D + 2 * H, to: now - 4 * S, live: true, chain: "chn_b" }] } : {},
    stays: headResources.filter((r) => r.kind === "bucket" || r.kind === "vm").map((r) => r.id),
    cannot: {},
    backups: {},
    deleted: [],
    idle: {},
    may: { canEdit: true, canGoBack: true, canCopy: true },
  };
}

const item = (id: string, name: string, at: number, state: Run["items"][number]["state"], source: Run["items"][number]["source"] = "point"): Run["items"][number] => ({ resourceId: id, name, kind: "database", engine: "", source, at: iso(at), state, copies: [] });
const service = (id: string, name: string, state: Run["services"][number]["state"], message?: string, deploymentId?: string): Run["services"][number] => ({ resourceId: id, name, state, message, deploymentId });

function aRun(now: number, at: number, o: Partial<Run>): Run {
  return {
    id: "tvl_scene", projectId: "prj_example", environmentId: "env_staging", intoEnvironmentId: "env_staging", intoName: "staging", mode: "back", what: "everything", at: iso(at), auto: true, state: "preparing", by: "usr_ada", byName: ADA, createdAt: iso(now - 42 * S), updatedAt: iso(now),
    items: [item("res_pg", "Postgres", at, "ready", "moment"), item("res_api", "API", at - 20 * MIN, "copying")], services: [service("res_pg", "Postgres", "waiting"), service("res_api", "API", "waiting"), service("res_worker", "Worker", "waiting")],
    notes: [], error: null, readyAt: null, readyUntil: null, downFrom: null, downTo: null, doneAt: null, undoUntil: null, keptUntil: null, ...o,
  };
}

const READY = (at: number) => [item("res_pg", "Postgres", at, "ready", "moment"), item("res_api", "API", at - 20 * MIN, "ready")];
const UP = [service("res_pg", "Postgres", "running"), service("res_api", "API", "running"), service("res_worker", "Worker", "running")];
const done = (now: number, at: number): Partial<Run> => ({ state: "done", items: READY(at), services: UP, downFrom: iso(now - 4 * MIN), downTo: iso(now - 4 * MIN + 41 * S), doneAt: iso(now - 3 * MIN), undoUntil: iso(now + 7 * D) });
const copied = (at: number) => ({ mode: "copy", state: "done", intoEnvironmentId: "env_prod", intoName: copyName("staging", at, localZone()) }) satisfies Partial<Run>;
const CRASHED = "It exited with code 1 right after it started.";
const LOGS = "Its deployment's logs say more. Then";
const WORKER = service("res_worker", "Worker", "failed", CRASHED, "dep_worker_2");
const AWAY = problem("machine_away", "It can't be undone now", "Kild can't reach the data from before: Postgres.", "Bring back the machine it is on, then undo it.");
const withRun = (o: (now: number, at: number) => Partial<Run>) => (p: Past, now: number) => void (p.runs = [aRun(now, now - 3 * H - 7 * MIN, o(now, now - 3 * H - 7 * MIN))]);

/** States that take a broken disk, a slow archive or a long wait. The texts are core/timetravel's. */
export const SCENES: Record<string, (p: Past, now: number, resources: Resource[]) => void> = {
  usual: () => undefined,
  /** Nothing was ever taken. */
  nothing: (p) => Object.assign(p, { points: [], windows: {}, schedule: { ...p.schedule, schedule: "", beforeDeploy: false } }),
  /** Its data can't be in a point. */
  cannot: (p, _, l) => Object.assign(p, { points: [], windows: {}, schedule: { ...p.schedule, schedule: "" }, cannot: Object.fromEntries(l.map((r) => [r.id, NO_SNAPSHOTS])) }),
  off: (p) => void (p.enabled = false),
  forbidden: (p) => void (p.broken = problem("forbidden", "Not allowed", "forbidden: you may not see this environment", "")),
  /** Somebody who may only look. */
  viewer: (p) => Object.assign(p, { may: { canEdit: false, canGoBack: false, canCopy: false } }),
  /** Nothing can be in a point, and there are backups: one a day. */
  backups: (p, now, l) => {
    SCENES.cannot!(p, now, l);
    const days = Array.from({ length: 7 }, (_, i) => Math.floor(now / D) * D + 3 * H - i * D).filter((t) => t < now);
    p.backups = Object.fromEntries(l.filter((r) => r.kind !== "volume" && r.volumes.length > 0).map((r) => [r.id, days]));
  },
  /** A plan with a bit of everything: a backup, what was deleted since, what did not run by then. */
  mixed: (p, now) =>
    Object.assign(p, {
      windows: {},
      cannot: { res_pg: NO_SNAPSHOTS },
      backups: { res_pg: [now - 9 * H, now - 33 * H] },
      deleted: [
        { resourceId: "res_old", name: "Search", kind: "service", engine: "", does: "comes_back" },
        { resourceId: "bkt_old", name: "Exports", kind: "bucket", engine: "", does: "empty", why: NO_FILES[0] },
        { resourceId: "res_nightly", name: "Nightly", kind: "service", engine: "", does: "comes_back", gone: now - 91 * MIN },
      ],
      idle: { res_worker: "It was paused by then, so it is not started. Resume it to run it." },
    }),
  /** Buckets and machines nobody marked yet. */
  blocked: (p) => void (p.stays = []),
  paused: (p) => void (p.paused = problem("disk_low", "No points are taken: the disk is nearly full", "8% of the disk is free, and points need 10%. Kild deletes the oldest points that nobody kept, one at a time, until there is room again.", "Free space on it, or lower the limit: kild config set timetravel.disk.min_free 5")),
  incomplete: (p) => {
    const why = "Its volume driver btrfs does not answer: connection refused.";
    p.failed = problem("point_incomplete", "The last point does not have everything", `API: ${why}`, "Fix that, or pick what a point has under Data in a point (timetravel.resources).");
    p.points.slice(0, 2).forEach((x) => (x.missed = [{ resourceId: "res_api", name: "API", why }]));
  },
  taking: (p, now) => void p.points.unshift(point("env_staging", 900, now - 3 * S, p.changes.length, { state: "taking", reason: "manual" })),
  /** A year of them. */
  many: (p, now) => {
    p.points = Array.from({ length: 366 }, (_, i) => point("env_staging", 366 - i, now - i * D - H, Math.max(1, p.changes.length - i), { of: [["res_pg", "Postgres", 60 * MB]], kept: i % 90 === 0, name: i % 90 === 0 ? `Quarter ${4 - i / 90}` : "" }));
    p.windows = {};
    p.made = now - 367 * D;
    p.changes[0]!.entry.createdAt = iso(p.made);
  },
  stale: (p) => void (p.stale = true),
  breaks: (p) => void (p.breaks = problem("copy_failed", "The copy of Postgres could not be made", "The archive ends 40 s before that moment: its last piece is damaged.", "Pick an earlier moment, or a point.")),
  preparing: withRun(() => ({})),
  ready: withRun((now, at) => ({ state: "ready", auto: false, items: READY(at), readyAt: iso(now), readyUntil: iso(now + D) })),
  switching: withRun((now, at) => ({ state: "switching", step: "start", items: READY(at), downFrom: iso(now - 12 * S), services: [service("res_pg", "Postgres", "running"), service("res_api", "API", "starting"), service("res_worker", "Worker", "stopped")] })),
  done: withRun(done),
  /** One service of a copy did not start: the rest runs. */
  partly: withRun((now, at) => ({
    ...copied(at), intoEnvironmentId: "env_staging", items: READY(at), doneAt: iso(now), services: [UP[0]!, UP[1]!, WORKER],
    notes: [`Its workflows wait until you let them go on: kild workflows resume-environment --env "${copied(at).intoName}"`, `Worker did not start. ${CRASHED} ${LOGS} deploy it there.`],
  })),
  /** One had never run by then: nothing starts it. */
  quiet: withRun((now, at) => ({ ...copied(at), items: READY(at), doneAt: iso(now), services: [UP[0]!, UP[1]!, service("res_worker", "Worker", "stopped")] })),
  /** In place all of it goes back then. */
  turned: withRun((now, at) => ({ ...done(now, at), state: "failed", undoUntil: null, keptUntil: iso(now + 7 * D), notStarted: WORKER, error: problem("not_started", "Worker did not start", CRASHED, `${LOGS} start again.`) })),
  /** An undo that was given up. */
  stuck: withRun((now, at) => ({ ...done(now, at), error: AWAY })),
  failed: withRun((now, at) => ({ state: "failed", items: [item("res_pg", "Postgres", at, "copying", "moment"), item("res_api", "API", at - 20 * MIN, "ready")], doneAt: iso(now), error: problem("prepare_timeout", "Preparing the copies took too long", "It was not done after 6 hours (timetravel.prepare.timeout). Nothing was changed.", "Raise the limit, or go back to a point: its copies are made in seconds.") })),
  undone: withRun((now, at) => ({ ...done(now, at), state: "undone", undoUntil: null, undoneBy: "usr_ada", keptUntil: iso(now + 7 * D) })),
  copied: withRun((now, at) => ({ ...copied(at), items: READY(at), services: UP, doneAt: iso(now) })),
  noundo: (p, now) => {
    SCENES.done!(p, now, []);
    p.noUndo = AWAY;
  },
  /** A copy that was made after going back: the undo stays beside its news. */
  both: (p, now) => {
    SCENES.done!(p, now, []);
    const at = now - 26 * H;
    p.runs.unshift(aRun(now, at, { ...copied(at), id: "tvl_later", items: READY(at), services: UP, createdAt: iso(now - 2 * MIN), doneAt: iso(now - MIN) }));
  },
};

export const mockTravel = (): TravelApi => demo().travel;
export const mockHistory = (): HistoryApi => demo().history;

let made: { server: MockServer; travel: TravelApi; history: HistoryApi } | null = null;
function demo() {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  if (made?.server !== server) made = { server, ...createDemo(server) };
  return made;
}

export function createDemo(server: MockServer): { travel: TravelApi; history: HistoryApi } {
  const holder = server.state as typeof server.state & { travel?: Record<string, Past> };
  const heads = (envId: string) => server.state.resources[envId] ?? [];
  const emit = (envId: string, kind: string, id: string, body?: unknown) => server.publish(`env.${envId}`, kind, id, body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) });
  const speed = () => Math.max(0.1, getSetting("ui.backups.mock_speed"));
  const wait = (n: number) => sleep(n / speed());

  /** The past of an environment; what was applied in the demo since it was read is in it too. */
  function past(envId: string): Past {
    const env = server.env(envId);
    const p = ((holder.travel ??= {})[envId] ??= usual(envId, Date.now(), heads(envId)));
    while (p.changes.length < env.headRevision) {
      const n = p.changes.length + 1;
      p.changes.push({ entry: { number: n, message: `Revision ${n}`, author: server.state.user.name, createdAt: iso(Date.now()) }, touch: [] });
    }
    return p;
  }

  async function call<T>(fn: () => T): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    await sleep(lo + Math.random() * Math.max(0, getSetting("ui.mock.latency_max") - lo));
    return clone(fn());
  }

  const stays = (p: Past, r: Resource) => r.config?.timeTravel === "stays" || p.stays.includes(r.id);
  function abilities(envId: string): Ability[] {
    const p = past(envId);
    return heads(envId).flatMap((r): Ability[] => {
      const none = r.kind === "bucket" ? NO_FILES : r.kind === "vm" ? NO_DISK : p.cannot[r.id];
      if (r.kind === "volume" || !(r.volumes.length || r.kind === "bucket" || r.kind === "vm")) return [];
      const windows = (p.windows[r.id] ?? []).map((w) => ({ chainId: w.chain, from: iso(w.from), to: iso(w.live ? Date.now() - 4 * S : w.to), live: w.live }));
      const backups = (p.backups[r.id] ?? []).map(iso);
      return [{ resourceId: r.id, name: r.name, kind: r.kind, engine: engineOf(r), way: windows.length ? "moment" : !none ? "points" : backups.length ? "backup" : "none", stays: stays(p, r), points: !none, why: none?.[0], fix: none?.[1], windows, gaps: [], backups }];
    });
  }

  const state = (envId: string): State => {
    const p = past(envId);
    if (p.broken) throw new ApiError(403, p.broken.what, p.broken.why, p.broken.code);
    const next = Math.ceil(Date.now() / H) * H;
    return { environmentId: envId, read: Date.now(), ...p.may, enabled: p.enabled, abilities: abilities(envId), points: p.points, usedBytes: p.points.reduce((n, x) => n + x.parts.reduce((m, y) => m + (y.bytes ?? 0), 0), 0), runs: p.runs, schedule: p.schedule, nextAt: p.schedule.schedule && !p.paused ? iso(next) : null, paused: p.paused, failed: p.failed };
  };

  const revisionAt = (p: Past, t: number) => p.changes.findLast((c) => ms(c.entry.createdAt) <= t)?.entry.number ?? 0;
  const between = (p: Past, from: number, to: number): DocumentDiff => {
    const [lo, hi] = [Math.min(from, to), Math.max(from, to)];
    const by = new Map<string, ResourceDiff>();
    for (const c of p.changes.slice(lo, hi))
      for (const [id, change, paths] of c.touch) {
        const r = Object.values(server.state.resources).flat().find((x) => x.id === id);
        const old = by.get(id);
        by.set(id, { id, name: r?.name ?? id, kind: r?.kind ?? "service", change: old?.change === "added" ? "added" : change, fields: [...(old?.fields ?? []), ...paths.map((path) => ({ path, before: null, after: null }))] });
      }
    return { resources: [...by.values()] };
  };

  function plan(envId: string, ask: Ask): Plan {
    const p = past(envId);
    const now = Date.now();
    const pt = ask.point ? p.points.find((x) => x.id === ask.point) : undefined;
    if (ask.point && !pt) throw refuse(404, problem("point_gone", "That point does not exist", "It was deleted, or it belongs to another environment.", "Look at the points there are: kild environment travel list"));
    const at = pt ? ms(pt.at) : ms(ask.at!);
    if (at > now) throw refuse(422, problem("moment_ahead", "That moment has not come yet", `It is ${rfc(at)}, and now is ${rfc(now)}.`, "Pick a moment in the past."));
    if (at < p.made) throw refuse(422, problem("moment_too_early", "The environment did not exist then", `${server.env(envId).name} was made on ${rfc(p.made)}.`, "Pick a later moment."));
    const then = revisionAt(p, at);
    const added = new Set(p.changes.slice(then).flatMap((c) => c.touch.filter((t) => t[1] === "added").map((t) => t[0])));
    const all = ask.what !== "data";
    const points = p.points.filter((x) => x.state === "done");
    const rows = heads(envId).filter((r) => r.kind !== "volume").map((r): Row => {
      const a = abilities(envId).find((x) => x.resourceId === r.id);
      const base = { resourceId: r.id, name: r.name, kind: r.kind, engine: engineOf(r), notes: [], volumes: r.volumes.map((v) => v.name) } satisfies Partial<Row>;
      if (a?.stays) return { ...base, does: "stays", inCopy: "empty" };
      if (all && added.has(r.id)) return { ...base, does: "removed", inCopy: "absent", why: "It did not exist then." };
      if (all && p.idle[r.id]) return { ...base, does: "settings", inCopy: "settings", runs: "then", starts: "paused", inCopyStarts: "paused", notes: [p.idle[r.id]!] };
      if (!a) return { ...base, does: "settings", inCopy: "settings", runs: all && r.kind === "service" && then < p.changes.length ? "then" : "same", commitSha: all && r.kind === "service" ? "3f9a1c27be" : undefined, starts: "running", inCopyStarts: "running" };
      if (a.way === "none") return { ...base, does: "blocked", inCopy: "empty", why: a.why, fix: a.fix };
      const has = points.filter((x) => x.parts.some((y) => y.resourceId === r.id));
      const before = has.find((x) => ms(x.at) <= at);
      const after = has.findLast((x) => ms(x.at) > at);
      const inside = p.windows[r.id]?.some((w) => at >= w.from && (at <= w.to || w.live));
      const runs = all ? ("same" as const) : undefined;
      const saved = p.backups[r.id]?.find((t) => t <= at);
      if (saved) return { ...base, does: "returns", inCopy: "returns", source: "backup", at: iso(saved), runs, starts: "running", inCopyStarts: "running" };
      if (inside) return { ...base, does: "returns", inCopy: "returns", source: "moment", at: iso(at), runs, starts: "running", inCopyStarts: "running" };
      if (before) return { ...base, does: "returns", inCopy: "returns", source: "point", pointId: before.id, at: before.at, runs, starts: "running", inCopyStarts: "running" };
      return { ...base, does: "blocked", inCopy: "empty", why: `There is no data of it from then or before.${after ? ` The first data Kild can use is from ${after.at}.` : ""}`, fix: "Pick a later moment.", after: after?.at };
    });
    for (const { does, why, gone = Infinity, ...x } of p.deleted) {
      const out = { ...x, does: "left_out", inCopy: "absent" } as const;
      const ago = Math.floor((at - gone) / MIN);
      if (gone > at) {
        if (!all) rows.push({ ...out, why: "It was deleted since, and the settings of now stay." });
        else if (does === "comes_back") rows.push({ ...x, does, inCopy: "returns", source: "point", at: points.find((y) => ms(y.at) <= at)?.at, volumes: ["index"], starts: "running", inCopyStarts: "running" });
        else rows.push({ ...x, does, inCopy: "empty", why });
      } else if (all && at - gone < H) rows.push({ ...out, why: `It was deleted ${ago ? `${ago} minute${ago === 1 ? "" : "s"}` : "right"} before that.`, before: iso(gone - S) });
    }
    const blocked = rows.filter((r) => r.does === "blocked").map((r) => ({ resourceId: r.resourceId, name: r.name, code: "no_data", why: r.why!, fix: r.fix! }));
    const copy = all ? [...blocked] : [{ code: "only_everything", why: "A copy has the settings and the data of then.", fix: "Ask for everything." }];
    const needs = rows.filter((r) => r.does === "returns");
    const same = needs.length > 1 && new Set(needs.map((r) => r.at)).size > 1 ? (points.find((x) => ms(x.at) <= at && needs.every((r) => x.parts.some((y) => y.resourceId === r.resourceId)))?.at ?? null) : null;
    return {
      environmentId: envId, at: iso(at), what: ask.what, token: `${then}.${p.changes.length}.${rows.map((r) => r.does[0]).join("")}`, pointId: pt?.id, same, revision: then, revisionAt: p.changes[then - 1]!.entry.createdAt, head: p.changes.length, rows,
      back: { ok: !blocked.length, problems: blocked }, copy: { ok: !copy.length, problems: copy }, copyNotes: all ? ["Its workflows wait until you let them go on, so that nothing is done twice."] : [], rotated: all && then < p.changes.length - 3 ? ["API_KEY"] : [], undoKeepMs: p.schedule.undoKeepMs,
    };
  }

  // ---- runs ----

  const find = (id: string): { p: Past; r: Run } => {
    for (const p of Object.values(holder.travel ?? {})) {
      const r = p.runs.find((x) => x.id === id);
      if (r) return { p, r };
    }
    throw refuse(404, problem("run_gone", "That run does not exist", "Its id is wrong, or its project was deleted.", "Look at the runs there are: kild environment travel list"));
  };
  const tellRun = (r: Run, patch: Partial<Run> = {}) => {
    Object.assign(r, patch, { updatedAt: iso(Date.now()) });
    server.persist();
    emit(r.environmentId, "timetravel.run", r.id, r);
  };
  const gone = (r: Run) => mockServer() !== server || !holder.travel || !Object.values(holder.travel).some((p) => p.runs.includes(r));

  async function services(r: Run, to: Run["services"][number]["state"][]) {
    for (const s of to[0] === "stopped" ? [...r.services].reverse() : r.services)
      for (const x of to) {
        if (gone(r)) return;
        s.state = x;
        tellRun(r);
        await wait(700);
      }
  }

  /** Everything stops, switches and starts again; then runs. */
  async function turn(p: Past, r: Run, message: string) {
    tellRun(r, { step: "stop", downFrom: iso(Date.now()), downTo: null });
    await services(r, ["stopped"]);
    tellRun(r, { step: "point" });
    const pt = point(r.environmentId, Date.now(), Date.now(), p.changes.length, { id: server.newId("tpt"), reason: r.state === "undoing" ? "undo" : "switch", run: r.id, of: r.items.map((i) => [i.resourceId, i.name, 20 * MB]) });
    p.points.unshift(pt);
    emit(r.environmentId, "timetravel.point", pt.id, pt);
    await wait(700);
    tellRun(r, { step: "apply" });
    server.env(r.environmentId).headRevision++;
    past(r.environmentId).changes.at(-1)!.entry.message = message;
    emit(r.environmentId, "revision.created", String(p.changes.length), { number: p.changes.length });
    await wait(500);
    tellRun(r, { step: "start" });
    await services(r, ["starting", "running"]);
  }

  async function go(p: Past, r: Run) {
    for (const i of r.items) {
      for (const s of ["copying", "checking"] as const) {
        if (gone(r) || r.state !== "preparing") return;
        i.state = s;
        tellRun(r);
        await wait(1100);
      }
      if (r.state !== "preparing") return;
      if (p.breaks) {
        i.state = "failed";
        i.message = p.breaks.why;
        return tellRun(r, { state: "failed", error: p.breaks, doneAt: iso(Date.now()) });
      }
      i.state = "ready";
      tellRun(r);
    }
    if (!r.auto) return tellRun(r, { state: "ready", readyAt: iso(Date.now()), readyUntil: iso(Date.now() + D) });
    await finish(p, r);
  }

  async function finish(p: Past, r: Run) {
    tellRun(r, { state: "switching", readyAt: r.readyAt ?? iso(Date.now()) });
    if (r.mode === "copy") {
      await services(r, ["starting", "running"]);
      copyEnv(r);
      return tellRun(r, { state: "done", doneAt: iso(Date.now()) });
    }
    await turn(p, r, `Back to ${r.at.slice(0, 16).replace("T", " ")} UTC`);
    tellRun(r, { state: "done", step: undefined, downTo: iso(Date.now()), doneAt: iso(Date.now()), undoUntil: iso(Date.now() + p.schedule.undoKeepMs) });
  }

  function copyEnv(r: Run) {
    const ids = new Map(heads(r.environmentId).map((x) => [x.id, `${x.id}_${r.id.slice(-4)}`]));
    server.state.environments.push({ id: r.intoEnvironmentId, projectId: r.projectId, name: r.intoName, protected: false, headRevision: 1 });
    server.state.resources[r.intoEnvironmentId] = clone(heads(r.environmentId)).map((x) => Object.assign(x, { id: ids.get(x.id)!, environmentId: r.intoEnvironmentId, volumes: x.volumes.map((v) => ({ ...v, id: ids.get(v.id) ?? v.id })), url: undefined, status: x.status && { state: "active" as const, since: iso(Date.now()) } }));
    server.persist();
  }

  const since = (p: Past, r: Run): Since | null => {
    if (r.state !== "done" || r.mode !== "back") return null;
    const later = p.changes.filter((c) => ms(c.entry.createdAt) > ms(r.doneAt!) + S);
    const touched = (is: (how: ResourceDiff["change"]) => boolean) => new Set(later.flatMap((c) => c.touch.filter((t) => is(t[1])).map((t) => heads(r.environmentId).find((x) => x.id === t[0])?.name ?? "")).filter(Boolean));
    const added = touched((how) => how === "added");
    const stays = heads(r.environmentId).filter((x) => x.config?.timeTravel === "stays" && r.services.some((s) => s.resourceId === x.id));
    return { revisions: later.length, resources: [...touched(() => true)].filter((n) => !added.has(n)), added: [...added], stays: stays.map((x) => x.name), drops: stays.filter((x) => r.items.some((i) => i.resourceId === x.id)).map((x) => x.name), undoKeepMs: p.schedule.undoKeepMs, problem: p.noUndo ?? null };
  };

  /** Whose data a point has. */
  const inPoint = (envId: string) => abilities(envId).filter((a) => a.points && !past(envId).schedule.resources.includes(`-${a.resourceId}`));
  async function takes(envId: string, o: Partial<Point>): Promise<Point> {
    const p = past(envId);
    const has = inPoint(envId);
    const pt = point(envId, Date.now(), Date.now(), p.changes.length, { id: server.newId("tpt"), state: "taking", ...o });
    p.points.unshift(pt);
    emit(envId, "timetravel.point", pt.id, pt);
    await wait(900);
    Object.assign(pt, { state: "done", parts: point(envId, pt.seq, ms(pt.at), pt.revision, { of: has.map((a) => [a.resourceId, a.name, 12 * MB]) }).parts });
    server.persist();
    emit(envId, "timetravel.point", pt.id, pt);
    return pt;
  }

  const hooks = typeof window === "undefined" ? undefined : window.__kildMock; // oxlint-disable-line no-underscore-dangle -- the documented dev hook name
  if (hooks)
    hooks.travel = (scene, envId = "env_staging") => {
      const make = SCENES[scene];
      if (!make) throw new Error(`No such scene. There are: ${Object.keys(SCENES).join(", ")}`);
      const p = usual(envId, Date.now(), heads(envId));
      make(p, Date.now(), heads(envId));
      (holder.travel ??= {})[envId] = p;
      server.persist();
      void queryClient.resetQueries({ predicate: (q) => String(q.queryKey[0]).startsWith("time-travel") });
    };

  const travel: TravelApi = {
    state: (envId) => call(() => state(envId)),
    runs: (envId) => call(() => past(envId).runs),
    deployed: (envId) => call(() => server.state.deployments.filter((d) => d.environmentId === envId).map((d) => ({ id: d.id, resourceId: d.resourceId, revision: d.revision, state: d.state, step: d.step, createdAt: d.createdAt, deployStartedAt: d.buildFinishedAt, title: d.title }))),
    set: (envId, { confirmDelete, ...body }) =>
      call(() => {
        const p = past(envId);
        const next = { ...p.schedule, ...body };
        const keeps = next.keepLast + next.keepHourly + next.keepDaily + next.keepWeekly;
        const over = p.points.filter((x) => !x.kept && x.state === "done").slice(keeps);
        if (over.length && keeps < p.schedule.keepLast + p.schedule.keepHourly + p.schedule.keepDaily + p.schedule.keepWeekly && !confirmDelete)
          throw new ApiError(428, DELETES, `${over.length} points in time go with it, for good. Repeat the request with confirmDelete: true to do it.`, "confirmation_required");
        const first = next.schedule && !p.schedule.schedule && !p.points.some((x) => x.reason === "schedule");
        p.schedule = next;
        if (confirmDelete) p.points = p.points.filter((x) => !over.includes(x));
        if (first && inPoint(envId).length) void takes(envId, { reason: "schedule" });
        server.persist();
        return state(envId);
      }),
    async take(envId, { name = "", keep = true }) {
      if (!inPoint(envId).length) throw refuse(409, problem("nothing_to_keep", "There is nothing to take a point of", "No service, database or key-value store in it has data yet.", "The history of the environment's settings goes back without points. A point needs data that is on volumes with snapshots (btrfs, ZFS) or in a key-value store."));
      return clone(await takes(envId, { reason: "manual", name, kept: keep, by: server.state.user.id }));
    },
    update: (envId, id, patch) =>
      call(() => {
        const p = past(envId);
        const pt = p.points.find((x) => x.id === id)!;
        const { keepLast, keepHourly, keepDaily, keepWeekly } = p.schedule;
        const goes = patch.keep === false && p.points.filter((x) => !x.kept && x.state === "done" && ms(x.at) > ms(pt.at)).length >= (keepLast + keepHourly + keepDaily + keepWeekly || Infinity);
        if (goes && !patch.confirmDelete) throw new ApiError(428, DELETES, 'The schedule has no room for this point, and deletes it at once. That can\'t be undone. Repeat the request with "confirmDelete": true to confirm.', "confirmation_required");
        Object.assign(pt, { name: patch.name ?? pt.name, kept: patch.keep ?? pt.kept });
        emit(envId, "timetravel.point", pt.id, pt);
        if (goes) {
          p.points = p.points.filter((x) => x !== pt);
          setTimeout(() => emit(envId, "timetravel.point.deleted", id), 300);
        }
        return pt;
      }),
    remove: (envId, id) =>
      call(() => {
        const p = past(envId);
        if (p.runs.some((r) => (openRun(r) || r.undoUntil) && r.items.some((i) => i.pointId === id))) throw refuse(409, problem("point_in_use", "A run needs that point", "The environment is going back to it, or went back and can still be undone.", "Wait until that is over, or end it: kild environment travel list"));
        p.points = p.points.filter((x) => x.id !== id);
        emit(envId, "timetravel.point.deleted", id);
      }),
    plan: (envId, ask) => call(() => plan(envId, ask)),
    start: (envId, body) =>
      call(() => {
        const p = past(envId);
        const env = server.env(envId);
        const now = plan(envId, body);
        if (p.stale || now.token !== body.token) {
          p.stale = false;
          throw refuse(409, problem("plan_stale", "The plan changed since you looked at it", "The environment, its points or its backups are not what they were.", "Look at the plan again, then start."));
        }
        const other = p.runs.find(openRun);
        if (other) throw refuse(409, problem("time_travel_running", `${env.name} is travelling in time`, other.mode === "copy" ? `A copy of it as it was at ${rfc(ms(other.at))} is being made.` : `It is going back to ${rfc(ms(other.at))}.`, `Wait until it is done, or end it: kild environment travel stop ${other.id}`));
        const name = body.name ?? "";
        if (body.mode === "copy" && server.state.environments.some((e) => e.projectId === env.projectId && e.name === name)) throw refuse(409, problem("name_taken", "That name is taken", `This project already has an environment named “${name}”.`, "Pick another name."));
        const t = Date.now();
        const r: Run = {
          ...aRun(t, ms(now.at), {}),
          id: server.newId("tvl"), by: server.state.user.id, byName: server.state.user.name, projectId: env.projectId, environmentId: envId, mode: body.mode, what: body.what, auto: body.auto ?? true, intoName: body.mode === "copy" ? name : env.name, intoEnvironmentId: body.mode === "copy" ? server.newId("env") : envId, createdAt: iso(t), updatedAt: iso(t),
          items: now.rows.filter((x) => x.does === "returns").map((x) => ({ resourceId: x.resourceId, name: x.name, kind: x.kind, engine: x.engine, source: x.source ?? "none", at: x.at ?? null, pointId: x.pointId, state: "waiting", copies: [] })),
          services: now.rows.filter((x) => x.kind !== "bucket" && x.kind !== "vm" && x.does !== "removed" && x.does !== "left_out").map((x) => service(x.resourceId, x.name, "waiting")),
          removes: body.mode === "copy" ? [] : now.rows.filter((x) => x.does === "removed").map((x) => ({ resourceId: x.resourceId, name: x.name, data: holds(x) })),
        };
        p.runs.unshift(r);
        tellRun(r);
        void go(p, r);
        return r;
      }),
    run: (id) => call(() => ({ run: find(id).r, since: since(find(id).p, find(id).r) })),
    switch: (id) =>
      call(() => {
        const { p, r } = find(id);
        void finish(p, r);
        return r;
      }),
    abort: (id) =>
      call(() => {
        const { r } = find(id);
        if (r.state !== "preparing" && r.state !== "ready") throw refuse(409, problem("too_late", "It can't be stopped any more", `It is ${r.state}.`, "When it is done, undo it: kild environment travel undo"));
        tellRun(r, { state: "aborted", doneAt: iso(Date.now()) });
        return r;
      }),
    undo: (id) =>
      call(() => {
        const { p, r } = find(id);
        if (p.noUndo) throw refuse(409, p.noUndo);
        tellRun(r, { state: "undoing" });
        void turn(p, r, "Undo going back").then(() => tellRun(r, { state: "undone", step: undefined, downTo: iso(Date.now()), undoUntil: null, undoneBy: server.state.user.id, keptUntil: iso(Date.now() + p.schedule.undoKeepMs) }));
        return r;
      }),
  };

  const history: HistoryApi = {
    history: (envId) => call(() => ({ items: past(envId).changes.map((c, i, l) => ({ ...c.entry, head: i === l.length - 1 })).reverse(), head: past(envId).changes.length })),
    point: (envId, n) =>
      call((): HistoryPoint => {
        const p = past(envId);
        const c = p.changes[n - 1];
        if (!c) throw new ApiError(404, "Revision not found", `This environment has no revision ${n}.`, "not_found");
        const later = p.changes.slice(n);
        const absent = new Set(later.flatMap((x) => x.touch.filter((t) => t[1] === "added").map((t) => t[0])));
        const there = heads(envId).filter((r) => !absent.has(r.id));
        const changed = (id: string, v: string): VarMark => (later.some((x) => x.touch.some((t) => t[0] === id && t[2].includes(`/variables/${v}`))) ? "changed" : "same");
        const ran = there.flatMap((r) => server.state.deployments.filter((d) => d.resourceId === r.id && d.createdAt <= (later[0]?.entry.createdAt ?? "9")).slice(0, 1));
        return {
          revision: { ...c.entry, head: n === p.changes.length },
          document: { resources: Object.fromEntries(there.map((r) => [r.id, { kind: r.kind, name: r.name }])) },
          marks: Object.fromEntries(there.flatMap((r) => (server.state.variables[r.id]?.length ? [[r.id, Object.fromEntries(server.state.variables[r.id]!.filter((v) => !v.platform).map((v) => [v.name, changed(r.id, v.name)]))]] : []))),
          positions: {},
          deployments: Object.fromEntries(ran.map((d) => [d.resourceId, { id: d.id, resourceId: d.resourceId, revision: Math.min(n, Math.max(1, d.revision)), state: d.state, createdAt: d.createdAt }])),
          diff: between(p, n, p.changes.length),
        };
      }),
    compare: (envId, from, to = 0) => call(() => between(past(envId), from, to || past(envId).changes.length)),
    restorePlan: (envId, n) =>
      call(() => {
        const p = past(envId);
        const diff = between(p, n, p.changes.length);
        return { revision: n, diff, removes: diff.resources.filter((d) => d.change === "added").map((d) => d.name), swapped: [], empty: [] };
      }),
    restore: () => Promise.reject(new ApiError(501, "Not in the demo backend", "Restoring settings needs a real Kild server. Run `kild server` and open its address instead of ?mock=1.", "not_in_mock")),
  };
  return { travel, history };
}
