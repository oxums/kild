// What a person can start: never without the name, never from a plan that is not
// there yet or not today's any more, and no button for what can't be done.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { getAction, type ActionCtx } from "@/actions/registry";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { putResolved } from "@/settings/store";
import "../life/actions";
import { setHistoryApi, type HistoryApi } from "../life/api";
import { HistorySheet } from "../life/HistorySheet";
import type { LifeUi } from "../life/store";
import type { ConfirmOptions } from "@/ui/confirm";
import { DELETES } from "@/ui/confirm-deletes";
import type { MenuEntry } from "@/ui/menu-types";
import { setTravelApi, type Ask, type Plan, type Row, type Run, type RunView, type Since, type State, type TravelApi } from "./api";
import { keepPoint } from "./ops";
import { putRun } from "./queries";
import { UndoBar } from "./UndoBar";

/** drift: the server's clock minus this browser's. */
const seams = vi.hoisted(() => ({ drift: 0, menu: [] as unknown[], confirm: vi.fn(), toast: vi.fn() }));
vi.mock("@/app/router", () => ({ router: { navigate: vi.fn(async () => {}) } }));
vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));
vi.mock("@/live/client", async (real) => ({ ...(await real<object>()), serverNow: () => Date.now() + seams.drift }));
vi.mock("@/ui/confirm", async (real) => ({ ...(await real<object>()), confirm: seams.confirm }));
vi.mock("@/ui/toast", async (real) => ({ ...(await real<object>()), toast: seams.toast }));
vi.mock("@/ui/context-menu", async (real) => ({ ...(await real<object>()), openContextMenu: (_: unknown, get: () => unknown[]) => void (seams.menu = get()), useContextMenu: (get: () => unknown[]) => () => void (seams.menu = get()) }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const H = 3_600_000;
const T = Math.floor(Date.now() / 1000) * 1000;
const iso = (t: number) => new Date(t).toISOString();
const at = T - 3 * H;

const row = (o: Partial<Row> = {}): Row => ({ resourceId: "pg", name: "Postgres", kind: "database", engine: "postgres", does: "returns", inCopy: "returns", source: "point", at: iso(at), notes: [], volumes: [], ...o }) as Row;
const planOf = (ask: Ask, o: Partial<Plan> = {}): Plan =>
  ({ environmentId: "e1", at: ask.at ?? iso(at), what: ask.what, token: "t1", revision: 3, head: 3, rows: [row()], same: null, back: { ok: true, problems: [] }, copy: { ok: true, problems: [] }, copyNotes: [], rotated: [], undoKeepMs: 168 * H, ...o }) as unknown as Plan;
const run = (o: Partial<Run> = {}): Run =>
  ({ id: "r1", projectId: "p1", environmentId: "e1", intoEnvironmentId: "e1", intoName: "staging", mode: "back", what: "everything", at: iso(at), auto: true, state: "preparing", createdAt: iso(T), updatedAt: iso(T), items: [], services: [], notes: [], error: null, readyAt: null, readyUntil: null, downFrom: null, downTo: null, doneAt: null, undoUntil: null, keptUntil: null, ...o }) as Run;
const state = { environmentId: "e1", read: T, enabled: true, canEdit: true, canGoBack: true, canCopy: true, abilities: [{ resourceId: "pg", name: "Postgres", kind: "database", way: "points", stays: false, points: true, windows: [], gaps: [], backups: [] }], points: [{ id: "p1", environmentId: "e1", seq: 1, at: iso(at), reason: "schedule", name: "", state: "done", kept: false, missed: [], wide: false, parts: [] }], usedBytes: 0, runs: [], schedule: { schedule: "hourly", resources: [], keepLast: 5, keepHourly: 24, keepDaily: 7, keepWeekly: 4, beforeDeploy: true, undoKeepMs: 168 * H, timeZone: "UTC" }, nextAt: null, paused: null, failed: null } as unknown as State;

let mine: () => Promise<State>;
let runs: Run[];
let since: Since | null;
/** Instead of runs and since. */
let view: (() => Promise<RunView>) | null;
let draft: object | null;
/** Everything stays as it is when going back. */
let marked: boolean;
let changes: object[];
let deployed: object[];
/** Whether the server applies a mark as soon as it is staged. */
let atOnce: boolean;
/** What is in the draft. */
let waiting: object[];
let projects: () => Promise<object>;
const restorePlan = vi.fn<() => Promise<object>>();
const revision = vi.fn<(envId: string, n: number) => Promise<object>>();
const compare = vi.fn<() => Promise<object>>();
const plan = vi.fn<(ask: Ask) => Promise<Plan>>();
const start = vi.fn<TravelApi["start"]>();
const undo = vi.fn<TravelApi["undo"]>();
const set = vi.fn<TravelApi["set"]>();
const take = vi.fn<TravelApi["take"]>();
const update = vi.fn<TravelApi["update"]>();
const stageUpdate = vi.fn(async (_: string, resourceId: string) => {
  if (!atOnce) waiting.push({ resourceId, path: "config.timeTravel" });
  return { changes: [...waiting] };
});
const applyChangeset = vi.fn(async () => ({}));

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  mine = async () => state;
  runs = [];
  since = null;
  view = null;
  draft = null;
  marked = false;
  changes = [];
  deployed = [];
  atOnce = true;
  waiting = [];
  projects = async () => ({ projects: [], environments: ["staging", "staging then"].map((name, i) => ({ id: `e${i + 1}`, projectId: "p1", name, protected: false, headRevision: 3, createdAt: iso(T - 240 * H) })) });
  queryClient.setDefaultOptions({ queries: { ...queryClient.getDefaultOptions().queries, retryDelay: 1 } });
  revision.mockReset().mockImplementation(async (_, number) => ({ revision: { number, createdAt: iso(at) }, document: { resources: {} }, marks: {}, deployments: {}, diff: { resources: [] } }));
  compare.mockReset().mockResolvedValue({ resources: [] });
  seams.drift = 0;
  seams.menu = [];
  seams.confirm.mockReset().mockResolvedValue(true);
  seams.toast.mockReset();
  for (const f of [stageUpdate, applyChangeset]) f.mockClear();
  set.mockReset().mockResolvedValue(state);
  take.mockReset().mockImplementation(async (_, o) => ({ ...state.points[0]!, id: "new", at: iso(T), kept: o.keep ?? true }));
  update.mockReset().mockImplementation(async (_, __, o) => ({ ...state.points[0]!, kept: o.keep ?? false }));
  plan.mockReset().mockImplementation(async (ask) => planOf(ask));
  start.mockReset().mockImplementation(async (_, b) => (runs = [run({ mode: b.mode })])[0]!);
  undo.mockReset().mockImplementation(async () => (runs = [run({ state: "undoing" })])[0]!);
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  localStorage.clear();
  queryClient.clear();
  setApi({ projects: () => projects(), environmentView: async () => ({ environment: { id: "e1" }, resources: ["pg", "vm1", "vm2"].map((id) => ({ id, name: id, kind: "database", volumes: [], config: { memory: 1, ...(marked && { timeTravel: "stays" }) } })), wires: [], changeset: draft }), stageUpdate, applyChangeset, settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setHistoryApi({ history: async () => ({ items: changes, head: 3 }), point: revision, compare, restorePlan } as unknown as HistoryApi);
  setTravelApi({ state: () => mine(), runs: async () => runs, deployed: async () => deployed, plan: (_: string, ask: Ask) => plan(ask), start, undo, set, take, update, run: (id: string) => view?.() ?? Promise.resolve({ run: runs.find((r) => r.id === id)!, since }) } as unknown as TravelApi);
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
  setTravelApi(null);
  setHistoryApi(null);
  for (const key of ["typed_confirm", "hold_confirm", "spinner_delay"]) putResolved({ key: `ui.feedback.${key}`, value: undefined, source: "default" });
  vi.unstubAllGlobals();
});
const setting = (key: string, value: unknown) => putResolved({ key, value, source: "override", ref: { scope: "user" } });
const offline = () => new ApiError(0, "Can't reach the server", "Check your connection and try again.");

/** Until nothing was read at two looks in a row: what was read is shown then, and what that asks for is read too. A read that never ends holds it up for half a second. */
const settle = async () => {
  for (let i = 0, quiet = 0; i < 40 && quiet < 2; i++) {
    await act(async () => void (await new Promise((r) => setTimeout(r, 12))));
    quiet = queryClient.isFetching() ? 0 : quiet + 1;
  }
};
const show = async (node: ReactNode) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{node}</QueryClientProvider>));
  await settle();
};
const sheet = (o: Partial<NonNullable<LifeUi["history"]>>) => show(<HistorySheet envId="e1" start={{ envId: "e1", ...o }} open onClose={() => {}} />);
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => (b.ariaLabel ?? b.textContent?.trim()) === name);
const press = async (name: string) => {
  const b = button(name);
  if (!b) throw new Error(`There is no button “${name}”: ${text()}`);
  await act(async () => b.click());
  await settle();
};
const type = async (v: string) =>
  act(async () => {
    const input = document.querySelector<HTMLInputElement>('input[placeholder="staging"]')!;
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
const text = () => document.body.textContent!;
/** An entry of the menu that was opened last. */
const entry = (label: string) => (seams.menu as Extract<MenuEntry, { kind: "item" }>[]).find((m) => m.label === label)!;
const choose = async (label: string) => {
  await act(async () => entry(label).onSelect());
  await settle();
};
const radio = async (label: string) => {
  await act(async () => [...document.querySelectorAll<HTMLElement>("button, [role=radio]")].find((b) => b.textContent === label)!.click());
  await settle();
};

describe("going back in place", () => {
  it("asks for the name, sends the plan that was read, and shows the run", async () => {
    await sheet({ at });
    await press("Go back here…");
    expect(button("Go back")!.disabled).toBe(true);
    await type("stag");
    expect(button("Go back")!.disabled).toBe(true);
    await type("staging");
    await press("Go back");
    expect(start.mock.calls).toEqual([["e1", { at: iso(at), what: "everything", mode: "back", token: "t1", auto: true, confirm: "staging" }]]);
    expect(text()).toContain("Nothing that runs is touched.");
  });

  it("reads the plan again when it is not today's any more, and starts nothing", async () => {
    start.mockRejectedValue(new ApiError(409, "The plan changed since you looked at it", "The environment is not what it was.", "plan_stale"));
    await sheet({ at });
    await press("Go back here…");
    await type("staging");
    await press("Go back");
    expect(text()).toContain("Something changed since you looked.");
    expect(plan).toHaveBeenCalledTimes(2);
    expect(start).toHaveBeenCalledTimes(1);
    expect(button("Go back")).toBeUndefined();
  });

  it("keeps the question open with the reason when it is refused", async () => {
    start.mockRejectedValue(new ApiError(409, "There is not enough space", "The copies need 2 GB, and 1 GB is free. Fix: Free some space.", "disk_low"));
    await sheet({ at });
    await press("Go back here…");
    await type("staging");
    await press("Go back");
    expect(text()).toContain("The copies need 2 GB, and 1 GB is free.");
    expect(button("Go back")!.disabled).toBe(false);
  });

  it("can be held once more after a refusal, where names aren't typed", async () => {
    setting("ui.feedback.typed_confirm", false);
    setting("ui.feedback.hold_confirm", 1);
    start.mockRejectedValueOnce(new ApiError(409, "There is not enough space", "The copies need 2 GB, and 1 GB is free. Fix: Free some space.", "disk_low"));
    await sheet({ at });
    await press("Go back here…");
    button("Hold to go back")!.focus();
    for (const n of [1, 2]) {
      await act(async () => void document.activeElement!.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true })));
      await settle();
      expect(start).toHaveBeenCalledTimes(n);
    }
    expect(text()).toContain("Nothing that runs is touched.");
  });

  it("starts once however often Enter is pressed, and the button shows that it is on its way", async () => {
    setting("ui.feedback.spinner_delay", 1);
    start.mockImplementation(() => new Promise(() => {}));
    await sheet({ at });
    await press("Go back here…");
    await type("staging");
    const form = document.querySelector<HTMLInputElement>('input[placeholder="staging"]')!.form!;
    for (const _ of [1, 2]) await act(async () => form.requestSubmit());
    await settle();
    expect(start).toHaveBeenCalledTimes(1);
    expect(button("Go back")!.getAttribute("aria-busy")).toBe("true");
  });

  it("says that today's settings stay where only the data was chosen before", async () => {
    await sheet({ at });
    await radio("Only the data");
    await press("More");
    await choose("Go back here…");
    expect(text()).toContain("Today's settings and versions stay");
    await type("staging");
    await press("Go back");
    expect(start.mock.lastCall![1]).toMatchObject({ mode: "back", what: "data" });
  });
});

