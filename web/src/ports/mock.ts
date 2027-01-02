// The in-browser backend of "run on one server, open the port on another"
// (?mock=1), faithful to core/api ops_ports_via.go and ops_ports_switch.go,
// over the machines of nodes/mock.ts. Outside, people get to ampere-1 and to
// rack-2, which is being emptied; edge runs an older Kild, attic is away, forge
// only builds, and the server's own name leads to Cloudflare. A switch takes a
// few seconds; the service "Pumpkin" does not start elsewhere.
import { ApiError } from "@/api/api";
import type { PublicDomain, Resource, RoutePort } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { Node } from "@/nodes/api";
import { onlyBuilds } from "@/nodes/logic";
import { mockNodes } from "@/nodes/mock";
import type { PortServer, PortsApi, PortSwitch, Proto, SuggestedPort } from "./api";
import { openedOn, portWords, SERVER, viaOf } from "./logic";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = () => new Date().toISOString();

let instance: PortsApi | null = null;
export function mockPorts(): PortsApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockPorts(server, () => mockNodes().machines()));
}

/** What the demo's services listen on and name, as "3000", "9987/udp" or "5173 local", and after "image" what is only named. */
const DEMO: Record<string, string[]> = {
  res_web: ["3000", "5173 local", "image 80"],
  res_api: ["3000", "9090"],
  res_mc: ["25575", "24454/udp", "image 25565"],
  res_voice: ["30033", "10011/udp", "9987 local"],
  res_pg: ["5432"],
  res_redis: ["6379"],
};

/** As core/api ops_ports_suggest.go sorts and picks. */
function suggested(r: Resource): Awaited<ReturnType<PortsApi["suggested"]>> {
  const live = r.status?.state === "active" || r.status?.state === "building" || r.status?.state === "waiting";
  const web = r.httpPort ?? 0;
  const domains = (r.config?.domains ?? []) as PublicDomain[];
  const items = (DEMO[r.id] ?? (live && web ? [String(web)] : []))
    .map((s): SuggestedPort => {
      const named = s.startsWith("image ");
      const port = Number.parseInt(s.replace("image ", ""));
      const protocol = s.includes("/udp") ? "udp" : "tcp";
      const published = [...new Set(domains.filter((d) => (d.kind === "tcp" || d.kind === "udp" ? d.kind === protocol && d.port === port : protocol === "tcp" && (d.targetPort || web) === port)).map((d): SuggestedPort["published"][number] => (d.kind === "tcp" || d.kind === "udp" ? d.kind : "web")))];
      return { port, protocol, from: named || !live ? ["image"] : ["listening"], loopback: live && s.endsWith("local"), published };
    })
    .sort((a, b) => Number(a.loopback) - Number(b.loopback) || Number(a.from[0] === "image") - Number(b.from[0] === "image") || Number(b.port === web) - Number(a.port === web) || a.port - b.port);
  const good = items.filter((p) => !p.loopback);
  const now = good.filter((p) => p.from[0] === "listening");
  const only = (ok: (p: SuggestedPort) => boolean) => {
    const l = (now.length ? now : good).filter(ok);
    return { l, one: l.length === 1 ? l[0]!.port : 0 };
  };
  const sites = only((p) => p.protocol === "tcp" && r.kind !== "database");
  return {
    items,
    live,
    reason: live ? undefined : `${r.name} is not running.`,
    web: !sites.l.length || sites.l.some((p) => p.port === web) ? web : sites.one,
    tcp: only((p) => p.protocol === "tcp" && !p.published.includes("tcp")).one,
    udp: only((p) => p.protocol === "udp" && !p.published.includes("udp")).one,
  };
}

