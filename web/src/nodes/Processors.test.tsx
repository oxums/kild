// Images of other processors (D391) as they are drawn and clicked: what each
// row says, on and off with what stops, the menu, and the button at a service
// whose image has no build for its machine.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { wayToRun } from "@/images/platforms";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setNodesApi, type Emulator, type MachineEmulation, type Node, type NodesApi } from "./api";
import { nodeMenu } from "./menus";
import { emulateSomewhere } from "./ops";
import { Processors } from "./Processors";
import { nk, useEmulation } from "./queries";

const go = vi.hoisted(() => vi.fn());
vi.mock("@/app/router", () => ({ router: { navigate: go } }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn((p: Promise<unknown>) => p) }) }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const x = (architecture: Emulator["architecture"], p: Partial<Emulator> = {}): Emulator => ({ architecture, state: "off", services: [], ...p });
const machine = (p: Partial<MachineEmulation> = {}): MachineEmulation => ({ node: "server", name: "server", architecture: "amd64", emulators: [x("arm64"), x("riscv64")], ...p });
const node = { id: "server", name: "server", server: true, arch: "amd64", work: [], checks: [], warnings: [] } as unknown as Node;
const shop = { id: "res_1", name: "shop", projectId: "p", environmentId: "e" };

let el: HTMLDivElement;
let root: Root;
let all: MachineEmulation[];
const emulate = vi.fn<NodesApi["emulate"]>();
const stop = vi.fn<NodesApi["stopEmulating"]>();

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
function Page() {
  const q = useEmulation(true);
  return <Processors n={node} m={q.data?.[0]} error={q.error} />;
}
const draw = async () => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><Page /></QueryClientProvider>));
  await settle();
};
const text = () => el.textContent ?? "";
const button = (name: string) => el.querySelector<HTMLButtonElement>(`button[aria-label="${name}"]`);
const click = async (b: Element | null) => {
  await act(async () => (b as HTMLElement).click());
  await settle();
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  all = [machine()];
  emulate.mockReset().mockImplementation(async (_, arch) => void (all[0]!.emulators = all[0]!.emulators.map((e) => (e.architecture === arch ? x(e.architecture, { state: "on", by: "kild", version: "10.2.3" }) : e))));
  stop.mockReset().mockImplementation(async () => machine());
  const list = async () => ({ nodes: all.map((m) => ({ id: m.node, role: m.name === "forge" ? "builds" : "services" })) });
  setNodesApi({ list, emulation: async (node?: string) => structuredClone(all.filter((m) => !node || m.node === node)), emulate, stopEmulating: stop } as unknown as NodesApi);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setNodesApi(null);
});

