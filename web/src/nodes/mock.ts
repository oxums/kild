// The in-browser nodes backend (?mock=1), faithful to core/nodes: a server, a
// ready arm64 node, one that went silent, one that drains, one on an older
// version, and commands that a pretend machine runs a few seconds later.
// All addresses are documentation ranges (RFC 5737, RFC 3849), and Tailscale's own
// (100.64.0.0/10) on the tailnet.
//
// Try the failure paths with the name in Add a node: "missing" has no
// containerd until you check it again, "vanish" joins and goes silent, "late"
// runs out before anything joins, "notools" has no WireGuard until you test one of
// its paths, TCP does not get through to "blocked" (one that is called "blocked-once"
// gives up instead of waiting), and "cut" loses TCP after it joined. "tunnel", "login",
// "porttaken", "httpoff" and "local" change this Kild for the commands after it: behind
// Cloudflare Tunnel, the same with Cloudflare Access in front, with the port of the
// nodes taken (attic says so then), with HTTP switched off (rack-2 does), and opened on
// the server itself. Those are on no tailnet. "tailnet" has one with many machines, so
// it prefers Tailscale, and on that of "shields" nobody gets in.
//
// rack-2 connects over HTTP, and does not get through with TCP. It cannot delete one
// of its sandboxes, so removing it fails until it is removed without stopping its work.
//
// Builds: forge only builds images, for all the others. ampere-1 and the server build
// too, rack-2 is a container that cannot, and the agent of edge does not know builds
// yet. A machine called "nobuild" cannot build until you check it again.
//
// Emulation: ampere-1 runs x86-64 images already, with a service that needs it;
// rack-2 is a container that cannot turn it on; riscv64 on ampere-1 does not
// download at the first try.
import { ApiError } from "@/api/api";
import type { Deployment, PublicDomain } from "@/api/types";
import { parseBytes } from "@/forms/validate";
import { isPausedAsleep } from "@/lib/wake";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { Sandbox } from "@/sandboxes/api";
import { SERVER, type Blocked, type CarriedPort, type Emulator, type HostMemoryView, type JoinToken, type Listener, type MachineEmulation, type MeshMember, type MeshMove, type MeshOverview, type MeshPath, type Node, type NodeJoin, type NodeList, type NodeOption, type NodesApi, type NodesCheck, type NodesStep, type SwapArea, type SwapFileView, type SwapService, type TailnetMachine, type Via, type WayTo, type Work } from "./api";
import { ARCHS, builds, describe, inNetwork, joinCommand, ONLY_BUILDS, onlyBuilds, runsServices, wayArgs, WAYS } from "./logic";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const GB = 2 ** 30;
const VERSION = "1.4.0";
const JOIN_TTL = 30 * MIN; // cluster.join.ttl
const DRAIN_ASKS = 10 * MIN; // cluster.drain.timeout
const ADDRESS = "203.0.113.10:4443";
const WEB = "https://kild.example.com";
type Way = Listener["ways"][number];
const OPEN: Record<Via, Way> = { tcp: { via: "tcp", servers: [ADDRESS], asks: false }, http: { via: "http", servers: [WEB], asks: false }, tailscale: { via: "tailscale", servers: ["100.64.0.2:4443", "kild.example.ts.net:4443"], asks: false } };
type Tailnet = Listener["tailscale"];
const NO_TAILNET: Tailnet = { state: "missing", signIn: false, problem: "Tailscale is not installed on this server", machines: [] };
const tailnet = (names: string[], problem?: string): Tailnet => ({ state: "up", signIn: !problem, address: "100.64.0.2", name: "kild.example.ts.net", problem, machines: names.map((name, i): TailnetMachine => ({ name, node: name, address: `100.64.0.${i + 20}`, system: "linux", online: !name.startsWith("old") })) });
/** How this Kild is reached (core/nodes/way.go): directly, and as the names in Add a node change it. */
const listening = (via: Via, tcp: Partial<Way> = {}, http: Partial<Way> = {}, tailscale = NO_TAILNET): Listener => {
  const ways = [{ ...OPEN.tcp, ...tcp }, { ...OPEN.http, ...http }, ...(tailscale.state === "up" ? [tailscale.problem ? { ...OPEN.tailscale, servers: [], problem: tailscale.problem } : OPEN.tailscale] : [])];
  const { servers, problem, asks } = ways.find((w) => w.via === via)!;
  return { open: true, address: ":4443", via, servers, ways, tailscale, own: [{ address: "192.0.2.10", kind: "lan" }, { address: "fd7a:115c:a1e0::a", kind: "tailscale" }, { address: "203.0.113.10", kind: "public" }], warning: asks ? `${problem}. Give it an address that other machines reach directly: kild config set cluster.advertise 192.0.2.10` : problem };
};
const TUNNEL = "This Kild is reached through a tunnel or proxy, which does not carry TCP";
const REACHED: Record<string, Listener> = {
  "": listening("tcp", {}, {}, tailnet(["berlin-1", "nas", "workshop", "old-laptop"])),
  tailnet: listening("tailscale", {}, {}, tailnet([...["ams", "fra", "nyc"].flatMap((at) => [1, 2, 3, 4].map((i) => `worker-${at}-${i}`)), "gpu-box", "nas", "old-laptop", "old-pi"])),
  shields: listening("tcp", {}, {}, tailnet([], "Tailscale on this server lets nobody in (shields up). Let machines in: sudo tailscale set --shields-up=false")),
  tunnel: listening("http", { servers: [], asks: true, problem: TUNNEL }),
  login: listening("http", { servers: [], asks: true, problem: TUNNEL }, { problem: `Cloudflare Access asks for a sign-in at ${WEB}, which a machine cannot do. In Cloudflare open Zero Trust, Access controls, Applications, edit the one for kild.example.com and add the public path /v1/node-link. Only that path opens, and Kild proves every machine there with its own certificates` }),
  porttaken: listening("tcp", { servers: [], problem: "Port 4443 is taken by caddy (pid 812), so machines cannot connect. Stop it, or set cluster.listen.default to a free port, like :4444" }),
  httpoff: listening("tcp", {}, { servers: [], problem: "HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true" }),
  local: listening("tcp", { servers: [], asks: true, problem: "This Kild knows no address of this server that other machines reach" }, { servers: [], problem: "HTTP uses the https:// address the dashboard opens with, and this Kild does not know it. Set it: kild config set server.public_url https://<name>" }),
};
/** As long as a real one, so that the box of the command is as high as it will be. */
const SECRET = "mock-token-not-real-".repeat(9).slice(0, 161);
const NO_KEY = "Tailscale says: requested tags [tag:kild-node] are invalid or not permitted (403). Give the OAuth client in Kild's component Tailscale the scope auth_keys, with a tag that owns the one of new nodes (cluster.tailscale.tag): https://login.tailscale.com/admin/settings/trust-credentials";
/** The sandbox no delete gets rid of. */
const STAYS = "sandbox_rck2";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (t: number) => new Date(t).toISOString();
const rid = (p: string) => `${p}_${Math.random().toString(36).slice(2, 12)}`;

let instance: ReturnType<typeof createMockNodes> | null = null;
export function mockNodes() {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockNodes(server));
}

/** The machines that run images of this processor under emulation now. */
export const emulatedOn = (arch: string) => {
  const { emulators, machines } = mockNodes();
  const services = new Set(machines().filter(runsServices).map((n) => n.id));
  return emulators().flatMap((m) => (services.has(m.node) && m.emulators.some((x) => x.architecture === arch && x.state === "on") ? [m.node === SERVER ? "the server" : m.name] : []));
};

