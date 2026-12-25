// The Nodes page as it is drawn: alone with the server, adding a machine (one
// command per opening, what a command that is over says), and what the
// address nodes dial has to say. Then what must not change with one machine.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { removeNode as sdkRemove } from "@/gen/api/sdk.gen";
import { MockServer } from "@/mock/server";
import { CreateDialog } from "@/sandboxes/CreateDialog";
import { deleteSandbox, sandboxMenu } from "@/sandboxes/actions";
import { setSandboxesApi, type Sandbox, type SandboxCreate, type SandboxDefaults } from "@/sandboxes/api";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { nodesApi, setNodesApi, type JoinToken, type Listener, type MeshOverview, type Node, type NodeList, type NodesApi } from "./api";
import type { RemovePlan } from "./logic";
import { createMockNodes } from "./mock";
import { NodesPage } from "./NodesPage";
import { removeNode } from "./ops";
import { nk } from "./queries";

const at = vi.hoisted(() => ({ search: {} as { node?: string; add?: true; replace?: string }, go: vi.fn() }));
vi.mock("@/app/router", () => ({ nodesRoute: { useSearch: () => at.search, useNavigate: () => at.go }, router: { navigate: vi.fn() } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/gen/api/sdk.gen", async (real) => ({ ...(await real<object>()), removeNode: vi.fn(async () => ({ data: { left: "" } })) }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn(async (p: Promise<unknown>, m: { success: (v: unknown) => unknown }) => m.success(await p)) }) }));
const live = vi.hoisted(() => new Set<(ev: object) => void>());
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (topic: string | null, on?: (ev: object) => void) =>
    useEffect(() => {
      if (topic !== "nodes" || !on) return;
      live.add(on);
      return () => void live.delete(on);
    });
  return { ...(await real<object>()), useTopic, useLiveStatus: () => "open" };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const LISTENER: Listener = { open: true, address: ":4443", servers: ["203.0.113.10:4443"] };
const node = (p: Partial<Node> = {}): Node => ({
  id: "node_1", name: "berlin", server: false, state: "ready", usable: true, stale: false, cordoned: false, needsUpdate: false, updating: false, checking: false, public: false,
  version: "1.4.0", arch: "arm64", lastSeen: "2026-12-22T14:02:00Z", checks: [], steps: [], warnings: [], work: [], ...p,
});
const SERVER = node({ id: "server", name: "server", server: true, arch: "amd64" });

let el: HTMLDivElement;
let root: Root;
let list: NodeList;
let tokens: JoinToken[];
let ttl: number;
let joinListener: Listener;
const join = vi.fn<NodesApi["join"]>();
const remove = vi.fn<NodesApi["remove"]>();
const revoke = vi.fn<NodesApi["revoke"]>();
const NO_MESH: MeshOverview = { on: false, enabled: true, relay: "auto", members: [], total: 0, direct: 0, relayed: 0, down: 0, paths: [], listed: true, moves: [], pool: { ranges: [], total: 0, used: 0 } };
const mesh = vi.fn(async () => NO_MESH);

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (ui: React.ReactNode = <NodesPage />) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>));
  await settle();
};
const changed = async () => {
  act(() => live.forEach((on) => on({ kind: "node.changed", payload: { case: undefined } })));
  await settle();
};
const text = () => document.body.textContent ?? "";
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim().startsWith(name));

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  at.search = {};
  ttl = 30 * 60_000;
  joinListener = LISTENER;
  tokens = [];
  list = { version: "1.4.0", adding: true, listener: LISTENER, joining: [], nodes: [SERVER] };
  join.mockReset().mockImplementation(async (b) => {
    const t: JoinToken = { id: `join_${tokens.length + 1}`, name: b.name, replace: b.replace, servers: LISTENER.servers, expiresAt: new Date(Date.now() + ttl).toISOString() };
    tokens.push(t);
    list = { ...list, joining: [...list.joining, t] };
    return { ...t, listener: joinListener, command: `install --node ${t.id}`, rejoin: `sudo kild agent join ${t.id}` };
  });
  revoke.mockReset().mockImplementation(async (id) => void (list = { ...list, joining: list.joining.filter((t) => t.id !== id) }));
  remove.mockReset().mockResolvedValue("");
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setNodesApi({ list: async () => structuredClone(list), join, revoke, remove, mesh, joinToken: async (id: string) => structuredClone(tokens.find((t) => t.id === id)!) } as unknown as NodesApi);
  queryClient.setQueryData(qk.session, { user: { id: "u", role: "owner" }, setupComplete: true } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setNodesApi(null);
  setSandboxesApi(null);
});