it("says before going back what loses its data, what does not start, and how long it can be undone", async () => {
  const mail = row({ resourceId: "d", name: "Mail", does: "settings", starts: "stopped", notes: ["It had not run yet by then, so it is not started. Deploy it to run it."] });
  plan.mockImplementation(async (ask) => planOf(ask, { rows: [row(), row({ resourceId: "b", name: "Redis", does: "empty", at: undefined }), row({ resourceId: "c", name: "Files", kind: "service", does: "removed", volumes: ["files"], at: undefined }), mail] }));
  await sheet({ at });
  await press("Go back here…");
  for (const x of ["Takes out what was written since: Postgres", "Starts without data: Redis", "Removes Files, with its data", "Not started, as it was then: Mail", "It can be undone for 7 days, then the data from before is deleted"]) expect(text()).toContain(x);
});

it("says the same once more where it was asked to wait", async () => {
  const item = (resourceId: string, name: string, source: string) => ({ resourceId, name, source, at: source === "none" ? null : iso(at), state: "ready" });
  runs = [run({ state: "ready", items: [item("pg", "Postgres", "point"), item("old", "Search", "point"), item("vm1", "Redis", "none")] as unknown as Run["items"], removes: [{ resourceId: "vm2", name: "Files", data: true }] })];
  seams.confirm.mockResolvedValue(false);
  await sheet({ run: "r1" });
  await press("Switch now…");
  const asked = seams.confirm.mock.calls[0]![0] as ConfirmOptions;
  expect(asked.title).toMatch(/^Go back to .* now\?$/);
  // Search is not there today: nothing was written to it since.
  expect(asked.body).toMatch(/“staging” stops for a while\.\nWhat was written since goes out of use: Postgres\.\nRemoves Files, with its data\.\nStarts without data: Redis\.\nIt can be undone for 7 days, then the data from before is deleted\.$/);
  await press("Stop");
  expect((seams.confirm.mock.calls[1]![0] as ConfirmOptions).body).toMatch(/^Every copy is ready, and they are deleted/);

  // Nothing is on its way while it asks.
  setting("ui.feedback.spinner_delay", 1);
  seams.confirm.mockImplementation(() => new Promise(() => {}));
  for (const name of ["Switch now…", "Stop"]) {
    await press(name);
    expect(button(name)!.getAttribute("aria-busy")).toBeNull();
  }
});

