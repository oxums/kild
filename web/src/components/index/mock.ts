// The in-browser component index (?mock=1), faithful to core/component/index:
// invented components in every state a card can have, and installations that
// run through their phases with live events. Every name and address is made up
// (RFC 2606 domains).
//
// Try: Meridian DNS changes while you read it (the sheet comes back with a new
// permission), Lathe does not start and is taken out again, Pebble Queue
// failed before you came. Check now walks through what an index can say about
// itself: ready, offline, frozen (installing asks again), refused, not
// published yet, never read, and ready again. In the console,
// __kildIndex("off") turns the feature off and __kildIndex("ready") on again.
import { ApiError } from "@/api/api";
import type { ComponentCatalogItem } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { ComponentPermission, IndexApi, IndexDetail, IndexOperation, IndexSource, IndexVersionView } from "./api";
import { compareVersions } from "./logic";

const H = 3600_000;
const D = 24 * H;
const MB = 2 ** 20;
const iso = (t: number) => new Date(t).toISOString();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

const STATES = ["ready", "offline", "frozen", "refused", "notReady", "empty"] as const;
export type MockState = (typeof STATES)[number] | "off";

declare global {
  interface Window {
    __kildIndex?: (state: MockState) => void;
  }
}

let instance: ReturnType<typeof createMockIndex> | null = null;
export function mockIndex(): IndexApi {
  if (instance) return instance.api;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  instance = createMockIndex(server);
  window.__kildIndex = instance.set;
  return instance.api;
}
/** What the Add dialog lists of what was installed here (src/mock/api.ts). */
export const mockIndexCatalog = (): ComponentCatalogItem[] => instance?.catalog() ?? [];

type Ver = Partial<IndexVersionView> & { version: string };
const perm = (name: string, why?: string, values?: string[], write?: boolean): ComponentPermission => ({ name, why, values, write });

/** What `next` asks for beyond `have`, as the server lists it: only the added values. */
function more(have: ComponentPermission[], next: ComponentPermission[]): ComponentPermission[] {
  return next.flatMap((p) => {
    const h = have.find((x) => x.name === p.name && (x.write || !p.write));
    if (!h) return [p];
    const values = (p.values ?? []).filter((v) => !h.values?.includes(v));
    return h.values?.length && (values.length || !p.values?.length) ? [{ ...p, values }] : [];
  });
}