/** only: a step of machines that only build (true), or of all others (false). */
const STEPS: [id: NodesStep["id"], title: string, only?: boolean][] = [
  ["command", "Command run"],
  ["certificate", "Certificate issued"],
  ["connected", "Connected"],
  ["containerd", "containerd found", false],
  ["network", "Network found", false],
  ["builds", "Builds images", true],
  ["ready", "Ready"],
];
const ALL = STEPS.length;
/** The checklist with the first `done` steps finished; `failed` names one that is not. */
const stepsAt = (done: number, failed?: NodesStep["id"], only = false): NodesStep[] =>
  STEPS.filter((s) => (s[2] ?? only) === only).map(([id, title], i) => ({ id, title, state: i < done && id !== failed ? "done" : id === failed ? "failed" : i === done ? "running" : "waiting" }));

const CHECKS: NodesCheck[] = [
  { step: "containerd", name: "containerd", ok: true, detail: "/run/containerd/containerd.sock" },
  { step: "network", name: "CNI plugins", ok: true, detail: "/opt/cni/bin" },
  { step: "sandboxes", name: "gVisor", ok: true, detail: "runsc" },
  { step: "system", name: "Free disk", ok: true, detail: "Enough" },
];
const NO_CONTAINERD: NodesCheck = {
  step: "containerd",
  name: "containerd",
  ok: false,
  detail: "Nothing answers at /run/containerd/containerd.sock",
  fix: "containerd is not installed on this machine, and sandboxes run in it. Install it, then check again.",
  command: "sudo apt-get install -y containerd",
};
const CAN_BUILD: NodesCheck = { step: "builds", name: "Builds images", ok: true };
const NOT_SAID: NodesCheck = { ...CAN_BUILD, ok: false, detail: "It has not said yet" };
const OLD_AGENT: NodesCheck = { ...CAN_BUILD, ok: false, detail: "Its agent is older and does not know builds yet", fix: "What runs there stays. Update it", command: "kild nodes update edge" };
const CANNOT_BUILD: NodesCheck = {
  ...CAN_BUILD,
  ok: false,
  detail: "Its kernel refuses the namespaces that keep a build apart from the machine: operation not permitted",
  fix: "In a container (LXC, Docker), allow nesting on the machine around it. Elsewhere, allow them there",
  command: "echo 'user.max_user_namespaces = 65536' | sudo tee /etc/sysctl.d/90-kild-builds.conf && sudo sysctl --system && sudo systemctl restart kild-agent",
};
/** All of it as one text (Check.Words in core/nodes). */
const words = (c: NodesCheck) => `${c.detail}. ${c.fix}${c.command ? `: ${c.command}` : ""}`;
const noBuilds = (n: Node) => onlyBuilds(n) && !!n.builds && !n.builds.ok;