it("asks before it is stopped as soon as something was copied", async () => {
  const item = (state: string) => [{ resourceId: "pg", name: "Postgres", source: "point", at: iso(at), state }] as unknown as Run["items"];
  runs = [run({ items: item("copying") })];
  await sheet({ run: "r1" });
  seams.confirm.mockResolvedValue(false);
  await press("Stop");
  expect((seams.confirm.mock.lastCall![0] as ConfirmOptions).body).toBe("What was copied so far is deleted. Nothing that runs was touched.");
});

describe("a revision", () => {
  const change = (number: number, t: number) => ({ number, message: `Change ${number}`, author: "Ada", createdAt: iso(t), head: number === 3 });
  beforeEach(() => {
    changes = [change(3, T - H), change(2, T - 5 * H), change(1, T - 9 * H)];
    deployed = [
      { id: "d3", resourceId: "pg", revision: 3, state: "active", createdAt: iso(T - H + 1000), deployStartedAt: iso(T - H + 300_000), title: "" },
      { id: "d2", resourceId: "pg", revision: 2, state: "removed", createdAt: iso(T - 4 * H), title: "" }, // an hour after its settings
    ];
  });

  it("goes back to the last moment it was as it left it, not to the second it was made", async () => {
    await sheet({ revision: 2 });
    await press("Go back here, data too…");
    expect(plan.mock.lastCall![0]).toEqual({ at: iso(T - H - 1000), what: "everything" });
  });

  it("is left alone by somebody who may only look", async () => {
    mine = async () => ({ ...state, canEdit: false, canGoBack: false, canCopy: false });
    await sheet({ revision: 2 });
    expect([button("Go back here, data too…")!.disabled, button("Restore settings…")!.disabled]).toEqual([true, true]);
    expect(text()).toContain("You need edit rights on this environment");
  });

  it("says why it can't be read, and tries again where that can help", async () => {
    revision.mockRejectedValue(new ApiError(404, "Revision not found", "This environment has no revision 2.", "not_found"));
    await sheet({ revision: 2 });
    expect(text()).toContain("This environment has no revision 2.");
    expect(button("Try again")).toBeUndefined();
    await show(null);
    queryClient.clear();
    revision.mockRejectedValue(offline());
    await sheet({ revision: 2 });
    revision.mockResolvedValue({ revision: { number: 2, message: "Two copies", createdAt: iso(at) }, document: { resources: {} }, marks: {}, deployments: {}, diff: { resources: [] } });
    await press("Try again");
    expect(text()).toContain("No differences.");
  });

  it("says what gets another volume with its settings, instead of that no data is rolled back", async () => {
    const said = () => renderToStaticMarkup((seams.confirm.mock.lastCall![0] as ConfirmOptions).body);
    seams.confirm.mockResolvedValue(false);
    const back = { revision: 2, diff: { resources: [{}] }, removes: [], swapped: [] as string[], empty: [] as string[] };
    restorePlan.mockResolvedValue(back);
    await sheet({ revision: 2 });
    await press("Restore settings…");
    expect(said()).toContain("Data is not rolled back.");
    restorePlan.mockResolvedValue({ ...back, swapped: ["API", "Files"] });
    await press("Restore settings…");
    expect(said()).not.toContain("Data is not rolled back.");
    expect(said()).toContain("Get another volume, with its data: API, Files.");
    restorePlan.mockResolvedValue({ ...back, empty: ["Files"] });
    await press("Restore settings…");
    expect(said()).not.toContain("Data is not rolled back.");
    expect(said()).toContain("Come back, maybe without their old data: Files.");
  });

  it("does not go back to what is live", async () => {
    await sheet({ revision: 3 });
    expect(button("Go back here, data too…")!.disabled).toBe(true);
    expect(text()).toContain("This is now");
  });
});