describe("the Nodes page", () => {
  it("is calm with only the server: its card, one button, what a node can run", async () => {
    await draw();
    expect(document.querySelectorAll('[aria-label="Nodes"] > li')).toHaveLength(1);
    expect(text()).toContain("A node is another machine that runs work for this Kild");
    expect(text()).toContain("Services, databases and crons run here.");
    expect(button("Add a node")!.disabled).toBe(false);
    expect(document.querySelector('[role="alert"]')).toBeNull();
    expect(join).not.toHaveBeenCalled();
    expect(document.querySelector('[aria-label="Network"]')).toBeNull(); // one machine has no network between machines,
    expect(mesh).not.toHaveBeenCalled(); // and nobody asks for it
  });
  it("tells people who are no admins why it is empty", async () => {
    queryClient.setQueryData(qk.session, { user: { id: "u", role: "member" }, setupComplete: true } as never);
    await draw();
    expect(text()).toContain("Only instance admins see nodes");
  });
  it("says a state in words on every card", async () => {
    list.nodes = [SERVER, node(), node({ id: "node_2", name: "attic", state: "unreachable", stale: true, lastSeen: new Date(Date.now() - 60_000).toISOString() })];
    await draw();
    const cards = [...document.querySelectorAll('[aria-label="Nodes"] > li')].map((c) => c.textContent);
    expect(cards[1]).toContain("Ready");
    expect(cards[2]).toMatch(/Unreachable since \d\d:\d\d/);
  });
  it("names both problems of the address nodes dial, and only the error interrupts", async () => {
    list = { ...list, nodes: [SERVER, node()], listener: { ...LISTENER, open: false, error: "Port 4443 is taken by caddy (pid 812).", warning: "This Kild is behind a Cloudflare Tunnel." } };
    await draw();
    const alerts = [...document.querySelectorAll('[role="alert"]')];
    expect(alerts).toHaveLength(1);
    expect(alerts[0]!.textContent).toContain("taken by caddy (pid 812)");
    expect(alerts[0]!.textContent).toContain("cluster.listen.default");
    expect(text()).toContain("behind a Cloudflare Tunnel");
    expect(text()).toContain("cluster.advertise");
  });
});

describe("removing a node", () => {
  const work: Node["work"] = [{ kind: "sandbox", id: "s", name: "nightly", state: "running", running: true, inUse: false }];
  const asked = (i = 0) => vi.mocked(confirm).mock.calls[i]![0];
  const plan = (i = 0) => (asked(i).body as React.ReactElement<{ plan: RemovePlan }>).props.plan;
  type Say = { duration?: number; action?: { label: string; onClick(): void } };
  const failed = (e: unknown) => (vi.mocked(toast.promise).mock.calls[0]![1] as { error: (e: unknown) => Say }).error(e);

  it("keeps what a removal could not clean up on screen until it is dismissed", async () => {
    const left = "Nothing on berlin was stopped. On it, run: sudo kild agent leave";
    remove.mockResolvedValue(left);
    await removeNode(node({ state: "unreachable", stale: true, work }));
    expect(asked()).toMatchObject({ danger: true, typeToConfirm: "berlin" });
    expect(remove).toHaveBeenCalledWith("node_1", "berlin", "leave");
    const say = vi.mocked(toast.promise).mock.calls[0]![1] as { success: (l: string) => object };
    expect(say.success(left)).toMatchObject({ description: left, duration: Infinity });
  });
  it("sends what was shown, also when the connection changed while the dialog was open", async () => {
    const goes = (p: Partial<Node>) => queryClient.setQueryData(nk.list, { ...list, nodes: [SERVER, node({ work, ...p })] });
    goes({});
    vi.mocked(confirm).mockImplementationOnce(async () => (goes({ state: "unreachable", stale: true }), true));
    await removeNode(node({ work }));
    expect(plan().work).toBe("delete");
    expect(remove).toHaveBeenLastCalledWith("node_1", "berlin", "delete");
    vi.mocked(confirm).mockImplementationOnce(async () => (goes({}), true));
    goes({ state: "unreachable", stale: true });
    await removeNode(node({ work })); // a menu opened before it went silent: the dialog tells it as it is now
    expect(plan(1).work).toBe("leave");
    expect(remove).toHaveBeenLastCalledWith("node_1", "berlin", "leave");
  });
  it("shows a refusal because the node is not connected, and offers nothing dangerous", async () => {
    const e = new ApiError(503, "Node not reachable", "berlin is not connected", "node_unreachable");
    remove.mockRejectedValue(e);
    expect(await removeNode(node({ work }))).toBe(false);
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(failed(e)).toEqual({ title: "Couldn't remove berlin" }); // the toast adds the server's words
  });
  it("offers to leave the work when it cannot be deleted, and asks for that separately", async () => {
    const e = new ApiError(502, "Its work could not be deleted", "nightly is still there", "node_work_stays");
    remove.mockRejectedValueOnce(e);
    expect(await removeNode(node({ work }))).toBe(false);
    expect(remove).toHaveBeenCalledTimes(1);
    const say = failed(e);
    expect(say).toMatchObject({ duration: Infinity, action: { label: "Remove anyway…" } });
    say.action!.onClick();
    await vi.waitFor(() => expect(remove).toHaveBeenCalledTimes(2));
    expect(asked(1)).toMatchObject({ title: "Remove berlin without stopping its work?", danger: true, typeToConfirm: "berlin" });
    expect(remove).toHaveBeenLastCalledWith("node_1", "berlin", "leave");
  });
  it("asks nothing while the node only reconnects, and says why", async () => {
    expect(await removeNode(node({ stale: true, work }))).toBe(false);
    expect(confirm).not.toHaveBeenCalled();
    expect(remove).not.toHaveBeenCalled();
    expect(vi.mocked(toast).mock.calls[0]![0]).toMatchObject({ title: "berlin cannot be removed right now", description: expect.stringContaining("Wait a few seconds") });
  });
  it("always says in the request what happens to the work", async () => {
    setNodesApi(null);
    for (const how of ["delete", "leave"] as const) {
      await nodesApi.remove("node_1", "berlin", how);
      expect(vi.mocked(sdkRemove).mock.lastCall![0]).toMatchObject({ path: { id: "node_1" }, query: { confirm: "berlin", work: how } });
    }
  });
});

