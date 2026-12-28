// The in-browser backend of the Instances page (?mock=1): this Kild, and other
// ones in every state a card has. Addresses are example names (RFC 2606).
//
// ?mock=1&peers=empty | many | error | off | slow shows those. In Add an
// instance, an address with "nobody" in it does not answer, "login" has a login
// page in front of it, "old" is too old and "self" is this one; signing in to
// "denied" is refused over there, and to "expired" the code runs out.
//
// The approval page: /cli/authorize?mock=1&code=111111-111111 was started by the
// page it names. 222222-222222 was not, 333333-333333 is from a page this browser
// cannot ask, and 444444-444444 is for another address (mock/tokens.ts).
import { ApiError } from "@/api/api";
import type { AllowedOrigin, DoctorSummary, InstanceAlert, InstanceAlerts, InstanceHit, InstanceInfo, PeerLinking, PeerList, PeersApi, PeerView, RemoteApi } from "./api";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const NEW = "1.5.0";
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (t: number) => new Date(t).toISOString();

type Kind = "ok" | "blocked" | "changed" | "old" | "down" | "revoked";
interface There {
  kind: Kind;
  info: InstanceInfo;
  alerts: InstanceAlert[];
  hits: InstanceHit[];
  checks: DoctorSummary["checks"];
  size: [number, number];
  run?: { phase: "running" | "done" | "failed"; to: string; until: number; error?: { what: string; why: string } };
  fails?: boolean;
}

let instance: ReturnType<typeof createMockPeers> | null = null;
export const mockPeers = () => (instance ??= createMockPeers({ show: new URLSearchParams(location.search).get("peers") ?? "" }));