it("keeps a run in view when it ends, also when nobody chose it", async () => {
  runs = [run({ state: "switching" })];
  await sheet({});
  expect(text()).toContain("Switching");
  runs = [run({ state: "done", undoUntil: iso(T + H), updatedAt: iso(T + 1000) })];
  await act(async () => putRun(queryClient, runs[0]!));
  await settle();
  expect(button("Undo…")).toBeDefined();
});

const why = { resourceId: "pg", name: "Postgres", code: "no_data", why: "There is no data of it from then or before.", fix: "Pick a later moment." };

describe("what can't be done", () => {
  it("has no button, says why, and offers the next moment that can", async () => {
    const no = { ok: false, problems: [why] };
    plan.mockImplementation(async (ask) => (ask.at === iso(at - H) ? planOf(ask, { rows: [row({ does: "blocked", after: iso(at) })], back: no, copy: no }) : planOf(ask)));
    await sheet({ at: at - H });
    expect(text()).toContain("It can't go back to this moment");
    expect(text()).toContain(why.why);
    expect([button("Go back here…"), button("Open as a copy…")]).toEqual([undefined, undefined]);
    const near = [...document.querySelectorAll('[role="alert"] button')].find((b) => b.textContent !== "Leave it as it is") as HTMLButtonElement;
    await act(async () => near.click());
    await settle();
    expect(plan.mock.lastCall![0].point).toBe("p1"); // the point of that moment, to the millisecond
    expect(button("Go back here…")!.disabled).toBe(false);
  });

  it.each([true, false])("leaves everything with the same obstacle out with one click (applied at once: %s)", async (now) => {
    atOnce = now;
    const two = ["vm1", "vm2"];
    const no = { ok: false, problems: two.map((id) => ({ resourceId: id, name: id, code: "vm", why: "Kild can't take a virtual machine's disk back yet.", fix: "Mark it." })) };
    plan.mockImplementation(async (ask) => planOf(ask, { rows: two.map((id) => row({ resourceId: id, name: id, does: "blocked" })), back: no, copy: no }));
    await sheet({ at });
    await press("Leave them as they are");
    expect(stageUpdate.mock.calls).toEqual(two.map((id) => ["e1", id, { config: { memory: 1, timeTravel: "stays" } }]));
    expect(applyChangeset.mock.calls).toEqual(now ? [] : [["e1", { deploy: false, message: "vm1 and vm2 stay as they are when the environment goes back" }]]);
    expect(seams.toast).not.toHaveBeenCalled(); // it is live, and the plan shows it
  });

  it("leaves one out from the menu of its row, or mentions it to the agent", async () => {
    plan.mockImplementation(async (ask) => planOf(ask, { rows: [row({ name: "pg" }), row({ resourceId: "old", name: "deleted since", does: "comes_back" })] }));
    await sheet({ at });
    const right = (name: string) => act(async () => void [...document.querySelectorAll("li")].find((l) => l.textContent!.includes(name))!.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true })));
    await right("deleted since");
    expect(seams.menu).toEqual([]); // there is nothing to leave as it is, or to look at
    await right("pg");
    expect(seams.menu.map((m) => (m as { label: string }).label)).toEqual(["Leave it as it is", "Mention to agent"]);
    await choose("Leave it as it is");
    expect(stageUpdate.mock.calls).toEqual([["e1", "pg", { config: { memory: 1, timeTravel: "stays" } }]]);
  });

  it("takes that back in the same place, but not for what can't go back", async () => {
    marked = true;
    atOnce = false;
    plan.mockImplementation(async (ask) => planOf(ask, { rows: [row({ name: "pg", does: "stays" }), row({ resourceId: "vm1", name: "vm1", kind: "vm", does: "stays" })] }));
    await sheet({ at });
    await press("pg and vm1: stay as they are");
    const right = (name: string) => act(async () => void [...document.querySelectorAll("li")].find((l) => l.textContent!.startsWith(name))!.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true })));
    await right("vm1");
    expect(seams.menu.map((m) => (m as { label: string }).label)).toEqual(["Mention to agent"]);
    await right("pg");
    await choose("Let it go back too");
    expect(stageUpdate.mock.calls).toEqual([["e1", "pg", { config: { memory: 1, timeTravel: "auto" } }]]);
    expect(applyChangeset.mock.calls).toEqual([["e1", { deploy: false, message: "pg goes back too when the environment goes back" }]]);
  });

  it("applies nothing of a draft that somebody began meanwhile", async () => {
    const no = { ok: false, problems: [why] };
    plan.mockImplementation(async (ask) => planOf(ask, { rows: [row({ does: "blocked" })], back: no, copy: no }));
    await sheet({ at });
    const said = () => seams.toast.mock.calls.map((c) => (c[0] as { title: string }).title);
    draft = { changes: [{}] };
    waiting = [{}];
    await press("Leave it as it is");
    expect(stageUpdate).toHaveBeenCalledTimes(1);
    expect(said()).toEqual([]); // it is live already, whatever waits in the draft
    atOnce = false;
    await press("Leave it as it is");
    draft = null;
    waiting = [{}]; // and one that came between looking and staging
    await press("Leave it as it is");
    expect(stageUpdate).toHaveBeenCalledTimes(3);
    expect(said()).toEqual(Array(2).fill("Staged: Postgres stays as it is"));
    expect(applyChangeset).not.toHaveBeenCalled();
  });

  it("applies nothing when only some of several could be left out", async () => {
    const two = ["vm1", "vm2"];
    const no = { ok: false, problems: two.map((id) => ({ resourceId: id, name: id, code: "vm", why: "Kild can't take a virtual machine's disk back yet.", fix: "Mark it." })) };
    plan.mockImplementation(async (ask) => planOf(ask, { rows: two.map((id) => row({ resourceId: id, name: id, does: "blocked" })), back: no, copy: no }));
    await sheet({ at });
    stageUpdate.mockResolvedValueOnce({ changes: [{ resourceId: "vm1", path: "config.timeTravel" }] }).mockRejectedValueOnce(offline());
    await press("Leave them as they are");
    expect(stageUpdate).toHaveBeenCalledTimes(2);
    expect(applyChangeset).not.toHaveBeenCalled();
    expect((seams.toast.mock.lastCall![0] as { title: string }).title).toBe("Staged: vm1 stays as it is");
  });

  it("leads to the last moment at which something was there that was deleted right before", async () => {
    plan.mockImplementation(async (ask) => planOf(ask, { rows: ask.at ? [row()] : [row(), row({ resourceId: "n", name: "Nightly", does: "left_out", why: "It was deleted 4 minutes before that.", before: iso(at - H / 12) })] }));
    await sheet({ at, point: "p1" });
    const nightly = [...document.querySelectorAll("li")].find((l) => l.textContent!.includes("Nightly"))!;
    expect(nightly.textContent).toContain("stays outIt was deleted 4 minutes before that.");
    await act(async () => nightly.querySelector("button")!.click());
    await settle();
    expect(plan.mock.lastCall![0]).toEqual({ at: iso(at - H / 12), what: "everything" });
  });

  it("says when the comparison with today can't be read, and tries again", async () => {
    plan.mockImplementation(async (ask) => planOf(ask, { revision: 2 }));
    compare.mockRejectedValue(offline());
    await sheet({ at });
    expect(text()).toContain("Can't reach the server");
    compare.mockResolvedValue({ resources: [] });
    await press("Try again");
    expect(text()).toContain("Nothing that differs today");
  });

  it("offers no second try for a moment that can't be", async () => {
    plan.mockRejectedValue(new ApiError(422, "That moment has not come yet", "It is later than now. Fix: Pick a moment in the past.", "moment_ahead"));
    await sheet({ at });
    expect(text()).toContain("That moment has not come yet");
    expect(button("Try again")).toBeUndefined();
  });

  it("waits for the plan of another choice before anything can be started", async () => {
    await sheet({ at });
    expect(button("Go back here…")!.disabled).toBe(false);
    plan.mockImplementation(() => new Promise(() => {}));
    await radio("Only the data");
    expect(plan.mock.lastCall![0].what).toBe("data");
    expect([button("Go back here…")!.disabled, button("Open as a copy…")!.disabled]).toEqual([true, true]);
  });

  it("does not offer an undo that would not work", async () => {
    runs = [run({ state: "done", undoUntil: iso(T + H) })];
    since = { revisions: 0, resources: [], added: [], stays: [], drops: [], undoKeepMs: H, problem: { code: "machine_away", what: "It can't be undone now", why: "Kild can't reach the data from before: Postgres.", fix: "Bring back the machine it is on, then undo it." } } as unknown as Since;
    await sheet({ run: "r1", ask: "undo" });
    expect(text()).toContain("Bring back the machine it is on, then undo it.");
    expect(text()).not.toContain("It can be undone until");
    expect(button("Undo")).toBeUndefined();
  });

  it("says until when an undo that did not work can be tried again", async () => {
    since = { revisions: 0, resources: [], added: [], stays: [], drops: [], undoKeepMs: H, problem: null };
    runs = [run({ state: "done", undoUntil: iso(T + H), error: { code: "undo_failed", what: "It could not be undone", why: "Postgres did not stop.", fix: "Look at its logs, then undo it again." } as Run["error"] })];
    await sheet({ run: "r1" });
    expect(text()).toContain("An undo did not work, and changed nothing. It can be tried again until");
    expect(button("Undo…")!.disabled).toBe(false);
  });

  it("does not offer the undo of a run on top of which another one was made", async () => {
    runs = [run({ id: "r2", state: "done", undoUntil: iso(T + H), createdAt: iso(T + 1000) }), run({ state: "done", undoUntil: iso(T + H) })];
    await sheet({ run: "r1" });
    expect(text()).toContain("It can be undone once the newer one is.");
    expect(button("Undo…")!.disabled).toBe(true);
    expect(text()).toContain("Undo the newer one first");
  });
});

