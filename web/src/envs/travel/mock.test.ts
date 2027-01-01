import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { loadResolved } from "@/settings/store";
import type { Ask } from "./api";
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
