// The Network section on the page, over the mock's five machines: one path is
// down, one goes through the server, one over a node's own connection, one machine is not connected.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { MockServer } from "@/mock/server";
import { putResolved } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast, type ToastOptions } from "@/ui/toast";
import { setNodesApi, type MeshOverview, type NodesApi } from "./api";
import { createMockNodes } from "./mock";
import { NodesPage } from "./NodesPage";
import { relayPath, renumber } from "./ops";

const at = vi.hoisted(() => ({ search: {} as { path?: string }, go: vi.fn() }));
vi.mock("@/app/router", () => ({ nodesRoute: { useSearch: () => at.search, useNavigate: () => at.go }, router: { navigate: vi.fn() } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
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

let el: HTMLDivElement;
let root: Root;
let api: ReturnType<typeof createMockNodes>;
/** What a test changes in the server's answer. */
let edit: (o: MeshOverview) => MeshOverview;
const mesh = vi.fn<NodesApi["mesh"]>(async (node) => edit(await api.mesh(node)));

const settle = async () => {
  for (let i = 0; i < 10; i++) await act(async () => new Promise((r) => setTimeout(r, 1)));
};
const draw = async () => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><NodesPage /></QueryClientProvider>));
  await settle();
};
const text = () => document.body.textContent ?? "";
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim().startsWith(name));
const labels = (list = "Paths") => [...document.querySelectorAll(`[aria-label="${list}"] button`)].map((b) => b.getAttribute("aria-label") ?? b.textContent);
const click = async (name: string) => {
  await act(async () => button(name)!.click());
  await settle();
};
const network = () => document.querySelector('section[aria-label="Network"]');

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  localStorage.clear();
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  at.search = {};
  edit = (o) => o;
  api = createMockNodes(new MockServer(), { latency: 0, step: 1 });
  setApi({ settings: async () => ({ defs: [], values: [] }), projects: async () => ({ projects: [], environments: [] }) } as unknown as KildApi);
  setNodesApi({ ...api, mesh });
  queryClient.setQueryData(qk.session, { user: { id: "u", role: "owner" }, setupComplete: true } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setNodesApi(null);
  putResolved({ key: "ui.nodes.mesh.picture_max", value: 5, source: "default" });
});

it("names every path, with how it goes in words", async () => {
  await draw();
  expect(labels()).toHaveLength(10);
  expect(labels()).toContain("Server to ampere-1: direct, 6 milliseconds");
  expect(labels()).toContain("Server to edge: down");
  expect(labels()).toContain("ampere-1 to rack-2: relayed, 35 milliseconds");
  expect(labels()).toContain("Server to rack-2: over HTTP, 25 milliseconds");
  expect(labels()).toContain("Server to attic: unknown");
  expect(network()!.textContent).toContain("The server and edge cannot talk.");
  expect(network()!.textContent).toContain("12 of 256 address ranges in use");
  expect(network()!.querySelector('svg[preserveAspectRatio="none"]')!.getAttribute("aria-hidden")).toBe("true");
  await click("Server to edge");
  expect(router.navigate).toHaveBeenCalledWith({ to: "/settings/nodes", search: { path: "server~node_edge" } });
});

it("says of a path that is down why, what to run and where, and is direct once a test finds it so", async () => {
  at.search = { path: "server~node_edge" };
  await draw();
  expect(text()).toContain("They cannot talk: what runs on one cannot reach the other.");
  expect(text()).toContain("dropped there, most likely by its firewall.");
  expect(text()).toContain("Run it on edge, then test the path:");
  expect(text()).toContain("sudo ufw allow 51871/udp");
  expect(text()).toContain("The server is the relay.");
  await click("Test path");
  await vi.waitFor(async () => {
    await settle();
    expect(text()).toContain("They talk to each other directly.");
  });
  expect(text()).not.toContain("sudo ufw allow");
  expect(document.querySelector('[aria-live="polite"].sr-only')).toBeTruthy();
  expect(text()).toContain("The server and edge: direct.");
});

it("says of a relayed path that it works, and what would make it direct", async () => {
  at.search = { path: "node_ampere~node_rack2" };
  await draw();
  expect(text()).toContain("What they send goes through the server. It works, only slower, and the server could read it.");
  expect(text()).toContain("get lost on the way: a firewall of your provider");
  expect(text()).toContain("To make it direct");
  expect(text()).not.toContain("Run it on");
});

it("says of a path over a node's own connection that it works, that nobody reads it, and what would make it direct", async () => {
  at.search = { path: "server~node_rack2" };
  await draw();
  expect(text()).toContain("What they send goes over the node's own connection to the server. It works, only slower, and nothing in between can read it.");
  expect(text()).toContain("To make it direct");
  expect(text()).toContain("Let UDP port 51871 in to the server or to rack-2, in the router or firewall in front of it. One of the two is enough.");
});

it("shows what a machine needs to take part when asked, in the section", async () => {
  edit = (o) => ({ ...o, members: o.members.map((m) => (m.name === "rack-2" ? { ...m, problem: "WireGuard's tools are missing on rack-2, so it works alone", fix: "Install them there", command: "sudo apt-get install -y wireguard-tools" } : m)) });
  await draw();
  expect(network()!.textContent).toContain("rack-2 takes no part in it.");
  expect(network()!.textContent).not.toContain("wireguard-tools");
  await click("Show the fix");
  expect(network()!.textContent).toContain("sudo apt-get install -y wireguard-tools");
  expect(button("Hide")!.getAttribute("aria-expanded")).toBe("true");
});

