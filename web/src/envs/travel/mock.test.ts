import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { loadResolved } from "@/settings/store";
import type { Ask } from "./api";
import { canUndo } from "./logic";
import { createDemo, SCENES } from "./mock";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });
beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.backups.mock_speed", 1)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});
/** Settles a mock call: its latency sleeps are timers. */
async function go<T>(p: Promise<T>): Promise<T> {
  p.catch(() => {});
  await vi.advanceTimersByTimeAsync(5);
  return p;
}
const E = "env_staging";
const H = 3_600_000;
const setup = () => {
  startMock();
  const server = mockServer()!;
  return { server, ...createDemo(server), scene: (s: string, env = E) => window.__kildMock!.travel!(s, env) }; // oxlint-disable-line no-underscore-dangle -- the documented dev hook name
};

it("goes back to a point in place, and undoes it", async () => {
  const { travel } = setup();
  const ask: Ask = { point: (await go(travel.state(E))).points[5]!.id, what: "everything" };
  const plan = await go(travel.plan(E, ask));
  expect(plan.back.ok).toBe(true);
  const r = await go(travel.start(E, { ...ask, mode: "back", token: plan.token, confirm: "staging" }));
  await vi.advanceTimersByTimeAsync(60_000);
  const done = await go(travel.run(r.id));
  expect(done.run).toMatchObject({ state: "done", services: expect.arrayContaining([expect.objectContaining({ state: "running" })]) });
  expect(canUndo(done.run, Date.now())).toBe(true);
  await go(travel.undo(r.id, "staging"));
  await vi.advanceTimersByTimeAsync(60_000);
  expect((await go(travel.run(r.id))).run.state).toBe("undone");
  expect((await go(travel.state(E))).points.slice(0, 2).map((p) => p.reason)).toEqual(["undo", "switch"]);
});

it("opens a copy as an environment of its own, one run at a time and never under a name that is taken", async () => {
  const { server, travel } = setup();
  const ask: Ask = { at: new Date(Date.now() - 3 * H).toISOString(), what: "everything" };
  const start = async () => go(travel.start(E, { ...ask, mode: "copy", token: (await go(travel.plan(E, ask))).token, name: "staging then" }));
  const r = await start();
  await expect(start()).rejects.toMatchObject({ code: "time_travel_running" });
  await vi.advanceTimersByTimeAsync(60_000);
  expect((await go(travel.run(r.id))).run).toMatchObject({ state: "done", intoName: "staging then" });
  expect(server.state.resources[r.intoEnvironmentId]!.map((x) => x.name)).toEqual(server.state.resources[E]!.map((x) => x.name));
  await expect(start()).rejects.toMatchObject({ code: "name_taken" });
});

it("waits before it switches when it was asked to, and can be stopped until then", async () => {
  const { travel } = setup();
  const ask: Ask = { at: new Date(Date.now() - 3 * H).toISOString(), what: "data" };
  const plan = await go(travel.plan(E, ask));
  const r = await go(travel.start(E, { ...ask, mode: "back", token: plan.token, auto: false, confirm: "staging" }));
  await vi.advanceTimersByTimeAsync(60_000);
  expect((await go(travel.run(r.id))).run).toMatchObject({ state: "ready", downFrom: null });
  expect((await go(travel.abort(r.id))).state).toBe("aborted");
  await expect(go(travel.abort(r.id))).rejects.toMatchObject({ code: "too_late" });
});

it("refuses a plan that is not today's, and a moment there was nothing in", async () => {
  const { travel, scene } = setup();
  const ask: Ask = { at: new Date(Date.now() - 3 * H).toISOString(), what: "everything" };
  scene("stale");
  await expect(go(travel.start(E, { ...ask, mode: "back", token: "old", confirm: "staging" }))).rejects.toMatchObject({ code: "plan_stale" });
  await expect(go(travel.plan(E, { at: new Date(Date.now() - 1000 * 24 * H).toISOString(), what: "everything" }))).rejects.toMatchObject({ code: "moment_too_early" });
  await expect(go(travel.plan(E, { at: new Date(Date.now() + H).toISOString(), what: "everything" }))).rejects.toMatchObject({ code: "moment_ahead" });
});

it("has a plan with all that can become of something", async () => {
  const { travel, scene } = setup();
  scene("mixed");
  const does = async (what: Ask["what"]) => (await go(travel.plan(E, { at: new Date(Date.now() - 3 * H).toISOString(), what }))).rows.map((r) => [r.name, r.does, r.source, r.starts].filter(Boolean).join(" "));
  expect(await does("everything")).toEqual(expect.arrayContaining(["Postgres returns backup running", "Worker settings paused", "Search comes_back point running", "Exports empty"]));
  expect(await does("data")).toEqual(expect.arrayContaining(["Search left_out", "Exports left_out"]));
  // Deleted within the hour before the moment: the last time it was there.
  const nightly = async (ago: number) => (await go(travel.plan(E, { at: new Date(Date.now() - ago).toISOString(), what: "everything" }))).rows.find((r) => r.name === "Nightly");
  const row = await nightly(H);
  expect(row).toMatchObject({ does: "left_out", why: "It was deleted 31 minutes before that." });
  expect(await nightly(Date.now() - Date.parse(row!.before!))).toMatchObject({ does: "comes_back" });
  expect(await nightly(H / 6)).toBeUndefined();
});

it("takes the first point of a new schedule at once", async () => {
  const { travel, scene } = setup();
  scene("nothing");
  expect((await go(travel.set(E, { schedule: "hourly" }))).points).toMatchObject([{ state: "taking", reason: "schedule", kept: false }]);
  await vi.advanceTimersByTimeAsync(2000);
  await go(travel.set(E, { schedule: "daily" }));
  expect((await go(travel.state(E))).points).toMatchObject([{ state: "done", reason: "schedule" }]);
});

it.each(Object.keys(SCENES))("has the scene %s", async (name) => {
  const { travel, scene } = setup();
  const env = name === "blocked" ? "env_prod" : E; // the one with a bucket
  scene(name, env);
  if (name === "forbidden") return void (await expect(go(travel.state(env))).rejects.toMatchObject({ code: "forbidden" }));
  const s = await go(travel.state(env));
  expect(s.abilities.length).toBeGreaterThan(0);
  const plan = await go(travel.plan(env, { at: new Date(Date.now() - 3 * H).toISOString(), what: "everything" }));
  expect(plan.back.ok).toBe(!["nothing", "cannot", "blocked"].includes(name));
  for (const r of s.runs) expect((await go(travel.run(r.id))).run.id).toBe(r.id);
});