export function createMockPeers(opts: { latency?: number; restart?: number; show?: string } = {}) {
  const latency = opts.latency ?? 180;
  const restart = opts.restart ?? 5000;
  const now = Date.now();
  const there = new Map<string, There>();
  const links = new Map<string, PeerLinking & { at: number }>();

  const alert = (n: number, name: string, project: string, ago: number, a: Partial<InstanceAlert> = {}): InstanceAlert => ({ id: `mon_${n}`, name, state: "firing", since: iso(now - ago), projectId: `prj_${n}`, projectName: project, environmentName: "production", ...a });
  function add(name: string, url: string, o: { kind?: Kind; signedIn?: boolean; as?: string; watch?: boolean; update?: boolean; mayUpdate?: boolean; version?: string; alerts?: InstanceAlert[]; down?: number; history?: [number, boolean][]; checks?: DoctorSummary["checks"]; size?: [number, number]; origin?: string; fails?: boolean; probes?: number } = {}): PeerView {
    const n = there.size + 1;
    const signedIn = o.signedIn ?? true;
    const id = `peer_${n}`;
    const version = o.version ?? (o.update ? "1.4.0" : NEW);
    const silent = o.kind === "down";
    there.set(url, {
      kind: o.kind ?? "ok",
      info: { id: `inst_${n}`, name, address: url, version, architecture: n % 2 ? "arm64" : "amd64", admin: true, mayUpdate: o.mayUpdate ?? true, update: { available: !!o.update, latest: NEW, ready: true } },
      alerts: o.alerts ?? [],
      hits: [
        { kind: "project", id: `prj_${n}`, name: `${name} shop`, projectId: `prj_${n}`, projectName: `${name} shop` },
        { kind: "service", id: `res_${n}`, name: "web", projectId: `prj_${n}`, projectName: `${name} shop`, environmentId: `env_${n}`, environmentName: "production" },
        { kind: "postgres", id: `res_${n}0`, name: "postgres", projectId: `prj_${n}`, projectName: `${name} shop`, environmentId: `env_${n}`, environmentName: "production" },
      ],
      checks: o.checks ?? [],
      size: o.size ?? [2, 9],
      fails: o.fails,
    });
    return {
      peer: {
        id,
        instanceId: o.kind === "changed" ? "inst_before" : `inst_${n}`,
        name,
        url,
        version,
        addedAt: iso(now - 40 * D),
        watch: o.watch ?? true,
        state: { known: true, up: !silent, since: iso(now - (o.down ?? 9 * D)), ...(silent && { down: true, code: "no_answer", problem: `Nothing answers at ${url}. See whether its server is on, then on it: sudo systemctl status kild` }) },
        history: (o.history ?? [[30 * H, true]]).map(([ago, up]) => ({ at: iso(now - ago), up })),
        probes: o.probes ? [{ id: "probe_1", name: "shop", checks: o.probes, skipped: 1 }] : [],
      },
      access: signedIn ? { signedIn, as: o.as ?? "ada@example.com", scopes: ["instance:read", "project:read", ...((o.mayUpdate ?? true) ? ["instance:update"] : [])], origin: o.origin ?? location.origin, expiresAt: iso(now + 60 * D) } : { signedIn, scopes: [], ...(o.as && { as: o.as }) },
      seenAt: iso(now - 20_000),
      ms: 34,
    } as PeerView;
  }

  const self: InstanceInfo = { id: "inst_self", name: "Home", address: "https://home.kild.example", version: "1.4.0", architecture: "amd64", admin: true, mayUpdate: true, update: { available: true, latest: NEW, ready: true } };
  const show = opts.show;
  const items: PeerView[] =
    show === "empty"
      ? []
      : show === "many"
        ? Array.from({ length: 24 }, (_, i) => add(`site-${i + 1}`, `https://site-${i + 1}.example.net`, { update: i % 3 === 0, alerts: i % 5 === 0 ? [alert(100 + i, `Checkout ${i} is slow`, "shop", i * H + MIN)] : [], watch: i % 2 === 0 }))
        : [
            add("Shop EU", "https://kild.shop.example", { update: true, size: [4, 31], probes: 6, alerts: [alert(1, "Checkout answers with 502", "shop", 47 * MIN, { message: "3 of 3 checks failed" }), alert(2, "Disk of postgres is 91 percent full", "shop", 3 * H, { acknowledged: true })], history: [[30 * H, true], [8 * H, false], [7.6 * H, true]] }),
            add("Homelab in the attic with a name that is much longer than its card", "http://attic.tail-net.example:7443", { update: true, fails: show === "fails", watch: false, size: [1, 3], checks: [{ id: "host.disk", title: "Disk", status: "warn", value: "9 GB free", detail: "Builds need room for their layers.", fix: "Delete what you do not need, or make the disk larger." }] }),
            add("Client staging", "https://staging.client.example", { signedIn: false }),
            add("Berlin office", "https://berlin.example.org", { kind: "revoked", watch: false }),
            add("Backup site", "https://backup.example.org", { kind: "down", down: 26 * MIN, history: [[30 * H, true], [26 * MIN, false]] }),
            add("Laptop", "http://192.0.2.15:7443", { kind: "blocked", origin: "http://192.0.2.4:7443", watch: false }),
            add("Old friend", "https://friend.example.com", { kind: "changed" }),
            add("Museum", "https://museum.example.com", { kind: "old", version: "0.9.2" }),
          ];
  let origins: AllowedOrigin[] =
    show === "empty" ? [] : [{ origin: "https://kild.shop.example", people: [{ userId: "usr_1", name: "Ada Lovelace", tokenId: "tok_1", scopes: ["instance:read", "project:read", "instance:update"], createdAt: iso(now - 30 * D), expiresAt: iso(now + 60 * D), lastUsedAt: iso(now - 4 * MIN) }] }, { origin: "https://berlin.example.org", people: [{ userId: "usr_1", name: "Ada Lovelace", tokenId: "tok_2", scopes: ["instance:read"], createdAt: iso(now - 90 * D), expiresAt: iso(now + 2 * D) }] }];
  const list: PeerList = { enabled: show !== "off", self, items };

  const wait = () => sleep(show === "slow" ? 4000 : latency);
  const call = async <T>(fn: () => T): Promise<T> => {
    await wait();
    return clone(fn() ?? null) as T;
  };
  const of = (id: string) => {
    const v = items.find((x) => x.peer.id === id);
    if (!v) throw new ApiError(404, "Instance not found", `${id} is not on the page; it may have been removed already. Reload the page.`, "not_found");
    return v;
  };
  const refuse = (what: string, detail: string, code: string, status = 422): never => {
    throw new ApiError(status, what, detail, code);
  };

  const urlOf = (address: string) => {
    const a = address.includes("://") ? address.replace(/\/+$/, "") : `https://${address.replace(/\/+$/, "")}`;
    if (a.includes("nobody")) refuse("Nothing answers there", `${a} refused the connection. See whether Kild runs there: sudo systemctl status kild. If it has another port, add it to the address.`, "no_answer", 502);
    if (a.includes("login")) refuse("Something else answers there", `${a} sent a login page and not Kild's answer. Let /v1/ through on the login in front of it, or use its address in your VPN.`, "not_kild", 502);
    if (a.includes("old")) refuse("That Kild is too old", `${a} runs Kild 0.9.2, which cannot be on an Instances page. Update it there: sudo kild update`, "too_old", 422);
    if (a.includes("self")) refuse("That is this instance", "It is always the first card, so there is nothing to add.", "self");
    if (items.some((v) => v.peer.url === a)) refuse("It is on the page already", `${a} was added before.`, "exists", 409);
    return a;
  };

  const here: PeersApi = {
    list: () => call(() => (show === "error" ? refuse("Couldn't read the list", "The database is busy. Wait a moment and try again.", "busy", 503) : list)),
    look: (address) => call(() => ({ url: urlOf(address), version: NEW, instanceId: "inst_new" })),
    add: (address, name) =>
      call(() => {
        const a = urlOf(address);
        const v = add(name || a.replace(/^https?:\/\//, "").split(/[.:]/)[0]!, a, { signedIn: false, watch: false, update: false });
        items.push(v);
        return v;
      }),
    rename: (id, name) =>
      call(() => {
        const v = of(id);
        v.peer.name = name || there.get(v.peer.url)!.info.name;
        return v;
      }),
    remove: (id) =>
      call(() => {
        const v = of(id);
        items.splice(items.indexOf(v), 1);
        return v.peer.state.up || !v.access.signedIn ? [] : [{ userId: "usr_1", url: `${v.peer.url}/tokens`, why: "It does not answer now." }];
      }),
    link: (id) =>
      call(() => {
        const l = { state: "waiting" as const, code: "111111-111111", url: `${location.origin}/cli/authorize?code=111111-111111`, expiresAt: iso(Date.now() + 10 * MIN), at: Date.now() };
        links.set(id, l);
        return l;
      }),
    linking: (id) =>
      call(() => {
        const l = links.get(id);
        if (!l) return { state: "none" as const };
        if (l.state === "waiting" && Date.now() - l.at > restart) {
          const v = of(id);
          l.state = v.peer.url.includes("denied") ? "denied" : v.peer.url.includes("expired") ? "expired" : "done";
          if (l.state === "done") {
            v.access = { signedIn: true, as: "ada@example.com", scopes: ["instance:read", "project:read"], origin: location.origin, expiresAt: iso(Date.now() + 90 * D) };
            const t = there.get(v.peer.url)!;
            if (t.kind === "revoked" || t.kind === "blocked") t.kind = "ok";
          }
        }
        return l;
      }),
    token: (id) =>
      call(() => {
        const v = of(id);
        if (!v.access.signedIn) refuse("You are not signed in there", `Sign in to ${v.peer.name} on the Instances page.`, "not_signed_in", 409);
        return { url: v.peer.url, instanceId: v.peer.instanceId, token: "kild_pat_mock", scopes: v.access.scopes, expiresAt: v.access.expiresAt! };
      }),
    check: (id) => call(() => of(id)),
    watch: (id, on) =>
      call(() => {
        const v = of(id);
        v.peer.watch = on;
        v.peer.history = on ? [{ at: iso(Date.now()), up: v.peer.state.up }] : [];
        if (!on) v.peer.probes = [];
        return v;
      }),
    addProbe: (id, token) =>
      call(() => {
        if (!token.startsWith("kpr_")) refuse("This is not a probe token", "Probe tokens begin with kpr_. Create a probe over there (Monitors, Probes) and copy the token it shows once.", "bad_probe_token");
        const v = of(id);
        v.peer.probes.push({ id: `probe_${v.peer.probes.length + 1}`, name: `project ${v.peer.probes.length + 1}`, checks: 4 });
        v.peer.watch = true;
        return v;
      }),
    removeProbe: (id, probe) =>
      call(() => {
        const v = of(id);
        v.peer.probes = v.peer.probes.filter((p) => p.id !== probe);
        return v;
      }),
    alerts: () => call((): InstanceAlerts => ({ items: [], total: 0, projects: 3, services: 14 })),
    nameSelf: (name) => call(() => ((self.name = name || "home.kild.example"), self)),
    origins: () => call(() => origins),
    cutOff: (origin) =>
      call(() => {
        origins = origins.filter((o) => o.origin !== origin);
      }),
  };

  const at = (url: string): There => {
    const t = there.get(url);
    if (!t || t.kind === "down" || t.kind === "blocked" || (t.run?.phase === "running" && t.run.until - Date.now() < restart / 2 && Date.now() < t.run.until)) throw new ApiError(0, "This browser gets no answer from it", undefined, "no_answer");
    return t;
  };
  const status = (t: There) => {
    if (t.run?.phase === "running" && Date.now() >= t.run.until) {
      t.run.phase = t.fails ? "failed" : "done";
      if (t.fails) t.run.error = { what: "The download stopped", why: "the disk is full" };
      else t.info = { ...t.info, version: t.run.to, update: { available: false, latest: NEW, ready: true } };
    }
    return { current: t.info.version, available: !!t.info.update?.available, latest: { version: NEW }, run: t.run && { phase: t.run.phase, error: t.run.error } };
  };
  const answer = (t: There, path: string): unknown => {
    if (t.kind === "revoked") throw new ApiError(401, "Sign in first", "This token was revoked.", "unauthorized");
    if (path === "/v1/instance") return (status(t), t.info);
    if (path === "/v1/instance/alerts") return { items: t.alerts, total: t.alerts.length, projects: t.size[0], services: t.size[1] } satisfies InstanceAlerts;
    if (path.startsWith("/v1/instance/search")) {
      const q = new URL(path, "http://x").searchParams.get("q")!.toLowerCase();
      return { items: t.hits.filter((h) => h.name.toLowerCase().includes(q)) };
    }
    if (path.startsWith("/v1/admin/doctor")) return { checks: t.checks };
    return status(t);
  };
  const thereApi: RemoteApi = {
    started: (_url, code) =>
      call(() => {
        if (code.startsWith("3")) throw new ApiError(0, "This browser gets no answer from it", undefined, "no_answer");
        return !code.startsWith("2");
      }),
    health: (url) => call(() => (at(url), { version: at(url).info.version, instance: at(url).kind === "old" ? undefined : at(url).info.id })),
    get: <T>(t: { url: string }, path: string) => call(() => answer(at(t.url), path) as T),
    post: <T>(t: { url: string }, path: string) =>
      call(() => {
        const x = at(t.url);
        if (path.endsWith("/apply")) x.run = { phase: "running", to: NEW, until: Date.now() + restart };
        return status(x) as T;
      }),
  };
  return { here, there: thereApi, list, cutAll: () => void (origins = []) };
}