export function createMockNodes(server: MockServer, opts: { latency?: number; step?: number } = {}) {
  const latency = opts.latency ?? 160;
  const step = opts.step ?? 1100;
  const now = Date.now();
  const project = server.state.projects[0]?.id;
  const environmentId = server.state.environments.find((e) => e.projectId === project)?.id;
  const work = (kind: string, id: string, name: string, w: Partial<Work> = {}): Work => ({ kind, id, name, projectId: project, ...(kind.startsWith("service") && { environmentId }), state: "running", running: true, inUse: false, ...w });
  const node = (id: string, name: string, at: number, n: Partial<Node>): Node => ({
    id,
    name,
    hostname: name,
    server: false,
    via: id === SERVER ? undefined : "tcp",
    role: "services",
    builds: id === SERVER ? undefined : clone(CAN_BUILD),
    state: "ready",
    usable: true,
    stale: false,
    cordoned: false,
    needsUpdate: false,
    updating: false,
    checking: false,
    arch: "amd64",
    os: "Debian 13",
    kernel: "6.12.0",
    version: VERSION,
    joinedAt: iso(at),
    lastSeen: iso(Date.now()),
    checkedAt: iso(Date.now() - 4 * MIN),
    certificateExpiresAt: iso(now + 61 * D),
    checks: clone(CHECKS),
    steps: stepsAt(ALL),
    warnings: [],
    work: [],
    public: false,
    carriesPorts: n.role !== "builds",
    ...n,
  });

  const st: NodeList = {
    version: VERSION,
    adding: true,
    listener: REACHED[""]!,
    joining: [],
    nodes: [
      node(SERVER, "server", now - 90 * D, {
        server: true,
        role: "services_and_builds",
        public: true,
        region: "eu-west",
        labels: ["nvme"],
        joinedAt: undefined,
        certificateExpiresAt: undefined,
        addresses: ["203.0.113.10", "2001:db8::10"],
        usage: { cpuCores: 8, load: 2.1, memoryTotal: 32 * GB, memoryAvailable: 17 * GB, swapTotal: 8 * GB, swapFree: 7.1 * GB, diskTotal: 480 * GB, diskFree: 291 * GB },
      }),
      node("node_ampere", "ampere-1", now - 24 * D, {
        role: "services_and_builds",
        region: "us-east",
        labels: ["big", "nvme"],
        public: true,
        arch: "arm64",
        os: "Ubuntu 26.04",
        address: "203.0.113.21",
        addresses: ["203.0.113.21", "2001:db8::21"],
        usage: { cpuCores: 16, load: 3.4, memoryTotal: 64 * GB, memoryAvailable: 41 * GB, swapTotal: 20 * GB, swapFree: 18.8 * GB, diskTotal: 960 * GB, diskFree: 702 * GB },
        work: [work("sandbox", "sandbox_amp1", "crawler"), work("sandbox", "sandbox_amp2", "evals", { inUse: true }), work("sandbox", "sandbox_amp3", "scratch", { state: "paused", running: false }), work("dev box", "devbox_amp1", "web main"), work("service", "res_web", "Web app", { state: "active" }), work("service with a volume", "res_redis", "Redis", { state: "active", inUse: true })],
      }),
      node("node_forge", "forge", now - 19 * D, {
        role: "builds",
        labels: ["big"],
        via: "tailscale",
        address: "100.64.0.64",
        addresses: ["198.51.100.64"],
        usage: { cpuCores: 24, load: 9.6, memoryTotal: 96 * GB, memoryAvailable: 71 * GB, swapTotal: 0, swapFree: 0, diskTotal: 960 * GB, diskFree: 612 * GB },
        checks: [],
        steps: stepsAt(ALL, undefined, true),
        warnings: [`Its sign-in to Tailscale ends on ${new Date(now + 9 * D).toLocaleDateString("en-GB", { day: "numeric", month: "short", year: "numeric", timeZone: "UTC" })}, and it cannot connect after that. Sign in again on it (sudo tailscale up --force-reauth), or turn key expiry off for it: https://login.tailscale.com/admin/machines`],
      }),
      node("node_attic", "attic", now - 71 * D, {
        region: "eu-west",
        state: "unreachable",
        usable: false,
        stale: true,
        address: "203.0.113.34",
        addresses: ["203.0.113.34"],
        lastSeen: iso(now - 47 * MIN),
        usage: { cpuCores: 4, load: 0.6, memoryTotal: 16 * GB, memoryAvailable: 9 * GB, swapTotal: 4 * GB, swapFree: 2.6 * GB, diskTotal: 240 * GB, diskFree: 52 * GB },
        detail: "Kild has not heard from it. Check that the machine is on and online, then its agent: sudo systemctl status kild-agent",
        work: [work("sandbox", "sandbox_att1", "nightly"), work("snapshot", "sbsnap_att1", "nightly base", { state: "saved", running: false }), work("service with a volume", "res_pg", "Postgres", { state: "active", inUse: true })],
      }),
      node("node_rack2", "rack-2", now - 40 * D, {
        swap: "system",
        region: "eu-west",
        state: "draining",
        usable: false,
        cordoned: true,
        builds: CANNOT_BUILD,
        via: "http",
        address: "198.51.100.42",
        addresses: ["192.0.2.42"],
        publicAddresses: ["198.51.100.42"],
        usage: { cpuCores: 12, load: 5.9, memoryTotal: 48 * GB, memoryAvailable: 11 * GB, swapTotal: 12 * GB, swapFree: 5.5 * GB, diskTotal: 480 * GB, diskFree: 160 * GB },
        drain: { startedAt: iso(now - 3 * MIN), asksAt: iso(now + 7 * MIN), asks: false, done: false },
        work: [work("sandbox", "sandbox_rck1", "build agent", { inUse: true }), work("dev box", "devbox_rck1", "api main", { inUse: true }), work("sandbox", STAYS, "old demo", { state: "paused", running: false })],
      }),
      node("node_edge", "edge", now - 58 * D, {
        state: "needs_update",
        usable: false,
        needsUpdate: true,
        builds: OLD_AGENT,
        version: "1.2.3",
        address: "203.0.113.77",
        addresses: ["203.0.113.77", "2001:db8::77"],
        usage: { cpuCores: 2, load: 0.2, memoryTotal: 4 * GB, memoryAvailable: 2.4 * GB, swapTotal: 0, swapFree: 0, diskTotal: 80 * GB, diskFree: 61 * GB },
        detail: "Its version is too old for this server. Update it to run new work there again.",
        warnings: ["Two machines use this identity: 203.0.113.77 and 203.0.113.78. One is a copy of the other: on the copy, run sudo kild agent leave, then add it as its own node."],
      }),
    ],
  };
  const tokens = new Map<string, JoinToken>();
  const changed = (id: string) => server.publish("nodes", "node.changed", id, { case: "json", value: jsonBytes({ id }) }, false);
  const wait = () => sleep(latency);
  const find = (id: string) => {
    const n = st.nodes.find((x) => x.id === id || x.name === id);
    if (!n) throw new ApiError(404, "No such node", `${id} is not a node of this Kild: it was removed, or the name is wrong.`, "not_found");
    return n;
  };
  const joined = (id: string) => {
    const n = find(id);
    if (n.server) throw new ApiError(409, "This is the server's own machine", "It always runs work for this Kild and cannot be drained, renamed or removed.", "server_machine");
    return n;
  };
  const reached = (n: Node) => {
    if (n.stale) throw new ApiError(503, `${n.name} cannot be reached`, "Check that the machine is on and online, then its agent: sudo systemctl status kild-agent", "node_unreachable");
    return n;
  };
  const save = (n: Node, patch: Partial<Node>) => {
    Object.assign(n, patch);
    changed(n.id);
    return clone(n);
  };
  const settled = (n: Node): Partial<Node> =>
    n.needsUpdate ? { state: "needs_update", usable: false } : n.cordoned ? { state: "cordoned", usable: false } : noBuilds(n) ? { state: "not_ready", usable: false, detail: words(n.builds!) } : { state: "ready", usable: true };

  /** Where the next image of a service is built (core/placement/build.go); undefined when no machine may. */
  const builder = (resourceId: string, not?: Node): Deployment["builtOn"] => {
    const set = server.headResource(resourceId)?.config?.architecture;
    const want = typeof set === "string" && set !== "default" ? set : "amd64";
    const fits = (n: Node) => n.arch === want;
    const can = st.nodes.filter((n) => n !== not && builds(n) && (n.server || (n.usable && n.builds?.ok)));
    const order: ((n: Node) => boolean)[] = [(n) => !n.server && fits(n) && onlyBuilds(n), (n) => !n.server && fits(n), (n) => !n.server && onlyBuilds(n), (n) => n.server && fits(n), (n) => !n.server, () => true];
    const n = order.map((is) => can.find(is)).find(Boolean);
    return n && { node: n.id, name: n.name, architecture: n.arch, ...(!fits(n) && { emulated: true }) };
  };
  /** Public ports that open on a machine for services, wherever those run (D436). */
  const carried = (n: Node): CarriedPort[] =>
    server.state.environments.flatMap((e) =>
      (server.state.resources[e.id] ?? []).flatMap((r) => ((r.config?.domains ?? []) as PublicDomain[]).flatMap((d) => (!n.server && d.via === n.id && (d.kind === "tcp" || d.kind === "udp") && d.publicPort ? [{ projectId: e.projectId, environmentId: e.id, resourceId: r.id, name: r.name, kind: d.kind, port: d.publicPort }] : []))),
    );
  /** What is built on a node now, as the deployments of the demo say it. */
  const made = (n: Node): Work[] =>
    server.state.deployments.flatMap((d): Work[] => {
      if (n.server || d.state !== "building" || d.builtOn?.node !== n.id) return [];
      const at = server.state.environments.find((e) => e.id === d.environmentId)?.projectId;
      return [{ kind: "build", id: d.id, name: server.headResource(d.resourceId)?.name ?? d.title, projectId: at, environmentId: d.environmentId, resourceId: d.resourceId, state: "building", running: true, inUse: true }];
    });
  /** What it builds starts again on the next machine. */
  const evict = (n: Node) => {
    for (const w of made(n)) server.rebuild(w.id, builder(w.resourceId!, n));
  };
  server.builder = builder;
  server.runsOn = (resourceId) => st.nodes.find((n) => !n.server && n.usable && n.work.some((w) => w.id === resourceId))?.name;

  /** What a drain waits for is gone. */
  const drained = (n: Node): Partial<Node> => (n.drain && !n.drain.done && ![...n.work, ...made(n)].some((w) => w.running) ? { state: "drained", drain: { ...n.drain, asks: false, done: true } } : {});
  /** Pauses what a drain may pause; done once nothing runs. */
  const pause = (n: Node, all: boolean) => {
    if (all) evict(n);
    // Services start on other nodes; one with a volume goes along with its data once that is asked for.
    n.work = n.work.filter((w) => w.kind !== "service" && !(all && w.kind === "service with a volume"));
    for (const w of n.work) if (w.running && (all || !w.inUse)) Object.assign(w, { running: false, inUse: false, state: "paused" });
    return save(n, drained(n));
  };

  // The network between them (core/mesh). The server's packets to edge are dropped
  // there until someone tests that path, which stands for having run its command;
  // ampere-1 and rack-2 talk through the server, and UDP does not get through from
  // there to rack-2; attic is not connected.
  const home = server.state.environments[0];
  const mesh = {
    shut: new Set([`${SERVER}~node_edge`]),
    lost: new Set(["node_ampere~node_rack2"]),
    relay: new Set<string>(),
    since: new Map([[`${SERVER}~node_edge`, now - 26 * MIN]]),
    noTools: new Set<string>(),
    moves: (home ? [{ node: "node_rack2", nodeName: "rack-2", environmentId: home.id, projectId: home.projectId, from: "10.89.4.0/24", to: "10.89.11.0/24" }] : []) as MeshMove[],
    ipv6: "fd89:4c1e:7a20::/48",
  };
  const meshChanged = () => server.publish("nodes", "mesh.changed", "mesh", { case: undefined }, false);
  /** Where UDP does not get through between the server and them. */
  const cut = new Set(["node_rack2"]);
  const trouble = (n: Node): Pick<MeshMember, "problem" | "fix" | "command"> =>
    mesh.noTools.has(n.id) ? { problem: `WireGuard's tools are missing on ${n.name}, so it works alone`, fix: "Install them there. Kild notices by itself", command: "sudo apt-get install -y wireguard-tools" } : {};
  /** How many milliseconds each machine adds to its paths. */
  const far: Record<string, number> = { [SERVER]: 0.2, node_ampere: 5.9, node_attic: 11, node_rack2: 0.6, node_edge: 17.3 };
  const pathOf = (a: Node, b: Node): MeshPath => {
    const id = `${a.id}~${b.id}`;
    const ends = [a, b];
    const is = (state: MeshPath["state"], more: Partial<MeshPath> = {}): MeshPath => ({ id, a: a.id, aName: a.name, b: b.id, bName: b.name, preferRelay: mesh.relay.has(id), since: iso(mesh.since.get(id) ?? now - 9 * H), state, ...more });
    const alone = ends.find((n) => trouble(n).problem);
    if (alone) {
      const { problem, fix, command } = trouble(alone);
      return is("down", { reason: problem, fix, command, on: alone.name });
    }
    const away = ends.find((n) => n.stale);
    if (away) return is("unknown", { reason: `${away.name} is not connected, so nobody can say. What talks over this path goes on without the server` });
    if (ends.some((n) => n.state === "joining")) return is("starting");
    if (mesh.shut.has(id))
      return is("down", {
        reason: `Packets from ${a.server ? "the server" : a.name} arrive at ${b.name} and are dropped there, most likely by its firewall`,
        fix: `Let UDP port 51871 in on ${b.name}`,
        command: "sudo ufw allow 51871/udp",
        on: b.name,
      });
    const latencyMs = (far[a.id] ?? 3) + (far[b.id] ?? 3);
    if (a.server && cut.has(b.id))
      return is("carried", {
        via: b.via,
        latencyMs: latencyMs + 24,
        reason: `Packets between the server and ${b.name} get lost on the way: a firewall of your provider, or a router that lets nothing in`,
        fix: `Let UDP port 51871 in to the server or to ${b.name}, in the router or firewall in front of it. One of the two is enough`,
      });
    if (mesh.relay.has(id)) return is("relayed", { latencyMs: latencyMs * 1.7, reason: "You chose to send this path through the server" });
    const slow = ends.filter((n) => cut.has(n.id));
    if (mesh.lost.has(id))
      return is("relayed", {
        latencyMs: latencyMs * 1.7 + 24 * slow.length,
        reason: `Packets between ${a.name} and ${b.name} get lost on the way: a firewall of your provider, or a router that lets nothing in${slow.length ? `. Between the server and ${slow.map((n) => n.name).join(" and ")} they go over ${slow.length === 1 ? "its" : "their"} own connection` : ""}`,
        fix: `In your provider's firewall, allow incoming UDP port 51871 for ${a.name} or port 51871 for ${b.name}. One of the two is enough`,
      });
    return is("direct", { latencyMs });
  };
  /** The server first, the rest by id, as the server lists them. */
  const sorted = (all: readonly Node[]) => [...all].sort((a, b) => Number(b.server) - Number(a.server) || a.id.localeCompare(b.id));
  const machines = () => sorted(st.nodes.filter(inNetwork));
  const paths = () => machines().flatMap((a, i, all) => all.slice(i + 1).map((b) => pathOf(a, b)));
  const pathBetween = (a: string, b: string) => {
    const ends = [find(a).id, find(b).id];
    return paths().find((p) => ends.includes(p.a) && ends.includes(p.b) && p.a !== p.b)!;
  };

  // The memory and swap of each machine (core/deploy/memory_swap.go). forge has none, ampere-1 has
  // a file of Kild's beside its own, and rack-2 is a container, where Kild cannot make one (D475).
  const AREAS: Record<string, SwapArea[]> = {
    [SERVER]: [{ name: "/swapfile", kind: "file", device: "nvme", speed: "fast", priority: -2, sizeBytes: 8 * GB, usedBytes: 0.9 * GB, encrypted: false }],
    node_ampere: [{ name: "/dev/mapper/swap", kind: "partition", device: "ssd", speed: "fast", priority: -2, sizeBytes: 16 * GB, usedBytes: 0, encrypted: true }],
    node_rack2: [
      { name: "/dev/zram0", kind: "zram", device: "memory", speed: "memory", priority: 100, sizeBytes: 4 * GB, usedBytes: 3.8 * GB, encrypted: false },
      { name: "/dev/sdb2", kind: "partition", device: "hdd", speed: "slow", priority: -2, sizeBytes: 8 * GB, usedBytes: 2.7 * GB, encrypted: true },
    ],
  };
  const SWAPFILE = "/var/lib/kild-agent/kild-swap/swapfile";
  const files = new Map<string, { size: number; used: number; doing?: "adding" | "removing" | "keeping"; at: number }>([["node_ampere", { size: 4 * GB, used: 1.2 * GB, at: 0 }]]);
  const swapFileOf = (n: Node): SwapFileView => {
    const freeBytes = (n.usage?.diskFree ?? 0) - (files.get(n.id)?.size ?? 0);
    if (n.id === "node_rack2") return { state: "blocked", freeBytes, detail: "This machine is a container (LXC, Docker or similar), so its swap belongs to the machine around it.", fix: "Give it swap there. On a Proxmox host, with this container's number in place of 100:", command: "pct set 100 --swap 4096" };
    const f = files.get(n.id);
    const done = f?.doing ? (Date.now() - f.at) / (step * (f.doing === "removing" ? 8 : 3)) : 0;
    if (f && done >= 1) {
      if (f.doing === "removing") files.delete(n.id);
      else delete f.doing;
      return swapFileOf(n);
    }
    const device = n.id === "node_forge" ? ("virtual" as const) : ("nvme" as const);
    if (!f) return { state: "none", path: SWAPFILE, freeBytes, device, suggestedBytes: 4 * GB, leastBytes: GB / 4, mostBytes: freeBytes - 5 * GB };
    return { state: f.doing ?? "on", path: SWAPFILE, freeBytes, device, sizeBytes: f.size, usedBytes: f.used * (f.doing === "removing" ? 1 - done : 1) };
  };
  /** What a machine has: its own and Kild's file. The list says the same. */
  const areasOf = (n: Node): SwapArea[] => {
    const f = swapFileOf(n);
    const all = [...(AREAS[n.id] ?? []), ...(f.state !== "none" && f.state !== "blocked" && f.state !== "adding" ? [{ name: SWAPFILE, kind: "file" as const, device: f.device, speed: "fast" as const, priority: -3, sizeBytes: f.sizeBytes!, usedBytes: f.usedBytes!, encrypted: false }] : [])];
    const counted = all.filter((a) => a.name !== SWAPFILE || f.state === "on");
    const total = counted.reduce((x, a) => x + a.sizeBytes, 0);
    if (n.usage && total !== n.usage.swapTotal) Object.assign(n.usage, { swapTotal: total, swapFree: total - counted.reduce((x, a) => x + a.usedBytes, 0) });
    return all;
  };
  const memory = (n: Node): HostMemoryView => {
    const u = n.usage!;
    const areas = n.needsUpdate ? [] : areasOf(n);
    const total = u.swapTotal ?? 0;
    const free = u.swapFree ?? 0;
    const at = iso(Date.now());
    const host = { at, totalBytes: u.memoryTotal, availableBytes: u.memoryAvailable, swapTotalBytes: total, swapFreeBytes: free, anonBytes: (u.memoryTotal - u.memoryAvailable) * 0.8, pressureSome: 0.3, pressureFull: 0, psi: true };
    const out: HostMemoryView = { host, state: "fine", room: { bytes: u.memoryAvailable, availableBytes: u.memoryAvailable, reservedBytes: GB / 4, lowBytes: u.memoryTotal * 0.05, zfsBytes: 0 }, steps: [], order: [] };
    if (n.needsUpdate) return { ...out, error: `${n.name} runs an older version of Kild that does not say how much memory it has left. Update it: kild nodes update ${n.name}` };
    const by = n.swap ?? "kild";
    const first = server.state.projects[0]?.id;
    const isPaused = (r: { id: string }, env: string) => server.state.deployments.some((d) => d.resourceId === r.id && d.environmentId === env && isPausedAsleep(d.state, d.message));
    const here = server.state.environments.filter((e) => e.projectId === first).flatMap((e, at) =>
      (server.state.resources[e.id] ?? []).filter((r) => ["service", "function", "database", "kv", "queue"].includes(r.kind) && (at === 0 || isPaused(r, e.id)) && (n.server || n.work.some((w) => w.id === r.id))).map((r, i): SwapService => {
        const setting = typeof r.config?.memorySwap === "string" && r.config.memorySwap ? r.config.memorySwap : "auto";
        const holds = r.kind !== "service" && r.kind !== "function";
        const share = setting === "off" || (setting === "auto" && holds) ? 0 : setting === "auto" ? GB / 4 : (parseBytes(setting) ?? 0);
        const paused = isPaused(r, e.id);
        const usedBytes = !share || total <= free ? 0 : paused ? 0.5 * GB : Math.min(share, (300 * 2 ** 20) / (i + 1));
        return { projectId: e.projectId, environmentId: e.id, resourceId: r.id, name: r.name, priority: "normal", setting, usedBytes, memoryBytes: (paused && usedBytes ? 0.1 : 0.6) * GB, limitBytes: (by === "system" || paused) && setting === "auto" ? -1 : share, shareBytes: share, over: false, paused, needsSwap: false };
      }),
    );
    const asleep = here.filter((x) => x.paused);
    const slow = areas.some((a) => a.speed === "slow");
    return {
      ...out,
      swapFile: swapFileOf(n),
      swap: {
        managedBy: by, chosen: !!n.swap, totalBytes: total, freeBytes: free, areas, zswap: false, swappiness: 60, rootFilesystem: "ext4",
        countsPercent: total ? Math.round(areas.reduce((x, a) => x + a.sizeBytes * { fast: 50, slow: 10, memory: 0 }[a.speed], 0) / total) : 0,
        sharedOutBytes: here.reduce((x, s) => x + (s.paused && s.limitBytes === -1 ? 0 : s.shareBytes), 0), services: here.sort((a, b) => (b.usedBytes ?? 0) - (a.usedBytes ?? 0)),
        ...(asleep.length > 0 && total > 0 && {
          pausedMemory: {
            services: asleep.length, swapBytes: asleep.reduce((x, s) => x + (s.usedBytes ?? 0), 0), memoryBytes: asleep.reduce((x, s) => x + s.memoryBytes, 0),
            state: by === "system" || slow ? "off" as const : "busy" as const,
            why: by === "system" ? "The system manages swap here" : slow ? "Swap here is on a slow disk, from which a service would take too long to wake" : "The disk is busier than usual (12%, usually 3%)",
          },
        }),
        ...(!total && {
          suggestion: {
            sizeBytes: 4 * GB,
            text: "Services can move memory there that they rarely use. It helps in bad moments and is no replacement for memory.",
            command: "sudo dd if=/dev/zero of=/swapfile bs=1M count=4096 && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile && echo '/swapfile none swap defaults 0 0' | sudo tee -a /etc/fstab",
          },
        }),
      },
    };
  };

  // Which other processors' images each machine runs (core/api/ops_emulation.go).
  const board = localStorage.getItem("kild.mock.machine") === "riscv64";
  const kept = new Map<string, Partial<Emulator>>([
    ["node_ampere amd64", { state: "on", by: "kild", version: "10.2.3", services: [{ id: "res_web", name: "Web app", projectId: project ?? "", environmentId: environmentId ?? "" }] }],
    ["node_attic arm64", { state: "on", by: "system", handler: "qemu-aarch64" }],
    ...["arm64", "riscv64"].map((a): [string, Partial<Emulator>] => [
      `node_rack2 ${a}`,
      {
        state: "blocked",
        detail: "This machine is a container (LXC, Docker or similar), and its kernel belongs to the machine around it.",
        fix: "Install QEMU on the machine around it, such as the Proxmox host. This is the command for Debian, Ubuntu and Proxmox. Then check again here.",
        command: "sudo apt-get update && { sudo apt-get install -y qemu-user-static || sudo apt-get install -y qemu-user-binfmt; }",
      },
    ]),
  ]);
  const tried = new Set<string>();
  const emulator = (n: Node, architecture: Emulator["architecture"]): Emulator => ({ architecture, state: "off", services: [], ...kept.get(`${n.id} ${architecture}`) });
  const emulators = (): MachineEmulation[] =>
    sorted(st.nodes).map((n) => {
      const own = n.server && board ? "riscv64" : n.arch;
      const old = n.needsUpdate ? { state: "blocked" as const, detail: "The kild agent there is older and does not know emulation yet.", fix: "Update it, then turn emulation on.", command: `kild nodes update ${n.name}` } : {};
      return { node: n.id, name: n.name, architecture: own, stale: n.stale || undefined, detail: n.stale ? `${n.name} is not connected` : undefined, emulators: ARCHS.filter((a) => a !== own).map((a) => ({ ...emulator(n, a), ...old })) };
    });
  const setEmulator = (n: Node, arch: string, x: Partial<Emulator> | undefined) => {
    if (x) kept.set(`${n.id} ${arch}`, x);
    else kept.delete(`${n.id} ${arch}`);
    changed(n.id);
  };

  /** What a machine says at the dashboard's address when it does not get through (core/nodes blockedBy). */
  const blocked = ({ via, servers: [at = ""] }: Pick<JoinToken, "via" | "servers">, hostname: string, waits: boolean): Blocked => {
    const port = at.slice(at.lastIndexOf(":") + 1);
    const b = { at: iso(Date.now()), hostname, waits, switches: false };
    if (via === "tailscale" || at === `${st.listener.tailscale.address}:${port}`) return { ...b, via: "tailscale", reason: `${at} does not answer: the tailnet's rules, or a firewall on this server, probably keep that machine from TCP port ${port}`, rule: `{"src": ["*"], "dst": ["${at.slice(0, at.lastIndexOf(":"))}"], "ip": ["tcp:${port}"]}` };
    return { ...b, via: "tcp", reason: `${at} does not answer: a firewall in between probably drops TCP port ${port}`, command: `sudo ufw allow ${port}/tcp` };
  };
  const refused = (w: Way) =>
    w.asks
      ? new ApiError(422, "TCP needs a direct address", `${w.problem}. Name an address of this server that the machine reaches directly. It has 192.0.2.10 (in its network), fd7a:115c:a1e0::a (Tailscale), 203.0.113.10 (public). For example: kild nodes add --via tcp --at 192.0.2.10`, "address_needed")
      : new ApiError(409, w.via === "tcp" ? "The node address could not be opened" : `No machine can connect over ${WAYS[w.via].title} now`, w.problem, w.via === "tcp" ? "node_address_closed" : "way_closed");
  /** An address of this server that somebody named for TCP, with its port. */
  const direct = ({ via, server }: Partial<WayTo>) => {
    if (!server) return;
    if (via && via !== "tcp") throw new ApiError(422, "Only TCP takes an address", "Over HTTP machines use the address the dashboard opens with, and over Tailscale this server's address there. Leave server out, or pick tcp.", "invalid");
    const bad = (why: string) => new ApiError(422, "This address does not work for TCP", `${why}. Name one that leads straight to this server: its IP in the network both machines are in, its Tailscale address, or its public IP.`, "invalid");
    if (/^https?:/i.test(server)) throw bad(`${server} is an address for web requests, which machines use over HTTP`);
    const [, host, port = "4443"] = /^\[?([0-9a-f:]*:[0-9a-f:]*|[a-z0-9.-]+?)\]?(?::(\d+))?$/i.exec(server) ?? [];
    if (!host) throw new ApiError(422, "Not an address", `"${server}" is not an address. Give a host name or IP address and a port, such as 203.0.113.7:7443 or [2001:db8::7]:7443, or the address the dashboard opens with, such as ${WEB}.`, "invalid");
    if (/^(localhost|127\..*|::1?|0\.0\.0\.0)$/i.test(host)) throw bad(`${host} is what every machine calls itself`);
    if (WEB.endsWith(host) && st.listener.ways[0]!.problem === TUNNEL) throw bad(`${host} leads to the tunnel or proxy in front of this Kild, which does not pass TCP on`);
    return `${host.includes(":") ? `[${host}]` : host}:${port}`;
  };
  const keepAddress = (at: string) => void (st.listener = listening("tcp", { servers: [at] }, st.listener.ways[1], st.listener.tailscale));
  /** One of the ways here; Tailscale is none on this server where it is on no tailnet. */
  const wayOf = (via: Via): Way => st.listener.ways.find((w) => w.via === via) ?? { via, servers: [], asks: false, problem: st.listener.tailscale.problem };
  /** Why the server itself takes no machine that way now. */
  const shut = (via: Via = "tcp") => {
    const { problem } = wayOf(via);
    return via === "tailscale" || (problem && /switched off|is taken by/.test(problem)) ? problem : undefined;
  };

  /** What a machine that runs the command does, a step at a time. */
  async function machine(t: JoinToken) {
    await sleep(step * 4);
    const over = () => !tokens.has(t.id) || Date.parse(t.expiresAt) <= Date.now();
    if (over()) return;
    const old = t.replace ? st.nodes.find((n) => n.id === t.replace) : undefined;
    const name = old?.name ?? t.name ?? `node-${st.nodes.length}`;
    if (t.via !== "http" && name.includes("blocked")) {
      t.blocked = blocked(t, name, !name.includes("once"));
      changed(t.id);
      if (!t.blocked.waits) return; // the command has to run there again
      while (!t.blocked.switches) {
        await sleep(step);
        if (over()) return;
      }
      await sleep(step * 2);
      Object.assign(t, { via: "http", blocked: undefined });
    }
    const role = old?.role ?? t.role ?? "services";
    const only = role === "builds";
    const n = node(old?.id ?? rid("node"), name, Date.now(), { role, builds: NOT_SAID, state: "joining", usable: false, checks: [], steps: stepsAt(2, undefined, only), checking: true, via: t.via, ...(t.via === "http" ? { address: "198.51.100.90", addresses: ["192.0.2.90"] } : t.via === "tailscale" ? { address: st.listener.tailscale.machines.find((m) => m.node === name)?.address ?? "100.64.0.90", addresses: ["192.0.2.90"] } : { address: "203.0.113.90", addresses: ["203.0.113.90", "2001:db8::90"], direct: t.servers[0] === ADDRESS ? undefined : t.servers[0] }), version: VERSION, work: old?.work ?? [] });
    if (t.via === "http") cut.add(n.id);
    st.nodes = old ? st.nodes.map((x) => (x === old ? n : x)) : [...st.nodes, n];
    st.joining = st.joining.filter((x) => x.id !== t.id);
    t.nodeId = n.id;
    if (name.includes("notools")) mesh.noTools.add(n.id);
    const usage = { cpuCores: 8, load: 0.1, memoryTotal: 16 * GB, memoryAvailable: 14.8 * GB, swapTotal: 0, swapFree: 0, diskTotal: 240 * GB, diskFree: 228 * GB };
    changed(n.id);
    const can = name.includes("nobuild") ? CANNOT_BUILD : clone(CAN_BUILD);
    for (let i = 3; i <= (only ? 4 : 5); i++) {
      await sleep(step);
      if (!st.nodes.includes(n)) return;
      if (i === 4 && name.includes("vanish")) return void save(n, { state: "unreachable", stale: true, checking: false, lastSeen: iso(Date.now()) });
      if (i === 4 && only && !can.ok) return void save(n, { state: "not_ready", checking: false, usage, detail: words(can), builds: can, steps: stepsAt(4, "builds", only) });
      if (i === 4 && !only && name.includes("missing")) return void save(n, { state: "not_ready", checking: false, usage, detail: NO_CONTAINERD.fix, builds: can, checks: [NO_CONTAINERD, ...clone(CHECKS.slice(1))], steps: stepsAt(5, "containerd") });
      save(n, { steps: stepsAt(i, undefined, only), usage, ...(i === 4 && { builds: can }) });
    }
    await sleep(step);
    if (st.nodes.includes(n)) save(n, { state: "ready", usable: true, checking: false, steps: stepsAt(ALL, undefined, only), checks: only ? [] : clone(CHECKS) });
    meshChanged();
    if (!name.includes("cut") || t.via === "http") return;
    await sleep(step * 3);
    const b = blocked(t, name, true);
    const way = WAYS[t.via].title;
    if (st.nodes.includes(n)) save(n, { state: "unreachable", usable: false, stale: true, lastSeen: iso(Date.now()), blocked: b, steps: stepsAt(2, "connected", only), detail: `${way} does not get through: ${b.reason}. What runs on it keeps running. Open the way for ${way}, or use HTTP instead: kild nodes set ${name} --via http` });
  }

  const api: NodesApi = {
    async list() {
      await wait();
      st.joining = st.joining.filter((t) => Date.parse(t.expiresAt) > Date.now());
      const said = (n: Node) => {
        const { problem, fix, command } = trouble(n);
        return problem ? [`${problem}. ${fix}: ${command}`] : [];
      };
      const seen = (n: Node): Node => {
        const closed = n.server ? undefined : shut(n.via);
        if (n.state === "draining") Object.assign(n, drained(n)); // its last build may have ended
        const cannot = n.role === "services_and_builds" && !n.stale && n.builds?.fix ? [`It is for builds too, and cannot build. ${words(n.builds)}`] : [];
        return { ...n, closed, ports: carried(n), work: [...n.work, ...made(n)], warnings: [...n.warnings, ...(closed && !n.stale ? [`It cannot come back once its connection ends: ${closed}`] : []), ...cannot, ...said(n)] };
      };
      const { tailscale } = st.listener;
      const free = tailscale.machines.filter((m) => !st.nodes.some((n) => n.name === m.node));
      return clone({ ...st, listener: { ...st.listener, tailscale: { ...tailscale, machines: free } }, nodes: st.nodes.map(seen) });
    },
    async join({ name, replace, role, via, signIn, ...to }) {
      await wait();
      if (name && st.nodes.some((n) => n.name === name)) throw new ApiError(409, "That name is taken", `Another node is called ${name}. Pick another name, or remove that node first.`, "name_taken");
      if (name && REACHED[name]) st.listener = REACHED[name];
      const at = direct({ via, ...to });
      if (at && to.keep) keepAddress(at);
      const { listener } = st;
      const ways = listener.ways.map((w): Way => (w.via === "tcp" && at ? { via: "tcp", servers: [at], asks: false } : w));
      const want = at ? "tcp" : (via ?? listener.via);
      const used = ways.find((w) => w.via === want) ?? wayOf(want);
      if (!used.servers.length) throw (changed("listener"), refused(used));
      const id = rid("join");
      const t: JoinToken = { id, name: name || undefined, replace, role: replace ? undefined : (role ?? "services"), via: used.via, servers: used.servers, expiresAt: iso(Date.now() + (name === "late" ? 8_000 : JOIN_TTL)), ...(signIn && (name === "nokey" ? { signInProblem: NO_KEY } : { signIn })) };
      tokens.set(id, t);
      st.joining = [...st.joining, t];
      changed(id);
      if (!["late", "login"].includes(name ?? "")) void machine(t);
      const commands = (w: Way) => (w.servers.length ? { command: joinCommand(ways, w.via, VERSION, !!replace, t.role === "builds", SECRET, t.signIn && w.via === "tailscale" ? "tskey-auth-demo-not-real-00000000000000000000000000000000000000" : ""), rejoin: `echo ${SECRET} | sudo kild agent join -${wayArgs(ways, w.via, !!replace)}` } : {});
      const { command = "", rejoin = "" } = commands(used);
      return clone<NodeJoin>({ ...t, token: SECRET, listener, command, rejoin, ways: ways.map((w) => ({ ...w, ...commands(w) })) });
    },
    async commandVia(id, via) {
      await wait();
      const t = tokens.get(id);
      if (!t?.blocked) throw new ApiError(409, "No machine waits with this command", `None has said that it does not get through. Run the command for the way you want: kild nodes add --via ${via}`, "conflict");
      t.blocked.switches = via === "http";
      changed(id);
      return clone(t);
    },
    async joinToken(id) {
      await wait();
      const t = tokens.get(id);
      if (!t) throw new ApiError(404, "No such command", "It was revoked, or it ran out a while ago. Make a new one.", "not_found");
      return clone(t);
    },
    async revoke(id) {
      await wait();
      tokens.delete(id);
      st.joining = st.joining.filter((t) => t.id !== id);
      changed(id);
    },
    async rename(id, name) {
      await wait();
      const n = joined(id);
      if (st.nodes.some((x) => x !== n && x.name === name)) throw new ApiError(409, "That name is taken", `Another node is called ${name}.`, "name_taken");
      return save(n, { name });
    },
    async remove(id, name, work) {
      await wait();
      const n = joined(id);
      if (name !== n.name) throw new ApiError(428, "Confirmation required", `Repeat the request with ?confirm=${n.name}.`, "confirmation_required");
      if (work === "delete") {
        const stays = reached(n).work.filter((w) => w.id === STAYS);
        if (stays.length) {
          save(n, { work: stays, cordoned: true, usable: false, ...(n.state === "ready" && { state: "cordoned" as const }) });
          throw new ApiError(502, "Its work could not be deleted", `${stays[0]!.name} is still on ${n.name}: runsc delete ran into its time limit there. ${n.name} is closed for new work. Restart the machine and remove it again, or remove it without stopping its work.`, "node_work_stays");
        }
      }
      evict(n);
      st.nodes = st.nodes.filter((x) => x !== n);
      changed(n.id);
      return work === "leave" ? `Nothing on ${n.name} was stopped, so this may still run there: ${n.work.map((w) => w.name).join(", ") || "nothing Kild knows of"}. On that machine, stop it and remove the agent: sudo kild agent leave` : "";
    },
    async configure(id, { confirm, addLabels, removeLabels = [], ...to }) {
      await wait();
      const n = Object.keys(to).every((k) => k === "region" || k === "swap") ? find(id) : joined(id);
      if (to.region && !/^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$/.test(to.region)) throw new ApiError(422, "Region not valid", `"${to.region}" cannot name a region. Use 1 to 40 lowercase letters, digits and dashes, such as eu-west`, "invalid");
      const label = addLabels?.find((l) => !/^[a-z0-9]([a-z0-9._-]{0,38}[a-z0-9])?$/.test(l.trim().toLowerCase()));
      if (label !== undefined) throw new ApiError(422, "Label not valid", `"${label}" cannot be a label. Use 1 to 40 lowercase letters, digits, dots, dashes and underscores, such as ssd`, "invalid");
      const labels = [...new Set([...(n.labels ?? []), ...(addLabels ?? []).map((l) => l.trim().toLowerCase())])].filter((l) => !removeLabels.includes(l)).sort();
      const bad = to.publicAddresses?.find((a) => !/^(\d+\.){3}\d+$|^[0-9a-f:]*:[0-9a-f:]*$/i.test(a));
      if (bad) throw new ApiError(422, "Address not valid", `"${bad}" is no address visitors could reach. Give the machine's public IPv4 or IPv6 address, such as 203.0.113.7`, "invalid");
      const open = carried(n);
      if (open.length && !confirm && (to.carriesPorts === false || (to.portName !== undefined && to.portName !== (n.portName ?? "")))) {
        const ends = to.carriesPorts === false ? `Nobody can connect to the public ports that open on ${n.name} any more, until they open on another server.` : `People who connect to ports on ${n.name} by ${n.portName || n.publicAddresses?.[0] || n.address} keep doing so only while that still leads there. Services get the new address with their next deployment.`;
        throw new ApiError(428, "Confirmation required", `${ends} Ports: ${open.map((p) => `${p.kind.toUpperCase()} ${p.port} of ${p.name}`).join(", ")}. Repeat the request with "confirm": true.`, "confirmation_required");
      }
      const { via, server, keep, swap, ...others } = to;
      const rest = { ...others, labels };
      const at = direct({ via, server });
      if (via && (via !== n.via || at)) {
        const w = wayOf(via);
        if (!n.blocked) reached(n);
        if (n.needsUpdate) throw new ApiError(409, "Its version is too old", `Node ${n.name} does not know the two ways yet. Update it first: kild nodes update ${n.name}`, "conflict");
        if (!at && !w.servers.length) throw refused(w);
        await sleep(step * 2);
        if (via === "tcp" && cut.has(n.id)) throw new ApiError(502, "It stays on HTTP", `Node ${n.name} tried TCP first, so nothing changed. It says: ${at ?? w.servers[0]} did not answer in 10s. A firewall in between probably drops TCP port 4443.`, "way_failed");
        if (n.blocked && at && keep) throw new ApiError(409, "This address cannot be kept yet", `Node ${n.name} is away, so nobody knows whether ${at} leads here. Leave out keep now, and keep it once the node is connected.`, "conflict");
        if (n.blocked) {
          n.blocked.switches = true;
          save(n, { detail: `${WAYS[n.blocked.via].title} does not get through to it. It takes what you picked the next time it asks, within 30s` });
          void sleep(step * 3).then(() => save(n, { via, direct: at, blocked: undefined, stale: false, state: "ready", usable: true, steps: stepsAt(ALL, undefined, onlyBuilds(n)), detail: undefined, lastSeen: iso(Date.now()) }));
          return clone(n);
        }
        Object.assign(n, { via, direct: via === "tcp" ? (at ?? n.direct) : n.direct });
        if (at && keep) keepAddress(at);
      }
      return save(n, { ...rest, swap: swap === "default" ? undefined : (swap ?? n.swap), region: to.region === undefined ? n.region : to.region || undefined });
    },
    async setRole(id, role, confirm) {
      await wait();
      const n = find(id);
      const only = role === "builds";
      const others = (is: (x: Node) => boolean) => st.nodes.some((x) => x !== n && is(x));
      const ask = [
        !n.server && builds({ role }) && !builds(n) && `${n.name} will build images for every project, and sees the source code, the build secrets and the logins for private base images of what it builds. Whoever controls that machine sees them too, and decides what is in the images`,
        builds(n) && !builds({ role }) && !others(builds) && "No other machine may build images, so every build fails until one may",
        only && runsServices(n) && `What runs on ${n.server ? "the server" : n.name} stays there. Services without a volume start on another machine with their next deployment`,
        only && runsServices(n) && !others(runsServices) && "No other machine runs services, so every deployment waits until one does",
      ].filter(Boolean);
      if (ask.length && !confirm) throw new ApiError(428, "Confirmation required", `${ask.join(". ")}. Repeat the request with ?confirm=true.`, "confirmation_required");
      if (n.server) return save(n, { role });
      Object.assign(n, { role, checks: only ? [] : clone(CHECKS), steps: noBuilds({ ...n, role }) ? stepsAt(4, "builds", only) : stepsAt(ALL, undefined, only) });
      meshChanged();
      return save(n, n.state === "ready" || n.state === "not_ready" ? { detail: undefined, ...settled(n) } : {});
    },
    async cordon(id, on) {
      await wait();
      const n = joined(id);
      n.cordoned = on;
      return save(n, n.stale ? {} : { ...settled(n), drain: undefined });
    },
    async drain(id, how) {
      await wait();
      const n = joined(id);
      if (how === "cancel") {
        n.cordoned = false;
        return save(n, { ...settled(n), drain: undefined });
      }
      reached(n);
      Object.assign(n, { cordoned: true, usable: false, state: "draining", drain: n.drain ?? { startedAt: iso(Date.now()), asksAt: iso(Date.now() + DRAIN_ASKS), asks: false, done: false } });
      return pause(n, how === "force");
    },
    async check(id) {
      const n = find(id);
      reached(n);
      save(n, { checking: true });
      await sleep(step);
      if (n.name.includes("nobuild")) n.builds = clone(CAN_BUILD);
      const fixed = n.checks.every((c) => c.ok) || n.name.includes("missing");
      const only = onlyBuilds(n);
      return save(n, { checking: false, checkedAt: iso(Date.now()), ...(fixed && { checks: only ? [] : clone(CHECKS), detail: n.needsUpdate ? n.detail : undefined, steps: noBuilds(n) ? stepsAt(4, "builds", only) : stepsAt(ALL, undefined, only), ...(n.state === "not_ready" && settled(n)) }) });
    },
    async update(id) {
      await wait();
      const n = reached(joined(id));
      void sleep(step * 4).then(() => {
        n.needsUpdate = false;
        if (n.builds === OLD_AGENT) n.builds = clone(CAN_BUILD);
        save(n, { updating: false, version: VERSION, detail: undefined, ...settled(n) });
      });
      evict(n);
      return save(n, { updating: true });
    },
    async sandboxHome(id) {
      await wait();
      const s = (server.state as { sandboxes?: Sandbox[] }).sandboxes?.find((x) => x.id === id);
      const env = server.state.environments[0];
      if (s) return { projectId: s.projectId, environmentId: s.environmentId };
      if (!env) throw new ApiError(404, "No such sandbox", `${id} does not exist: it was deleted.`, "not_found");
      return { projectId: env.projectId, environmentId: env.id };
    },
    async mesh(of) {
      await wait();
      const on = machines().length > 1;
      const all = on ? paths() : [];
      const count = (state: MeshPath["state"]) => all.filter((p) => p.state === state).length;
      return clone<MeshOverview>({
        on,
        enabled: true,
        relay: "auto",
        members: on
          ? machines().map((n, i) => ({ id: n.id, name: n.name, connected: !n.stale, address: `10.89.255.${i + 1}`, port: 51871, endpoints: (n.addresses ?? []).map((a) => (a.includes(":") ? `[${a}]:51871` : `${a}:51871`)), mtu: 1420, networks: n.server ? 7 : 1, refused: 0, ...trouble(n) }))
          : [],
        total: all.length,
        direct: count("direct"),
        relayed: count("relayed"),
        carried: count("carried"),
        down: count("down"),
        paths: of ? all.filter((p) => p.a === of || p.b === of) : all,
        listed: true,
        moves: on ? mesh.moves : [],
        pool: on ? { ranges: ["10.89.0.0/16"], total: 256, used: 12, ipv6: mesh.ipv6 } : { ranges: [], total: 0, used: 0 },
      });
    },
    async testPath(a, b) {
      const p = pathBetween(a, b);
      await sleep(step * 2);
      for (const id of [p.a, p.b]) mesh.noTools.delete(id);
      if (mesh.shut.delete(p.id)) mesh.since.set(p.id, Date.now());
      meshChanged();
      return clone(pathBetween(a, b));
    },
    async relayPath(a, b, relay) {
      await wait();
      const { id } = pathBetween(a, b);
      if (id.startsWith(`${SERVER}~`)) throw new ApiError(409, "The server is the relay", "A path to the server cannot go through the server.", "server_machine");
      if (relay) mesh.relay.add(id);
      else mesh.relay.delete(id);
      mesh.since.set(id, Date.now());
      meshChanged();
      return clone(pathBetween(a, b));
    },
    async renumber() {
      await sleep(step);
      const part = Math.floor(Math.random() * 0xffff).toString(16).padStart(4, "0");
      mesh.ipv6 = `fd89:4c1e:${part}::/48`;
      mesh.moves = server.state.environments.slice(0, 3).map((e, i) => ({ node: SERVER, nodeName: "server", environmentId: e.id, projectId: e.projectId, from: `10.89.${i + 1}.0/24`, to: `10.89.${i + 21}.0/24` }));
      meshChanged();
      return clone({ ipv6: mesh.ipv6, moves: mesh.moves });
    },
    async memory(id) {
      await wait();
      return clone(memory(reached(find(id))));
    },
    async addSwapFile(id, size) {
      await wait();
      const n = reached(find(id));
      const was = swapFileOf(n);
      if (was.state === "blocked") throw new ApiError(409, "Kild cannot make a swap file there", `${was.detail} ${was.fix} ${was.command}`, "swap_file_blocked");
      const f = files.get(n.id);
      if (f) Object.assign(f, { doing: "keeping", used: was.usedBytes, at: Date.now() });
      else files.set(n.id, { size: size ?? was.suggestedBytes!, used: 0, doing: "adding", at: Date.now() });
      void sleep(step * 3).then(() => (areasOf(n), changed(n.id)));
      return clone(swapFileOf(n));
    },
    async removeSwapFile(id) {
      await wait();
      const n = reached(find(id));
      swapFileOf(n);
      const f = files.get(n.id);
      if (!f) throw new ApiError(409, "Kild made no swap file there", `${n.name} has none from Kild. Swap that somebody else set up is turned off there, the way it was set up.`, "swap_file_missing");
      Object.assign(f, { doing: "removing", at: Date.now() });
      areasOf(n);
      changed(n.id);
      void sleep(step * 8).then(() => (areasOf(n), changed(n.id)));
      return clone(swapFileOf(n));
    },
    async emulation(node) {
      await wait();
      return clone(emulators().filter((m) => !node || m.node === node));
    },
    async emulate(id, arch) {
      await wait();
      const n = reached(find(id));
      const key = `${n.id} ${arch}`;
      const fails = key === "node_ampere riscv64" && !tried.has(key);
      tried.add(key);
      void sleep(step * 3).then(() =>
        setEmulator(n, arch, fails ? { state: "problem", detail: "github.com did not answer: i/o timeout.", fix: "Try again. If that machine does not reach GitHub, set node.emulation.mirror in its agent.yaml to a mirror or a folder." } : { state: "on", by: "kild", version: "10.2.3" }),
      );
      setEmulator(n, arch, { state: "installing" });
    },
    async stopEmulating(id, arch, confirm) {
      await wait();
      const n = reached(find(id));
      const services = emulator(n, arch as Emulator["architecture"]).services.map((s) => s.name);
      if (services.length && !confirm) throw new ApiError(428, "Services need it", `${services.join(", ")} runs emulated on ${n.name} and stops working without it. Repeat the request with ?confirm=true to turn it off all the same.`, "confirmation_required");
      setEmulator(n, arch, undefined);
      return clone(emulators().find((m) => m.node === n.id)!);
    },
  };
  return {
    ...api,
    /** As they are now, for the placement mock. */
    machines: () => st.nodes,
    emulators,
    /** What the create dialogs pick from (sandbox defaults' node and nodes): nothing while there is only the server. */
    options(): { node?: string; nodes?: NodeOption[] } {
      const only = (n: Node) => !n.server && onlyBuilds(n);
      if (st.nodes.every((n) => n.server || only(n))) return {};
      return { node: "auto", nodes: st.nodes.map((n) => ({ id: n.id, name: n.server ? "Server" : n.name, region: n.region, arch: n.arch, usable: n.usable && !only(n), reason: !n.usable ? describe(n, Date.now()).word : only(n) ? ONLY_BUILDS : undefined })) };
    },
  };
}
