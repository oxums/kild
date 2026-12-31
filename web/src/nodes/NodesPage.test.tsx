// The Nodes page as it is drawn: alone with the server, adding a machine (one
// command per opening, over TCP, HTTP or Tailscale, what a command that is over says),
// how a machine connects and changes that, and what the address nodes dial has to say.
// Then what must not change with one machine.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { actionCtx, actionTitle, allActions } from "@/actions/registry";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { removeNode as sdkRemove } from "@/gen/api/sdk.gen";
import { MockServer } from "@/mock/server";
import { CreateDialog } from "@/sandboxes/CreateDialog";
import { deleteSandbox, sandboxMenu } from "@/sandboxes/actions";
import { setSandboxesApi, type Sandbox, type SandboxCreate, type SandboxDefaults } from "@/sandboxes/api";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import "./actions";
import { nodesApi, setNodesApi, type Blocked, type JoinToken, type Listener, type MeshOverview, type Node, type NodeList, type NodesApi } from "./api";
import { joinCommand, type RemovePlan } from "./logic";
import { createMockNodes } from "./mock";
import { NodesPage } from "./NodesPage";
import { removeNode } from "./ops";
import { nk } from "./queries";
import { RenameDialog } from "./RenameDialog";

const at = vi.hoisted(() => ({ search: {} as { node?: string; add?: true; replace?: string }, go: vi.fn() }));
vi.mock("@/app/router", () => ({
  nodesRoute: { useSearch: () => at.search, useNavigate: () => at.go },
  router: { navigate: vi.fn(), get state() { return { location: { pathname: "/settings/nodes", search: at.search } }; } },
}));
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

const WEB = "https://kild.example.com";
type Way = Listener["ways"][number];
type Tailnet = Listener["tailscale"];
const listening = (via: Way["via"], tcp: Partial<Way> = {}, http: Partial<Way> = {}, tailscale: Tailnet = { state: "missing", signIn: false, machines: [] }): Listener => {
  const ways: Way[] = [{ via: "tcp", servers: ["203.0.113.10:4443"], asks: false, ...tcp }, { via: "http", servers: [WEB], asks: false, ...http }];
  if (tailscale.state === "up") ways.push({ via: "tailscale", servers: tailscale.problem ? [] : ["100.64.0.2:4443", "kild.example.ts.net:4443"], asks: false, problem: tailscale.problem });
  return { open: true, address: ":4443", via, ways, tailscale, servers: ways.find((w) => w.via === via)!.servers, own: [{ address: "192.0.2.10", kind: "lan" }, { address: "203.0.113.10", kind: "public" }] };
};
/** This server is on a tailnet with these machines. */
const onTailnet = (names: string[], via: Way["via"] = "tailscale", problem?: string, signIn = false) =>
  listening(via, {}, {}, { state: "up", signIn, address: "100.64.0.2", name: "kild.example.ts.net", problem, machines: names.map((name, i) => ({ name, node: name.toLowerCase(), address: `100.64.0.${i + 20}`, system: "linux", online: !name.startsWith("old") })) });
const LISTENER = listening("tcp");
const TUNNEL = listening("http", { servers: [], asks: true, problem: "This Kild is reached through a tunnel or proxy, which does not carry TCP" });
const BLOCKED: Blocked = { via: "tcp", at: "2026-12-22T14:02:00Z", hostname: "rack-3", waits: true, switches: false, reason: "203.0.113.10:4443 does not answer: a firewall in between probably drops TCP port 4443", command: "sudo ufw allow 4443/tcp" };
const RULE = '{"src": ["*"], "dst": ["100.64.0.2"], "ip": ["tcp:4443"]}';
const KEPT_OUT: Blocked = { ...BLOCKED, via: "tailscale", reason: "100.64.0.2:4443 does not answer: the tailnet's rules, or a firewall on this server, probably keep that machine from TCP port 4443", command: undefined, rule: RULE };
const node = (p: Partial<Node> = {}): Node => ({
  id: "node_1", name: "berlin", server: false, role: "services", via: "tcp", state: "ready", usable: true, stale: false, cordoned: false, needsUpdate: false, updating: false, checking: false, public: false, carriesPorts: true,
  version: "1.4.0", arch: "arm64", lastSeen: "2026-12-22T14:02:00Z", checks: [], steps: [], warnings: [], work: [], ...p,
});
const SERVER = node({ id: "server", name: "server", server: true, role: "services_and_builds", via: undefined, arch: "amd64" });
const CAN_BUILD = { step: "builds", name: "Builds images", ok: true } as const;

let el: HTMLDivElement;
let root: Root;
let list: NodeList;
let tokens: JoinToken[];
let ttl: number;
let noKey = "";
const join = vi.fn<NodesApi["join"]>();
const remove = vi.fn<NodesApi["remove"]>();
const revoke = vi.fn<NodesApi["revoke"]>();
const configure = vi.fn<NodesApi["configure"]>();
const commandVia = vi.fn<NodesApi["commandVia"]>();
const setRole = vi.fn<NodesApi["setRole"]>();
const NO_MESH: MeshOverview = { on: false, enabled: true, relay: "auto", members: [], total: 0, direct: 0, relayed: 0, carried: 0, down: 0, paths: [], listed: true, moves: [], pool: { ranges: [], total: 0, used: 0 } };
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
/** The same without what is not on screen: panels that wait on the same spot, and texts that only keep a place. */
const shown = () => {
  const body = document.body.cloneNode(true) as HTMLElement;
  body.querySelectorAll("[inert], .invisible").forEach((x) => x.remove());
  return body.textContent ?? "";
};
/** In the sheet that is open, else on the page. */
const button = (name: string) => [...(document.querySelector('[role="dialog"]') ?? document).querySelectorAll("button")].find((b) => !b.closest("[inert]") && (b.getAttribute("aria-label") ?? b.textContent ?? "").trim().startsWith(name));
const press = async (name: string) => {
  const b = button(name)!;
  await act(async () => (b.focus(), b.click()));
  await settle();
};
const type = async (into: string, value: string) => {
  const field = document.querySelector<HTMLInputElement>(`input[aria-label="${into}"]`)!;
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field, value);
  await act(async () => field.dispatchEvent(new Event("input", { bubbles: true })));
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  at.search = {};
  ttl = 30 * 60_000;
  noKey = "";
  tokens = [];
  list = { version: "1.4.0", adding: true, listener: LISTENER, joining: [], nodes: [SERVER] };
  join.mockReset().mockImplementation(async (b) => {
    const { listener } = list;
    const ways = listener.ways.map((w) => (w.via === "tcp" && b.server ? { via: w.via, servers: [`${b.server}:4443`], asks: false } : w));
    const via = b.server ? "tcp" : (b.via ?? listener.via);
    const t: JoinToken = { id: `join_${tokens.length + 1}`, name: b.name, replace: b.replace, role: b.role, via, servers: ways.find((w) => w.via === via)!.servers, expiresAt: new Date(Date.now() + ttl).toISOString(), ...(b.signIn && (noKey ? { signInProblem: noKey } : { signIn: true })) };
    tokens.push(t);
    list = { ...list, joining: [...list.joining, t] };
    const said = ways.map((w) => (w.servers.length ? { ...w, command: `install --node ${t.id} --via ${w.via} ${w.servers[0]}${b.role === "builds" ? " --only-builds" : ""}${t.signIn && w.via === "tailscale" ? " KEY" : ""}`, rejoin: `sudo kild agent join ${t.id} --via ${w.via}` } : w));
    return { ...t, listener, ways: said, command: "", rejoin: "" };
  });
  configure.mockReset().mockImplementation(async (id, to) => {
    list = { ...list, nodes: list.nodes.map((n) => (n.id === id ? { ...n, via: to.via, direct: to.server } : n)) };
    return list.nodes.find((n) => n.id === id)!;
  });
  commandVia.mockReset().mockImplementation(async (id, via) => {
    const t = tokens.find((x) => x.id === id)!;
    t.blocked = { ...t.blocked!, switches: via === "http" };
    return structuredClone(t);
  });
  setRole.mockReset().mockImplementation(async (id, role, confirm) => {
    const n = list.nodes.find((x) => x.id === id)!;
    if (role !== "services" && n.role === "services" && !confirm) throw new ApiError(428, "Confirmation required", `${n.name} will build images for every project, and sees the source code. Whoever controls that machine sees them too. Repeat the request with ?confirm=true.`, "confirmation_required");
    list = { ...list, nodes: list.nodes.map((x) => (x === n ? { ...n, role } : x)) };
    return list.nodes.find((x) => x.id === id)!;
  });
  revoke.mockReset().mockImplementation(async (id) => void (list = { ...list, joining: list.joining.filter((t) => t.id !== id) }));
  remove.mockReset().mockResolvedValue("");
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setNodesApi({ list: async () => structuredClone(list), join, revoke, remove, configure, commandVia, setRole, mesh, joinToken: async (id: string) => structuredClone(tokens.find((t) => t.id === id)!) } as unknown as NodesApi);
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

