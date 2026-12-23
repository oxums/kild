// The warm pool card as it is drawn, against a backend each test sets up: not
// available and the way out, counts before a share, every state of a template,
// the slider's cost before its one save, and delete with its confirm. Then the
// mock, and the arithmetic of the cost.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { MockServer } from "@/mock/server";
import { putResolved } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setPoolApi, type PoolApi, type SandboxPool, type Template } from "./api";
import { backendWay, brokenWhy, costText, poolCost, shortWhy, templateNotes, templateState, waitingText, warmStarts } from "./logic";
import { createMockPool } from "./mock";
import { PoolCard } from "./PoolCard";

const go = vi.hoisted(() => vi.fn());
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => go, Link: ({ children }: { children: ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn(async (p: Promise<unknown>, m: { success: (v: unknown) => unknown }) => m.success(await p)) }) }));
const live = vi.hoisted(() => new Set<(ev: object) => void>());
const config = vi.hoisted(() => new Set<(ev: object) => void>());
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (topic: string | null, on?: (ev: object) => void) =>
    useEffect(() => {
      const to = topic === "nodes" ? live : topic === "config.instance" ? config : undefined;
      if (!to || !on) return;
      to.add(on);
      return () => void to.delete(on);
    });
  return { ...(await real<object>()), useTopic, useLiveStatus: () => "open" };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
Element.prototype.scrollIntoView = () => {}; // jsdom has none, and an open menu calls it

const GiB = 2 ** 30;
const tpl = (p: Partial<Template> = {}): Template => ({
  id: "sbtpl_1", environmentId: "env_1", projectId: "prj_1", image: "alpine:3", cpu: 1, memoryBytes: GiB, network: "isolated", backend: "cmp_vm", state: "ready",
  copies: 3, inUse: 0, waiting: 0, served: 0, missed: 0, sizeBytes: GiB, usedAt: "2026-12-23T10:00:00Z", madeAt: "2026-12-23T09:00:00Z", ...p,
});
const NODE = { backend: "cmp_vm", name: "Server", waiting: 0, memoryBytes: 0, memoryLimit: 4 * GiB, memoryFree: 9 * GiB, sizeBytes: GiB };
const POOL: SandboxPool = { enabled: true, snapshots: 3, running: 0, maxMemoryPercent: 10, maxBytes: 50 * GiB, served: 12, missed: 3, nodes: [NODE], templates: [tpl()] };
const OFF: SandboxPool = { ...POOL, enabled: false, reason: "Warm starts need a machine with KVM.", nodes: [], templates: [], served: 0, missed: 0 };
const comp = (id: string, component: string, enabled = true) => ({ id, name: id, component, kind: "c", enabled, state: "serving" }) as ComponentInstance;
const VM = comp("cmp_vm", "c/microvm");
const GVISOR = comp("cmp_gv", "c/gvisor");

let el: HTMLDivElement;
let root: Root;
let pool: SandboxPool;
let comps: ComponentInstance[];
const get = vi.fn<PoolApi["get"]>(async () => structuredClone(pool));
const set = vi.fn<PoolApi["set"]>(async (b) => structuredClone((pool = { ...pool, ...b })));
const removeTemplate = vi.fn<PoolApi["removeTemplate"]>(async (id) => void (pool = { ...pool, templates: pool.templates.filter((t) => t.id !== id) }));
const setSetting = vi.fn(async (key: string, value: unknown, ref: object) => ({ key, value, source: "override", ref }));

const sleep = (ms: number) => act(async () => new Promise((r) => setTimeout(r, ms)));
const draw = async (scope?: string) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><PoolCard scope={scope} /></QueryClientProvider>));
  await sleep(20);
};
const button = (text: string) => [...document.body.querySelectorAll<HTMLElement>("button, [role=menuitem]")].find((b) => b.textContent?.trim().startsWith(text) || b.getAttribute("aria-label") === text);
const click = async (text: string) => {
  for (let i = 0; i < 100 && !button(text); i++) await sleep(20); // a busy machine is slow
  const b = button(text);
  expect(b, text).toBeTruthy();
  await act(async () => b!.click());
  await sleep(b!.getAttribute("role") === "menuitem" ? 300 : 20); // a menu row blinks before it runs
};
const value = async (i: HTMLInputElement, v: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(i, v);
    i.dispatchEvent(new Event("input", { bubbles: true }));
    i.dispatchEvent(new Event("change", { bubbles: true }));
  });
const cost = () => el.querySelector("[data-cost]")?.textContent;
const slider = () => el.querySelector<HTMLInputElement>("input[type=range]")!;
const number = () => el.querySelector<HTMLInputElement>("input[type=number]")!;

beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  pool = structuredClone(POOL);
  comps = [VM];
  vi.clearAllMocks();
  setPoolApi({ get, set, removeTemplate });
  setApi({
    components: async () => comps,
    projects: async () => ({ projects: [{ id: "prj_1", name: "Shop" }], environments: [{ id: "env_1", projectId: "prj_1", name: "production" }] }),
    settings: async () => ({ defs: [], values: [] }),
    setSetting,
  } as unknown as KildApi);
  putResolved({ key: "sandbox.backend", source: "default" });
  putResolved({ key: "sandbox.pool.running", source: "default" });
  putResolved({ key: "ui.settings.debounce", value: 60, source: "override", ref: { scope: "user" } });
  queryClient.setQueryData(qk.session, { user: { id: "usr_1", role: "owner" }, setupComplete: true });
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPoolApi(null);
  queryClient.clear();
});

describe("without warm starts", () => {
  it("says why and leads to Components when there is no c/microvm", async () => {
    pool = OFF;
    comps = [GVISOR];
    await draw();
    expect(el.textContent).toContain("Warm starts need a machine with KVM.");
    expect(button("Use microVMs")).toBeUndefined();
    await click("Add c/microvm in Components");
    expect(go).toHaveBeenCalledWith({ to: "/components", hash: "add" });
  });

  it("offers the c/microvm there is, and sets sandbox.backend only after the confirm", async () => {
    pool = OFF;
    comps = [GVISOR, VM];
    await draw();
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click("Use microVMs for sandboxes");
    expect(setSetting).not.toHaveBeenCalled();
    await click("Use microVMs for sandboxes");
    expect(vi.mocked(confirm).mock.lastCall![0].body).toContain("stay where they are");
    expect(setSetting.mock.lastCall!.slice(0, 3)).toEqual(["sandbox.backend", "cmp_vm", { scope: "instance" }]);
    expect(button("Use microVMs for sandboxes")).toBeUndefined(); // sandboxes run on it now
  });

  it("says so when the pool is on but sandboxes use another backend", async () => {
    comps = [GVISOR, VM];
    await draw();
    expect(el.textContent).toContain("New sandboxes run on cmp_gv, which starts every one of them cold");
    expect(button("Use microVMs for sandboxes")).toBeTruthy();
  });

  it("is not there for a project's settings or for people who are no admins", async () => {
    await draw("project:prj_1");
    expect(el.innerHTML).toBe("");
    queryClient.setQueryData(qk.session, { user: { id: "usr_2", role: "member" }, setupComplete: true });
    await draw();
    expect(el.innerHTML).toBe("");
    expect(get).not.toHaveBeenCalled();
  });

  it("shows what went wrong and tries again", async () => {
    get.mockRejectedValueOnce(new ApiError(503, "Not now", "The database is busy.", "busy"));
    await draw();
    expect(el.querySelector("[role=alert]")?.textContent).toContain("The database is busy.");
    await click("Try again");
    expect(el.textContent).toContain("12 of 15 starts were warm");
  });
});

