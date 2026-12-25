import { describe as group, expect, it } from "vitest";
import type { InstanceInfo, PeerView } from "./api";
import { alertLink, allAlerts, DAY, dayText, describe, hitLink, namesOf, readAlerts, readDoctor, readHits, readInfo, readStatus, segments, updateEach, updateSummary, whyBlocked, type Asked, type Status, type UpdateStep, type UpdateTarget } from "./logic";

const NOW = Date.parse("2026-12-23T12:00:00Z");
const iso = (ago: number) => new Date(NOW - ago).toISOString();
const view = (p: Partial<PeerView["peer"]> = {}, a: Partial<PeerView["access"]> = {}): PeerView =>
  ({ peer: { id: "peer_1", instanceId: "inst_1", name: "Berlin", url: "https://b.example", version: "1.4.0", addedAt: iso(0), watch: true, state: { known: true, up: true, since: iso(DAY) }, history: [], probes: [], ...p }, access: { signedIn: true, scopes: ["instance:read"], origin: "https://home.example", ...a } }) as PeerView;
const info = { id: "inst_1", name: "Berlin", version: "1.4.0", architecture: "amd64", admin: true, mayUpdate: true } as InstanceInfo;

/** An instance that restarts for `restarts` questions and then runs `to`, or never comes back. */
function target(name: string, o: { current?: string; restarts?: number; ends?: "failed" | "never"; log?: string[] } = {}): UpdateTarget {
  let left = -1;
  const st = (current: string, run?: Status["run"]): Status => ({ current, available: current !== "2.0.0", latest: { version: "2.0.0" }, run });
  return {
    id: name,
    name,
    check: async () => (o.log?.push(`check ${name}`), st(o.current ?? "1.0.0")),
    apply: async () => (o.log?.push(`apply ${name}`), (left = o.restarts ?? 2)),
    status: async () => {
      if (o.ends === "never" || left-- > 0) throw Object.assign(new Error("No answer"), { status: 0 });
      return o.ends === "failed" ? st("1.0.0", { phase: "failed", error: { what: "The download stopped", why: "the disk is full" } }) : st("2.0.0", { phase: "done" });
    },
  };
}
async function run(targets: UpdateTarget[]) {
  let t = 0;
  const seen: UpdateStep[][] = [];
  const steps = await updateEach(targets, { wait: 600_000, every: 3000, now: () => t, sleep: async (ms) => void (t += ms), onStep: (s) => seen.push(s) });
  return { steps, seen, states: steps.map((s) => s.state) };
}