it("asks before a new name takes the address of public ports away, and stays open on No", async () => {
  const n = node({ id: "nd_1", name: "berlin" });
  const rename = vi.fn<NodesApi["rename"]>(async (_id, name, sure) => {
    if (!sure) throw new ApiError(428, "Confirmation required", 'People can no longer connect by berlin.example.com. Ports: TCP 25565 of game. Repeat the request with "confirm": true.', "confirmation_required");
    return { ...n, name };
  });
  setNodesApi({ list: async () => structuredClone(list), rename } as unknown as NodesApi);
  const close = vi.fn();
  await draw(<RenameDialog node={n} onClose={close} />);
  const field = document.querySelector<HTMLInputElement>("#k-node-name")!;
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field, "rome");
  await act(async () => field.dispatchEvent(new Event("input", { bubbles: true })));
  vi.mocked(confirm).mockResolvedValueOnce(false);
  await press("Rename");
  expect(vi.mocked(confirm).mock.lastCall![0]).toMatchObject({ title: "Rename berlin to rome?", body: "People can no longer connect by berlin.example.com. Ports: TCP 25565 of game.", danger: true });
  expect(rename).toHaveBeenCalledTimes(1);
  expect(close).not.toHaveBeenCalled();
  await press("Rename");
  expect(rename).toHaveBeenLastCalledWith("nd_1", "rome", true);
  expect(close).toHaveBeenCalled();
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
    list = { ...list, nodes: [SERVER, node()], listener: { ...LISTENER, open: false, error: "Port 4443 is taken by caddy (pid 812).", warning: "This Kild does not know its own address. Give one: kild config set cluster.advertise <address>" } };
    await draw();
    const alerts = [...document.querySelectorAll('[role="alert"]')];
    expect(alerts).toHaveLength(1);
    expect(alerts[0]!.textContent).toContain("taken by caddy (pid 812)");
    expect(alerts[0]!.textContent).toContain("cluster.listen.default");
    expect(text()).toContain("does not know its own address");
    expect(text()).toContain("kild config set cluster.advertise <address>.");
  });
});