describe("the pool", () => {
  it("shows counts and a share, and no share before the first start", async () => {
    await draw();
    expect(el.textContent).toContain("12 of 15 starts were warm");
    expect(el.textContent).toContain("80%");
    pool = { ...POOL, served: 0, missed: 0, templates: [] };
    await act(async () => live.forEach((on) => on({ kind: "sandbox.pool.changed" })));
    await sleep(1100);
    expect(el.textContent).toContain("No starts yet");
    expect(el.textContent).not.toContain("%");
    expect(el.textContent).toContain("The first sandbox of an image starts cold");
  });

  it("reads the pool once for a burst of events", async () => {
    await draw();
    get.mockClear();
    await act(async () => { for (let i = 0; i < 5; i++) live.forEach((on) => on({ kind: "sandbox.pool.changed" })); });
    await sleep(1100);
    expect(get).toHaveBeenCalledTimes(1);
  });

  it("reads the pool again when a setting behind its numbers changed, and not for another one", async () => {
    await draw();
    get.mockClear();
    await act(async () => config.forEach((on) => on({ kind: "config.changed", id: "sandbox.image" })));
    await sleep(1100);
    expect(get).not.toHaveBeenCalled();
    pool = { ...POOL, maxBytes: 80 * GiB };
    await act(async () => config.forEach((on) => on({ kind: "config.changed", id: "sandbox.snapshot.max_bytes" })));
    await sleep(1100);
    expect(el.textContent).toContain("of 80 GiB");
  });

  it("says why nothing can start on a machine without KVM and leads to the component", async () => {
    comps = [{ ...VM, state: "degraded", stateMessage: "/dev/kvm is missing." } as ComponentInstance];
    await draw();
    expect(el.textContent).toContain("MicroVMs do not work here");
    expect(el.textContent).toContain("/dev/kvm is missing.");
    await click("Open component");
    expect(go).toHaveBeenCalledWith({ to: "/components/$id", params: { id: "cmp_vm" } });
  });

  it("shows each state of a template with its reasons, and the rest on demand", async () => {
    pool.nodes = [{ ...NODE, waiting: 2, memoryBytes: 2 * GiB, short: true }];
    pool.templates = [
      tpl({ served: 9, missed: 1, lastMiss: "all of its copies were taken" }),
      tpl({ id: "sbtpl_2", image: "node:26", state: "making", making: true, copies: 0 }),
      tpl({ id: "sbtpl_3", image: "bad:1", state: "failed", copies: 0, error: "the image has no /bin/sh." }),
      tpl({ id: "sbtpl_4", image: "py:3", warmupError: "exit 1", stale: "its image has a new version", making: true, environmentId: "env_gone" }),
      tpl({ id: "sbtpl_5", image: "last:1" }),
    ];
    await draw();
    for (let i = 0; i < 50 && !el.textContent?.includes("Shop"); i++) await sleep(20);
    const row = (id: string) => el.querySelector(`[data-template=${id}]`);
    expect(el.textContent).toContain("2 machines wait, 2 GiB of 4 GiB");
    expect(el.textContent).toContain("2 GiB of 4 GiB: ");
    expect(row("sbtpl_1")?.textContent).toMatch(/3 copies ready.*1 vCPU, 1 GiB · Shop, production.*9 warm, 1 cold.*Last cold start: all of its copies were taken\./);
    expect(row("sbtpl_2")?.textContent).toContain("Being made");
    expect(row("sbtpl_2")?.querySelector(".ld-trace")).toBeTruthy();
    expect(row("sbtpl_3")?.textContent).toMatch(/Failed.*It could not be made: the image has no \/bin\/sh\.(?!\.)/);
    expect(row("sbtpl_4")?.textContent).toMatch(/A deleted environment.*A new one is being made: its image has a new version\. This one serves until then\..*warm-up command failed.*exit 1\./);
    expect(row("sbtpl_5")).toBeNull();
    await click("Show all 5");
    expect(row("sbtpl_5")).toBeTruthy();
  });

  it("shows the cost while the slider moves and saves once", async () => {
    await draw();
    expect(cost()).toContain("Takes no memory");
    await value(slider(), "2");
    expect(cost()).toBe("Up to 2 machines, 2 GiB of 4 GiB.");
    await value(slider(), "6");
    expect(cost()).toContain("Up to 4 machines, 4 GiB. All would take 6 GiB");
    expect(set).not.toHaveBeenCalled();
    await sleep(120);
    expect(set.mock.calls).toEqual([[{ running: 6 }]]);
    expect(number().value).toBe("6");
  });

  it("takes more than the slider's end from the number field, and follows the setting's own row", async () => {
    await draw();
    await value(number(), "25");
    await act(async () => number().dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true })));
    await sleep(120);
    expect(set.mock.calls).toEqual([[{ running: 25 }]]);
    expect(slider().value).toBe("10");
    await act(async () => putResolved({ key: "sandbox.pool.running", value: 1, source: "override", ref: { scope: "instance" } }));
    expect(number().value).toBe("1");
  });

  it("goes back to what is saved when the server refuses", async () => {
    set.mockRejectedValueOnce(new ApiError(409, "Set outside Kild", "sandbox.pool.running is set by KILD_X; change it there.", "setting_locked"));
    await draw();
    await value(slider(), "3");
    await sleep(120);
    expect(number().value).toBe("0");
    expect(vi.mocked(toast).mock.lastCall![0].description).toContain("change it there");
  });

  it("deletes a template only after the confirm", async () => {
    await draw();
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click("More for alpine:3");
    await click("Delete template…");
    expect(removeTemplate).not.toHaveBeenCalled();
    await click("More for alpine:3");
    await click("Delete template…");
    expect(vi.mocked(confirm).mock.lastCall![0].body).toContain("Sandboxes that started from it go on");
    expect(removeTemplate).toHaveBeenCalledWith("sbtpl_1");
    expect(el.querySelector("[data-template]")).toBeNull();
  });
});