describe("Add a node", () => {
  beforeEach(() => void (at.search = { add: true }));
  const status = () => [...document.querySelectorAll("output")].map((s) => s.textContent);

  it("makes one command per opening, and shows it once", async () => {
    await draw(<React.StrictMode><NodesPage /></React.StrictMode>);
    await changed();
    expect(join).toHaveBeenCalledTimes(1);
    expect(text()).toContain("install --node join_1");
    expect(text()).toContain("opens no port there");
    expect(status()).toEqual(["Waiting for the command to run on the other machine."]);
  });
  it("follows the machine to ready, then offers a sandbox there", async () => {
    await draw();
    const steps = (d: number) => (["command", "certificate", "connected", "containerd", "network", "ready"] as const).map((id, i) => ({ id, title: id, state: i < d ? ("done" as const) : ("waiting" as const) }));
    tokens[0]!.nodeId = "node_1";
    list = { ...list, joining: [], nodes: [SERVER, node({ state: "joining", steps: steps(3) })] };
    await changed();
    expect(status()).toEqual(["berlin joined. Checking it."]);
    list = { ...list, nodes: [SERVER, node({ steps: steps(6) })] };
    await changed();
    expect(status()).toEqual(["berlin is ready."]);
    expect(button("New sandbox here")).toBeTruthy();
    expect(button("Done")).toBeTruthy();
    list = { ...list, nodes: [SERVER, node({ arch: "riscv64", steps: steps(6) })] }; // no gVisor there
    await changed();
    expect(button("New sandbox here")).toBeFalsy();
    expect(button("Done")).toBeTruthy();
  });
  it("replaces a command that ran out in place", async () => {
    ttl = 40;
    await draw();
    await act(async () => new Promise((r) => setTimeout(r, 60)));
    list = { ...list, joining: [] };
    await changed();
    expect(text()).toMatch(/This command (ran out|was revoked)/);
    ttl = 30 * 60_000;
    await act(async () => button("Make a new one")!.click());
    await settle();
    expect(join).toHaveBeenCalledTimes(2);
    expect(text()).toContain("install --node join_2");
  });
  it("says a machine joined and was removed again", async () => {
    await draw();
    tokens[0]!.nodeId = "node_gone";
    list = { ...list, joining: [] };
    await changed();
    expect(text()).toContain("That machine joined and was removed again.");
  });
  it("makes nothing while the feature is off", async () => {
    list.adding = false;
    await draw();
    expect(join).not.toHaveBeenCalled();
    expect(text()).toContain("Adding nodes is switched off");
  });
});