describe("how a machine connects", () => {
  const card = (i: number) => document.querySelectorAll('[aria-label="Nodes"] > li')[i]!;
  const page = async (p: Partial<Node>, listener = LISTENER) => {
    at.search = { node: "node_1" };
    list = { ...list, listener, nodes: [SERVER, node(p)] };
    await draw();
  };
  it("is on its card when it is HTTP, and on its page with what that is good for", async () => {
    await page({ via: "http" });
    expect(card(1).textContent).toContain("HTTP");
    expect(shown()).toContain("Slower, works without an open port.");
    list.nodes = [SERVER, node({ direct: "192.0.2.10:4443" })];
    await changed();
    expect(card(1).textContent).not.toContain("HTTP");
    expect(shown()).toContain("Faster, best for moving built images. It tries 192.0.2.10:4443 first.");
  });
  it("changes with one click, and a way that does not work is told where it was picked", async () => {
    await page({ via: "http" });
    configure.mockRejectedValueOnce(new ApiError(502, "It stays on HTTP", "Node berlin tried TCP first, so nothing changed. It says: 203.0.113.10:4443 did not answer in 10s.", "way_failed"));
    await press("Use TCP");
    expect(document.querySelector('[role="alert"]')!.textContent).toBe("It stays on HTTP. Node berlin tried TCP first, so nothing changed. It says: 203.0.113.10:4443 did not answer in 10s.");
    const say = vi.mocked(toast.promise).mock.lastCall![1].error as () => object;
    expect(say()).toEqual({ title: "Couldn't change how berlin connects", description: "" }); // the reason is on the page
    await press("Use TCP");
    expect(configure).toHaveBeenLastCalledWith("node_1", { via: "tcp" });
    expect(document.querySelector('[role="alert"]')).toBeNull();
    expect(button("Use HTTP instead")).toBeTruthy();
    expect(document.activeElement).toBe(button("Another address…")); // a second Enter does not take it back
    at.search = {};
    await draw(); // somebody closed the page while the machine still tried
    expect(say()).toEqual({ title: "Couldn't change how berlin connects" }); // the toast adds the server's words
  });
  it("offers Tailscale beside the others while this server is on a tailnet, and says what keeps a machine out there", async () => {
    await page({}, onTailnet([], "tcp"));
    expect(button("Use HTTP")!.textContent).toBe("Use HTTP");
    await press("Use Tailscale");
    expect(configure).toHaveBeenLastCalledWith("node_1", { via: "tailscale" });
    expect(card(1).textContent).toContain("Tailscale");
    expect(shown()).toContain("No port to open. Both machines are on your tailnet.");
    expect(document.activeElement).toBe(button("Use TCP"));
    list.nodes = [SERVER, node({ via: "tailscale", state: "unreachable", stale: true, blocked: KEPT_OUT })];
    await changed();
    expect(card(1).textContent).toContain("Tailscale does not get through: 100.64.0.2:4443 does not answer");
    expect(shown()).toContain(`To let it in, add this to the grants in your tailnet's access controls:${RULE}`);
    expect(button("Copy the rule")).toBeTruthy();
  });
  it("has Tailscale in the palette for the machine whose page is open, while it could", async () => {
    const entry = allActions().find((a) => a.id === "nodes.tailscale")!;
    const offered = () => entry.when!(actionCtx());
    await page({});
    expect(offered()).toBe(false); // this server is on no tailnet
    list.listener = onTailnet([], "tcp");
    await changed();
    expect(offered()).toBe(true);
    expect(actionTitle(entry, actionCtx())).toBe("Connect berlin over Tailscale");
    await act(async () => entry.run(actionCtx()));
    expect(configure).toHaveBeenLastCalledWith("node_1", { via: "tailscale" });
    await changed();
    expect(offered()).toBe(false); // it does already
  });
  it("asks for an address where TCP needs one, and says at the field what is wrong with it", async () => {
    await page({ via: "http" }, TUNNEL);
    await press("Use TCP");
    expect(configure).not.toHaveBeenCalled();
    expect(shown()).toContain("which does not carry TCP. Name an address of this server that the other machine reaches directly.");
    configure.mockRejectedValueOnce(new ApiError(422, "This address does not work for TCP", "kild.example.com leads to the tunnel", "invalid"));
    await type("Address of this server", "kild.example.com");
    await press("Use this address");
    expect(shown()).toContain("This address does not work for TCP. kild.example.com leads to the tunnel");
    await press("LAN192.0.2.10");
    await press("Use this address");
    expect(configure).toHaveBeenLastCalledWith("node_1", { via: "tcp", server: "192.0.2.10", keep: false });
    expect(button("Use this address")).toBeFalsy();
    expect(document.activeElement).toBe(button("Another address…"));
  });
  it("keeps an address for the next nodes only once the machine has tried it", async () => {
    await page({});
    await press("Another address…");
    expect(shown()).toContain("Use it for the next nodes too");
    list.nodes = [SERVER, node({ state: "unreachable", stale: true, blocked: BLOCKED })];
    await changed();
    expect(shown()).not.toContain("Use it for the next nodes too");
    expect(button("Use this address")).toBeTruthy();
  });
  it("says what this server closed itself, and does not send anybody to the machine for it", async () => {
    await page({ via: "http", state: "unreachable", stale: true, closed: "HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true" });
    for (const words of [card(1).textContent, shown()]) expect(words).toContain("HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true. What runs there keeps running.");
    expect(shown()).not.toMatch(/journalctl|on and online/);
  });
  it("says why TCP does not get through, how to open it, and offers HTTP on the card and on the page", async () => {
    await page({ state: "unreachable", stale: true, blocked: BLOCKED });
    expect(card(1).textContent).toContain("TCP does not get through: 203.0.113.10:4443 does not answer");
    expect(card(1).textContent).toContain("Use HTTP instead");
    expect(shown()).toContain("sudo ufw allow 4443/tcp");
    expect(shown()).not.toContain("journalctl");
    const out = [...card(1).querySelectorAll("button")].find((b) => b.textContent === "Use HTTP instead")!;
    out.focus();
    await act(async () => out.click());
    await settle();
    expect(configure).toHaveBeenCalledWith("node_1", { via: "http" });
    list.nodes = [SERVER, node({ state: "unreachable", stale: true, detail: "It takes what you picked within 30s", blocked: { ...BLOCKED, switches: true } })];
    await changed();
    expect(card(1).textContent).toContain("It takes what you picked within 30s.");
    expect(card(1).textContent).not.toContain("Use HTTP instead");
    expect(card(1).contains(document.activeElement)).toBe(true); // the button is gone, the keyboard stays where it was
  });
  it("lists a machine that waits with an open command, with the way out", async () => {
    tokens.push({ id: "join_9", via: "tcp", servers: ["203.0.113.10:4443"], expiresAt: new Date(Date.now() + ttl).toISOString(), blocked: BLOCKED });
    list = { ...list, joining: [tokens[0]!], nodes: [SERVER, node()] };
    await draw();
    expect(shown()).toContain("TCP does not get through to rack-3: 203.0.113.10:4443 does not answer");
    await press("Use HTTP instead");
    expect(commandVia).toHaveBeenCalledWith("join_9", "http");
    await changed();
    expect(shown()).toContain("rack-3 goes over to HTTP");
    expect(button("Use HTTP instead")).toBeFalsy();
    tokens[0]!.blocked = { ...BLOCKED, switches: true, waits: false }; // somebody stopped it there
    await changed();
    expect(shown()).toContain("Run it on rack-3 again: it uses HTTP then");
  });
});

describe("the public ports a machine carries", () => {
  const GAME = { projectId: "p", environmentId: "env_1", resourceId: "res_1", name: "game", kind: "tcp", port: 25565, state: "open" } as NonNullable<Node["ports"]>[number];
  const carries = () => document.querySelector<HTMLElement>('[role="switch"][aria-label="berlin carries ports of others"]')!;
  const said = `Nobody can connect to the public ports that open on berlin any more, until they open on another server. Ports: TCP 25565 of game. Repeat the request with "confirm": true.`;
  beforeEach(() => {
    at.search = { node: "node_1" };
    list.nodes = [SERVER, node({ address: "203.0.113.7", ports: [GAME] })];
    configure.mockImplementation(async (id, { confirm: yes, ...to }) => {
      if (to.carriesPorts === false && !yes) throw new ApiError(428, "Confirmation required", said, "confirmation_required");
      list = { ...list, nodes: list.nodes.map((n) => (n.id === id ? ({ ...n, ...to } as Node) : n)) };
      return list.nodes.find((n) => n.id === id)!;
    });
  });

  it("lists them, and asks in the server's words before they close", async () => {
    await draw();
    expect(document.querySelector('[aria-label="Ports that open here"]')!.textContent).toBe("gameTCP25565");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await act(async () => carries().click());
    await settle();
    expect(vi.mocked(confirm).mock.lastCall![0]).toMatchObject({ title: "Close the ports on berlin?", danger: true, body: said.replace(/ Repeat.*/, "") });
    expect(carries().getAttribute("aria-checked")).toBe("true");
    await act(async () => carries().click());
    await settle();
    expect(configure).toHaveBeenLastCalledWith("node_1", { carriesPorts: false, confirm: true });
    expect(carries().getAttribute("aria-checked")).toBe("false");
    expect(document.querySelector('input[placeholder="tcp.example.com"]')).toBeNull();
  });

  it("asks where people reach it only when Kild cannot tell", async () => {
    await draw();
    expect(text()).toContain("Name for ports");
    expect(text()).not.toContain("Public addresses");
    act(() => root.unmount());
    root = createRoot(el);
    list.nodes = [SERVER, node({ via: "http", address: "203.0.113.7" })];
    queryClient.removeQueries({ queryKey: nk.list });
    await draw();
    expect(text()).toContain("Public addresses");
    expect(text()).toContain("Where people reach its ports.");
  });
});

