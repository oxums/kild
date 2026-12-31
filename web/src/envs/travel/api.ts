// Time travel (core/api/ops_timetravel.go): what an environment can go back to,
// its points in time, the plan of going back to a moment, and the run that does it.
import * as sdk from "@/gen/api/sdk.gen";
import type * as G from "@/gen/api/types.gen";
import { serverNow } from "@/live/client";
import { arr, backendOf, o } from "@/traces/http";

// Pointers come back as null, which the generated schema doesn't say.
type OrNull<T, K extends keyof T> = Omit<T, K> & { [P in K]: T[P] | null };
export type Ability = G.TravelAbility;
export type Point = G.TravelPoint;
export type Row = G.TravelRow;
export type Obstacle = G.TravelObstacle;
export type Plan = G.TravelPlan;
export type Schedule = G.TravelSchedule;
export type ScheduleInput = G.TravelSetInBody;
export type Run = OrNull<G.TravelRun, "error">;
export type Since = OrNull<G.TravelSince, "problem">;
export type State = OrNull<Omit<G.TravelState, "runs">, "failed" | "paused"> & {
  runs: Run[];
  /** When it was read, by the server's clock. */
  read: number;
};
export interface RunView {
  run: Run;
  /** Until the undo is over: what it takes back, and whether it can be done now. */
  since: Since | null;
}
export type What = Plan["what"];
/** Which moment: a time, or a point's own (to the millisecond). */
export interface Ask {
  at?: string;
  point?: string;
  what: What;
}
/** A deployment as a mark on the band. */
export interface Deployed {
  id: string;
  resourceId: string;
  revision: number;
  state: string;
  /** How far it was when it ended. */
  step?: string;
  createdAt: string;
  /** Until then it waited or was built, and what ran before it went on. */
  deployStartedAt?: string;
  /** What the same change deleted, by name: that stopped at once, before any of this was built. */
  deleted?: string[];
  title: string;
}

export interface TravelApi {
  state(envId: string): Promise<State>;
  /** From the database alone: for the canvas. */
  runs(envId: string): Promise<Run[]>;
  set(envId: string, body: ScheduleInput): Promise<State>;
  take(envId: string, o: { name?: string; keep?: boolean }): Promise<Point>;
  update(envId: string, id: string, patch: { name?: string; keep?: boolean; confirmDelete?: boolean }): Promise<Point>;
  remove(envId: string, id: string): Promise<void>;
  plan(envId: string, ask: Ask, signal?: AbortSignal): Promise<Plan>;
  start(envId: string, body: Ask & { mode: Run["mode"]; token: string; auto?: boolean; name?: string; confirm?: string }): Promise<Run>;
  run(id: string): Promise<RunView>;
  switch(id: string): Promise<Run>;
  abort(id: string): Promise<Run>;
  undo(id: string, confirm: string): Promise<Run>;
  deployed(envId: string): Promise<Deployed[]>;
}

const point = (id: string, p: string) => ({ ...o, path: { id, point: p } });
const run = (id: string) => ({ ...o, path: { run: id } });

const now = (s: Omit<State, "read">): State => ({ ...s, read: serverNow() });

const live: TravelApi = {
  state: async (id) => now((await sdk.getTimeTravel({ ...o, path: { id } })).data),
  // shortcut: an undo behind 100 newer runs is only in its notification and in `kild environment travel list`, until one has them.
  runs: async (id) => arr((await sdk.listTimeTravelRuns({ ...o, path: { id }, query: { limit: 100 } })).data),
  set: async (id, body) => now((await sdk.setTimeTravel({ ...o, path: { id }, body })).data),
  take: async (id, body) => (await sdk.takePointInTime({ ...o, path: { id }, body })).data,
  update: async (id, p, body) => (await sdk.updatePointInTime({ ...point(id, p), body })).data,
  remove: async (id, p) => void (await sdk.deletePointInTime({ ...point(id, p), query: { confirm: true } })),
  plan: async (id, body, signal) => (await sdk.planTimeTravel({ ...o, path: { id }, body, signal })).data,
  start: async (id, body) => (await sdk.startTimeTravel({ ...o, path: { id }, body })).data,
  run: async (id) => (await sdk.getTimeTravelRun(run(id))).data,
  switch: async (id) => (await sdk.switchTimeTravel(run(id))).data,
  abort: async (id) => (await sdk.abortTimeTravel(run(id))).data,
  undo: async (id, confirm) => (await sdk.undoTimeTravel({ ...run(id), body: { confirm } })).data,
  deployed: async (id) => arr((await sdk.listEnvironmentDeployments({ ...o, path: { id }, query: { limit: 200 } })).data.items),
};

const b = backendOf<TravelApi>(live, () => import("./mock").then((m) => m.mockTravel()));
export const travelApi = b.api;
/** Tests: replace the backend. */
export const setTravelApi = b.setOverride;