export function createMockIndex(server: Pick<MockServer, "publish">, opts: { step?: number } = {}) {
  const step = opts.step ?? 250;
  const now = Date.now();
  let state: MockState = "ready";

  const ver = (daysAgo: number, v: Ver): IndexVersionView => ({
    published: iso(now - daysAgo * D),
    platforms: ["linux/amd64", "linux/arm64"],
    size: 11 * MB,
    stability: "stable",
    permissions: [],
    newPermissions: [],
    needs: [],
    tier: "verified",
    consent: `consent-${v.version}`,
    ...v,
  });
  const item = (d: Partial<IndexDetail> & Pick<IndexDetail, "id" | "kind" | "name" | "summary" | "publisher" | "versions">): IndexDetail => ({
    index: "kild",
    official: true,
    tier: "verified",
    keyId: "3F1A9C2E7B44D015",
    license: "Apache-2.0",
    homepage: `https://${d.id.split("/")[1]}.example.com`,
    source: `https://code.example.com/${d.id.split("/")[1]}`,
    tags: [],
    alsoIn: [],
    update: false,
    readme: `${d.name}\n\n${d.summary}\n\nSetting it up\n  1. Install it from here.\n  2. Add it with its settings.\n  3. Pick it for a project, or make it the default.\n\nQuestions and bugs: see the source.`,
    ...d,
  });
  const installed = (id: string, version: string, x: Partial<NonNullable<IndexDetail["installed"]>> = {}) => ({
    version, file: `${id.replace("/", "-")}.kild.kpkg`, pinned: false, at: iso(now - 40 * D), instances: 1, index: "kild", ...x,
  });

  const items: IndexDetail[] = [
    item({
      id: "n/northgate", kind: "ingress", name: "Northgate", icon: "door-open", publisher: "Halden Labs", publisherUrl: "https://halden.example.com",
      summary: "An ingress with automatic certificates, HTTP/3 and rules you can read. Reloads without dropping a connection.",
      replaces: "the built-in Caddy ingress", tags: ["proxy", "https", "http3"], installed: installed("n/northgate", "3.1.0", { previous: "3.0.4" }),
      versions: [
        ver(2, {
          version: "3.2.0", size: 38 * MB, changes: "Blocks addresses that attack your sites, in the firewall.\nStarts twice as fast.",
          permissions: [
            perm("files", "It reads certificates you already have.", ["/etc/letsencrypt", "/etc/northgate"], true),
            perm("network", "It adds firewall rules for addresses that attack you."),
            perm("listen", undefined, ["80", "443"]),
            perm("internet", "It asks Let's Encrypt for certificates."),
          ],
        }),
        ver(44, { version: "3.1.0", size: 37 * MB, changes: "HTTP/3 is on by default.", permissions: [perm("files", "It reads certificates you already have.", ["/etc/letsencrypt"], true), perm("listen", undefined, ["80", "443"]), perm("internet", "It asks Let's Encrypt for certificates.")] }),
        ver(90, { version: "3.0.4", size: 36 * MB, changes: "Fixes a leak with many websockets.", permissions: [perm("listen", undefined, ["80", "443"]), perm("internet")] }),
      ],
    }),
    item({
      id: "e/relay", kind: "egress", name: "Relay", icon: "route", publisher: "Acme Networks", summary: "Sends outgoing traffic through your own WireGuard gateway, one address per project.", tags: ["wireguard", "vpn"],
      installed: installed("e/relay", "1.4.2"),
      versions: [
        ver(5, { version: "1.5.0", size: 9.4 * MB, changes: "Reconnects in under a second after the gateway restarts.", needs: ["wg"], permissions: [perm("programs", "It sets the tunnel up with wg.", ["wg", "ip"]), perm("network", "The tunnel is a network interface.")] }),
        ver(61, { version: "1.4.2", size: 9.3 * MB, changes: "Fixes IPv6 through the tunnel.", permissions: [perm("programs", "It sets the tunnel up with wg.", ["wg", "ip"]), perm("network", "The tunnel is a network interface.")] }),
      ],
    }),
    item({
      id: "o/tidewatch", kind: "telemetry", name: "Tidewatch", icon: "waves", publisher: "Tidewatch", summary: "Sends logs and metrics to Tidewatch, with the noisy lines left out.", tags: ["logs", "metrics"],
      installed: installed("o/tidewatch", "3.1.0"),
      versions: [
        ver(1, { version: "3.1.1", changes: "No longer writes the API key into its own log.", permissions: [perm("secrets"), perm("internet", "It sends to your Tidewatch account.", ["ingest.tidewatch.example.com"])] }),
        ver(30, { version: "3.1.0", changes: "Filters by level.", permissions: [perm("secrets"), perm("internet", "It sends to your Tidewatch account.", ["ingest.tidewatch.example.com"])],
          revoked: { type: "vulnerability", reason: "it wrote its API key into its log, where everyone who can read logs saw it", date: iso(now - 10 * D), fixed: "3.1.1", url: "https://tidewatch.example.com/advisories/1" } }),
      ],
    }),
    item({
      id: "s/coldstore", kind: "storage", name: "Coldstore", icon: "snowflake", publisher: "Quiet Bytes", summary: "Keeps old backups in the cheapest storage class of your provider.", tags: ["backup", "archive"],
      installed: installed("s/coldstore", "0.9.3", { instances: 0 }),
      versions: [ver(20, { version: "0.9.3", permissions: [perm("secrets"), perm("internet")], revoked: { type: "malware", reason: "the publisher's build server was taken over and this version sends stored keys to an unknown server", date: iso(now - 2 * D), url: "https://code.example.com/coldstore/report" } })],
    }),
    item({
      id: "g/brook", kind: "source", name: "Brook", icon: "git-branch", publisher: "Brook Contributors", summary: "Deploys from a Brook forge: pushes, pull requests and commit statuses.", tags: ["git", "forge"],
      installed: installed("g/brook", "2.0.1", { instances: 0, pinned: true }),
      versions: [ver(12, { version: "2.0.1", size: 6 * MB, changes: "Commit statuses link to the deployment.", permissions: [perm("internet", "It talks to your forge.")] })],
    }),
    item({
      id: "dns/meridian", kind: "dns", name: "Meridian DNS", icon: "signpost", publisher: "Halden Labs", summary: "Writes the DNS records of your domains at Meridian, wildcard certificates included.", tags: ["domains", "acme"],
      versions: [ver(8, { version: "1.2.0", platforms: ["wasm"], size: 1.1 * MB, changes: "Wildcard certificates.", permissions: [perm("internet", "It writes the records.", ["api.meridian.example.com"])] })],
    }),
    item({
      id: "dns/atoll", kind: "dns", name: "Atoll", publisher: "Kild", tier: "official", summary: "Answers DNS for *.internal names on this server only.", icon: "palmtree", tags: ["domains", "local"],
      versions: [ver(15, { version: "1.0.0", size: 2.1 * MB })],
    }),
    item({
      id: "n/caddie", kind: "ingress", name: "Caddie", icon: "flag", publisher: "greenside", tier: "community", keyId: undefined, summary: "A small ingress with a golf theme.", lookalike: "n/caddy", tags: ["proxy"],
      versions: [ver(3, { version: "0.2.0", size: 14 * MB, stability: "beta", permissions: [perm("root", "Simpler that way."), perm("listen", undefined, ["80", "443"]), perm("telepathy", "It guesses what you want.")] })],
    }),
    item({
      id: "n/caddy", kind: "ingress", name: "Caddy", icon: "svgl:caddy", publisher: "Kild", tier: "official", summary: "Serves your sites over HTTPS with certificates it gets on its own.", builtin: true, tags: ["proxy", "https"],
      versions: [ver(6, { version: "2.10.0", size: 42 * MB, blockedTag: "Included", blocked: "This Kild has n/caddy built in. There is nothing to install." })],
    }),
    item({
      id: "b/kiln", kind: "builder", name: "Kiln", icon: "flame", publisher: "Kiln", summary: "Builds images on a Mac or an arm64 board in your network.", tags: ["images", "arm64"],
      versions: [ver(9, { version: "0.8.0", platforms: ["linux/arm64"], size: undefined, consent: undefined, blockedTag: "Not built for amd64", blocked: "Its publisher has no build for this server (linux/amd64). It exists for linux/arm64. Ask the publisher for one (https://code.example.com/kiln)." })],
    }),
    item({
      id: "f/orbit", kind: "function", name: "Orbit", icon: "orbit", publisher: "Orbit Runtime", summary: "Runs functions in tiny virtual machines that start in 5 ms.", tags: ["functions", "wasm"],
      versions: [ver(4, { version: "2.0.0", minKild: "1.6.0", blockedTag: "Needs Kild 1.6.0", blocked: "It needs Kild 1.6.0 and this is 1.4.0. Update Kild first: kild update", permissions: [perm("devices", "It uses the processor's virtualisation.", ["/dev/kvm"])] })],
    }),
    item({
      id: "q/pebble", kind: "queue", name: "Pebble Queue", icon: "layers-2", publisher: "Pebble", summary: "A queue on one file, for a few thousand jobs an hour.", tags: ["jobs"],
      operation: { component: "q/pebble", index: "kild", version: "0.5.0", phase: "failed", done: 3 * MB, total: 7 * MB, startedAt: iso(now - 2 * H), finishedAt: iso(now - 2 * H + 40_000), error: "The package could not be downloaded: nothing arrived for 30s. Nothing was changed. Check this server's connection, or put the file into component.index.mirror as 9f2c…e1.kpkg." },
      versions: [ver(18, { version: "0.5.0", size: 7 * MB })],
    }),
    item({
      id: "bc/lathe", kind: "cache", name: "Lathe", icon: "disc-3", publisher: "Acme Networks", summary: "A build cache other servers can share.", keyChanged: "Acme's old laptop was stolen; we spoke to them on a call and checked the new key on their website.", tags: ["builds", "images"],
      versions: [ver(7, { version: "1.1.0", size: 19 * MB, keyChanged: "Acme's old laptop was stolen; we spoke to them on a call and checked the new key on their website.", permissions: [perm("files", "The cache lives there.", ["/var/cache/lathe"], true), perm("listen", undefined, ["5080"])] })],
    }),
    item({
      id: "kv/acorn", kind: "kv", name: "Acorn", icon: "nut", publisher: "Our own team", index: "my-lab", official: false, keyId: "AA01BC22DD33EE44", summary: "The key-value store we run at home.", tags: ["cache"], homepage: undefined, license: undefined,
      versions: [ver(25, { version: "0.1.0", size: 5 * MB, permissions: [perm("listen", undefined, ["6380"])] })],
    }),
    item({ id: "e/quill", kind: "egress", name: "Quill", publisher: "Quill", summary: "Writes down where outgoing requests go.", index: "my-lab", official: false, gone: true, keyId: undefined, icon: "feather", homepage: undefined, source: undefined, readme: undefined, installed: installed("e/quill", "0.3.0", { index: "my-lab", instances: 0 }), versions: [] }),
  ];

  /** Works out what follows from what is installed, as the server does on every read. */
  const settle = (d: IndexDetail) => {
    const at = d.installed;
    const has = at && d.versions.find((v) => v.version === at.version);
    for (const v of d.versions) {
      v.installed = !!at && v.version === at.version;
      v.tier = d.tier;
      v.newPermissions = at ? more(has?.permissions ?? [], v.permissions) : [];
      if (v.revoked) Object.assign(v, { blockedTag: "Withdrawn", blocked: `This version was withdrawn: ${v.revoked.reason}` });
    }
    d.latest = d.versions.find((v) => !v.blocked) ?? d.versions[0];
    d.update = !!at && !!d.latest && !d.latest.blocked && compareVersions(d.latest.version, at.version) > 0;
    if (at) at.revoked = has?.revoked;
    return d;
  };
  items.forEach(settle);

  const send = (op: IndexOperation | null) => void server.publish("instance", "component.index", "index", { case: "json", value: jsonBytes(op) }, false);

  const sources = (): IndexSource[] => {
    const kild: IndexSource = { id: "a1b2c3", name: "kild", official: true, location: "https://index.example.com/index.json", keyId: "7C44D0153F1A9C2E", state: "ready", version: 214, created: iso(now - D), expires: iso(now + 13 * D), checkedAt: iso(now - 2 * H), components: items.filter((i) => i.index === "kild").length };
    const lab: IndexSource = { id: "d4e5f6", name: "my-lab", official: false, location: "/srv/index", keyId: "AA01BC22DD33EE44", state: "ready", version: 9, created: iso(now - 25 * D), expires: iso(now + 60 * D), checkedAt: iso(now - 2 * H), components: 1 };
    const old = { checkedAt: iso(now - 3 * D) };
    switch (state) {
      case "offline":
        return [{ ...kild, ...old, error: "it could not be read: dial tcp: lookup index.example.com: no such host" }, lab];
      case "frozen":
        return [{ ...kild, state: "frozen", created: iso(now - 30 * D), expires: iso(now - 16 * D) }, lab];
      case "refused":
        return [{ ...kild, ...old, refused: true, error: "it is number 209 and Kild has already seen 214. An older list hides newer versions and warnings, so it is never accepted. The index or a mirror in between is out of date" }, lab];
      case "notReady":
        return [{ ...kild, name: "", state: "notReady", location: "", keyId: undefined, version: undefined, created: undefined, expires: undefined, checkedAt: undefined, components: 0 }];
      case "empty":
        return [{ ...kild, name: "", state: "empty", version: undefined, created: undefined, expires: undefined, checkedAt: undefined, components: 0, error: "it could not be read: dial tcp: lookup index.example.com: no such host" }];
    }
    return [kild, lab];
  };
  const bare = () => state === "notReady" || state === "empty";
  const guard = () => {
    if (state === "off") throw new ApiError(404, "The component index is turned off", "An admin turned flags.component-index off. Turn it on: kild config set flags.component-index true.", "feature_off");
  };
  const list = () => {
    guard();
    return clone({
      sources: sources(),
      items: bare() ? [] : items.map(({ readme: _readme, versions: _versions, ...i }) => i).toSorted((a, b) => a.kind.localeCompare(b.kind) || a.name.localeCompare(b.name)),
      platform: "linux/amd64",
      runsAsRoot: true,
      autoUpdate: false,
      allowUnsigned: true,
    });
  };
  const find = (id: string, index?: string) => {
    guard();
    const d = items.find((i) => i.id === id && (!index || i.index === index));
    if (!d) throw new ApiError(404, "Not in the index", `No index has a component ${id}.`, "not_found");
    return d;
  };

  const stops = new Set<string>();
  async function run(d: IndexDetail, v: IndexVersionView, op: IndexOperation) {
    const put = (p: Partial<IndexOperation>) => {
      Object.assign(op, p);
      d.operation = op;
      if (op.finishedAt) settle(d);
      send(op);
    };
    const end = (p: Partial<IndexOperation>) => put({ ...p, finishedAt: iso(Date.now()) });
    stops.delete(d.id);
    for (let k = 1; k <= 12; k++) {
      await sleep(step);
      if (stops.delete(d.id)) return end({ phase: "canceled" });
      put({ done: Math.round((op.total * k) / 12) });
    }
    for (const phase of ["check", "install", "restart"] as const) {
      put({ phase });
      await sleep(step * 3);
    }
    if (d.id === "bc/lathe") {
      put({ phase: "rollback" });
      await sleep(step * 3);
      return end({ phase: "failed", error: "It did not start: port 5080 is in use by another program. It was taken out again, and nothing else changed. Free the port (sudo ss -ltnp | grep 5080), then try again." });
    }
    d.installed = installed(d.id, v.version, { file: `${d.id.replace("/", "-")}.${d.index}.kpkg`, index: d.index, instances: d.installed?.instances ?? 0, pinned: d.installed?.pinned || v !== d.latest, previous: op.from, at: iso(Date.now()) });
    end({ phase: "done" });
  }

  let changed = false; // Meridian changes once while it is read
  const api: IndexApi = {
    async list() {
      await sleep(step);
      return list();
    },
    async refresh() {
      await sleep(step * 3);
      guard();
      state = STATES[(STATES.indexOf(state as (typeof STATES)[number]) + 1) % STATES.length]!;
      send(null);
      return list();
    },
    async get(id, index) {
      await sleep(step);
      return clone(find(id, index));
    },
    async install(id, body) {
      await sleep(step);
      const d = find(id, body.index);
      const v = d.versions.find((x) => x.version === (body.version ?? d.latest?.version));
      if (!v) throw new ApiError(404, "No such version", `${id} has no version ${body.version}.`, "not_found");
      if (d.operation && !d.operation.finishedAt) throw new ApiError(409, "Already being installed", `${id} ${d.operation.version} is being installed right now. Wait for it to finish, or cancel it while it downloads.`, "already_running");
      if (v.blocked) throw new ApiError(409, v.blockedTag ?? "Blocked", `${d.name} ${v.version} cannot be installed. ${v.blocked}`, "cannot_install");
      if (state === "frozen" && !body.acceptStale) throw new ApiError(409, "The list may be out of date", `The index ${d.index} expired and was not renewed, so a warning about ${d.name} may be missing.`, "index_frozen");
      if (id === "dns/meridian" && !changed) {
        changed = true;
        v.permissions = [perm("programs", "It checks the records with dig.", ["dig"]), ...v.permissions];
        v.consent = "consent-changed";
      }
      if (body.consent !== v.consent) throw new ApiError(409, "It changed since you looked", `The package, its key or its permissions are not the ones you were shown. Look at ${d.name} again and confirm once more.`, "review_again");
      const op: IndexOperation = { component: id, index: d.index, version: v.version, from: d.installed?.version, phase: "download", done: 0, total: v.size ?? 0, startedAt: iso(Date.now()) };
      d.operation = op;
      send(op);
      void run(d, v, op);
      return clone(op);
    },
    async cancel(id) {
      const d = find(id);
      if (d.operation?.phase !== "download") throw new ApiError(409, "Too late to cancel", `${id} is downloaded and being put in place. If it does not work, Kild goes back on its own.`, "too_late");
      stops.add(id);
    },
    async pin(id, pinned) {
      await sleep(step);
      const at = find(id).installed;
      if (!at) throw new ApiError(404, "Not installed", `${id} was not installed from an index, so there is no version to pin.`, "not_installed");
      at.pinned = pinned;
      send(null);
    },
    async uninstall(file) {
      await sleep(step);
      const d = items.find((i) => i.installed?.file === file);
      if (!d) throw new ApiError(404, "Not found", `${file} is not in the drop-in folder.`, "not_found");
      if (d.installed!.instances > 0) throw new ApiError(409, "In use", `${d.id} has ${d.installed!.instances} instance(s): delete them in Components first.`, "package_in_use");
      d.installed = undefined;
      d.operation = undefined;
      if (d.gone) items.splice(items.indexOf(d), 1);
      else settle(d);
      send(null);
    },
  };
  return {
    api,
    set(next: MockState) {
      state = next;
      send(null);
    },
    catalog: (): ComponentCatalogItem[] =>
      items
        .filter((i) => i.installed)
        .map((i) => ({
          component: i.id,
          displayName: i.name,
          description: i.summary,
          icon: i.icon,
          schema: { type: "object", required: ["token"], properties: { token: { type: "string", title: "Access token", description: `Made in your ${i.name} account.`, format: "password" } } },
          defaults: {},
        })),
  };
}