it("says when a copy was deleted since, instead of opening it", async () => {
  runs = [run({ mode: "copy", state: "done", intoEnvironmentId: "e9", intoName: "staging then", doneAt: iso(T) })];
  await sheet({ run: "r1" });
  expect(text()).toContain("It was deleted since.");
  expect([button("Open the copy"), button("Look at this moment again")].map((b) => !!b)).toEqual([false, true]);
  await show(null);
  await show(<UndoBar envId="e1" />);
  expect(text()).toBe("");
  await show(null);
  await sheet({ run: "r1" });
  projects = () => new Promise(() => {});
  await act(async () => void queryClient.invalidateQueries({ queryKey: ["projects"] }));
  await settle();
  expect(text()).toContain("It was deleted since."); // also while they are read again
  runs = [run({ ...runs[0]!, intoEnvironmentId: "e10", updatedAt: iso(T + 1000) })];
  await act(async () => putRun(queryClient, runs[0]!));
  await settle();
  expect(text()).not.toContain("It was deleted since."); // and this one may be new
});

it("waits for what an undo takes back right after the run, instead of saying that its time is over", async () => {
  runs = [run({ state: "switching" })];
  await sheet({});
  let come: (v: RunView) => void = () => {};
  view = () => new Promise((r) => (come = r));
  runs = [run({ state: "done", undoUntil: iso(T + H), updatedAt: iso(T + 1000) })];
  await act(async () => putRun(queryClient, runs[0]!));
  await settle();
  await press("Undo…");
  expect(text()).toContain("Undo going back?");
  expect(text()).not.toContain("The time for it is over.");
  await act(async () => come({ run: runs[0]!, since: { revisions: 1, resources: [], added: ["Orders"], stays: ["Media", "Mail"], drops: ["Media"], undoKeepMs: H, problem: null } }));
  await settle();
  expect(text()).toContain("Taken back with it: 1 change of settings");
  expect(text()).toContain("Removes what was added since: Orders");
  expect(text()).toContain("Marked since, so left as it is now: Media and Mail");
  expect(text()).toContain("What Media had before is deleted after 1 h");
  expect(button("Undo")).toBeDefined();
});