describe("the processors of a machine", () => {
  it("has its own and a button for each other one, and turns it on", async () => {
    await draw();
    expect(text()).toContain("x86-64Its own");
    await click(button("Turn on ARM64 emulation"));
    expect(emulate).toHaveBeenCalledWith("server", "arm64");
    expect(text()).toContain("QEMU 10.2.3");
    expect(button("Turn off ARM64 emulation")).not.toBeNull();
    expect(confirm).not.toHaveBeenCalled();
  });
  it("says what is in the way, with the command, and looks again", async () => {
    all = [machine({ emulators: [x("arm64", { state: "blocked", detail: "This machine is a container.", fix: "Install QEMU around it.", command: "sudo apt-get install -y qemu-user-static" }), x("riscv64", { state: "problem", detail: "No answer.", fix: "Try again." })] })];
    await draw();
    expect(text()).toContain("This machine is a container.");
    expect(text()).toContain("sudo apt-get install -y qemu-user-static");
    expect(button("Try again: riscv64 emulation")).not.toBeNull();
    all = [machine()];
    await click([...el.querySelectorAll("button")].find((b) => b.textContent?.includes("Check again"))!);
    expect(button("Turn on ARM64 emulation")).not.toBeNull();
  });
  it("says once what stops every processor", async () => {
    const lxc = { state: "blocked", detail: "This machine is a container.", fix: "Install QEMU around it.", command: "apt-get install" } as const;
    all = [machine({ emulators: [x("arm64", lxc), x("riscv64", lxc)] })];
    await draw();
    expect(text().split("This machine is a container.")).toHaveLength(2);
    expect([...el.querySelectorAll("button")].filter((b) => b.textContent?.includes("Check again"))).toHaveLength(2);
  });
  it("offers nothing for an emulator of somebody else, and nothing while the machine is away", async () => {
    all = [machine({ stale: true, detail: "server is not connected", emulators: [x("arm64", { state: "on", by: "system" }), x("riscv64")] })];
    await draw();
    expect(button("Turn off ARM64 emulation")).toBeNull();
    expect(text()).toContain("Emulated");
    expect(button("Turn on riscv64 emulation")!.disabled).toBe(true);
    expect(text()).toContain("Server is not connected.");
  });
  it("names what stops before it turns it off, and asks again when that changed", async () => {
    all = [machine({ emulators: [x("arm64", { state: "on", by: "kild", services: [shop] }), x("riscv64")] })];
    await draw();
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(button("Turn off ARM64 emulation"));
    expect(vi.mocked(confirm).mock.lastCall![0].body).toBe("These run emulated there and stop working without it: shop.");
    expect(stop).not.toHaveBeenCalled();
    all[0]!.emulators[0]!.services = [];
    await act(async () => queryClient.invalidateQueries({ queryKey: nk.emulation }));
    await settle();
    stop.mockImplementationOnce(async () => {
      all[0]!.emulators[0]!.services = [shop];
      throw new ApiError(428, "Services need it", "", "confirmation_required");
    });
    await click(button("Turn off ARM64 emulation"));
    expect(stop.mock.calls).toEqual([["server", "arm64", false], ["server", "arm64", true]]);
  });
  it("can be turned off while it does not work, and says so when another one takes over", async () => {
    all = [machine({ emulators: [x("arm64", { state: "problem", by: "kild", detail: "No network." }), x("riscv64", { state: "problem", detail: "No network." })] })];
    await draw();
    expect(button("Turn off riscv64 emulation")).toBeNull(); // it was never on
    stop.mockImplementationOnce(async () => machine({ emulators: [x("arm64", { state: "on", by: "system" }), x("riscv64")] }));
    await click(button("Turn off ARM64 emulation"));
    expect(toast).toHaveBeenCalledWith(expect.objectContaining({ title: "Kild's ARM64 emulator is off on the server" }));
  });
  it("asks once for two clicks, and says why nobody knows", async () => {
    await draw();
    const b = button("Turn on ARM64 emulation")!;
    await act(async () => (b.click(), b.click()));
    await settle();
    expect(emulate).toHaveBeenCalledTimes(1);
    queryClient.clear();
    setNodesApi({ emulation: async () => Promise.reject(new ApiError(503, "Kild's database does not answer.")) } as unknown as NodesApi);
    act(() => root.unmount());
    root = createRoot(el);
    await draw();
    expect(text()).toContain("Kild's database does not answer.");
    expect(el.querySelector("ul")!.getAttribute("aria-busy")).toBe("false");
  });
  it("is in the machine's menu, checked when on", () => {
    const of = (e?: MachineEmulation[]) => nodeMenu(node, [node], "1", { open: vi.fn(), rename: vi.fn(), replace: vi.fn(), swap: vi.fn(), emulation: e }).find((i) => i.kind === "submenu" && i.label === "Emulation");
    expect(of()).toMatchObject({ disabled: "Not known yet" });
    expect(of([machine({ emulators: [x("arm64", { state: "on", by: "kild" }), x("riscv64", { state: "blocked" })] })])).toMatchObject({ disabled: false, items: [{ label: "ARM64", checked: true, disabled: false }, { label: "riscv64…", checked: false, disabled: false }] });
  });
});

describe("a service whose image has no build here", () => {
  const c = (architecture: string, runs: "native" | "emulated" | "none") => ({ architecture, runs, detail: "" });
  it("takes a machine of that processor first, then one that emulates it", () => {
    const here = [c("amd64", "none"), c("arm64", "emulated"), c("riscv64", "native")];
    expect(wayToRun(here, ["linux/amd64", "linux/arm64/v8", "linux/riscv64"])?.architecture).toBe("riscv64");
    expect(wayToRun(here, ["linux/amd64", "linux/arm64/v8"])?.architecture).toBe("arm64");
    expect(wayToRun(here, ["linux/amd64"])?.runs).toBe("none");
    expect(wayToRun(here, ["linux/s390x"])).toBeUndefined();
    expect(wayToRun(here, ["windows/amd64"])).toBeUndefined();
    expect(wayToRun(undefined, ["linux/amd64"])).toBeUndefined();
  });
  it("turns it on on the server, else on a machine that can, else shows the command", async () => {
    all = [machine({ emulators: [x("arm64", { state: "blocked" })] }), machine({ node: "node_0", name: "forge" }), machine({ node: "node_1", name: "berlin" })];
    emulate.mockImplementation(async () => void (all[2]!.emulators[0]!.state = "on")); // no service runs on forge: it only builds
    expect(await emulateSomewhere("arm64")).toBe(true);
    expect(emulate).toHaveBeenCalledWith("node_1", "arm64");
    expect(await emulateSomewhere("arm64", ["server"])).toBe(false); // the service may only run there
    all = [all[0]!];
    expect(await emulateSomewhere("arm64")).toBe(false);
    expect(toast).toHaveBeenCalledWith(expect.objectContaining({ description: "Its page has the command to run there." }));
    expect(go).toHaveBeenCalledWith({ to: "/settings/nodes", search: { node: "server" } });
  });
});
