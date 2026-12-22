import { describe, expect, it, vi } from "vitest";
import { MockServer } from "@/mock/server";
import {
  actionTitle,
  agoWords,
  canGoBack,
  cardOf,
  comparedText,
  estimateText,
  imageAt,
  imagesIn,
  isBusy,
  keeperOf,
  losesData,
  lossText,
  newerMajors,
  pgMajor,
  rangeWords,
  span,
  stageOf,
  stageText,
  stepsOf,
  stepText,
  upgradeComesFirst,
  writesClock,
  type UpgradeRun,
  type UpgradeState,
} from "./upgrade-logic";
import { createMockUpgrade } from "./upgrade-mock";

const T0 = Date.parse("2026-12-22T14:00:00Z");
const at = (s: number) => new Date(T0 + s * 1000).toISOString();
const MIN = 60;
const DAY = 86_400;

const run = (p: Partial<UpgradeRun> = {}): UpgradeRun => ({
  id: "rst_1", mode: "rehearsal", state: "done", fromImage: "postgres:16", toImage: "postgres:18", fromMajor: 16, toMajor: 18, method: "dump", why: "",
  steps: ["check", "copy", "upgrade", "compare"].map((name) => ({ name, state: "done", startedAt: null, finishedAt: null, message: "" })),
  startedAt: at(0), endedAt: at(60), writesStoppedAt: null, writesResumedAt: null, estimateMs: 40_000, estimateMaxMs: 60_000, sizeBytes: 4 * 2 ** 30,
  findings: [], compared: null, error: null, noHarm: false, undoing: false, keptUntil: null, canRevert: false, ...p,
});
const real = (p: Partial<UpgradeRun> = {}) => run({ id: "rst_2", mode: "run", startedAt: at(100), ...p });
const state = (p: Partial<UpgradeState> = {}): UpgradeState => ({
  resourceId: "pg", environmentId: "e1", name: "shop-db", image: "postgres:16", major: 16, supported: true, phase: "idle",
  rehearsal: null, run: null, revert: null, writes: null, revertWindowMs: 7 * DAY * 1000, stopLimitMs: 600_000, ...p,
});
const title = (s: UpgradeState, now = T0) => stageText(stageOf(s), s, now).title;

describe("versions", () => {
  it("reads the major out of every kind of Postgres tag", () => {
    expect(["postgres:16", "postgres:16.9-alpine", "pgvector/pgvector:pg17", "timescale/timescaledb:latest-pg17", "timescale/timescaledb:2.19.0-pg17", "postgis/postgis:16-3.5", "localhost:5000/pg:18@sha256:ab"].map(pgMajor)).toEqual([16, 16, 17, 17, 17, 16, 18]);
    expect(["postgres", "postgres:latest", "localhost:5000/pg", "postgres:bookworm"].map(pgMajor)).toEqual([0, 0, 0, 0]);
  });
  it("keeps the kind of image in another major, and drops the minor", () => {
    expect(imageAt("postgres:16", 18)).toBe("postgres:18");
    expect(imageAt("postgres:16.9-alpine", 18)).toBe("postgres:18-alpine");
    expect(imageAt("timescale/timescaledb:2.19.0-pg16", 17)).toBe("timescale/timescaledb:2.19.0-pg17");
    expect(imageAt("postgis/postgis:16-3.5", 18)).toBe("postgis/postgis:18-3.7");
    expect(imageAt("localhost:5000/pg", 18)).toBe("localhost:5000/pg:18");
    expect(imageAt("postgres:latest", 18)).toBe("postgres:18");
  });
  it("offers the versions above the running one, and what people added to the list", () => {
    expect(newerMajors(17, "17, 16, 15, 14")).toEqual([18, 19]);
    expect(newerMajors(19, "17, 16")).toEqual([]);
    expect(newerMajors(19, "20, 19")).toEqual([20]);
    expect(newerMajors(0, "17")).toEqual([]);
  });
  it("puts the upgrade first for a newer Postgres only", () => {
    expect(upgradeComesFirst(true, "postgres:16", "postgres:18")).toBe(true);
    expect(upgradeComesFirst(true, "postgres:16", "pgvector/pgvector:pg18")).toBe(true);
    expect(upgradeComesFirst(true, "postgres:latest", "postgres:18")).toBe(true);
    expect(upgradeComesFirst(true, "postgres:16", "postgres:16-alpine")).toBe(false);
    expect(upgradeComesFirst(true, "postgres:16", "postgres:15")).toBe(false);
    expect(upgradeComesFirst(true, "postgres:16", "postgres:latest")).toBe(false);
    expect(upgradeComesFirst(false, "mysql:8", "mysql:9")).toBe(false);
  });
  it("finds the images that have a missing extension", () => {
    const fix = 'Choose an image that has all of them: vector is in pgvector/pgvector:pg18; postgis is in postgis/postgis:18-3.7. Or drop what you don\'t use, in app: DROP EXTENSION "vector";';
    expect(imagesIn({ code: "extensions_missing", level: "block", what: "", why: "", fix, items: [] })).toEqual(["pgvector/pgvector:pg18", "postgis/postgis:18-3.7"]);
    expect(imagesIn({ code: "disk_full", level: "block", what: "", why: "", fix, items: [] })).toEqual([]);
  });
});