it("does not say that the time for an undo is over when it can't be read, and tries again", async () => {
  runs = [run({ state: "switching" })];
  await sheet({});
  view = () => Promise.reject(offline());
  runs = [run({ state: "done", undoUntil: iso(T + H), updatedAt: iso(T + 1000) })];
  await act(async () => putRun(queryClient, runs[0]!));
  await settle();
  await press("Undo…");
  expect(text()).toContain("Can't reach the server");
  expect(text()).not.toContain("The time for it is over.");
  view = null;
  since = { revisions: 0, resources: [], added: [], stays: [], drops: [], undoKeepMs: H, problem: null };
  await press("Try again");
  expect(button("Undo")).toBeDefined();
});

it("asks for the name the environment has today, also where it went back under another one", async () => {
  runs = [run({ state: "done", intoName: "before", undoUntil: iso(T + H) })];
  since = { revisions: 0, resources: [], added: [], stays: [], drops: [], undoKeepMs: H, problem: null };
  await sheet({ run: "r1", ask: "undo" });
  expect(text()).toContain("“staging” stops for a while");
  expect(text()).not.toContain("Marked since");
  expect(text()).not.toContain("before”");
  await type("staging");
  await press("Undo");
  expect(undo.mock.calls).toEqual([["r1", "staging"]]);
});

it("leads to the logs of what did not start", async () => {
  const error = { code: "not_started", what: "Worker did not start", why: "It exited with code 1.", fix: "Its deployment's logs say more. Then start again." } as Run["error"];
  runs = [run({ state: "failed", downFrom: iso(T), error, notStarted: { resourceId: "w", name: "Worker", state: "failed", deploymentId: "d1" } })];
  await sheet({ run: "r1" });
  await press("Logs of Worker");
  expect(router.navigate).toHaveBeenLastCalledWith(expect.objectContaining({ search: { sel: "w", tab: "deployments", dep: "d1:runtime" } }));
});

it("opens a copy from the menu also where only the data was chosen", async () => {
  await sheet({ at });
  await radio("Only the data");
  await press("More");
  await choose("Open as a copy…");
  expect(plan.mock.lastCall![0].what).toBe("everything");
  expect(button("Open the copy")).toBeDefined();
});

describe("what this person or this server can't do", () => {
  const buttons = () => ["Go back here…", "Open as a copy…", "Take a point now"].map((n) => button(n)!.disabled);

  it("is off with the reason, not after the name was typed", async () => {
    mine = async () => ({ ...state, enabled: false });
    await sheet({ at });
    expect(buttons()).toEqual([true, true, true]);
    expect(text()).toContain("Time travel is off (timetravel.enabled)");
    await press("More");
    expect(["Open as a copy…", "Go back here…", "Take a point now"].map((l) => entry(l).disabled)).toEqual(Array(3).fill("Time travel is off (timetravel.enabled)"));
  });

  it("is said to somebody who may only look", async () => {
    mine = async () => ({ ...state, canEdit: false, canGoBack: false, canCopy: false });
    runs = [run({ state: "done", undoUntil: iso(T + H) })];
    await sheet({ at });
    expect(buttons()).toEqual([true, true, true]);
    expect(text()).toContain("You need edit and deploy rights on this environment");
    expect(getAction("env.point")!.disabled!({ projectId: "p1", envId: "e1" } as ActionCtx)).toBe("You need edit rights on this environment");
    await show(null);
    await sheet({ run: "r1" });
    expect(button("Undo…")!.disabled).toBe(true);
    await show(null);
    const no = { ok: false, problems: [why] };
    plan.mockImplementation(async (ask) => planOf(ask, { rows: [row({ does: "blocked" })], back: no, copy: no }));
    await sheet({ at: at - H });
    expect(button("Leave it as it is")!.disabled).toBe(true);
    expect(text()).toContain("You need edit rights on this environment");
    await show(null);
    runs = [run()];
    queryClient.clear();
    await show(<UndoBar envId="e1" />);
    await act(async () => void document.querySelector("output > div")!.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true })));
    expect(entry("Stop").disabled).toBe("You need edit and deploy rights on this environment");
  });

  it("is said offline, too, and read again when somebody asks", async () => {
    mine = () => Promise.reject(offline());
    await sheet({ at });
    await press("Why?");
    expect(text()).toContain("Can't reach the server");
    mine = async () => state;
    await press("Try again");
    expect(text()).not.toContain("Can't reach the server");
    expect(button("Take a point now")!.disabled).toBe(false);
  });

  it("says why it can't be read, and offers no second try that can't help", async () => {
    mine = () => Promise.reject(new ApiError(403, "Not allowed", "forbidden: you may not see this environment", "forbidden"));
    await sheet({ at });
    await press("Why?");
    expect(text()).toContain("You may not see this environment.Fix: Ask an owner or admin");
    expect([...document.querySelectorAll('[aria-label="Points in time"] button')].map((b) => b.textContent)).not.toContain("Try again");
  });

  it("leaves the moments of backups open, where nothing else is there", async () => {
    mine = async () => ({ ...state, points: [], abilities: [{ ...state.abilities[0]!, points: false, way: "backup", why: "No snapshots.", backups: [iso(T - 26 * H)] }] });
    await sheet({ at });
    expect(text()).not.toContain("can't go back yet");
    await press("26 h ago");
    expect(plan.mock.lastCall![0].at).toBe(iso(T - 26 * H));
  });
});