export function createMockPorts(server: MockServer, machines: () => Node[], opts: { latency?: number; step?: number } = {}): PortsApi {
  const latency = opts.latency ?? 160;
  const step = opts.step ?? 1400;
  const wait = () => sleep(latency);
  const at = (id: string) => machines().find((n) => n.id === id);
  const nameOf = (id: string) => (id === SERVER ? "server" : (at(id)?.name ?? id));
  const hostOf = (n: Node) => (n.server ? "tcp.example.com" : n.portName || n.publicAddresses?.[0] || (n.via === "tcp" ? n.address : undefined));
  /** Where a service went with a switch; else where the machines say it is. */
  const homes = new Map<string, string>();
  const homeOf = (id: string) => homes.get(id) ?? machines().find((n) => !n.server && n.work.some((w) => w.id === id))?.id ?? SERVER;
  /** What was tried a moment ago is known. */
  const tried = new Set<string>();
  const cannotRun = (n: Node) => (n.server ? undefined : n.stale ? "It is unreachable: nothing was heard from it" : onlyBuilds(n) ? "It only builds images" : n.needsUpdate ? "It is waiting for an update" : n.cordoned ? "It is closed for new work" : undefined);

  const find = (id: string) => {
    const r = server.headResource(id);
    if (!r) throw new ApiError(404, "No such service", "It was deleted.", "not_found");
    return r;
  };
  const listOf = (r: Resource) => (r.config?.domains ?? []) as PublicDomain[];

  function look(r: Resource, n: Node, kind: Proto, port: number): PortServer {
    const home = homeOf(r.id);
    const cur = viaOf(listOf(r), kind, port);
    const open = listOf(r).some((d) => d.kind === kind && d.publicPort === port);
    const up = port ? portWords(kind, port) : `${kind.toUpperCase()} ports 16384 to 32767`;
    const host = hostOf(n);
    const s: PortServer = { id: n.id, name: nameOf(n.id), region: n.region, state: "reached", usable: true, current: open && cur === n.id, runsHere: n.id === home, address: host && (port ? `${host}:${port}` : host), direct: true, delayMs: n.id === home ? undefined : 6.1, checkedAt: iso(), cannotRun: n.id === home ? undefined : cannotRun(n) };
    const not = (state: PortServer["state"], reason: string, fix?: string, command?: string, on?: string) => Object.assign(s, { state, reason, fix, command, on, usable: state === "not_checked" });
    if (n.server) return cur === SERVER || !port ? not("not_reached", "The name tcp.example.com leads to Cloudflare, which carries websites only", 'Give ports a name of their own that leads straight here: a DNS record that is "DNS only" (grey cloud) with this server\'s IP address, then kild config set ui.forms.domains.tcp_host <name>') : s;
    if (!n.carriesPorts) return not("not_allowed", onlyBuilds(n) ? `${n.name} only builds images` : `${n.name} carries no ports of services`, "An admin can let it", `kild nodes set ${n.name} --carries-ports on`);
    if (n.stale) return not("offline", `${n.name} is not connected to Kild now`, "Look at what it says", `kild nodes show ${n.name}`);
    if (n.needsUpdate) return not("not_checked", `${n.name} runs an older Kild, which cannot check ports`, "Update it", `kild nodes update ${n.name}`);
    if (!host) return not("not_checked", `Kild does not know at which address people reach ${n.name}`, "Say which it is", `kild nodes set ${n.name} --address <its public IP>`);
    if (n.name.includes("shut")) return not("not_reached", `Nobody outside gets to ${up} of ${n.name}: a connection from server to ${host} got no answer`, `Let ${up} in at the firewall of ${n.name}. When its provider has a firewall too, or a router is in front of it, let them in there as well`, `sudo ufw allow ${port || "16384:32767"}/${kind}`, n.name);
    if (n.cordoned) return Object.assign(s, { direct: false, delayMs: 25.2, reason: `${n.name} is being emptied, and once it is off nobody gets to its ports`, fix: "Take it only if it stays on", command: `kild nodes uncordon ${n.name}` });
    return s;
  }
  const rank = (s: PortServer) => (!s.usable ? 3 : s.reason?.includes("being emptied") ? 2 : s.state === "reached" ? 0 : 1);
  const ranked = (r: Resource, kind: Proto, port: number) => machines().map((n) => look(r, n, kind, port)).sort((a, b) => rank(a) - rank(b) || (a.delayMs ?? 0) - (b.delayMs ?? 0) || a.name.localeCompare(b.name));

  /** What the routers say once a port opens somewhere else. */
  const follow = (r: Resource) => {
    const moved = (r.routePorts ?? []).filter((p) => listOf(r).some((d) => d.kind === p.kind && d.publicPort === p.port && (d.via ?? SERVER) !== (p.via ?? SERVER)));
    for (const p of moved) {
      const to = listOf(r).find((d) => d.kind === p.kind && d.publicPort === p.port)!.via;
      const { via: _v, viaName: _n, address: _a, appState: _s, appMessage: _m, ...rest } = p;
      const s = to ? look(r, at(to)!, p.kind, p.port) : undefined;
      const next: RoutePort = s ? { ...rest, via: to, viaName: s.name, address: s.address, state: "starting", message: `${s.name} is opening ${portWords(p.kind, p.port)}.` } : before.get(`${r.id}:${p.kind}:${p.port}`) ?? { ...rest, state: "listening", message: `Open: the router listens on ${portWords(p.kind, p.port)}.` };
      if (!p.via) before.set(`${r.id}:${p.kind}:${p.port}`, clone(p));
      put(r, next);
      if (s) void sleep(step).then(() => find(r.id).routePorts?.some((x) => x.port === p.port && x.via === to) && put(find(r.id), { ...next, state: "listening", message: `Open on ${s.name}: people connect to ${s.address}.` }));
    }
  };
  const before = new Map<string, RoutePort>();
  const put = (r: Resource, next: RoutePort) => {
    r.routePorts = (r.routePorts ?? []).map((p) => (p.kind === next.kind && p.port === next.port ? next : p));
    server.publish(`env.${r.environmentId}`, "routes.status", r.id, { case: "json", value: jsonBytes({ resourceId: r.id, errors: r.routeErrors ?? [], ports: r.routePorts }) });
  };
  server.portsMoved = (id) => follow(find(id));

  const say = (sw: PortSwitch, more: Partial<PortSwitch> = {}) => {
    Object.assign(sw, more);
    find(sw.resourceId).portSwitch = sw.state === "moving" ? clone(sw) : undefined;
    server.publish(`env.${sw.environmentId}`, "port.switch.updated", sw.resourceId, { case: "json", value: jsonBytes(sw) });
  };
  const open = (sw: PortSwitch) => {
    const r = find(sw.resourceId);
    server.mutateEnv(sw.environmentId, () => {
      r.config = { ...r.config, domains: openedOn(listOf(r), sw.kind, sw.port, sw.to) };
    });
    follow(r);
  };
  /** Follows the deployment, as followSwitches does. */
  async function run(sw: PortSwitch) {
    const r = find(sw.resourceId);
    for (;;) {
      await sleep(step / 2);
      const d = server.state.deployments.find((x) => x.id === sw.deploymentId);
      if (d && ["queued", "building", "deploying", "initializing"].includes(d.state)) continue;
      if (d?.state === "active") {
        homes.set(r.id, sw.to);
        open(sw);
        return say(sw, { state: "done", finishedAt: iso(), message: `${r.name} runs on ${sw.toName} now, and ${portWords(sw.kind, sw.port)} opens there.` });
      }
      const why = d?.state === "cancelled" ? "Its deployment was cancelled" : `It did not start on ${sw.toName}: ${d?.message ?? "nobody knows why"}`;
      return say(sw, { state: "failed", finishedAt: iso(), message: `${r.name} stays where it was, and ${portWords(sw.kind, sw.port)} opens where it did. ${why.replace(/\.$/, "")}.` });
    }
  }

  return {
    async suggested(id) {
      await wait();
      return clone(suggested(find(id)));
    },
    async servers(id, kind, port, again) {
      const r = find(id);
      const key = `${id}:${kind}:${port}`;
      await sleep(again || !tried.has(key) ? step : latency);
      tried.add(key);
      return clone({ items: ranked(r, kind, port), running: r.status?.state === "active" });
    },
    async switchTo(id, kind, port, to, confirm) {
      await wait();
      const r = find(id);
      const n = at(to) ?? machines().find((x) => x.name === to);
      if (!n) throw new ApiError(404, "No such server", `There is no server ${to}. List them: kild nodes`, "not_found");
      if (!listOf(r).some((d) => d.kind === kind && d.publicPort === port)) throw new ApiError(404, "No such public port", `${r.name} has no public ${portWords(kind, port)} in the settings that apply now. List them: kild ports. Apply your changes first if you just added it.`, "no_port");
      if (r.portSwitch) throw new ApiError(409, `${r.name} is on its way already`, `${r.name} is on its way to ${r.portSwitch.toName} for ${portWords(r.portSwitch.kind, r.portSwitch.port)}. Wait until it is there, or cancel its deployment to call that off. Then try again.`, "switch_running");
      const sw: PortSwitch = { id: `psw_${Math.random().toString(36).slice(2, 10)}`, environmentId: r.environmentId, resourceId: id, kind, port, to: n.id, toName: nameOf(n.id), state: "moving", message: `${r.name} starts on ${nameOf(n.id)}`, startedAt: iso() };
      const asks = (what: string) => new ApiError(428, "Confirmation required", `${what} Afterwards people connect to ${hostOf(n)}:${port}. Repeat the request with ?confirm=true.`, "confirmation_required");
      if (homeOf(id) === n.id) {
        if (!confirm && viaOf(listOf(r), kind, port) !== n.id) throw asks(`${r.name} runs on ${sw.toName} already, so only its port goes there.`);
        open(sw);
        say(sw, { state: "done", finishedAt: iso(), message: `${r.name} runs on ${sw.toName} now, and ${portWords(kind, port)} opens there.` });
        return clone(sw);
      }
      const why = cannotRun(n);
      if (why) throw new ApiError(409, `${r.name} cannot run on ${sw.toName}`, `${r.name} cannot run on ${sw.toName}. ${why}. Pick another server, or leave it where it is and only open the port on ${sw.toName} (Proxy, or via at the port).`, "cannot_run_there");
      if (!confirm) throw asks(`${r.name} starts on ${sw.toName}. People who are connected are cut off once.`);
      sw.deploymentId = server.createDeployment(id, { title: sw.message, skipBuild: true }).id;
      say(sw);
      void run(sw);
      return clone(sw);
    },
  };
}
