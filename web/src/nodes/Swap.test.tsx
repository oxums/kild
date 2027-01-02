// Swap (D408, D409): the words of each choice with a machine's numbers, the
// dialog as it is clicked, without swap, away and refused, and the field of a service.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, useState, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { setNodesApi, type HostMemoryView, type Node, type NodesApi, type SwapService, type SwapState } from "./api";
import { nodeMenu, type PageActions } from "./menus";
import { setPlacementApi, type PlacementApi, type SwapHere } from "./placement-api";
import { SwapDialog } from "./SwapDialog";
import { SwapField } from "./SwapField";
import { means, shownSwap, swapMode, swapNote, toSwap, warnings } from "./swap-logic";

const go = vi.hoisted(() => vi.fn());
vi.mock("@/app/router", () => ({ router: { navigate: go } }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn((p: Promise<unknown>, m: { success?: (v: unknown) => unknown }) => p.then((v) => (m.success?.(v), v))) }) }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const GB = 2 ** 30;
const MB = 2 ** 20;
const service = (name: string, p: Partial<SwapService> = {}): SwapService => ({ projectId: "p", environmentId: "e", resourceId: `res_${name}`, name, priority: "normal", setting: "auto", usedBytes: 0, memoryBytes: 300 * MB, limitBytes: 256 * MB, shareBytes: 256 * MB, over: false, paused: false, needsSwap: false, ...p });
const swap = (p: Partial<SwapState> = {}): SwapState => ({
  managedBy: "kild", chosen: false, totalBytes: 4 * GB, freeBytes: 3 * GB, zswap: false, swappiness: 60, countsPercent: 50, sharedOutBytes: 512 * MB,
  areas: [{ name: "/swapfile", kind: "file", device: "nvme", speed: "fast", priority: -2, sizeBytes: 4 * GB, usedBytes: GB, encrypted: true }],
  services: [service("web"), service("api"), service("db", { shareBytes: 0, limitBytes: 0 })],
  ...p,
});
const view = (s?: Partial<SwapState>, error?: string): HostMemoryView => ({
  host: { at: "2026-12-31T10:00:00Z", totalBytes: 16 * GB, availableBytes: 6 * GB, swapTotalBytes: 4 * GB, swapFreeBytes: 3 * GB, anonBytes: 8 * GB, pressureSome: 0, pressureFull: 0, psi: true },
  state: "fine", room: { bytes: 6 * GB, availableBytes: 6 * GB, reservedBytes: 0, lowBytes: GB, zfsBytes: 0 }, steps: [], order: [],
  ...(error ? { error } : { swap: swap(s) }),
});
const node = { id: "node_1", name: "berlin", server: false, arch: "amd64", work: [], checks: [], warnings: [] } as unknown as Node;

let el: HTMLDivElement;
let root: Root;
const closed = vi.fn();
const configure = vi.fn<NodesApi["configure"]>();
const memory = vi.fn<NodesApi["memory"]>();
const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (what: ReactNode) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{what}</QueryClientProvider>));
  await settle();
};
const dialog = () => draw(<SwapDialog node={node} onClose={closed} />);
const text = () => document.body.textContent ?? "";
const button = (label: string) => [...document.querySelectorAll("button")].find((b) => b.textContent === label);
const radio = (label: string) => [...document.querySelectorAll("label")].find((l) => l.textContent?.startsWith(label))!.querySelector("input")!;
const click = async (b: HTMLElement | undefined) => {
  await act(async () => b!.click());
  await settle();
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  memory.mockReset().mockImplementation(async () => view());
  configure.mockReset().mockImplementation(async () => node);
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setNodesApi({ memory, configure } as unknown as NodesApi);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setNodesApi(null);
  setPlacementApi(null);
});