it("goes by the server's clock where this browser's is wrong", async () => {
  seams.drift = H; // this one is an hour behind
  mine = async () => ({ ...state, read: T + H, points: [T, T - H].map((t, i) => ({ ...state.points[0]!, id: `q${i}`, at: iso(t) })) });
  await sheet({ at });
  await press("An hour ago");
  expect(plan.mock.lastCall![0].point).toBe("q0");
  runs = [run({ state: "done", undoUntil: iso(T + H / 2) })];
  queryClient.clear();
  await show(<UndoBar envId="e1" />);
  expect(button("Undo…")).toBeUndefined(); // over, half an hour ago
});

it("says on the card what a point lacks", async () => {
  mine = async () => ({ ...state, points: [{ ...state.points[0]!, missed: [{ resourceId: "api", name: "API", why: "Its volume driver btrfs does not answer: connection refused." }] }] });
  await sheet({ at, point: "p1" });
  expect(text()).toContain("Without API: Its volume driver btrfs does not answer");
});

it("asks before a point goes because nobody keeps it any more, and only then", async () => {
  const p = state.points[0]!;
  await keepPoint(p);
  await keepPoint({ ...p, kept: true }); // the schedule has room for it
  expect(update.mock.calls.map((c) => c[2])).toEqual([{ keep: true }, { keep: false }]);
  expect(seams.confirm).not.toHaveBeenCalled();
  update.mockImplementation(async (_, __, o) => {
    if (!o.confirmDelete) throw new ApiError(428, DELETES, 'It is deleted at once. Repeat the request with "confirmDelete": true to confirm.', "confirmation_required");
    return p;
  });
  const kept = () => queryClient.getQueryData<State>(["time-travel", "e1"])!.points[0]!.kept;
  queryClient.setQueryData(["time-travel", "e1"], { ...state, points: [{ ...p, kept: true }] });
  seams.confirm.mockResolvedValueOnce(false);
  expect([await keepPoint({ ...p, kept: true }), kept()]).toEqual([false, true]);
  expect(seams.confirm.mock.lastCall![0]).toMatchObject({ title: "Stop keeping this point?", body: expect.stringMatching(/^.+\. It is deleted at once\.$/) as string });
  expect([await keepPoint({ ...p, kept: true }), kept()]).toEqual([true, false]);
  expect(update.mock.lastCall![2]).toEqual({ keep: false, confirmDelete: true });
});

it("asks nothing any more once somebody else undid it", async () => {
  runs = [run({ state: "done", undoUntil: iso(T + H) })];
  since = { revisions: 0, resources: [], added: [], stays: [], drops: [], undoKeepMs: H, problem: null };
  await sheet({ run: "r1", ask: "undo" });
  expect(button("Undo")).toBeDefined();
  since = null;
  runs = [run({ state: "undone", updatedAt: iso(T + 1000) })];
  await act(async () => putRun(queryClient, runs[0]!));
  await settle();
  expect(text()).toContain("It is undone already.");
  expect(button("Undo")).toBeUndefined();
});

it("sends only what was changed here of a schedule that somebody else changed meanwhile", async () => {
  await sheet({ ask: "schedule" });
  await act(async () => void queryClient.setQueryData(["time-travel", "e1"], { ...state, schedule: { ...state.schedule, keepLast: 9 } }));
  await act(async () => document.querySelector<HTMLElement>('[role=switch][aria-label="Before each deployment"]')!.click());
  await press("Save");
  expect(set.mock.calls).toEqual([["e1", { beforeDeploy: false }]]);
});

it("writes down whose data a point leaves out, so that what is added later is in the next one", async () => {
  const of = (id: string, o: object = {}) => ({ ...state.abilities[0]!, resourceId: id, name: id, ...o });
  const box = (name: string) => document.querySelector<HTMLElement>(`input[type=checkbox][aria-label="${name}"]`)!;
  const send = async (resources: string[], ...names: string[]) => {
    queryClient.clear();
    set.mockClear();
    mine = async () => ({ ...state, abilities: [of("db"), of("media", { stays: true }), of("files", { points: false, stays: true })], schedule: { ...state.schedule, resources } });
    await sheet({ ask: "schedule" });
    for (const n of names) await act(async () => box(n).click());
    await press("Save");
    await act(async () => root.render(null));
    return set.mock.lastCall?.[1].resources;
  };
  expect(await send([], "media")).toEqual(["-media"]); // also of what stays as it is when going back
  expect(await send(["-media"], "media")).toEqual([]);
  expect(await send(["db"], "media")).toEqual(["-files"]); // the list of a script: what it did not name stays left out
  expect(await send(["-media"], "db", "files")).toBeUndefined(); // the last one stays, and what can't be in one is in none
  expect(await send(["-files"], "media")).toEqual(["-media", "-files"]); // also while its driver doesn't answer
});

it("says that every point stays when nothing says for how long", async () => {
  mine = async () => ({ ...state, schedule: { ...state.schedule, keepLast: 0, keepHourly: 0, keepDaily: 0, keepWeekly: 0 } });
  await sheet({ ask: "schedule" });
  expect(text()).toContain("Every point stays.");
});

