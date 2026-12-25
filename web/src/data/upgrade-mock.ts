// The in-browser backend of the guided Postgres upgrade (?mock=1), faithful to
// core/pgupgrade: a job that ticks through its steps and says so with
// restore.updated events, and a state that is worked out from its records.
//
// Try the other paths with the tag of the new image: "18-missing" lacks an
// extension (pgvector's image has it), "18-full" does not fit on the disk,
// "18-differs" copies one table wrong, "18-stale" is out of date at once,
// "18-slow" takes longer than on the copy until it gives up, "18-broken" does
// not start after the switch and is undone, "18-harm" does not come back
// either, "18-restarted" can't tell what was written since, "18-warns" is
// checked with warnings. window.__kildMock.upgrade("ha") and ("forbidden")
// refuse every upgrade.
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { dk } from "./queries";
import { pgMajor, span, type Compared, type Finding, type UpgradeApi, type UpgradeMethod, type UpgradePlan, type UpgradeRun, type UpgradeState } from "./upgrade-logic";

const GB = 2 ** 30;
const WINDOW = 7 * 24 * 3_600_000; // pgupgrade.revert.window
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (ms = Date.now()) => new Date(ms).toISOString();

let instance: UpgradeApi | null = null;
export function mockUpgrade(): UpgradeApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockUpgrade(server));
}

const COMPARED: Compared = { databases: 2, tables: 42, rows: 1_240_318, sequences: 18, extensions: 5, hashed: 40, differences: [] };
const TEXT: Finding = { code: "text_sorts_differently", level: "info", what: "Indexes on text are built again", why: "The new image sorts text with another library (glibc 2.36 to glibc 2.41), and an index in the old order would miss rows. That is why this takes longer than the size alone suggests.", items: [] };
const MISSING = (major: number): Finding => ({
  code: "extensions_missing",
  level: "block",
  what: "The new image lacks extensions this database uses",
  why: "Tables and functions that need them could not be created.",
  fix: `Choose an image that has all of them: vector is in pgvector/pgvector:pg${major}. Or drop what you don't use, in app: DROP EXTENSION "vector";`,
  items: ["vector"],
});
const FULL: Finding = {
  code: "disk_full",
  level: "block",
  what: "There is not enough free disk space",
  why: "The database is 1.4 GB. The upgrade works on a copy and needs up to 3.3 GB next to it, and 1.1 GB is free.",
  fix: "Free space on the machine (kild backup list shows old backups; kild images prune removes unused images), or make its disk larger. Then check again.",
  items: [],
};

const WARNINGS: Finding[] = [
  { code: "replicas", level: "warn", what: "Replicas have to be made again", why: "A replica can't follow its primary to a new major version.", fix: "After the upgrade, create each replica again from the new server.", items: ["replica_eu_central_1_reporting_and_analytics_readonly", "replica_1"] },
  { code: "subscriptions", level: "warn", what: "Subscriptions come back switched off", why: "Otherwise the rehearsal would take changes that belong to the live database.", fix: 'After the upgrade, switch each on in its database: ALTER SUBSCRIPTION "orders_from_the_warehouse" ENABLE;', items: ["orders_from_the_warehouse in app"] },
];

type Trouble = NonNullable<UpgradeRun["error"]>;
class Stopped extends Error {}
/** What a step of the job ends with. */
class Bad extends Error {
  problem: Trouble;
  constructor(problem: Trouble) {
    super(problem.what);
    this.problem = problem;
  }
}