group("updating one after the other", () => {
  it("TestUpdateAllStops: the one that does not come back stops it, and says what was done and what to run there", async () => {
    const log: string[] = [];
    const { steps, states } = await run([target("a", { log }), target("b", { log, ends: "never" }), target("c", { log })]);
    expect(states).toEqual(["done", "failed", "skipped"]);
    expect(log).toEqual(["check a", "apply a", "check b", "apply b"]);
    const s = updateSummary(steps);
    expect(s.title).toBe("Stopped at b");
    expect(s.detail).toContain("Updated: a.");
    expect(s.detail).toContain("Not started: c.");
    expect(s.detail).toContain("peers.update.health_timeout");
    expect(s.command).toBe("sudo kild update status");
  });
  it("stops at once when the update itself failed, with its reason", async () => {
    const { steps, states } = await run([target("a", { ends: "failed" }), target("b")]);
    expect(states).toEqual(["failed", "skipped"]);
    expect(steps[0]!.problem).toBe("The download stopped: the disk is full. It runs 1.0.0.");
  });
  it("does not take the failure of the run before for this one's", async () => {
    const old = { id: "upr_1", phase: "failed", error: { what: "Last week" } };
    let n = 0;
    const t: UpdateTarget = { id: "a", name: "a", check: async () => ({ current: "1.0.0", available: true, latest: { version: "2.0.0" }, run: old }), apply: async () => {}, status: async () => (n++ < 3 ? { current: "1.0.0", available: true, run: old } : { current: "2.0.0", available: false, run: { id: "upr_2", phase: "done" } }) };
    expect((await run([t])).states).toEqual(["done"]);
  });
  it("waits for an update that runs there already, and its failure counts", async () => {
    const there = (ends: Status) => {
      let n = 0;
      const mine = { id: "upr_1", phase: "running" };
      const t: UpdateTarget = {
        id: "a", name: "a",
        check: async () => ({ current: "1.0.0", available: true, latest: { version: "2.0.0" }, run: mine }),
        apply: async () => Promise.reject(Object.assign(new Error("an update is already in progress"), { code: "update_running" })),
        status: async () => (n++ < 3 ? { current: "1.0.0", available: true, run: mine } : ends),
      };
      return t;
    };
    expect((await run([there({ current: "2.0.0", available: false, run: { id: "upr_1", phase: "done" } })])).states).toEqual(["done"]);
    const bad = await run([there({ current: "1.0.0", available: true, run: { id: "upr_1", phase: "failed", error: { what: "The disk is full" } } })]);
    expect(bad.steps[0]!.problem).toContain("The disk is full");
  });
  it("stops when the person who started it signs out", async () => {
    const log: string[] = [];
    let t = 0;
    const steps = await updateEach([target("a", { log }), target("b", { log })], { wait: 600_000, every: 3000, now: () => t, sleep: async (ms) => void (t += ms), onStep: () => {}, stop: () => (log.includes("apply a") ? "You signed out" : undefined) });
    expect(steps.map((s) => s.state)).toEqual(["failed", "skipped"]);
    expect(steps[0]!.problem).toBe("You signed out");
    expect(log).toEqual(["check a", "apply a"]);
  });
  it("the next starts only when the last runs the new version, so the last in the list goes last", async () => {
    const log: string[] = [];
    const { states } = await run([target("a", { log, restarts: 5 }), target("this one", { log })]);
    expect(states).toEqual(["done", "done"]);
    expect(log).toEqual(["check a", "apply a", "check this one", "apply this one"]);
  });
  it("leaves one alone that runs the newest already", async () => {
    const log: string[] = [];
    const { steps, states } = await run([target("a", { log, current: "2.0.0" })]);
    expect(states).toEqual(["current"]);
    expect(log).toEqual(["check a"]);
    expect(updateSummary(steps).title).toBe("Everything was up to date already");
  });
});

group("what a card says", () => {
  const say = (a: Asked | undefined, v = view()) => describe(v, a, NOW);
  it("has its own words for each state", () => {
    const words = [
      say(undefined),
      say({ state: "ok", info, ms: 4 }),
      say({ state: "ok", info, ms: 4, alerts: { items: [{ id: "mon_1", name: "Disk full" } as never], total: 1, projects: 1, services: 1 } }),
      say({ state: "sign_in" }),
      say({ state: "signed_out" }),
      say({ state: "blocked", why: "x" }),
      say({ state: "changed", why: "x" }),
      say({ state: "old", why: "x" }),
      say({ state: "down", why: "x" }),
    ].map((s) => s.word);
    expect(new Set(words).size).toBe(words.length);
  });
  it("names the reason a browser may not ask", () => {
    const here = { origin: "https://home.example", secure: true };
    expect(whyBlocked(view({}, { origin: "http://10.0.0.4" }), here)).toMatchObject({ again: true });
    expect(whyBlocked(view({ url: "http://b.example" }), here).why).toContain("Settings › Networking › Publishing");
    expect(whyBlocked(view(), here).why).toContain("local network");
  });
});