describe("a typed time", () => {
  const wall = async (v: string) => {
    vi.spyOn(Intl.DateTimeFormat.prototype, "resolvedOptions").mockReturnValue({ timeZone: "Europe/Rome" } as Intl.ResolvedDateTimeFormatOptions);
    await sheet({ at });
    await act(async () => {
      const input = document.querySelector<HTMLInputElement>('input[type="datetime-local"]')!;
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, v);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await settle();
  };
  afterEach(() => vi.mocked(Intl.DateTimeFormat.prototype.resolvedOptions).mockRestore());

  it("that was there twice asks which one", async () => {
    await wall("2026-10-25T02:30:15");
    expect(text()).toContain("02:30:15 happened twice");
    expect(button("Go back here…")).toBeUndefined();
  });

  it("that never was offers the seconds beside it", async () => {
    await wall("2026-03-29T02:30:00");
    expect(text()).toContain("Clocks went forward and skipped that time.");
    expect(button("Go back here…")).toBeUndefined();
    const offer = [...document.querySelectorAll("button")].filter((b) => /01:59:59|03:00:00/.test(b.textContent!));
    expect(offer).toHaveLength(2);
    await act(async () => offer[0]!.click());
    await settle();
    expect(plan.mock.lastCall![0].at).toBe("2026-03-29T00:59:59.000Z");
  });
});

describe("the band", () => {
  const zoom = () => document.querySelector('[aria-label="Zoom"]')!;
  const points = (n: number, gap: number, o: object = {}) => Array.from({ length: n }, (_, i) => ({ ...state.points[0]!, id: `q${i}`, at: iso(T - i * gap), ...o }));

  it.each([
    ["24h", H],
    ["7d", 24 * H],
    ["All", 168 * H],
  ])("starts at %s, where a few points can be seen", async (label, gap) => {
    mine = async () => ({ ...state, points: points(60, gap) });
    await sheet({ at });
    expect(zoom().querySelector('[aria-checked="true"]')!.textContent).toBe(label);
  });

  it("asks for one plan while a key is held down, when it is let go", async () => {
    mine = async () => ({ ...state, points: points(9, H) });
    await sheet({ at: T });
    plan.mockClear();
    const key = (type: string, repeat = false) => act(async () => void document.querySelector('input[type="range"]')!.dispatchEvent(new KeyboardEvent(type, { key: "ArrowLeft", bubbles: true, cancelable: true, repeat })));
    const asked = () => plan.mock.calls.map((c) => c[0].point);
    await key("keydown");
    await settle();
    expect(asked()).toEqual(["q1"]);
    for (let i = 0; i < 4; i++) await key("keydown", true);
    await settle();
    expect(asked()).toEqual(["q1"]);
    await key("keyup");
    await settle();
    expect(asked()).toEqual(["q1", "q5"]);
  });

  it("shows no zoom and no times until they are right", async () => {
    let come: (s: State) => void = () => {};
    mine = () => new Promise((r) => (come = r));
    await sheet({ at });
    expect(zoom().closest(".invisible")).not.toBeNull();
    await act(async () => come(state));
    await settle();
    expect(zoom().closest(".invisible")).toBeNull();
  });

  it("offers the first point once", async () => {
    mine = async () => ({ ...state, points: [] });
    await sheet({ at });
    expect(button("Just one now")).toBeDefined();
    queryClient.clear();
    await show(null);
    mine = async () => ({ ...state, points: points(1, H, { state: "taking" }) });
    await sheet({ at });
    expect(text()).toContain("Taking the first point");
    expect(button("Just one now")).toBeUndefined();
  });

  it("leaves the first of a schedule to the schedule, so that it goes when its time comes", async () => {
    mine = async () => ({ ...state, points: [], schedule: { ...state.schedule, schedule: "" } });
    set.mockImplementation(async () => ({ ...state, points: [] }));
    await sheet({ at });
    await press("Every hour");
    expect([set.mock.calls, take.mock.calls]).toEqual([[["e1", { schedule: "hourly" }]], []]);
    queryClient.clear();
    await show(null);
    mine = async () => ({ ...state, points: [], schedule: { ...state.schedule, schedule: "daily" } });
    await sheet({ at });
    expect(button("Every hour")).toBeUndefined(); // that would change the one it has
    await press("Just one now");
    expect(take.mock.calls).toEqual([["e1", { keep: true }]]);
  });
});

describe("the bar on the canvas", () => {
  it("offers the undo, and stays away once it was closed", async () => {
    runs = [run({ state: "done", undoUntil: iso(T + H) })];
    await show(<UndoBar envId="e1" />);
    expect(button("Undo…")).toBeDefined();
    await press("Hide");
    expect(button("Undo…")).toBeUndefined();
    await show(null);
    await show(<UndoBar envId="e1" />);
    expect(button("Undo…")).toBeUndefined();
  });

  it("keeps the undo beside the news of a copy that was made after it", async () => {
    runs = [run({ id: "r2", mode: "copy", state: "done", doneAt: iso(T), intoName: "staging then" }), run({ state: "done", undoUntil: iso(T + H) })];
    await show(<UndoBar envId="e1" />);
    expect([button("Open"), button("Undo…")].map((b) => !!b)).toEqual([true, true]);
  });

  it("can't be closed while a run goes on", async () => {
    runs = [run()];
    await show(<UndoBar envId="e1" />);
    expect(text()).toContain("Going back to");
    expect(button("Hide")).toBeUndefined();
  });

  it("opens the copy that is ready", async () => {
    runs = [run({ mode: "copy", state: "done", intoEnvironmentId: "e2", intoName: "staging then" })];
    await show(<UndoBar envId="e1" />);
    await press("Open");
    expect(router.navigate).toHaveBeenCalledWith({ to: "/p/$projectId/e/$envId", params: { projectId: "p1", envId: "e2" } });
  });
});
