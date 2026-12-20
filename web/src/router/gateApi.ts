// The edge gate's REST seam (core/api/ops_gate.go): challenge providers per
// scope, clearance key rotation, firewall presets and the GeoIP databases.
// Live: geoip.updated on the instance topic carries a fresh GeoIPStatus.
// Mock (?mock=1): an in-memory backend below.
// shortcut: hand-written like api.ts; swap for sdk.gen calls once the router seam moves.
import { bootMode } from "@/app/boot";
import { call, type Rule } from "./api";

export type ProviderScope = { kind: "instance" } | { kind: "workspace"; id: string } | { kind: "project"; id: string };

export interface ChallengeProvider {
  url: string;
  siteKey: string;
  /** Write only: empty keeps the stored one. */
  secret?: string;
  resourceId?: string;
}

export interface ProviderBinding extends ChallengeProvider {
  scope: { kind: "instance" | "workspace" | "project"; id?: string };
  hasSecret: boolean;
  updatedAt?: string;
}

export interface ProviderView {
  bound: ProviderBinding | null;
  effective: ProviderBinding | null;
  unreachable: boolean;
  canManage: boolean;
}

export interface BotPreset {
  id: string;
  name: string;
  description: string;
  userAgents: string[];
  block: boolean;
  rule: Rule;
}

export interface FirewallPresets {
  botsVersion: string;
  bots: BotPreset[];
  geoip: boolean;
  geoipHint?: string;
  bodyMax: number;
}

export interface GeoIPDatabase {
  id: "country" | "asn";
  name: string;
  description: string;
  file: string;
  approxBytes: number;
  state: "missing" | "downloading" | "installed" | "update" | "failed";
  done?: number;
  total?: number;
  version?: string;
  latest?: string;
  type?: string;
  built?: string;
  size?: number;
  path: string;
  problem?: { what: string; why?: string; fix?: string };
}

export interface GeoIPFile {
  setting: string;
  path: string;
  loaded: boolean;
  type?: string;
  built?: string;
  size?: number;
  error?: string;
}

export interface GeoIPStatus {
  files: GeoIPFile[];
  databases: GeoIPDatabase[];
  using: string;
  ready: boolean;
  problem?: string;
  autoUpdate: boolean;
  attribution: { text: string; url: string; license: string; licenseUrl: string };
}

export interface GateApi {
  provider(s: ProviderScope): Promise<ProviderView>;
  setProvider(s: ProviderScope, p: ChallengeProvider): Promise<ProviderView>;
  unlinkProvider(s: ProviderScope): Promise<ProviderView>;
  testProvider(p: ChallengeProvider, at?: { project?: string; workspace?: string }): Promise<{ ok: boolean; message: string }>;
  rotateKeys(projectId: string): Promise<{ keyId: string }>;
  presets(projectId?: string): Promise<FirewallPresets>;
  geoip(): Promise<GeoIPStatus>;
  download(id: string): Promise<GeoIPStatus>;
  downloadAll(): Promise<GeoIPStatus>;
  removeDb(id: string): Promise<GeoIPStatus>;
  check(id: string): Promise<GeoIPStatus>;
}

const enc = encodeURIComponent;
const scopePath = (s: ProviderScope) => (s.kind === "instance" ? "/v1/instance" : `/v1/${s.kind}s/${enc(s.id)}`) + "/challenge-provider";

const live: GateApi = {
  provider: (s) => call("GET", scopePath(s)),
  setProvider: (s, p) => call("PUT", scopePath(s), p),
  unlinkProvider: (s) => call("DELETE", scopePath(s) + "?confirm=true"),
  testProvider: (p, at) => call("POST", "/v1/challenge-provider/test", { ...p, ...at }),
  rotateKeys: (pid) => call("POST", `/v1/projects/${enc(pid)}/gate/rotate-keys`, { confirm: true }),
  presets: (pid) => call("GET", `/v1/router/firewall-presets${pid ? `?project=${enc(pid)}` : ""}`),
  geoip: () => call("GET", "/v1/geoip/status"),
  download: (id) => call("POST", `/v1/geoip/databases/${enc(id)}/download`),
  downloadAll: () => call("POST", "/v1/geoip/download-all"),
  removeDb: (id) => call("DELETE", `/v1/geoip/databases/${enc(id)}?confirm=true`),
  check: (id) => call("POST", `/v1/geoip/databases/${enc(id)}/check`),
};

// ---- mock ----