describe("the arithmetic and words", () => {
  it("fills each machine up to its own limit, the template used last first", () => {
    const p = {
      nodes: [NODE, { ...NODE, backend: "b2", memoryLimit: 1 * GiB }],
      templates: [tpl({ memoryBytes: 3 * GiB }), tpl({ id: "x" }), tpl({ id: "y", backend: "b2" }), tpl({ id: "z", state: "failed" })],
    };
    expect(poolCost(p, 2)).toEqual({ count: 3, bytes: 5 * GiB, wanted: 10 * GiB, limit: 5 * GiB });
    expect(costText(p, 2)).toContain("on all machines together");
    expect(costText({ nodes: [{ ...NODE, memoryLimit: 0 }], templates: [tpl()] }, 1)).toContain("None will wait");
    expect(costText({ nodes: [NODE], templates: [] }, 3)).toContain("no template");
  });
  it("counts one and none in words, and says 100% only for all", () => {
    expect(waitingText(NODE)).toBe("No machine waits");
    expect(waitingText({ ...NODE, waiting: 1, memoryBytes: GiB, memoryLimit: 0 })).toBe("1 machine waits, 1 GiB");
    expect(warmStarts({ served: 1, missed: 0 })).toEqual({ text: "1 of 1 start was warm", share: 100 });
    expect(warmStarts({ served: 999, missed: 1 }).share).toBe(99);
    expect(templateNotes(tpl())).toEqual([]);
  });
  it("says why fewer machines wait than asked for", () => {
    const p = { running: 3, maxMemoryPercent: 10, templates: [tpl({ waiting: 1 }), tpl({ id: "x", memoryBytes: 2 * GiB })] };
    const n = { ...NODE, waiting: 1, short: true };
    expect(shortWhy({ ...n, short: undefined }, p)).toBeUndefined();
    expect(shortWhy(n, p)).toBe("no room for more");
    expect(shortWhy({ ...n, memoryFree: GiB / 2 }, p)).toBe("too little free memory");
    expect(shortWhy({ ...n, memoryLimit: 0 }, p)).toContain("not known");
    expect(shortWhy(n, { ...p, maxMemoryPercent: 0 })).toBe("sandbox.pool.max_memory is 0");
  });
  it("names what a template has ready, and what is wrong with a backend", () => {
    expect(templateState(tpl({ copies: 3, waiting: 2 }))).toBe("3 copies and 2 machines ready");
    expect(templateState(tpl({ copies: 0, waiting: 1 }))).toBe("1 machine ready");
    expect(templateState(tpl({ copies: 0 }))).toBe("Ready");
    expect(brokenWhy([VM], "cmp_vm")).toBeUndefined();
    expect(brokenWhy([{ ...VM, state: "degraded", stateMessage: "No KVM.", fix: "Turn it on." } as ComponentInstance], "cmp_vm")).toBe("Turn it on.");
  });
  it("picks the backend as the server does", () => {
    // Another machine's gVisor is not where sandboxes go on their own.
    expect(backendWay([VM, { ...GVISOR, node: "node_1" } as ComponentInstance], "", [])).toBeUndefined();
    expect(backendWay([VM], "", [])).toBeUndefined();
    expect(backendWay([GVISOR, VM], "", [])).toMatchObject({ to: VM, used: "cmp_gv" });
    expect(backendWay([GVISOR, VM], "cmp_vm", [])).toBeUndefined();
    expect(backendWay([GVISOR], "agent:vm", ["agent:vm"])).toBeUndefined();
    expect(backendWay([comp("off", "c/microvm", false)], "", [])).toMatchObject({ off: { id: "off" }, to: undefined, used: undefined });
  });
});

it("the mock starts machines after the slider moved, and stops at the limit", async () => {
  const m = createMockPool(new MockServer(), 0);
  expect((await m.get()).nodes[0]!.waiting).toBe(0);
  await m.set({ running: 5 });
  m.tend();
  expect((await m.get()).nodes[0]!.waiting).toBeGreaterThan(0);
  for (let i = 0; i < 10; i++) m.tend();
  const p = await m.get();
  expect(p.nodes[0]!.memoryBytes).toBeLessThanOrEqual(p.nodes[0]!.memoryLimit);
  expect(p.nodes[0]!.short).toBe(true);
  await m.removeTemplate("sbtpl_alpine");
  expect((await m.get()).templates.map((t) => t.id)).not.toContain("sbtpl_alpine");
  await expect(m.set({ running: 101 })).rejects.toMatchObject({ status: 422 });
  await m.set({ snapshots: 0 });
  expect(await m.get()).toMatchObject({ enabled: false, reason: expect.stringContaining("sandbox.pool.snapshots") });
});
