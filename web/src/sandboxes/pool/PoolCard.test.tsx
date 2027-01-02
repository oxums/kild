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
import { putResolved } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setPoolApi, type PoolApi, type SandboxPool, type Template } from "./api";
import { backendWay } from "./logic";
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

it("is there when the list of components fails, and does not ask for that without end", async () => {
  const components = vi.fn(() => (components.mock.calls.length > 9 ? new Promise(() => {}) : Promise.reject(new ApiError(503, "Busy"))));
  setApi({ components, projects: async () => ({ projects: [], environments: [] }), settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  await draw();
  await sleep(100);
  expect(slider()).toBeTruthy();
  expect(components.mock.calls.length).toBeLessThan(4);
});

describe("without warm starts", () => {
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

  it("is not there for a project's settings or for people who are no admins", async () => {
    await draw("project:prj_1");
    expect(el.innerHTML).toBe("");
    queryClient.setQueryData(qk.session, { user: { id: "usr_2", role: "member" }, setupComplete: true });
    await draw();
    expect(el.innerHTML).toBe("");
    expect(get).not.toHaveBeenCalled();
  });
});

describe("the pool", () => {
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
