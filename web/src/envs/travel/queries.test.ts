import { create } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import { qk } from "@/api/queries";
import { EventSchema } from "@/gen/kild/live/v1/live_pb";
import { jsonBytes } from "@/live/frames";
import type { Point, Run, RunView, State } from "./api";
import { applyTravelEvent, tk } from "./queries";

const T = Date.parse("2026-12-20T12:00:00Z");
const iso = (s: number) => new Date(T + s * 1000).toISOString();
const run = (o: Partial<Run> = {}) => ({ id: "r1", environmentId: "e1", mode: "back", state: "preparing", createdAt: iso(0), updatedAt: iso(0), items: [], services: [], ...o }) as unknown as Run;
const point = (id: string, at: number, o: Partial<Point> = {}) => ({ id, environmentId: "e1", at: iso(at), seq: at, state: "done", ...o }) as unknown as Point;
const PLAN = [...tk.plans("e1"), { at: iso(0), what: "everything" }];

function setup(r = run()) {
  const qc = new QueryClient();
  qc.setQueryData(tk.runs("e1"), [r]);
  qc.setQueryData(tk.run("r1"), { run: r, since: null });
  qc.setQueryData(tk.state("e1"), { runs: [r], points: [point("p2", 20), point("p1", 10)] });
  for (const k of [tk.deployed("e1"), PLAN, qk.env("e1"), qk.projects]) qc.setQueryData(k, {});
  const all = { runs: tk.runs("e1"), run: tk.run("r1"), state: tk.state("e1"), deployed: tk.deployed("e1"), plan: PLAN, env: qk.env("e1"), projects: qk.projects };
  return {
    send: (kind: string, body?: unknown, id = "") => applyTravelEvent(qc, "e1", create(EventSchema, { topic: "env.e1", kind, id, payload: body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) } })),
    /** What each place that shows the run says. */
    says: () => [qc.getQueryData<Run[]>(tk.runs("e1"))!, qc.getQueryData<State>(tk.state("e1"))!.runs].map((l) => l.map((x) => `${x.id} ${x.state}`).join()).concat(qc.getQueryData<RunView>(tk.run("r1"))!.run.state),
    points: () => qc.getQueryData<State>(tk.state("e1"))!.points.map((p) => p.id).join(" "),
    /** What is read again. */
    again: () => Object.entries(all).filter(([, k]) => qc.getQueryState(k)!.isInvalidated).map(([n]) => n),
  };
}

describe("a run's events", () => {
  it("move it everywhere it is shown, and read nothing again while it goes on", () => {
    const x = setup();
    x.send("timetravel.run", run({ state: "switching", updatedAt: iso(5) }));
    expect(x.says()).toEqual(["r1 switching", "r1 switching", "switching"]);
    expect(x.again()).toEqual([]);
  });

  it("never put an older one over a newer one", () => {
    const x = setup(run({ state: "done", updatedAt: iso(9) }));
    x.send("timetravel.run", run({ state: "switching", updatedAt: iso(5) }));
    expect(x.says()).toEqual(["r1 done", "r1 done", "done"]);
  });

  it("read again what its end changed, once", () => {
    const x = setup(run({ state: "switching" }));
    x.send("timetravel.run", run({ state: "done", updatedAt: iso(5) }));
    expect(x.again()).toEqual(["run", "state", "env"]);
    const y = setup(run({ state: "done" }));
    y.send("timetravel.run", run({ state: "done", updatedAt: iso(5) }));
    expect(y.again()).toEqual([]);
  });

  it("show one that somebody else started, and the environment a copy made", () => {
    const x = setup();
    x.send("timetravel.run", run({ id: "r2", mode: "copy", state: "preparing", createdAt: iso(3) }));
    expect(x.says()).toEqual(["r2 preparing,r1 preparing", "r2 preparing,r1 preparing", "preparing"]);
    x.send("timetravel.run", run({ id: "r2", mode: "copy", state: "done", createdAt: iso(3), updatedAt: iso(5) }));
    expect(x.again()).toEqual(["state", "env", "projects"]);
  });

  it("put an old one that no list had in its place in time, not at the top", () => {
    const x = setup();
    x.send("timetravel.run", run({ id: "r0", state: "undone", createdAt: iso(-60), updatedAt: iso(9) }));
    expect(x.says()[0]).toBe("r1 preparing,r0 undone");
  });
});

describe("a point's events", () => {
  it("put it in its place in time, and read the rest again once it is taken", () => {
    const x = setup();
    x.send("timetravel.point", point("p3", 15, { state: "taking" }));
    expect([x.points(), x.again()]).toEqual(["p2 p3 p1", []]);
    x.send("timetravel.point", point("p3", 15));
    expect([x.points(), x.again()]).toEqual(["p2 p3 p1", ["state", "plan"]]);
  });

  it("take a deleted one out", () => {
    const x = setup();
    x.send("timetravel.point.deleted", undefined, "p2");
    expect([x.points(), x.again()]).toEqual(["p1", ["state", "plan"]]);
  });
});

it("asks for the plan again when what it was made from changed, and not for every step of a deployment", () => {
  const x = setup();
  x.send("deployment.updated", { state: "building" });
  x.send("resource.updated", {});
  expect(x.again()).toEqual([]);
  x.send("revision.created", { number: 3 });
  expect(x.again()).toEqual(["plan"]);
  const y = setup();
  y.send("deployment.updated", { state: "active" });
  expect(y.again()).toEqual(["deployed", "plan"]);
});

it("asks again what an undo takes back when something was deployed or changed since", () => {
  const x = setup(run({ state: "done" }));
  x.send("deployment.updated", { state: "active" });
  expect(x.again()).toEqual(["run", "deployed", "plan"]);
});