export function createMockUpgrade(server: MockServer, opts: { latency?: number; step?: number; limit?: number } = {}): UpgradeApi {
  const latency = opts.latency ?? 160;
  const step = opts.step ?? 2600;
  const limit = opts.limit ?? step * 12; // pgupgrade.writes_stop_limit
  const runs: Record<string, UpgradeRun[]> = {}; // newest first
  const logs: Record<string, string[]> = {};
  const wantStop = new Set<string>();
  let refusal: "ha" | "forbidden" | undefined;
  const hooks = typeof window === "undefined" ? undefined : window.__kildMock;
  if (hooks)
    hooks.upgrade = (r, id = "res_pg") => {
      refusal = r;
      void queryClient.invalidateQueries({ queryKey: dk.all(id) });
    };
  const no = (status: number, code: string, title: string, detail: string) => new ApiError(status, title, detail, code);

  const of = (id: string) => (runs[id] ??= []);
  const image = (id: string) => server.headResource(id)?.source?.image ?? server.findResource(id).resource.source?.image ?? "";
  const hint = (r: UpgradeRun) => /^\d+-(\w+)$/.exec((r.mode === "revert" ? r.fromImage : r.toImage).split(":")[1] ?? "")?.[1] ?? "";
  const say = (r: UpgradeRun, line: string) => (logs[r.id] ??= []).push(`${iso().slice(0, 19).replace("T", " ")}  ${line}`);

  function state(id: string, writes = false): UpgradeState {
    const { envId, resource } = server.findResource(id);
    const l = of(id);
    const run = l.find((r) => r.mode === "run") ?? null;
    const revert = l.find((r) => r.mode !== "rehearsal")?.mode === "revert" ? l.find((r) => r.mode === "revert")! : null;
    const n = l[0];
    let phase: UpgradeState["phase"] = "idle";
    if (n?.state === "running") phase = n.mode === "rehearsal" ? "rehearsing" : n.mode === "revert" ? "reverting" : n.steps.at(-1)!.state === "running" && !n.undoing ? "switching" : "running";
    else if (n?.state === "failed") phase = "failed";
    else if (n?.mode === "rehearsal" && n.state === "done") phase = hint(n) === "stale" ? "stale" : "rehearsed";
    else if (run?.canRevert) phase = "upgraded";
    const up = !!resource.status && refusal !== "ha";
    const since = run?.endedAt ? Date.now() - Date.parse(run.endedAt) : 0;
    return clone({
      resourceId: id,
      environmentId: envId,
      name: resource.name,
      image: image(id),
      major: pgMajor(image(id)),
      supported: up,
      reason: up ? undefined : refusal === "ha" ? "This database has several servers. They have to run the same major version, and upgrading one of them would stop the others from following it (postgres-1, postgres-2, postgres-3). Make it a single Postgres first (Data, Availability, or kild db ha <name> --revert), upgrade that, then make it highly available again." : `${resource.name} is not running. The upgrade asks the running database what is in it. Start it (deploy it, or resume it), then try again.`,
      phase,
      rehearsal: l.find((r) => r.mode === "rehearsal") ?? null,
      run,
      revert,
      writes: writes && run?.canRevert ? (hint(run) === "restarted" ? { known: false, rows: 0 } : { known: true, rows: since < 20_000 ? 0 : Math.round(since / 90) }) : null,
      revertWindowMs: WINDOW,
      stopLimitMs: limit,
    });
  }

  function plan(id: string, img: string | undefined, method?: UpgradeMethod): UpgradePlan {
    const from = pgMajor(image(id));
    const to = pgMajor(img ?? "");
    if (!img) throw no(422, "invalid", "That isn't an image reference", "Write it as repository:tag, like postgres:18.");
    if (to && to < from) throw no(422, "pg_downgrade", `Postgres ${from} can't go back to ${to}`, "An older version does not read the data of a newer one. Use Go back if you upgraded here a short while ago, or copy the data with pg_dump into an empty database of that version.");
    if (to === from) throw no(422, "same_version", `${img} is Postgres ${to} too`, "Within a major version the data stays as it is, so there is nothing to upgrade. Change the image and deploy: Settings, Image.");
    return { image: img, fromMajor: from, toMajor: to, method: method ?? "dump", skipLimitMs: 6 * 3_600_000, why: method ? "You chose it." : "Everything is written again, so the new files are clean.", sizeBytes: 1.4 * GB, needBytes: 3.3 * GB, freeBytes: img.endsWith("-full") ? 1.1 * GB : 291 * GB, findings: img.endsWith("-full") ? [FULL, ...WARNINGS] : img.endsWith("-warns") ? [...WARNINGS, TEXT] : [] };
  }

  const changed = (id: string, r: UpgradeRun, kind = "restore.updated") => {
    const wire = { id: r.id, purpose: "upgrade", targetResourceId: id, state: r.state === "running" ? "restoring" : r.state !== "done" ? "failed" : r.mode === "rehearsal" ? "done" : "swapped" };
    server.publish(`env.${server.findResource(id).envId}`, kind, r.id, { case: "json", value: jsonBytes(wire) }, false);
  };

  function add(id: string, mode: UpgradeRun["mode"], toImage: string, more: Partial<UpgradeRun> = {}) {
    if (of(id)[0]?.state === "running") throw no(409, "upgrade_running", "This database is being upgraded already", "Wait for it, or stop it.");
    const names = mode === "rehearsal" ? ["check", "copy", "upgrade", "compare"] : mode === "run" ? ["check", "copy", "upgrade", "compare", "switch"] : ["check", "save", "switch"];
    const r: UpgradeRun = {
      id: server.newId("rst"),
      mode,
      state: "running",
      fromImage: image(id),
      toImage,
      fromMajor: pgMajor(image(id)),
      toMajor: pgMajor(toImage),
      steps: names.map((name) => ({ name, state: "pending", startedAt: null, finishedAt: null, message: "" })),
      startedAt: iso(),
      endedAt: null,
      writesStoppedAt: null,
      writesResumedAt: null,
      estimateMs: 0,
      estimateMaxMs: 0,
      sizeBytes: 1.4 * GB,
      findings: [],
      compared: null,
      error: null,
      noHarm: false,
      undoing: false,
      keptUntil: null,
      canRevert: false,
      ...more,
    };
    of(id).unshift(r);
    changed(id, r, "restore.created");
    return r;
  }

  const setImage = (id: string, img: string) => {
    const head = server.headResource(id);
    if (head) server.mutateEnv(head.environmentId, () => void (head.source = { ...head.source, image: img }));
  };

  /** Runs one step: starts it, says what it does, waits, and ends it. */
  async function tick(id: string, r: UpgradeRun, name: string, during: string, after: string, ms = step) {
    const s = r.steps.find((x) => x.name === name)!;
    Object.assign(s, { state: "running", startedAt: iso(), message: during });
    say(r, during);
    changed(id, r);
    for (const end = Date.now() + ms; Date.now() < end; await sleep(Math.min(100, ms))) {
      if (wantStop.delete(r.id)) throw new Stopped();
      if (r.mode === "run" && r.writesStoppedAt && Date.now() - Date.parse(r.writesStoppedAt) > limit)
        throw new Bad({ code: "stopped_too_long", what: "It took much longer than the rehearsal", why: `The database had been stopped for ${span(limit)}.`, fix: "Rehearse again for a new estimate, at a time when the machine has less to do, or raise pgupgrade.writes_stop_limit." });
    }
    Object.assign(s, { state: "done", finishedAt: iso(), message: after });
    changed(id, r);
  }

  const fail = (r: UpgradeRun, error: Trouble) => {
    const s = r.steps.find((x) => x.state === "running");
    if (s) Object.assign(s, { state: "failed", finishedAt: iso(), message: error.what });
    r.error = error;
    say(r, `${error.what}. ${error.why}`);
  };

  async function job(id: string, r: UpgradeRun) {
    const h = hint(r);
    try {
      if (r.mode === "revert") {
        await tick(id, r, "check", "Looking at the old volume", `${r.toMajor} can start on it`);
        if (r.steps[1]!.state !== "skipped") {
          await tick(id, r, "save", "Saving the newer data", "Saved, 228 MB");
          r.backupId = server.newId("bak");
        }
        r.writesStoppedAt = iso();
      } else {
        await tick(id, r, "check", `Trying out ${r.toImage}`, "Nothing in the way");
        r.findings = [TEXT];
        if (h === "missing") {
          const f = MISSING(r.toMajor);
          r.findings.push(f);
          r.steps[0]!.state = "running";
          throw new Bad({ code: f.code, what: f.what, why: `${f.why} (vector)`, fix: f.fix ?? "" });
        }
        if (r.mode === "run") r.writesStoppedAt = iso();
        await tick(id, r, "copy", "Copying the data, 1.4 GB", "1.4 GB copied");
        await tick(id, r, "upgrade", "Restoring app (1 of 2, 1.4 GB)", "2 databases moved", r.mode === "run" && h === "slow" ? step * 14 : step);
        const s = r.steps.find((x) => x.name === "compare")!;
        await tick(id, r, "compare", "Counting and adding up app (1 of 2)", "All the same");
        r.compared = h === "differs" ? { ...COMPARED, differences: ["the rows of public.orders in app: 18230 and 18229"] } : COMPARED;
        if (h === "differs") {
          s.state = "running";
          throw new Bad({ code: "compare_failed", what: "The upgraded copy is not the same", why: "Differences: 1. First: the rows of public.orders in app: 18230 and 18229.", fix: "Try pg_upgrade as the method. The log lists everything that differs." });
        }
      }
      if (r.mode === "rehearsal") Object.assign(r, { estimateMs: step * 4, estimateMaxMs: step * 6 });
      else {
        const start = `Starting Postgres ${r.toMajor}`;
        await tick(id, r, "switch", start, `Postgres ${r.toMajor} serves`);
        if (r.mode === "run" && (h === "broken" || h === "harm")) {
          r.steps.at(-1)!.state = "running";
          throw new Bad({ code: "new_not_started", what: "The new version did not start", why: "It ended with code 1: FATAL: could not load library.", fix: h === "harm" ? `The version that ran before did not start again either. Its data is untouched. Deploy it again, and look at its deployment's logs.` : "Its deployment's logs say why. The old version runs again, and nothing was lost." });
        }
        setImage(id, r.toImage);
        const run = of(id).find((x) => x.mode === "run" && x !== r);
        if (r.mode === "revert" && run) Object.assign(run, { canRevert: false, keptUntil: null });
        Object.assign(r, { writesResumedAt: iso(), keptUntil: iso(Date.now() + WINDOW), canRevert: r.mode === "run" });
      }
      Object.assign(r, { state: "done", endedAt: iso() });
      say(r, "Done");
    } catch (err) {
      const p = err instanceof Bad ? err.problem : { code: "stopped", what: "It was stopped", why: "Someone stopped it.", fix: "Start again when you like." };
      fail(r, p);
      if (r.writesStoppedAt) {
        r.undoing = true;
        changed(id, r);
        await sleep(step);
        r.writesResumedAt = h === "harm" ? null : iso();
      }
      Object.assign(r, { undoing: false, state: p.code === "stopped" ? "stopped" : "failed", noHarm: h !== "harm", endedAt: iso() });
    }
    changed(id, r);
  }

  const confirmed = (id: string, confirm: string | undefined, detail: string) => {
    if (confirm !== server.findResource(id).resource.name) throw no(428, "confirm_mismatch", "Type the database's name to confirm", detail);
  };

  return {
    async state(id, writes) {
      await sleep(latency);
      return state(id, writes);
    },
    async act(id, input) {
      await sleep(latency);
      if (refusal === "forbidden") throw no(403, "forbidden", "Not allowed", "forbidden: you may not deploy this resource");
      const l = of(id);
      const rehearsal = l.find((r) => r.mode === "rehearsal" && r.state === "done");
      const run = l.find((r) => r.mode === "run");
      switch (input.action) {
        case "plan":
          return { plan: plan(id, input.image, input.method), state: state(id) };
        case "rehearse": {
          const p = plan(id, input.image, input.method);
          const f = p.findings.find((x) => x.level === "block");
          if (f) throw no(422, f.code, f.what, `${f.why} ${f.fix}`);
          void job(id, add(id, "rehearsal", p.image, { method: p.method, why: p.why }));
          break;
        }
        case "run":
          if (input.skipRehearsal && (!rehearsal || rehearsal.toImage !== input.image || hint(rehearsal) === "stale")) {
            const p = plan(id, input.image, input.method);
            confirmed(id, input.confirm, "There was no rehearsal, so nobody knows how long writes stop, nor whether its data loads into the new version.");
            void job(id, add(id, "run", p.image, { method: p.method, why: p.why }));
            break;
          }
          if (!rehearsal) throw no(409, "not_rehearsed", "Rehearse this upgrade first", "Only a rehearsal on a copy knows how long writes stop. Rehearse it.");
          if (hint(rehearsal) === "stale") throw no(409, "rehearsal_stale", "The rehearsal is too old", "The database may have changed a lot since. Rehearse again.");
          confirmed(id, input.confirm, "Writes stop while its data is copied, upgraded and compared.");
          void job(id, add(id, "run", rehearsal.toImage, { method: rehearsal.method, why: rehearsal.why, estimateMs: rehearsal.estimateMs, estimateMaxMs: rehearsal.estimateMaxMs }));
          break;
        case "revert": {
          if (!run?.canRevert) throw no(422, "no_way_back", "There is no way back any more", "The volume with the old version's data was deleted, or its time was over. Restore a backup from before the upgrade.");
          confirmed(id, input.confirm, "The data goes back to what it was before the upgrade.");
          const r = add(id, "revert", run.fromImage);
          if (!input.saveFirst) r.steps[1]!.state = "skipped";
          void job(id, r);
          break;
        }
        case "stop":
          if (l[0]?.state !== "running") throw no(409, "conflict", "Nothing runs that could be stopped", "It has just ended.");
          if (l[0].steps.at(-1)!.state === "running") throw no(409, "too_late", "It is switching already", "The new version is starting. Wait a moment. If you want the old version, use Go back then.");
          wantStop.add(l[0].id);
          break;
        case "keep": {
          const keeper = l.find((r) => r.keptUntil);
          if (!keeper) throw no(409, "conflict", "There is no old volume that is kept", "It was deleted already, or its time was over.");
          confirmed(id, input.confirm, "The volume with the other version's data is deleted now.");
          Object.assign(keeper, { keptUntil: null, canRevert: false });
          changed(id, keeper);
          break;
        }
      }
      return { plan: null, state: state(id) };
    },
    async logs(runId, onText, signal) {
      for (let sent = 0; !signal.aborted; await sleep(250)) {
        const lines = logs[runId] ?? [];
        if (lines.length > sent) onText(`${lines.slice(sent).join("\n")}\n`);
        sent = lines.length;
        if (!Object.values(runs).flat().some((r) => r.id === runId && r.state === "running")) return;
      }
    },
  };
}