group("what another instance sends", () => {
  it("reaches the page only in the shape it knows", () => {
    for (const bad of [null, 1, "x", [], {}, { total: 1 }, { items: {} }, { items: "abc" }]) expect(readAlerts(bad)).toBeUndefined();
    expect(readAlerts({ total: "9", items: [null, 3, { id: "mon_1", name: { a: 1 }, since: iso(0) }, { id: "mon_2", name: "Disk", since: "never" }, { id: "mon_3", name: "Disk", since: iso(0), projectName: ["x"] }] })).toMatchObject({ total: 0, items: [{ id: "mon_3", projectName: "" }] });
    for (const bad of [null, [], { id: 1 }, { id: "ins_1" }]) expect(readInfo(bad)).toBeUndefined();
    expect(readInfo({ id: "ins_1", version: "2", name: {}, admin: "yes", mayUpdate: 1, update: { available: true, latest: {} } })).toEqual({ id: "ins_1", version: "2", name: "", architecture: "", admin: false, mayUpdate: false, update: { available: true, ready: false, latest: undefined } });
    expect(readHits({ items: [{ id: "a", name: {} }, { id: "b", name: "b" }] })).toHaveLength(1);
    expect(readDoctor({ checks: 5 })).toEqual({ checks: [] });
  });
  it("reaches the update panel only as texts, and a made-up error is words too", async () => {
    const bad = { toString: 1 };
    expect(() => readStatus({ current: bad })).toThrow("Update the older of the two");
    expect(readStatus({ current: "1.0.0", latest: { version: bad }, run: { phase: "failed", error: { what: bad, why: "w" } } })).toEqual({ current: "1.0.0", available: false, run: { phase: "failed", error: { what: "", why: "w" } } });
    const t: UpdateTarget = { id: "a", name: "a", check: () => Promise.reject({ message: "No", detail: bad }), status: () => Promise.reject(bad), apply: async () => {} };
    expect((await run([t])).steps[0]!.problem).toBe("No");
  });
  it("names a person once, however many of their accesses work", () => {
    expect(namesOf({ people: [{ userId: "u1", name: "Ada" }, { userId: "u1", name: "Ada" }, { userId: "u2", name: "Eve" }] })).toBe("Ada, Eve");
  });
  it("never decides where a link goes", () => {
    const url = "https://b.example";
    expect(alertLink(url, { id: "mon_1", projectId: "prj_1" })).toBe("https://b.example/p/prj_1/monitors?monitor=mon_1");
    expect(alertLink(url, { id: "mon_1", projectId: "@evil.example/" })).toBe(url);
    expect(hitLink(url, { kind: "service", id: "../../x", projectId: "prj_1", environmentId: "env_1" })).toBe(url);
  });
  it("lists alerts of all, newest first", () => {
    const a = (id: string, ago: number) => ({ id, name: id, since: iso(ago), projectId: "prj_1" }) as never;
    expect(allAlerts([{ name: "A", url: "https://a.example", alerts: { items: [a("mon_1", 9000)], total: 1, projects: 1, services: 1 } }, { name: "B", url: "https://b.example", alerts: { items: [a("mon_2", 1000)], total: 1, projects: 1, services: 1 } }, { name: "C", url: "https://c.example" }]).map((x) => x.instance)).toEqual(["B", "A"]);
  });
});

group("the last day", () => {
  it("fills the whole bar, without holes", () => {
    const s = segments({ history: [{ at: iso(6 * 3600_000), up: true }, { at: iso(3 * 3600_000), up: false }, { at: iso(2 * 3600_000), up: true }] }, NOW);
    expect(s.map((x) => x.up)).toEqual([undefined, true, false, true]);
    expect(s.reduce((n, x) => n + x.to - x.from, 0)).toBe(DAY);
    expect(dayText(s)).toBe("Silent once, 60 min in all, seen from this server");
  });
  it("takes what was before the day as its start, and nothing as not watched", () => {
    expect(segments({ history: [{ at: iso(2 * DAY), up: true }] }, NOW)).toEqual([{ from: NOW - DAY, to: NOW, up: true }]);
    expect(dayText(segments({ history: [] }, NOW))).toBe("Not watched yet");
  });
});