describe("words", () => {
  it("says spans, ranges and times", () => {
    expect([12_000, 60_000, 200_000, 3_900_000, 7_200_000, -5].map(span)).toEqual(["12 s", "1 min", "3 min 20 s", "1 h 5 min", "2 h", "0 s"]);
    expect(rangeWords(35_000, 59_000)).toBe("35 to 59 s");
    expect(rangeWords(50_000, 75_000)).toBe("50 s to 1 min 15 s");
    expect(rangeWords(40_000, 40_000)).toBe("40 s");
    expect(agoWords(at(0), T0 + 5_000)).toBe("just now");
    expect(agoWords(at(0), T0 + 60_000)).toBe("1 minute ago");
    expect(agoWords(at(0), T0 + 3 * DAY * 1000)).toBe("3 days ago");
  });
  it("says where the estimate comes from", () => {
    expect(estimateText(run(), T0 + (60 + 12 * MIN) * 1000)).toBe("Measured on the copy, 12 minutes ago. Expect 40 s to 1 min.");
  });
  it("says what going back loses, and never 0 for unknown", () => {
    expect(lossText({ known: true, rows: 0 }, "18")).toBe("Nothing was written since the upgrade to 18, so nothing is lost.");
    expect(lossText({ known: true, rows: 1 }, "18")).toBe("1 changed row since the upgrade to 18 would be missing.");
    expect(lossText({ known: true, rows: 1240 }, "18")).toBe("1,240 changed rows since the upgrade to 18 would be missing.");
    for (const w of [{ known: false, rows: 0 }, null, undefined]) {
      expect(lossText(w, "18")).toMatch(/can't tell/);
      expect(lossText(w, "18")).not.toMatch(/\b0\b|Nothing/);
      expect(losesData(w)).toBe(true);
    }
    expect(losesData({ known: true, rows: 0 })).toBe(false);
  });
  it("says what was compared, and how", () => {
    const c = { databases: 1, tables: 42, rows: 1_200_000, sequences: 1, extensions: 5, hashed: 42, differences: [] };
    expect(comparedText(c)).toBe("Compared 42 tables, 1,200,000 rows, 1 sequence and 5 extensions in 1 database. All the same. Every table was compared row by row.");
    expect(comparedText({ ...c, hashed: 41 })).toMatch(/41 tables were compared row by row, in the other one the rows were counted\.$/);
    expect(comparedText({ ...c, differences: ["a", "b"] })).toMatch(/2 things are not the same\.$/);
  });
});

describe("how long writes have been stopped", () => {
  const s = state({ phase: "running" });
  const r = real({ state: "running", endedAt: null, writesStoppedAt: at(0) });
  const clock = (sec: number, over: Partial<UpgradeState> = {}, runOver: Partial<UpgradeRun> = {}) => writesClock({ ...s, ...over }, { ...r, ...runOver }, T0 + sec * 1000);

  it("counts against the estimate", () => {
    expect(clock(12)).toEqual({ text: "Writes are stopped. 12 s of about 40 s.", part: 0.3 });
    expect(clock(-3)!.text).toBe("Writes are stopped. 0 s of about 40 s.");
  });
  it("is honest past it, and the bar stops pretending", () => {
    expect(clock(45)).toEqual({ text: "Writes are stopped. 45 s, expected at most 1 min.", part: null });
    expect(clock(70)).toEqual({ text: "Writes are stopped. 1 min 10 s, longer than on the copy. At 10 min Kild gives up by itself and starts 16 again.", part: null });
    expect(clock(70, { phase: "switching" })!.text).toMatch(/If 18 does not start, 16 comes back by itself\.$/);
  });
  it("has no estimate for a way back or an undo", () => {
    expect(clock(8, {}, { estimateMs: 0 })).toEqual({ text: "Writes are stopped. 8 s so far.", part: null });
    expect(clock(8, {}, { undoing: true })!.part).toBeNull();
  });
  it("says nothing while the database takes writes", () => {
    expect(clock(5, {}, { writesStoppedAt: null })).toBeNull();
    expect(clock(5, {}, { writesResumedAt: at(3) })).toBeNull();
  });
});

describe("phase to view", () => {
  const upgraded = state({ phase: "upgraded", image: "postgres:18", rehearsal: run(), run: real({ endedAt: at(200), writesStoppedAt: at(110), writesResumedAt: at(148), keptUntil: at(200 + 7 * DAY), canRevert: true }) });

  it("follows the server's phase", () => {
    expect(stageOf(state())).toBe("plan");
    expect(stageOf(state({ phase: "rehearsing", rehearsal: run({ state: "running" }) }))).toBe("rehearsing");
    expect(stageOf(state({ phase: "rehearsed", rehearsal: run() }))).toBe("rehearsed");
    expect(stageOf(state({ phase: "stale", rehearsal: run() }))).toBe("stale");
    expect(stageOf(upgraded)).toBe("upgraded");
  });
  it("tells an undo, a stop and a way back from the phase around them", () => {
    expect(stageOf(state({ phase: "running", run: real({ state: "running", undoing: true }) }))).toBe("undoing");
    expect(stageOf(state({ rehearsal: run({ state: "stopped", noHarm: true }) }))).toBe("stopped");
    expect(stageOf(state({ run: real(), revert: run({ id: "rst_3", mode: "revert", startedAt: at(300) }) }))).toBe("back");
  });
  it("starts a new choice only when nothing runs", () => {
    expect(stageOf(upgraded, true)).toBe("plan");
    expect(stageOf(state({ phase: "running", run: real({ state: "running" }) }), true)).toBe("running");
  });
  it("still tells what happened where no new upgrade can start", () => {
    expect(stageOf(state(), false, false)).toBe("off");
    expect(stageOf(state({ supported: false }))).toBe("unsupported");
    expect(stageOf(state({ phase: "rehearsed", rehearsal: run() }), false, false)).toBe("off");
    expect(stageOf(state({ phase: "failed", supported: false, run: real({ state: "failed" }) }))).toBe("failed");
    expect(stageOf(upgraded, false, false)).toBe("upgraded");
  });

  it("says that no data changed only when the server does", () => {
    const failed = (r: UpgradeRun) => state({ phase: "failed", run: r.mode === "run" ? r : null, rehearsal: r.mode === "rehearsal" ? r : null });
    expect(title(failed(run({ state: "failed", noHarm: true })))).toBe("Still on 16. No data changed.");
    expect(title(failed(real({ state: "failed", noHarm: true })))).toBe("Still on 16. No data changed.");
    expect(title(failed(real({ state: "failed", noHarm: false })))).toBe("The database may not be running");
    expect(stageText("stopped", state({ run: real({ state: "stopped", noHarm: false }) }), T0).sub).not.toMatch(/No data changed/);
  });
  it("puts the numbers in the headline", () => {
    expect(title(state({ phase: "rehearsed", rehearsal: run() }))).toBe("Writes will stop for about 40 s");
    const t = stageText("upgraded", upgraded, T0 + (200 + 2 * MIN) * 1000);
    expect(t).toEqual({ title: "Upgraded to 18, 2 minutes ago", sub: "Writes stopped for 38 s. 16 is kept for 7 days more." });
  });

  it("draws all five steps from the start", () => {
    expect(stepsOf(null).map((s) => s.name)).toEqual(["check", "copy", "upgrade", "compare", "switch"]);
    expect(stepsOf(run()).at(-1)).toMatchObject({ name: "switch", state: "pending", message: "For real only, after you confirm" });
    const steps = run().steps.map((s, i) => ({ ...s, state: i === 0 ? ("done" as const) : i === 1 ? ("running" as const) : ("pending" as const) }));
    expect(stepText(run({ steps }))).toBe("Step 2 of 4, Copy");
    expect(stepText(run())).toBe("");
    const back = run({ mode: "revert", steps: [{ ...steps[0]!, state: "done" }, { ...steps[0]!, name: "save", state: "skipped" }, { ...steps[1]!, name: "switch" }] });
    expect(stepText(back)).toBe("Step 2 of 2, Switch");
  });

  it("gives the card and the menu the next thing to do", () => {
    const now = T0 + (200 + 2 * MIN) * 1000;
    expect(cardOf(state(), [17, 18, 19], now)).toMatchObject({ title: "Postgres 19 is available", action: "Upgrade…" });
    expect(cardOf(state(), [], now)).toBeNull();
    expect(cardOf(state(), [18], now, false)).toBeNull();
    expect(cardOf(upgraded, [19], now)).toMatchObject({ title: "Upgraded to 18, 2 minutes ago", goBack: true });
    const failed = { ...upgraded, phase: "failed" as const, rehearsal: run({ id: "rst_4", state: "failed", noHarm: true, fromMajor: 18, toMajor: 19, startedAt: at(300) }) };
    expect(cardOf(failed, [19], now)).toMatchObject({ title: "The rehearsal of 19 failed", sub: "Still on 18. No data changed.", tone: "bad" });
    expect(canGoBack(failed)).toBe(true);
    expect(actionTitle(undefined)).toBe("Upgrade Postgres…");
    expect(actionTitle(state({ phase: "rehearsed", rehearsal: run() }))).toBe("Upgrade to 18…");
    expect(actionTitle(state({ phase: "running", run: real({ state: "running" }) }))).toBe("Show the upgrade");
  });
  it("knows which volume can be given up", () => {
    expect(keeperOf(upgraded)?.id).toBe("rst_2");
    expect(keeperOf({ ...upgraded, phase: "rehearsing" })).toBeNull();
    expect(keeperOf(state())).toBeNull();
  });
});

describe("the mock server", () => {
  const start = () => {
    const server = new MockServer();
    return { server, api: createMockUpgrade(server, { latency: 2, step: 3, limit: 60_000 }) };
  };
  const settled = (api: ReturnType<typeof createMockUpgrade>) => vi.waitFor(async () => {
    const s = await api.state("res_pg");
    expect(isBusy(s)).toBe(false);
    return s;
  }, 5000);

  it("rehearses, upgrades and goes back", async () => {
    const { server, api } = start();
    await expect(api.act("res_pg", { action: "run", confirm: "Postgres" })).rejects.toMatchObject({ status: 409, code: "not_rehearsed" });
    expect((await api.act("res_pg", { action: "rehearse", image: "postgres:18" })).state.phase).toBe("rehearsing");
    expect(await settled(api)).toMatchObject({ phase: "rehearsed", image: "postgres:17" });
    await expect(api.act("res_pg", { action: "run", confirm: "nope" })).rejects.toMatchObject({ status: 428 });
    await api.act("res_pg", { action: "run", confirm: "Postgres" });
    expect(await settled(api)).toMatchObject({ phase: "upgraded", image: "postgres:18", run: { canRevert: true } });
    expect(server.headResource("res_pg")?.source?.image).toBe("postgres:18");
    await api.act("res_pg", { action: "revert", confirm: "Postgres" });
    const back = await settled(api);
    expect(back).toMatchObject({ phase: "idle", image: "postgres:17", run: { canRevert: false } });
    expect(stageOf(back)).toBe("back");
    server.dispose();
  });
  it("fails the ways its header names", async () => {
    const { server, api } = start();
    await api.act("res_pg", { action: "rehearse", image: "postgres:18-missing" });
    expect(await settled(api)).toMatchObject({ phase: "failed", rehearsal: { noHarm: true, error: { code: "extensions_missing" } } });
    await expect(api.act("res_pg", { action: "rehearse", image: "postgres:18-full" })).rejects.toMatchObject({ code: "disk_full" });
    await api.act("res_pg", { action: "rehearse", image: "postgres:18-harm" });
    await settled(api);
    await api.act("res_pg", { action: "run", confirm: "Postgres" });
    expect(await settled(api)).toMatchObject({ phase: "failed", image: "postgres:17", run: { noHarm: false, error: { code: "new_not_started" } } });
    server.dispose();
  });
});