describe("what a choice means", () => {
  it("says it with the numbers of the machine", () => {
    expect(means(swap(), "kild")).toEqual(["50% of what is free counts as room, so fewer services are put to sleep.", "2 services may use up to 512mb together, 1 none."]);
    expect(means(swap(), "system")).toEqual(["Kild counts memory only, so it may put services to sleep while 3.0gb of swap is free.", "Services may use any amount."]);
  });
  it("names services with a limit of their own, with too much there, and that have to wait", () => {
    const s = swap({ services: [service("web", { setting: "off", shareBytes: 0 }), service("api", { over: true }), service("old", { later: "Its container component changes limits only with a deployment" })] });
    expect(means(s, "system")[1]).toBe("The other services may use any amount. web keeps its own limit.");
    expect(means(s, "kild").slice(2)).toEqual(["api has more there than allowed. It comes back as it is used.", "old: its container component changes limits only with a deployment."]);
  });
  it("does not promise room from compressed memory, nor a share to nobody", () => {
    expect(means(swap({ countsPercent: 0, services: [service("db", { shareBytes: 0 })] }), "kild")).toEqual(["It does not count as room, since it takes memory itself.", "No service that runs here gets any: critical ones, databases and queues do not."]);
    expect(means(swap({ services: [] }), "kild")).toHaveLength(1);
  });
  it("warns of what can go wrong with it", () => {
    expect(warnings(swap())).toEqual([]);
    const area = swap().areas[0]!;
    expect(warnings(swap({ areas: [{ ...area, encrypted: false, zfs: true }], swappiness: 0, container: "lxc" }))).toHaveLength(4);
    expect(warnings(swap({ areas: [{ ...area, encrypted: false, kind: "zram", speed: "memory" }] }))).toEqual([]);
  });
});

describe("Manage swap", () => {
  it("is in the menu of a node and of the server, and not while it is away", () => {
    const open = vi.fn();
    const item = (n: Node) => nodeMenu(n, [node], "1.5.0", { swap: open } as unknown as PageActions).find((e) => e.kind === "item" && e.label === "Manage swap…") as { disabled?: unknown; onSelect(): void };
    for (const n of [node, { ...node, id: "server", server: true }]) {
      expect(item(n).disabled).toBe(false);
      item(n).onSelect();
      expect(open).toHaveBeenLastCalledWith(n);
    }
    expect(item({ ...node, stale: true }).disabled).toBe("Kild cannot reach it");
  });
  it("applies the other choice, and only that", async () => {
    await dialog();
    expect(text()).toContain("Swap on berlin");
    expect(text()).toContain("/swapfile");
    expect(radio("Kild").checked).toBe(true);
    expect(button("Apply")!.disabled).toBe(true);
    expect(button("Use the default")).toBeUndefined();
    await click(radio("The system"));
    await click(button("Apply"));
    expect(configure).toHaveBeenCalledWith("node_1", { swap: "system" });
    expect(closed).toHaveBeenCalledOnce();
  });
  it("goes back to the default", async () => {
    memory.mockImplementation(async () => view({ chosen: true, managedBy: "system" }));
    await dialog();
    await click(button("Use the default"));
    expect(configure).toHaveBeenCalledWith("node_1", { swap: "default" });
  });
  it("stays open with the choice when the server refuses", async () => {
    configure.mockRejectedValue(new ApiError(503, "Kild's database does not answer."));
    await dialog();
    await click(radio("The system"));
    await click(button("Apply"));
    expect(closed).not.toHaveBeenCalled();
    expect(radio("The system").checked).toBe(true);
  });
  it("shows the command on a machine without swap, and goes on once there is some", async () => {
    memory.mockImplementation(async () => view({ totalBytes: 0, freeBytes: 0, areas: [], suggestion: { text: "It helps in bad moments.", command: "sudo swapon /swapfile" } }));
    await dialog();
    expect(text()).toContain("This machine has no swap. It helps in bad moments.");
    expect(text()).toContain("sudo swapon /swapfile");
    expect(button("Apply")).toBeUndefined();
    memory.mockImplementation(async () => view());
    await act(async () => queryClient.invalidateQueries());
    await settle();
    expect(radio("Kild").checked).toBe(true);
  });
  it("says why a machine does not tell", async () => {
    memory.mockImplementation(async () => view(undefined, "edge runs an older version of Kild. Update it: kild nodes update edge"));
    await dialog();
    expect(text()).toContain("kild nodes update edge");
    expect(button("Apply")).toBeUndefined();
  });
  it("opens a service that has something there", async () => {
    await dialog();
    await click([...document.querySelectorAll("button")].find((b) => b.textContent?.startsWith("Services here")));
    expect(text()).toContain("up to 256mb");
    await click([...document.querySelectorAll("li button")].find((b) => b.textContent?.startsWith("web")) as HTMLElement);
    expect(go).toHaveBeenCalledWith(expect.objectContaining({ search: { sel: "res_web" } }));
  });
});