describe("with a single machine nothing new appears", () => {
  const D: SandboxDefaults = { presets: [], image: "alpine", cpu: 1, memoryBytes: 2 ** 30, network: "isolated", timeoutSeconds: 3600 };
  const dialog = async (d: SandboxDefaults) => {
    const create = vi.fn(async (_env: string, b: SandboxCreate) => ({ id: "sb", environmentId: "env_1", ...b }));
    setSandboxesApi({ defaults: async () => d, create } as never);
    await draw(<CreateDialog envId="env_1" open onOpenChange={() => {}} snapshots={[]} onCreated={() => {}} />);
    return create;
  };
  it("the New sandbox dialog has no node picker, and names no node", async () => {
    const create = await dialog(D);
    expect(document.querySelector('[aria-label="Node"]')).toBeNull();
    await act(async () => button("Create")!.click());
    expect(create.mock.calls[0]![1].node).toBeUndefined();
  });
  it("and has one as soon as there is a second machine", async () => {
    await dialog({ ...D, node: "auto", nodes: [{ id: "server", name: "Server", usable: true }, { id: "node_1", name: "berlin", usable: true }] });
    expect(document.querySelector('[aria-label="Node"]')!.textContent).toContain("Auto");
  });
  it("a node the setting names is kept with its reason while it is away, and never becomes auto", async () => {
    const create = await dialog({ ...D, node: "berlin", nodes: [{ id: "server", name: "Server", usable: true }, { id: "node_1", name: "berlin", usable: false, reason: "It is unreachable" }] });
    expect(document.querySelector('[aria-label="Node"]')!.textContent).toContain("berlin");
    expect([...document.querySelectorAll('[role="alert"]')].map((x) => x.textContent)).toContain("It is unreachable. Pick another node.");
    await act(async () => button("Create")!.click());
    expect(create.mock.calls[0]![1].node).toBeUndefined();
  });
});

it("a lost sandbox can only be forgotten, and is never called deleted", async () => {
  const s = { id: "sb", environmentId: "env_1", name: "nightly", state: "lost" } as Sandbox;
  expect(sandboxMenu(s, () => {}).flatMap((e) => (e.kind === "item" ? [e.label] : []))).toEqual(["Copy ID", "Forget…"]);
  vi.mocked(confirm).mockResolvedValueOnce(false);
  await deleteSandbox(s);
  expect(JSON.stringify(vi.mocked(confirm).mock.calls[0]![0])).not.toMatch(/delete/i);
});

describe("the mock", () => {
  it("joins a machine step by step, and one without containerd is fixed by checking again", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1 });
    const wait = async (id: string, state: Node["state"]) => vi.waitFor(async () => expect((await api.list()).nodes.find((n) => n.id === id)?.state).toBe(state));
    const used = async (id: string) => vi.waitFor(async () => {
      const t = await api.joinToken(id);
      expect(t.nodeId).toBeTruthy();
      return t.nodeId!;
    });
    await wait(await used((await api.join({ name: "paris" })).id), "ready");
    const broken = await used((await api.join({ name: "missing" })).id);
    await wait(broken, "not_ready");
    expect((await api.check(broken)).state).toBe("ready");
  });
  it("deletes work only on a connected node, and keeps the node when some of it stays", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0 });
    await expect(api.remove("node_attic", "attic", "delete")).rejects.toMatchObject({ status: 503, code: "node_unreachable" });
    expect(await api.remove("node_attic", "attic", "leave")).toContain("sudo kild agent leave");
    await expect(api.remove("node_rack2", "rack-2", "delete")).rejects.toMatchObject({ status: 502, code: "node_work_stays" });
    expect((await api.list()).nodes.find((n) => n.id === "node_rack2")).toMatchObject({ cordoned: true, usable: false, work: [{ name: "old demo" }] });
    expect(await api.remove("node_rack2", "rack-2", "leave")).toContain("old demo");
    expect(await api.remove("node_ampere", "ampere-1", "delete")).toBe("");
    expect((await api.list()).nodes.map((n) => n.id)).toEqual(["server", "node_edge"]);
  });
  it("keeps the token out of the arguments of its commands", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1e6 });
    const t = await api.join({ replace: "node_attic" });
    expect(t.command).toBe(`curl -fsSL https://kild.example/install.sh | KILD_JOIN_TOKEN=${t.token} sh -s -- --node --version 1.4.0 --server '203.0.113.10:4443' --replace`);
    expect(t.rejoin).toBe(`echo ${t.token} | sudo kild agent join - --server '203.0.113.10:4443' --replace`);
    expect((await api.join({})).rejoin).not.toContain("--replace");
  });
  it("has only documentation addresses", async () => {
    const all = JSON.stringify(await createMockNodes(new MockServer(), { latency: 0 }).list());
    for (const ip of all.match(/\b\d+\.\d+\.\d+\.\d+\b/g)!) expect(ip).toMatch(/^203\.0\.113\./);
  });
});