describe("what a machine is for", () => {
  const could = node({ builds: CAN_BUILD });
  const question = (i = 0) => vi.mocked(confirm).mock.calls[i]![0];
  const role = (title: string) => [...document.querySelectorAll<HTMLInputElement>('[aria-label="What it is for"] input')].find((r) => r.closest("label")!.textContent!.startsWith(title))!;
  const choose = async (title: string) => {
    await act(async () => role(title).click());
    await settle();
  };
  it("asks before a machine may build, in the server's words and without how an API is called", async () => {
    at.search = { node: "node_1" };
    list.nodes = [SERVER, could];
    await draw();
    expect(role("Services only").checked).toBe(true);
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await choose("Services and builds");
    expect(question()).toMatchObject({ title: "Let berlin build images?", confirmLabel: "Let it build", approve: true, body: "berlin will build images for every project, and sees the source code. Whoever controls that machine sees them too." });
    expect(setRole.mock.calls).toEqual([["node_1", "services_and_builds", false]]);
    expect(role("Services only").checked).toBe(true); // no: it springs back
    await choose("Services and builds");
    expect(setRole).toHaveBeenLastCalledWith("node_1", "services_and_builds", true);
    expect(role("Services and builds").checked).toBe(true);
    await choose("Services only"); // less than before: nothing to ask
    expect(confirm).toHaveBeenCalledTimes(2);
    expect(vi.mocked(toast).mock.lastCall![0]).toMatchObject({ title: "berlin is for services only now", tone: "success" });
  });
  it("walks with the arrow keys, and changes only with Enter or Space", async () => {
    at.search = { node: "node_1" };
    list.nodes = [SERVER, could];
    await draw();
    const key = async (k: string) => {
      await act(async () => document.activeElement!.dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true })));
      await settle();
    };
    role("Services only").focus();
    await key("ArrowDown");
    await key("ArrowDown");
    expect(document.activeElement).toBe(role("Services and builds")); // round the end
    expect(setRole).not.toHaveBeenCalled();
    expect(role("Services only").checked).toBe(true);
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await key("Enter");
    expect(setRole.mock.calls).toEqual([["node_1", "services_and_builds", false]]);
  });
  it("says once why it was not changed", async () => {
    at.search = { node: "node_1" };
    list.nodes = [SERVER, node({ role: "builds", builds: CAN_BUILD })];
    await draw();
    setRole.mockRejectedValueOnce(new ApiError(503, "Kild does not answer", "Try again.", "unavailable"));
    await choose("Services only");
    expect(vi.mocked(toast).mock.calls).toHaveLength(1);
    expect(vi.mocked(toast).mock.lastCall![0]).toMatchObject({ title: "Couldn't change what berlin is for", tone: "danger" });
    expect(role("Builds only").checked).toBe(true);
  });
  it("is on the cards of the machines that build, once there are several", async () => {
    const chips = () => [...document.querySelectorAll('[aria-label="Nodes"] > li')].map((c) => /Builds only|Builds(?! )/.exec(c.textContent ?? "")?.[0]);
    list.nodes = [SERVER];
    await draw();
    expect(chips()).toEqual([undefined]);
    list.nodes = [SERVER, node(), node({ id: "node_2", name: "forge", role: "builds", builds: CAN_BUILD })];
    await changed();
    expect(chips()).toEqual(["Builds", undefined, "Builds only"]);
  });
  it("offers a node that could build, until one does or somebody hides it", async () => {
    const offer = () => document.querySelector('[aria-label="Builds on nodes"]');
    await draw();
    expect(offer()).toBeNull();
    list.nodes = [SERVER, could];
    await changed();
    expect(offer()!.textContent).toContain("berlin can build your images");
    await press("Let it build…");
    expect(setRole).toHaveBeenLastCalledWith("node_1", "services_and_builds", true);
    await changed();
    expect(offer()).toBeNull();
  });
  it("lists what a machine builds, and a click goes to that deployment", async () => {
    at.search = { node: "node_2" };
    list.nodes = [SERVER, node({ id: "node_2", name: "forge", role: "builds", builds: CAN_BUILD, work: [{ kind: "build", id: "dep_1", name: "Web app", projectId: "p", environmentId: "e", resourceId: "res_1", state: "building", running: true, inUse: true }] })];
    await draw();
    await press("Web app");
    expect(router.navigate).toHaveBeenLastCalledWith({ to: "/p/$projectId/e/$envId", params: { projectId: "p", envId: "e" }, search: { sel: "res_1", dep: "dep_1" } });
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
  const status = () => [...document.querySelectorAll("output")].map((s) => s.textContent).filter(Boolean);

  it("makes one command per opening, and shows it once", async () => {
    await draw(<React.StrictMode><NodesPage /></React.StrictMode>);
    await changed();
    expect(join).toHaveBeenCalledTimes(1);
    expect(text()).toContain("install --node join_1");
    expect(shown()).toContain("It connects to 203.0.113.10:4443");
    expect(status()).toEqual(["Waiting for the command to run."]);
  });

  const radios = (of: string) => [...document.querySelectorAll<HTMLInputElement>(`[aria-label="${of}"] input[type=radio]`)];
  const picked = (of = "How it connects") => radios(of).find((r) => r.checked)!.closest("label")!.textContent;
  const pick = async (way: string, of = "How it connects") => {
    await act(async () => radios(of).find((r) => r.closest("label")!.textContent!.startsWith(way))!.click());
    await settle();
  };
  it("asks what the machine is for, and another answer makes another command", async () => {
    const FOR = "What it is for";
    await draw();
    expect(picked(FOR)).toMatch(/^Services and builds/);
    expect(shown()).toContain("A machine that builds sees the source code");
    expect(join.mock.calls).toEqual([[expect.objectContaining({ role: "services_and_builds" })]]);
    const steps = () => document.querySelectorAll('[aria-label="Joining, step by step"] > li').length;
    expect(steps()).toBe(6);
    await pick("Builds only", FOR);
    expect(join).toHaveBeenCalledTimes(2);
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ role: "builds" }));
    expect(revoke.mock.calls).toEqual([["join_1"]]); // that one would let services run there
    expect(shown()).toContain("install --node join_2 --via tcp 203.0.113.10:4443 --only-builds");
    expect(steps()).toBe(5);
    await pick("HTTP"); // the other way needs no new one
    expect(shown()).toContain("install --node join_2 --via http");
    tokens[1]!.nodeId = "node_1";
    list = { ...list, joining: [], nodes: [SERVER, node({ role: "builds", builds: CAN_BUILD, steps: (["command", "certificate", "connected", "builds", "ready"] as const).map((id) => ({ id, title: id, state: "done" as const })) })] };
    await changed();
    expect(status()).toEqual(["berlin is ready."]);
    expect(button("New sandbox here")).toBeFalsy(); // none can run there
    expect(document.querySelector(`[aria-label="${FOR}"]`)!.closest("[inert]")).toBeTruthy();
    expect(join).toHaveBeenCalledTimes(2);
  });
  it("makes no command after command where the server does not say what one is for", async () => {
    const real = join.getMockImplementation()!;
    join.mockImplementation(async (b) => ({ ...(await real(b)), role: undefined }));
    await draw();
    await changed();
    expect(join).toHaveBeenCalledTimes(1);
  });
  it("asks nothing of a machine that takes the place of another", async () => {
    at.search = { replace: "node_1", add: true };
    list.nodes = [SERVER, node({ role: "builds", builds: CAN_BUILD })];
    await draw();
    expect(document.querySelector('[role="dialog"] [aria-label="What it is for"]')).toBeNull();
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ replace: "node_1", role: undefined }));
    expect(document.querySelectorAll('[aria-label="Joining, step by step"] > li')).toHaveLength(5);
  });
  it("picks TCP by itself, and behind a tunnel HTTP, with a command that works as it is", async () => {
    await draw();
    expect(picked()).toBe("TCPFaster, best for moving built images");
    act(() => root.unmount());
    root = createRoot(el);
    list = { ...list, listener: TUNNEL, joining: [] };
    queryClient.removeQueries({ queryKey: nk.all });
    await draw();
    expect(picked()).toBe("HTTPSlower, works without an open port");
    expect(shown()).toContain(`install --node join_2 --via http ${WEB}`);
    expect(join.mock.calls[1]![0]).toMatchObject({ via: undefined, server: undefined });
    expect(document.querySelector('[role="alert"]')).toBeNull();
    expect(shown()).not.toMatch(/kild\.example\.com:\d|does not carry TCP/);
  });
  it("keeps what somebody picked, and one command does for both ways", async () => {
    await draw();
    await pick("HTTP");
    expect(shown()).toContain("install --node join_1 --via http");
    expect(shown()).not.toContain("--via tcp");
    expect(shown()).not.toContain("Change…");
    list = { ...list, listener: { ...LISTENER } };
    await changed();
    expect(picked()).toMatch(/^HTTP/);
    await pick("TCP");
    list = { ...list, listener: { ...LISTENER, via: "http" } }; // what Kild prefers now changes nothing here
    await changed();
    expect(picked()).toMatch(/^TCP/);
    expect(shown()).toContain("install --node join_1 --via tcp");
    expect(join).toHaveBeenCalledTimes(1);
    expect(commandVia).not.toHaveBeenCalled();
  });
  it("asks for an address where TCP needs one, and uses it for this command", async () => {
    list.listener = TUNNEL;
    await draw();
    await pick("TCP");
    expect(shown()).toContain("This Kild is reached through a tunnel or proxy, which does not carry TCP. Name an address of this server");
    expect(shown()).not.toContain("install --node");
    expect(join).toHaveBeenCalledTimes(1);
    expect(button("Make the command")!.disabled).toBe(true);
    join.mockRejectedValueOnce(new ApiError(422, "This address does not work for TCP", "localhost is what every machine calls itself.", "invalid"));
    await type("Address of this server", "localhost");
    await press("Make the command");
    expect(shown()).toContain("This address does not work for TCP. localhost is what every machine calls itself.");
    expect(revoke).not.toHaveBeenCalled(); // the command there was still works
    await press("LAN192.0.2.10");
    await press("Make the command");
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ via: "tcp", server: "192.0.2.10", keep: undefined }));
    expect(shown()).toContain("install --node join_2 --via tcp 192.0.2.10:4443");
    expect(revoke).toHaveBeenCalledWith("join_1");
    expect(document.activeElement).toBe(button("Copy command"));
    await press("Change…"); // another one
    expect(document.activeElement).toBe(document.querySelector('input[aria-label="Address of this server"]'));
    await press("Cancel");
    expect(shown()).toContain("install --node join_2");
    expect(document.activeElement).toBe(button("Change…"));
  });
  it("asks for one also when only the next command needs it, and the one there was is a click away", async () => {
    const needed = new ApiError(422, "TCP needs a direct address", "This Kild is reached through a tunnel or proxy, which does not carry TCP.", "address_needed");
    await draw();
    await press("Give it a name");
    await type("Name of the node", "berlin-2");
    join.mockRejectedValueOnce(needed);
    await press("Use name");
    expect(status()).toEqual(["TCP needs an address of this server."]);
    expect(shown()).not.toMatch(/install --node|It connects to \d/);
    await press("Cancel");
    expect(shown()).toContain("install --node join_1");
    expect(document.activeElement).toBe(button("Change…"));
    join.mockRejectedValueOnce(needed);
    await press("Use name");
    join.mockRejectedValueOnce(new ApiError(422, "This address does not work for TCP", "localhost is what every machine calls itself.", "invalid"));
    await type("Address of this server", "localhost");
    await press("Make the command");
    expect(shown()).toContain("localhost is what every machine calls itself.");
    await type("Address of this server", "192.0.2.10");
    await press("Make the command");
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ name: "berlin-2", server: "192.0.2.10" }));
    expect(shown()).toContain("install --node join_2 --via tcp 192.0.2.10:4443");
    expect(status()).toEqual(["Waiting for the command to run."]);
  });
  it("lets somebody pick another name where one is taken", async () => {
    await draw();
    await press("Give it a name");
    await type("Name of the node", "attic");
    join.mockRejectedValueOnce(new ApiError(409, "That name is taken", "Another node is called attic.", "name_taken"));
    await press("Use name");
    expect(shown()).toContain("Another node is called attic.");
    expect(status()).toEqual(["The command could not be made."]);
    await type("Name of the node", "attic-2");
    await press("Use name");
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ name: "attic-2" }));
    expect(shown()).toContain("install --node join_2");
  });
  it("asks at once where Kild knows no address at all, and makes no command before that", async () => {
    list.listener = listening("tcp", { servers: [], asks: true, problem: "This Kild knows no address of this server that other machines reach" }, { servers: [], problem: "HTTP uses the https:// address the dashboard opens with, and this Kild does not know it. Set it: kild config set server.public_url https://<name>" });
    await draw();
    expect(join).not.toHaveBeenCalled();
    expect(button("Make the command")).toBeTruthy();
    await pick("HTTP"); // a way that is closed says what to do, in the place of its command
    expect(shown()).toContain("kild config set server.public_url https://<name>.");
    expect(join).not.toHaveBeenCalled();
    list = { ...list, listener: { ...LISTENER } }; // it was set
    await changed();
    expect(join).toHaveBeenCalledTimes(1);
    expect(shown()).toContain("install --node join_1 --via http");
  });
  it("shows why the port is not open in the command's place, and tries again", async () => {
    join.mockRejectedValueOnce(new ApiError(409, "The node address could not be opened", "Port 4443 is taken by caddy (pid 812).", "node_address_closed"));
    await draw();
    expect(shown()).toContain("Port 4443 is taken by caddy (pid 812).");
    expect(shown()).not.toContain("install --node");
    await press("Try again");
    expect(shown()).toContain("install --node join_1 --via tcp");
  });
  it("names a sign-in page in front of HTTP, and only there", async () => {
    list.listener = listening("tcp", {}, { problem: "Cloudflare Access asks for a sign-in at https://kild.example.com" });
    await draw();
    expect(shown()).not.toContain("Cloudflare Access");
    await pick("HTTP");
    expect(shown()).toContain("Cloudflare Access asks for a sign-in at https://kild.example.com.");
    expect(shown()).toContain("install --node join_1 --via http");
  });
  it("says that TCP does not get through to a machine that waits, and lets it go on over HTTP", async () => {
    await draw();
    tokens[0]!.blocked = BLOCKED;
    await changed();
    expect(status()).toEqual(["TCP does not get through."]);
    expect(shown()).toContain("a firewall in between probably drops TCP port 4443.");
    expect(shown()).toContain("Open the port on this server, or use HTTP instead.");
    expect(shown()).toContain("sudo ufw allow 4443/tcp");
    expect(picked()).toMatch(/^TCP/); // nothing changes the way but a person
    const steps = document.querySelector('[aria-label="Joining, step by step"]')!.parentElement!;
    commandVia.mockRejectedValueOnce(new ApiError(503, "Kild does not answer", "Try again.", "unavailable"));
    await press("Use HTTP instead"); // it did not work, so all is as it was
    expect(picked()).toMatch(/^TCP/);
    expect(status()).toEqual(["TCP does not get through."]);
    expect(vi.mocked(toast).mock.lastCall![0]).toMatchObject({ title: "Couldn't change how that machine connects", tone: "danger" });
    await press("Use HTTP instead");
    expect(commandVia).toHaveBeenCalledWith("join_1", "http");
    expect(picked()).toMatch(/^HTTP/);
    expect(status()).toEqual(["Going over to HTTP."]);
    expect(document.activeElement).toBe(steps); // its button is gone
    await pick("TCP"); // and back, while it has not gone yet
    expect(commandVia).toHaveBeenLastCalledWith("join_1", "tcp");
    expect(status()).toEqual(["TCP does not get through."]);
  });
  it("follows a machine that was let go on over HTTP elsewhere, and then how it did connect", async () => {
    await draw();
    await pick("TCP");
    tokens[0]!.blocked = { ...BLOCKED, switches: true };
    await changed();
    expect(picked()).toMatch(/^HTTP/);
    expect(status()).toEqual(["Going over to HTTP."]);
    Object.assign(tokens[0]!, { nodeId: "node_1", blocked: undefined });
    list = { ...list, joining: [], nodes: [SERVER, node({ via: "http" })] };
    await changed();
    expect(picked()).toMatch(/^HTTP/);
  });
  it("gives a machine that does not wait the command for HTTP", async () => {
    await draw();
    tokens[0]!.blocked = { ...BLOCKED, waits: false };
    await changed();
    expect(shown()).toContain("or use HTTP instead. Then run the command there again.");
    await press("Use HTTP instead");
    expect(commandVia).not.toHaveBeenCalled();
    expect(shown()).toContain("install --node join_1 --via http");
    expect(status()).toEqual(["Waiting for the command to run."]);
  });
  const machines = () => [...document.querySelectorAll<HTMLButtonElement>('[aria-label="Name it after a machine of your tailnet"] button')];
  const names = () => machines().map((b) => b.getAttribute("aria-label") ?? b.textContent);
  const click = async (name: string) => {
    await act(async () => machines().find((b) => b.textContent!.startsWith(name))!.click());
    await settle();
  };
  it("has Tailscale as a third way on a tailnet, and a click names the command after one of its machines", async () => {
    await draw();
    expect(radios("How it connects")).toHaveLength(2);
    expect(shown()).not.toMatch(/tailscale|tailnet/i); // nothing of it for who has none
    act(() => root.unmount());
    root = createRoot(el);
    list = { ...list, listener: onTailnet(["berlin-1", "Nas", "old-laptop"]), joining: [] };
    queryClient.removeQueries({ queryKey: nk.all });
    await draw();
    expect(picked()).toBe("TailscaleNo port to open. Both machines are on your tailnet");
    expect(shown()).toContain("install --node join_2 --via tailscale 100.64.0.2:4443");
    expect(names()).toEqual(["berlin-1", "Nas", "old-laptop, offline"]);
    await click("Nas");
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ name: "nas", via: undefined })); // as the server made it valid
    expect(revoke).toHaveBeenLastCalledWith("join_2");
    expect(machines().map((b) => b.ariaPressed ?? b.getAttribute("aria-pressed"))).toEqual(["false", "true", "false"]);
    await click("Nas"); // and takes it back
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ name: undefined }));
  });
  it("shows the machines of the tailnet only below Tailscale, and keeps them once one used the command", async () => {
    list.listener = onTailnet(["berlin-1", "nas"], "tcp");
    await draw();
    expect(names()).toEqual([]);
    await pick("Tailscale");
    expect(names()).toEqual(["berlin-1", "nas"]);
    expect(shown()).toContain("install --node join_1 --via tailscale");
    expect(join).toHaveBeenCalledTimes(1); // one command does for every way
    tokens[0]!.nodeId = "node_1";
    list = { ...list, listener: onTailnet(["nas"], "tcp"), joining: [], nodes: [SERVER, node({ name: "berlin-1", via: "tailscale" })] };
    await changed();
    expect(names()).toEqual(["berlin-1", "nas"]); // so what is below stays where it is
    expect(machines()[0]!.closest("[inert]")).toBeTruthy();
  });
  it("lists no machines for one that takes the place of another", async () => {
    at.search = { replace: "node_1", add: true };
    list = { ...list, listener: onTailnet(["nas"]), nodes: [SERVER, node({ via: "tailscale" })] };
    await draw();
    expect(picked()).toMatch(/^Tailscale/);
    expect(names()).toEqual([]);
  });
  it("signs the machine in only for who asks for that command, and says when it cannot", async () => {
    const SWITCH = '[role="switch"][aria-label="Sign the machine in to your tailnet"]';
    const flip = async () => {
      await act(async () => document.querySelector<HTMLElement>(SWITCH)!.click());
      await settle();
    };
    list.listener = onTailnet(["nas"]); // Kild has no access that makes keys
    await draw();
    expect(document.querySelector(SWITCH)).toBeNull();
    list = { ...list, listener: onTailnet(["nas"], "tailscale", undefined, true) };
    await changed();
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ signIn: undefined })); // nobody asked yet
    await flip();
    expect(join).toHaveBeenCalledTimes(2);
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ via: "tailscale", signIn: true }));
    expect(revoke).toHaveBeenLastCalledWith("join_1"); // one command at a time, and with it its key
    expect(shown()).toContain("install --node join_2 --via tailscale 100.64.0.2:4443 KEY");
    await pick("TCP"); // the same token, and nothing of the key
    expect(join).toHaveBeenCalledTimes(2);
    expect(shown()).not.toContain("KEY");
    expect(document.querySelector(SWITCH)).toBeNull();
    await pick("Tailscale");
    await flip();
    expect(join).toHaveBeenLastCalledWith(expect.objectContaining({ signIn: undefined }));
    expect(shown()).not.toContain("KEY");
    noKey = "Tailscale's API did not answer";
    await flip();
    expect(shown()).toContain("The machine has to sign in by itself. Tailscale's API did not answer.");
    expect(shown()).toContain("install --node join_4 --via tailscale"); // the command is there all the same
    list = { ...list, listener: onTailnet(["nas"]) }; // the access is gone: the reason stays with who asked
    await changed();
    expect(shown()).toContain("The machine has to sign in by itself.");
    await flip();
    expect(shown()).not.toContain("The machine has to sign in by itself.");
  });
  it("leaves no command behind that nobody sees, however quickly somebody picks", async () => {
    list.listener = onTailnet(["berlin-1", "nas"]);
    await draw();
    const made = join.getMockImplementation()!;
    const gates: (() => void)[] = [];
    join.mockImplementation(async (b) => {
      const t = await made(b);
      await new Promise<void>((r) => gates.push(r));
      return t;
    });
    await act(async () => machines()[0]!.click());
    await act(async () => machines()[1]!.click());
    expect(gates).toHaveLength(2);
    gates[1]!(); // the later one is answered first
    await settle();
    gates[0]!();
    await settle();
    expect(shown()).toContain("install --node join_3 --via tailscale");
    expect(revoke.mock.calls.map(([id]) => id).sort()).toEqual(["join_1", "join_2"]);
  });
  /** The next command takes until this is called. */
  const slow = () => {
    const made = join.getMockImplementation()!;
    let answer = () => {};
    join.mockImplementationOnce(async (b) => {
      const t = await made(b);
      await new Promise<void>((r) => (answer = r));
      return t;
    });
    return async () => (answer(), await settle());
  };
  it("leaves no command behind when somebody closes it while one is made", async () => {
    const answer = slow();
    await draw();
    at.search = {};
    await draw();
    await answer();
    expect(revoke.mock.calls).toEqual([["join_1"]]);
    at.search = { add: true };
    await draw();
    expect(shown()).toContain("install --node join_2");
  });
  it("makes the command after all when an address was refused while it was made", async () => {
    await draw();
    await press("Change…");
    const answer = slow();
    await pick("Builds only", "What it is for");
    await type("Address of this server", "localhost");
    join.mockRejectedValueOnce(new ApiError(422, "This address does not work for TCP", "localhost is what every machine calls itself.", "invalid"));
    await press("Make the command");
    await answer();
    expect(revoke.mock.calls).toEqual([["join_2"]]); // nobody saw it
    await press("Cancel");
    expect(join).toHaveBeenCalledTimes(4);
    expect(shown()).toContain("install --node join_3");
  });
  it("has a search for more than six machines of the tailnet, by name and address", async () => {
    const SEARCH = "Search the machines of your tailnet";
    list.listener = onTailnet(["a", "b", "c", "d", "e", "f"]);
    await draw();
    expect(document.querySelector(`input[aria-label="${SEARCH}"]`)).toBeNull();
    list = { ...list, listener: onTailnet(["a", "b", "c", "d", "e", "f", "Nas"]) };
    await changed();
    await type(SEARCH, "NA");
    expect(names()).toEqual(["Nas"]);
    await type(SEARCH, "100.64.0.21");
    expect(names()).toEqual(["b"]);
    await type(SEARCH, "zzz");
    expect(shown()).toContain("No machine there is called that.");
  });
  it("says in the command's place why nobody gets in over Tailscale", async () => {
    list.listener = onTailnet(["nas"], "tcp", "Tailscale on this server lets nobody in (shields up). Let machines in: sudo tailscale set --shields-up=false");
    await draw();
    expect(shown()).not.toContain("shields up");
    await pick("Tailscale");
    expect(shown()).toContain("lets nobody in (shields up). Let machines in:");
    expect([...document.querySelectorAll("code")].map((c) => c.textContent)).toContain("sudo tailscale set --shields-up=false"); // to copy as it stands
    expect(names()).toEqual([]);
  });
  it("names the rule to add where the tailnet keeps a machine out, and lets it go on over HTTP", async () => {
    list.listener = onTailnet(["nas"]);
    await draw();
    tokens[0]!.blocked = KEPT_OUT;
    await changed();
    expect(status()).toEqual(["Tailscale does not get through."]);
    expect(shown()).toContain("Add this to the grants in your tailnet's access controls, or use HTTP instead.");
    expect(shown()).toContain(RULE);
    expect(machines()[0]!.closest("[inert]")).toBeTruthy(); // another name would be another command
    await press("Use HTTP instead");
    expect(commandVia).toHaveBeenCalledWith("join_1", "http");
    expect(picked()).toMatch(/^HTTP/);
    expect(status()).toEqual(["Going over to HTTP."]);
  });
  it("says so too where a command for TCP names this server's address on the tailnet", async () => {
    await draw();
    await pick("TCP");
    tokens[0]!.blocked = KEPT_OUT;
    await changed();
    expect(status()).toEqual(["Tailscale does not get through."]);
    expect(shown()).toContain(RULE);
  });
  it("keeps the place of the command until it is there, in the length it will have", async () => {
    join.mockImplementationOnce(() => new Promise(() => {}));
    await draw();
    expect(text()).toContain(`KILD_JOIN_TOKEN=${"0".repeat(161)} sh -s -- --node --version 1.4.0 --via tcp --server '203.0.113.10:4443' --server '${WEB}'`);
    expect(text()).toContain(`--node --version 1.4.0 --via http --server '${WEB}'`);
    for (const role of ["services", "builds"] as const) {
      const real = await createMockNodes(new MockServer(), { latency: 0, step: 1e6 }).join({ role });
      for (const w of real.ways) expect(joinCommand(real.ways, w.via, "1.4.0", false, role === "builds")).toHaveLength(w.command!.length);
    }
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
    expect(shown()).toContain("install --node join_2");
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
    await act(async () => button("More")!.click());
    expect(document.querySelector('[aria-label="Node"]')).toBeNull();
    await act(async () => button("Create")!.click());
    expect(create.mock.calls[0]![1].node).toBeUndefined();
  });
  it("and has one as soon as there is a second machine", async () => {
    await dialog({ ...D, node: "auto", nodes: [{ id: "server", name: "Server", usable: true }, { id: "node_1", name: "berlin", usable: true }] });
    await act(async () => button("More")!.click());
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
    expect((await api.list()).nodes.map((n) => n.id)).toEqual(["server", "node_forge", "node_edge"]);
  });
  it("asks what the server asks before a machine changes what it is for, and builds go on elsewhere", async () => {
    const server = new MockServer();
    const api = createMockNodes(server, { latency: 0, step: 1 });
    const of = async (id: string) => (await api.list()).nodes.find((n) => n.id === id)!;
    expect((await of("node_forge")).work).toMatchObject([{ kind: "build", id: "dep_web_6", name: "Web app", resourceId: "res_web" }]);
    await expect(api.setRole("node_attic", "builds", false)).rejects.toMatchObject({ status: 428, detail: expect.stringMatching(/^attic will build images .* decides what is in the images\. What runs on attic stays there\. .*\. Repeat the request with \?confirm=true\.$/) });
    expect(await api.setRole("node_forge", "services_and_builds", false)).toMatchObject({ role: "services_and_builds", checks: [{ ok: true }, {}, {}, {}] }); // it builds already
    await api.drain("node_forge", "force");
    expect(await of("node_forge")).toMatchObject({ state: "drained", work: [] });
    expect(server.state.deployments.find((d) => d.id === "dep_web_6")).toMatchObject({ state: "building", builtOn: { node: "server" } }); // ampere-1 has another processor
    await api.setRole("node_forge", "services", true);
    await api.setRole("node_ampere", "services", true);
    await expect(api.setRole("server", "services", false)).rejects.toMatchObject({ detail: expect.stringContaining("No other machine may build images, so every build fails until one may.") });
  });
  it("joins a machine for builds alone in five steps, and one that cannot build is fixed by checking again", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1 });
    const t = await api.join({ name: "nobuild", role: "builds" });
    const now = async () => (await api.list()).nodes.find((n) => n.name === "nobuild");
    await vi.waitFor(async () => expect(await now()).toMatchObject({ state: "not_ready", role: "builds", checks: [], builds: { ok: false } }));
    expect((await now())!.steps.map((s) => s.state)).toEqual(["done", "done", "done", "failed", "running"]);
    const fixed = await api.check((await api.joinToken(t.id)).nodeId!);
    expect(fixed).toMatchObject({ state: "ready", usable: true, builds: { ok: true } });
    expect(fixed.detail).toBeUndefined();
  });
  it("keeps the token out of the arguments of its commands", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1e6 });
    const t = await api.join({ replace: "node_attic" });
    const to = "--via tcp --server '203.0.113.10:4443' --server 'https://kild.example.com' --replace";
    expect(t.command).toBe(`curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | KILD_JOIN_TOKEN=${t.token} sh -s -- --node --version 1.4.0 ${to}`);
    expect(t.rejoin).toBe(`echo ${t.token} | sudo kild agent join - ${to}`);
    expect((await api.join({})).rejoin).not.toContain("--replace");
    expect((await api.join({ name: "tunnel" })).command).toMatch(/--via http --server 'https:\/\/kild\.example\.com'$/);
    await expect(api.join({ via: "tcp" })).rejects.toMatchObject({ status: 422, code: "address_needed" });
    expect((await api.join({ via: "tcp", server: "192.0.2.10" })).command).toContain("--via tcp --server '192.0.2.10:4443' --server 'https://kild.example.com'");
    expect((await api.join({ name: "login" })).listener.warning).toContain("Cloudflare Access asks for a sign-in");
  });
  it("lets a machine that TCP does not reach go on over HTTP, and a change that fails changes nothing", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1 });
    const t = await api.join({ name: "blocked" });
    await vi.waitFor(async () => expect((await api.joinToken(t.id)).blocked?.waits).toBe(true));
    await api.commandVia(t.id, "http");
    await vi.waitFor(async () => expect((await api.list()).nodes.find((n) => n.name === "blocked")).toMatchObject({ via: "http" }));
    await expect(api.configure("node_rack2", { via: "tcp" })).rejects.toMatchObject({ status: 502, code: "way_failed" });
    await expect(api.configure("node_rack2", { via: "tcp", server: "192.0.2.10", keep: true })).rejects.toMatchObject({ status: 502 });
    expect((await api.list()).listener.servers).toEqual(["203.0.113.10:4443"]); // what did not work is not kept
    expect((await api.list()).nodes.find((n) => n.id === "node_rack2")!.via).toBe("http");
    expect((await api.configure("node_ampere", { via: "http" })).via).toBe("http");
    const gone = await api.join({ name: "blocked-once" }); // it does not wait, so nothing happens there by itself
    await vi.waitFor(async () => expect((await api.joinToken(gone.id)).blocked?.waits).toBe(false));
    expect((await api.commandVia(gone.id, "http")).blocked).toMatchObject({ switches: true, waits: false });
  });
  it("prefers Tailscale on a tailnet with machines, lists those that are no nodes, and names the rule that is missing", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1 });
    const at = async () => (await api.list()).listener;
    expect(await at()).toMatchObject({ via: "tcp", tailscale: { state: "up", machines: [{ name: "berlin-1" }, {}, {}, { name: "old-laptop", online: false }] } });
    await api.join({ name: "nas", via: "tailscale" });
    await vi.waitFor(async () => expect((await api.list()).nodes.find((n) => n.name === "nas")).toMatchObject({ via: "tailscale", address: "100.64.0.21" }));
    expect((await at()).tailscale.machines.map((m) => m.name)).toEqual(["berlin-1", "workshop", "old-laptop"]);
    expect((await api.join({ name: "tailnet" })).command).toMatch(/--via tailscale --server '100\.64\.0\.2:4443' --server 'kild\.example\.ts\.net:4443' --server 'https:\/\/kild\.example\.com'$/);
    const t = await api.join({ name: "blocked" });
    await vi.waitFor(async () => expect((await api.joinToken(t.id)).blocked).toMatchObject({ via: "tailscale", rule: RULE }));
    await expect(api.join({ name: "shields", via: "tailscale" })).rejects.toMatchObject({ code: "way_closed", detail: expect.stringContaining("--shields-up=false") });
    await api.join({ name: "tunnel" }); // on no tailnet
    await expect(api.configure("node_ampere", { via: "tailscale" })).rejects.toMatchObject({ detail: expect.stringContaining("Tailscale is not installed on this server") });
  });
  it("says what is wrong with an address for TCP as the server does", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1e6 });
    const says = (server: string) => api.join({ via: "tcp", server }).then((t) => t.servers, (e: ApiError) => e.detail);
    expect(await says("fd7a:115c:a1e0::a")).toEqual(["[fd7a:115c:a1e0::a]:4443"]);
    expect(await says("[2001:db8::7]:4444")).toEqual(["[2001:db8::7]:4444"]);
    expect(await says("kild.example.com")).toEqual(["kild.example.com:4443"]); // a proxy on this machine leaves the port alone
    expect(await says("localhost")).toMatch(/^localhost is what every machine calls itself\./);
    expect(await says("https://kild.example.com")).toMatch(/is an address for web requests, which machines use over HTTP\./);
    expect(await says("my server")).toMatch(/^"my server" is not an address\./);
    await api.join({ name: "tunnel" });
    expect(await says("kild.example.com")).toMatch(/^kild\.example\.com leads to the tunnel or proxy in front of this Kild/);
  });
  it("tells the machines whose way this server closed", async () => {
    const api = createMockNodes(new MockServer(), { latency: 0, step: 1e6 });
    const closed = async (id: string) => (await api.list()).nodes.find((n) => n.id === id)!;
    expect((await closed("node_attic")).closed).toBeUndefined();
    await expect(api.join({ name: "porttaken" })).rejects.toMatchObject({ code: "node_address_closed" });
    expect((await closed("node_attic")).closed).toMatch(/^Port 4443 is taken by caddy/);
    await api.join({ name: "httpoff" });
    expect((await closed("node_rack2")).warnings).toEqual(["It cannot come back once its connection ends: HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true"]);
    expect((await closed("node_attic")).closed).toBeUndefined();
  });
  it("has only documentation addresses", async () => {
    const all = JSON.stringify(await createMockNodes(new MockServer(), { latency: 0 }).list());
    for (const ip of all.match(/\b\d+\.\d+\.\d+\.\d+\b/g)!) expect(ip).toMatch(/^(203\.0\.113|198\.51\.100|192\.0\.2|100\.64\.0)\./); // the last: any tailnet
  });
});
