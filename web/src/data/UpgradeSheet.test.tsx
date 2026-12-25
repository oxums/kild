// The sheet as it is drawn, against the mock: no stage crashes, what is said
// where, and that going back asks first what would be lost.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "@/app/queryClient";
import { confirm, type ConfirmOptions } from "@/ui/confirm";
import { openUpgrade } from "./store";
import { UpgradeCard } from "./Upgrade";
import { UpgradeHost } from "./UpgradeHost";
import { setUpgradeApi, type UpgradeApi, type UpgradeRun, type UpgradeState } from "./upgrade-logic";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn() }));
vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));
vi.mock("@/settings/store", async (real) => ({ ...(await real<object>()), ensureAllDefs: async () => {} }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const now = new Date().toISOString();
const later = new Date(Date.now() + 7 * 86_400_000).toISOString();
const run = (p: Partial<UpgradeRun>): UpgradeRun => ({
  id: "rst_1", mode: "rehearsal", state: "done", fromImage: "postgres:16", toImage: "postgres:18", fromMajor: 16, toMajor: 18, method: "dump", why: "Everything is written again, so the new files are clean.",
  steps: ["check", "copy", "upgrade", "compare"].map((name) => ({ name, state: "done", startedAt: now, finishedAt: now, message: "" })),
  startedAt: now, endedAt: now, writesStoppedAt: null, writesResumedAt: null, estimateMs: 40_000, estimateMaxMs: 60_000, sizeBytes: 2 ** 30,
  findings: [], compared: { databases: 1, tables: 3, rows: 9, sequences: 1, extensions: 0, hashed: 3, differences: [] }, error: null, noHarm: false, undoing: false, keptUntil: null, canRevert: false, ...p,
});
const state = (p: Partial<UpgradeState> = {}): UpgradeState => ({
  resourceId: "pg", environmentId: "e1", name: "shop-db", image: "postgres:16", major: 16, supported: true, phase: "idle", rehearsal: null, run: null, revert: null, writes: null, revertWindowMs: 7 * 86_400_000, stopLimitMs: 600_000, ...p,
});
const upgraded = state({ phase: "upgraded", image: "postgres:18", run: run({ mode: "run", keptUntil: later, canRevert: true }) });

let el: HTMLDivElement;
let root: Root;
let current: UpgradeState;
const send = vi.fn<UpgradeApi["act"]>();
const read = vi.fn<UpgradeApi["state"]>();
const ask = vi.mocked(confirm);
const button = (text: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.includes(text));
const has = (text: string) => vi.waitFor(async () => {
  await act(async () => new Promise((r) => setTimeout(r, 0)));
  expect(document.body.textContent).toContain(text);
}, 10_000);

beforeEach(() => {
  queryClient.clear();
  ask.mockReset().mockResolvedValue(false);
  read.mockReset().mockImplementation(async () => current);
  send.mockReset().mockImplementation(async (_, input) => ({
    plan: input.action === "plan" ? { image: input.image!, fromMajor: 16, toMajor: 18, method: "dump", why: "Everything is written again.", sizeBytes: 2 ** 30, needBytes: 2 ** 31, freeBytes: 0, skipLimitMs: 21_600_000, findings: input.image!.includes("full") ? [{ code: "disk_full", level: "block", what: "There is not enough free disk space", why: "It is full.", fix: "Free some.", items: [] }] : [] } : null,
    state: current,
  }));
  setUpgradeApi({ state: read, act: send, logs: async () => {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
  setUpgradeApi(null);
});

const draw = async (s: UpgradeState, says: string, image?: string) => {
  current = s;
  await act(async () => {
    openUpgrade("e1", "pg", image);
    root.render(<QueryClientProvider client={queryClient}><UpgradeHost /></QueryClientProvider>);
  });
  await has(says);
};

describe("the upgrade sheet", () => {
  const failed = (p: Partial<UpgradeRun>) => state({ phase: "failed", run: run({ mode: "run", state: "failed", error: { code: "x", what: "It broke", why: "Because.", fix: "Mend it." }, ...p }) });
  it.each<[string, UpgradeState, string]>([
    ["unsupported", state({ supported: false, reason: "shop-db has no volume." }), "shop-db has no volume."],
    ["plan", state(), "Nothing in the way so far"],
    ["rehearsing", state({ phase: "rehearsing", rehearsal: run({ state: "running", endedAt: null, compared: null }) }), "Stop rehearsal"],
    ["rehearsed", state({ phase: "rehearsed", rehearsal: run({}) }), "Writes will stop for about 40 s"],
    ["stale", state({ phase: "stale", rehearsal: run({}) }), "Rehearse again first"],
    ["running", state({ phase: "running", run: run({ mode: "run", state: "running", endedAt: null, writesStoppedAt: now }) }), "of about 40 s."],
    ["undoing", state({ phase: "running", run: run({ mode: "run", state: "running", endedAt: null, undoing: true, writesStoppedAt: now, error: { code: "x", what: "It broke", why: "", fix: "" } }) }), "Starting 16 again"],
    ["switching", state({ phase: "switching", run: run({ mode: "run", state: "running", endedAt: null, writesStoppedAt: now }) }), "Switching to 18"],
    ["upgraded", upgraded, "Go back to 16…"],
    ["reverting", state({ phase: "reverting", revert: run({ mode: "revert", state: "running", endedAt: null, fromMajor: 18, toMajor: 16 }) }), "Going back to 16"],
    ["back", state({ revert: run({ mode: "revert", fromMajor: 18, toMajor: 16, keptUntil: later }) }), "Back on 16"],
    ["failed without harm", failed({ noHarm: true }), "Still on 16. No data changed."],
    ["failed with harm", failed({ noHarm: false }), "The database may not be running"],
    ["stopped", state({ rehearsal: run({ state: "stopped", noHarm: true }) }), "Rehearsal stopped"],
  ])("draws %s", async (_, s, says) => {
    await draw(s, says);
    expect(document.querySelectorAll('ol[aria-label] > li').length).toBeGreaterThanOrEqual(4);
    expect(document.querySelector("output")).toBeTruthy();
  });

  it("never offers to resume", async () => {
    await draw(failed({ noHarm: true }), "It broke");
    expect(button("Resume")).toBeUndefined();
    expect(button("Rehearse again")).toBeTruthy();
  });
  it("keeps the rehearsal back while something is in the way", async () => {
    await draw(state(), "There is not enough free disk space", "postgres:18-full");
    expect(button("Rehearse on a copy")!.disabled).toBe(true);
  });
  it("asks with the name typed, and sends it", async () => {
    ask.mockResolvedValue(true);
    await draw(state({ phase: "rehearsed", rehearsal: run({}) }), "Upgrade to 18…");
    await act(async () => button("Upgrade to 18…")!.click());
    await vi.waitFor(() => expect(send).toHaveBeenCalledWith("pg", { action: "run", confirm: "shop-db" }));
    expect(ask.mock.calls[0]![0]).toMatchObject({ danger: true, typeToConfirm: "shop-db" });
  });
  it("skips the rehearsal only after saying what is not known then", async () => {
    ask.mockResolvedValueOnce(false).mockResolvedValue(true);
    await draw(state(), "Nothing in the way so far", "postgres:18");
    await act(async () => button("Upgrade without a rehearsal…")!.click());
    expect(ask.mock.calls[0]![0]).toMatchObject({ danger: true, typeToConfirm: "shop-db", confirmLabel: "Upgrade without a rehearsal" });
    expect(send).not.toHaveBeenCalledWith("pg", expect.objectContaining({ action: "run" }));
    await act(async () => button("Upgrade without a rehearsal…")!.click());
    await vi.waitFor(() => expect(send).toHaveBeenCalledWith("pg", { action: "run", image: "postgres:18", method: undefined, skipRehearsal: true, confirm: "shop-db" }));
  });
  it("shows what the server refused with", async () => {
    await draw(state({ phase: "rehearsed", rehearsal: run({}) }), "Rehearse again");
    send.mockRejectedValueOnce(Object.assign(new Error("A backup of this database runs")));
    await act(async () => button("Rehearse again")!.click());
    await has("A backup of this database runs");
  });
});

describe("going back from the card", () => {
  const card = async (writes: UpgradeState["writes"]) => {
    current = { ...upgraded, writes };
    await act(async () => root.render(<QueryClientProvider client={queryClient}><UpgradeCard target={{ envId: "e1", id: "pg" }} s={current} on /></QueryClientProvider>));
    await has("Upgraded to 18");
    ask.mockResolvedValue(true);
    await act(async () => button("Go back…")!.click());
    await vi.waitFor(() => expect(send).toHaveBeenCalled());
    return ask.mock.calls[0]![0] as ConfirmOptions;
  };
  it("asks the database first, and saves by default when something would be lost", async () => {
    const asked = await card({ known: true, rows: 12 });
    expect(read).toHaveBeenCalledWith("pg", true);
    expect(asked.typeToConfirm).toBe("shop-db");
    expect(send).toHaveBeenCalledWith("pg", { action: "revert", confirm: "shop-db", saveFirst: true });
  });
  it("treats unknown like a loss", async () => {
    expect((await card({ known: false, rows: 0 })).typeToConfirm).toBe("shop-db");
    expect(send).toHaveBeenCalledWith("pg", { action: "revert", confirm: "shop-db", saveFirst: true });
  });
  it("needs no typing when nothing was written", async () => {
    expect((await card({ known: true, rows: 0 })).typeToConfirm).toBeUndefined();
    expect(send).toHaveBeenCalledWith("pg", { action: "revert", confirm: "shop-db", saveFirst: undefined });
  });
});