it("shows why the server could not bring it up to date, and that the network is off", async () => {
  edit = (o) => ({ ...o, problem: "no free range in network.ipv4_pool" });
  await draw();
  await click("Show why");
  expect(network()!.textContent).toContain("No free range in network.ipv4_pool.");
  edit = () => ({ on: false, enabled: false, relay: "auto", members: [], total: 0, direct: 0, relayed: 0, carried: 0, down: 0, paths: [], listed: true, moves: [], pool: { ranges: [], total: 0, used: 0 } });
  await act(async () => live.forEach((on) => on({ kind: "mesh.changed", payload: { case: undefined } })));
  await settle();
  expect(network()!.textContent).toContain("so every machine is on its own. Turn on mesh.enabled.");
  expect(labels()).toEqual([]);
  expect(labels("Machines")).toHaveLength(5);
});

it("reads it again on mesh.changed, and only then", async () => {
  await draw();
  expect(mesh).toHaveBeenCalledTimes(1);
  await act(async () => live.forEach((on) => on({ kind: "mesh.changed", payload: { case: undefined } })));
  await settle();
  expect(mesh).toHaveBeenCalledTimes(2);
});

it("keeps its height while the answer is on its way", async () => {
  mesh.mockImplementationOnce(() => new Promise(() => {}));
  await draw();
  const body = () => network()!.querySelector<HTMLElement>(".my-3")!.style.height;
  const before = body();
  expect(labels("Machines")).toHaveLength(5);
  expect(labels()).toEqual([]);
  queryClient.setQueryData(["nodes", "mesh", ""], await api.mesh());
  await settle();
  expect(labels()).toHaveLength(10);
  expect(body()).toBe(before);
});

it("lists what is not direct and one machine's paths when there are too many to draw", async () => {
  putResolved({ key: "ui.nodes.mesh.picture_max", value: 4, source: "override", ref: { scope: "user" } });
  await draw();
  expect(labels("Machines")).toEqual([]);
  expect(labels()).toHaveLength(4); // the server's
  const apart = labels("Paths that are not direct");
  expect(apart[0]).toBe("Server to edge: down");
  expect(apart).toContain("attic has 4 unknown paths");
  await act(async () => [...document.querySelectorAll<HTMLElement>('[aria-label="Paths that are not direct"] button')].find((b) => b.textContent!.startsWith("attic"))!.click());
  await settle();
  expect(labels()).toEqual(["Server to attic: unknown", "ampere-1 to attic: unknown", "attic to edge: unknown", "attic to rack-2: unknown"]);
});

it("asks for one machine's paths when the answer does not hold them all", async () => {
  putResolved({ key: "ui.nodes.mesh.picture_max", value: 4, source: "override", ref: { scope: "user" } });
  mesh.mockImplementation(async (node) => {
    const o = await api.mesh(node);
    return node ? o : { ...o, listed: false, paths: o.paths.filter((p) => p.state !== "direct") };
  });
  await draw();
  expect(mesh.mock.calls).toEqual([[undefined], ["server"]]);
  expect(labels()).toHaveLength(4);
  mesh.mockImplementation(async (node) => edit(await api.mesh(node)));
});

it("sends a path through the server with a way back, and says when it is refused", async () => {
  await draw();
  const p = (await api.mesh()).paths.find((x) => x.id === "node_ampere~node_edge")!;
  await relayPath(p, true);
  await settle();
  expect(labels()).toContain("ampere-1 to edge: relayed, 39 milliseconds");
  const say = vi.mocked(toast).mock.calls[0]![0] as ToastOptions;
  expect(say).toMatchObject({ title: "ampere-1 and edge talk through the server", tone: "success" });
  await act(async () => void (await say.undo!()));
  await settle();
  expect(labels()).toContain("ampere-1 to edge: direct, 23 milliseconds");
  setNodesApi({ ...api, mesh, relayPath: async () => Promise.reject(new ApiError(503, "Not now", "The server is restarting", "x")) });
  await relayPath(p, true);
  expect(vi.mocked(toast).mock.lastCall![0]).toMatchObject({ title: "Couldn't change how ampere-1 and edge talk", description: "Not now: The server is restarting", tone: "danger" });
  expect(queryClient.getQueryData<MeshOverview>(["nodes", "mesh", ""])!.paths.find((x) => x.id === p.id)!.preferRelay).toBe(false);
});

it("renumbers only after a yes to what moves, and shows the environments", async () => {
  const o = await api.mesh();
  const sent = vi.fn(api.renumber);
  setNodesApi({ ...api, mesh, renumber: sent });
  const show = vi.fn();
  vi.mocked(confirm).mockResolvedValueOnce(false);
  await renumber(o, show);
  expect(sent).not.toHaveBeenCalled();
  const asked = vi.mocked(confirm).mock.calls[0]![0];
  expect(asked).toMatchObject({ danger: true, confirmLabel: "Renumber" });
  expect(asked.body).toContain("No container moves now");
  expect(asked.body).toContain("Programs that remember an address instead of a name have to be changed.");
  await renumber(o, show);
  expect(sent).toHaveBeenCalledTimes(1);
  await draw();
  await click(`${new Set((await api.mesh()).moves.map((m) => m.environmentId)).size} environment`);
  expect(document.querySelectorAll('ul[aria-label="Environments that move"] li')).toHaveLength((await api.mesh()).moves.length);
});