describe("the swap of a service", () => {
  const on = (p: Partial<SwapHere> = {}): SwapHere => ({ node: "server", managedBy: "kild", totalBytes: 4 * GB, usedBytes: 0, memoryBytes: 300 * MB, paused: false, autoBytes: 256 * MB, ...p });
  it("knows its three modes", () => {
    expect(["", undefined, "Auto", "off", "512MiB"].map(swapMode)).toEqual(["auto", "auto", "auto", "off", "upto"]);
  });
  it("means the same bytes as the server", () => {
    expect(["1gb", "512mb", "1.5g", "2 gb", "512mib", "off", ""].map(toSwap)).toEqual(["1gib", "512mib", "1.5gib", "2 gib", "512mib", "off", ""]);
    expect(["1gib", "512MiB", "1.5g", "1gb", "auto", undefined].map(shownSwap)).toEqual(["1gb", "512mb", "1.5g", "954mb", "auto", ""]);
  });
  it("says what Automatic is now", () => {
    expect(swapNote([on()], "auto")).toBe("Now 256mb for each replica.");
    expect(swapNote([on(), on({ node: "berlin", autoBytes: -1 })], "auto")).toBe("Now 256mb on the server, any amount on berlin for each replica.");
    expect(swapNote([on({ autoBytes: 0 })], "auto")).toBe("Now none.");
    expect(swapNote([on({ totalBytes: 0, autoBytes: 0 })], "auto")).toBe("No swap on the server, so this changes nothing yet.");
    expect(swapNote([on({ problem: "The cluster decides" })], "auto")).toBe("The cluster decides.");
    expect(swapNote([], "auto")).toBeUndefined();
    expect(swapNote([on({ totalBytes: undefined, autoBytes: undefined })], "auto")).toBeUndefined();
    expect(swapNote([on(), on({ node: "berlin", totalBytes: undefined, autoBytes: undefined })], "auto")).toBe("Now 256mb for each replica.");
    expect(swapNote([on()], "upto", "8gb")).toBe("More than there is on the server: 4.0gb.");
    expect(swapNote([on()], "upto", "1gb")).toBeUndefined();
  });
  it("is Automatic, Off or an amount, and an emptied amount is Automatic only once it is left", async () => {
    setPlacementApi({ swap: async () => [on()] } as unknown as PlacementApi);
    let now: string | undefined;
    const Field = () => {
      const [v, set] = useState<string>();
      now = v;
      return <SwapField id="s" title="Swap" value={v} resourceId="res_1" onChange={set} onBlur={() => {}} />;
    };
    await draw(<Field />);
    expect(text()).toContain("Now 256mb for each replica.");
    await click(button("Off"));
    expect(now).toBe("off");
    await click(button("Up to"));
    expect(now).toBe("256mib"); // the server reads 256mb as 10^6
    expect(document.querySelector("input")!.value).toBe("256mb");
    const input = document.querySelector("input")!;
    const type = async (s: string) => {
      await act(async () => {
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, s);
        input.dispatchEvent(new Event("input", { bubbles: true }));
      });
    };
    await type("");
    expect(document.querySelector("input")).toBe(input);
    await type("1.5g");
    expect(now).toBe("1.5gib");
    await type("1gb");
    expect(now).toBe("1gib");
    expect(input.value).toBe("1gb");
    await type("");
    await act(async () => input.dispatchEvent(new FocusEvent("focusout", { bubbles: true })));
    await settle();
    expect(now).toBeUndefined();
    expect(document.querySelector("input")).toBeNull();
  });
});