function mockGate(): GateApi {
  const attribution = { text: "IP Geolocation by DB-IP", url: "https://db-ip.com", license: "CC BY 4.0", licenseUrl: "https://creativecommons.org/licenses/by/4.0/" };
  const dbs: GeoIPDatabase[] = [
    { id: "country", name: "Country", description: "Country conditions and analytics' countries.", file: "dbip-country-lite.mmdb", approxBytes: 8 << 20, state: "missing", path: "/var/lib/kild/geoip/dbip-country-lite.mmdb" },
    { id: "asn", name: "Network (ASN)", description: "Analytics' counting filters by network.", file: "dbip-asn-lite.mmdb", approxBytes: 9 << 20, state: "missing", path: "/var/lib/kild/geoip/dbip-asn-lite.mmdb" },
  ];
  let provider: ProviderBinding | null = null;
  const status = (): GeoIPStatus => {
    const c = dbs[0]!;
    const ready = c.state === "installed" || c.state === "update";
    return { files: [], databases: dbs.map((d) => ({ ...d })), using: ready ? c.path : "", ready, problem: ready ? undefined : "no GeoIP database is set up", autoUpdate: false, attribution };
  };
  const run = (d: GeoIPDatabase) => {
    Object.assign(d, { state: "downloading", done: 0, total: d.approxBytes, problem: undefined });
    const tick = setInterval(() => {
      d.done = Math.min(d.total!, (d.done ?? 0) + d.total! / 12);
      if (d.done >= d.total!) {
        clearInterval(tick);
        Object.assign(d, { state: "installed", version: new Date().toISOString().slice(0, 7), size: d.approxBytes * 3, built: new Date().toISOString(), type: `DBIP-${d.name}-Lite` });
      }
    }, 250);
  };
  const view = (): ProviderView => ({ bound: provider, effective: provider, unreachable: false, canManage: true });
  return {
    provider: async () => view(),
    setProvider: async (s, p) => {
      provider = { ...p, secret: undefined, scope: s.kind === "instance" ? { kind: "instance" } : { kind: s.kind, id: s.id }, hasSecret: true, updatedAt: new Date().toISOString() };
      return view();
    },
    unlinkProvider: async () => ((provider = null), view()),
    testProvider: async (p) => (p.url.includes("cap") ? { ok: true, message: "Cap answered and accepts this site key and secret." } : { ok: false, message: `the Cap provider at ${p.url} could not be reached` }),
    rotateKeys: async () => ({ keyId: Math.random().toString(16).slice(2, 10) }),
    presets: async () => ({
      botsVersion: "2026-12",
      geoip: status().ready,
      geoipHint: status().problem,
      bodyMax: 0,
      bots: [
        { id: "ai-crawlers", name: "AI crawlers", description: "Bots that collect pages to train AI models.", userAgents: ["GPTBot", "CCBot"], block: true, rule: { id: "kild-block-ai-crawlers", name: "Block AI crawlers", when: { field: "user_agent", op: "regex", value: "(?i)(GPTBot|CCBot)" }, then: { type: "block", status: 403 } } },
        { id: "scanners", name: "Vulnerability scanners", description: "Tools that probe for weak spots.", userAgents: ["sqlmap", "nikto"], block: true, rule: { id: "kild-block-scanners", name: "Block scanners", when: { field: "user_agent", op: "regex", value: "(?i)(sqlmap|nikto)" }, then: { type: "block", status: 403 } } },
      ],
    }),
    geoip: async () => status(),
    download: async (id) => (run(dbs.find((d) => d.id === id)!), status()),
    downloadAll: async () => (dbs.filter((d) => d.state !== "installed" && d.state !== "downloading").forEach(run), status()),
    removeDb: async (id) => (Object.assign(dbs.find((d) => d.id === id)!, { state: "missing", version: undefined, size: undefined }), status()),
    check: async () => status(),
  };
}

// ---- pick the backend ----

let override: GateApi | null = null;
let mock: GateApi | null = null;
const backend = (): GateApi => override ?? (bootMode() === "mock" ? (mock ??= mockGate()) : live);

/** Tests: replace the backend. */
export function setGateApi(a: GateApi | null) {
  override = a;
}

export const gateApi = new Proxy({} as GateApi, {
  get:
    (_, k: keyof GateApi) =>
    (...args: unknown[]) =>
      (backend()[k] as (...a: unknown[]) => unknown)(...args),
}) as GateApi;

export const geoipKey = ["geoip.status"] as const;
export const providerKey = (s: ProviderScope) => ["challenge.provider", s.kind, s.kind === "instance" ? "" : s.id] as const;
