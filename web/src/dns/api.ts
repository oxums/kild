// DNS providers REST seam (core/api/ops_dns.go, core/dns, D201). Same
// transport as access and envs: session cookie, Idempotency-Key on POST,
// problems as ApiError with the server's what / why / fix. Types come from the
// generated client (web/src/gen/api). No live events: the domain row polls
// plan while a step is open. Mock (?mock=1): src/mock/dns.ts, loaded on first use.
import { bootMode } from "@/app/boot";
import { queryClient } from "@/app/queryClient";
import { enc, get, send } from "@/envs/api";
import type { DnsDomainStatus, DnsInstanceError, DnsManaged, DnsRec, DnsZoneInfo, DnsZoneRecord } from "@/gen/api/types.gen";

export type { DnsDomainStatus, DnsInstanceError, DnsRec, DnsZoneInfo, DnsZoneRecord };

/** A drift list row: core/dns marks deletions still to do as state orphan, which the generated enum leaves out. */
export type DnsDriftItem = Omit<DnsManaged, "state"> & { state: DnsManaged["state"] | "orphan" };
export interface DnsZones {
  zones: DnsZoneInfo[];
  errors: DnsInstanceError[];
}
export interface DnsRecords {
  zone: DnsZoneInfo | null;
  records: DnsZoneRecord[];
}
export interface PlanInput {
  /** For a domain not applied yet: the environment it is being added in. */
  environmentId?: string;
  /** For a domain not applied yet: the generated domain it will point at. */
  target?: string;
  /** Also check public DNS and the certificate. */
  probe?: boolean;
}

export interface DnsApi {
  zones(fresh?: boolean): Promise<DnsZones>;
  setProvider(zone: string, instance: string): Promise<void>;
  records(domain: string): Promise<DnsRecords>;
  drift(): Promise<DnsDriftItem[]>;
  plan(host: string, input?: PlanInput): Promise<DnsDomainStatus>;
  apply(host: string): Promise<DnsDomainStatus>;
  repair(host: string): Promise<DnsDomainStatus>;
  manual(host: string): Promise<DnsDomainStatus>;
}

export const dnsKey = {
  all: ["dns"] as const,
  zones: ["dns", "zones"] as const,
  records: (domain: string) => ["dns", "records", domain] as const,
  drift: ["dns", "drift"] as const,
  plan: (host: string, target = "") => ["dns", "plan", host, target] as const,
};

const live: DnsApi = {
  zones: async (fresh) => {
    const r = await get<{ zones: DnsZoneInfo[] | null; errors: DnsInstanceError[] | null }>(`/v1/dns/zones${fresh ? "?fresh=true" : ""}`);
    return { zones: r.zones ?? [], errors: r.errors ?? [] };
  },
  setProvider: (zone, instance) => send<void>("PUT", `/v1/dns/zones/${enc(zone)}/provider`, { instance }),
  records: async (domain) => {
    const r = await get<{ zone: DnsZoneInfo | null; records: DnsZoneRecord[] | null }>(`/v1/dns/records?domain=${enc(domain)}`);
    return { zone: r.zone, records: r.records ?? [] };
  },
  drift: async () => (await get<{ items: DnsDriftItem[] | null }>("/v1/dns/drift")).items ?? [],
  plan: (host, input = {}) => send<DnsDomainStatus>("POST", `/v1/domains/${enc(host)}/dns/plan`, input),
  apply: (host) => send<DnsDomainStatus>("POST", `/v1/domains/${enc(host)}/dns/apply`, {}),
  repair: (host) => send<DnsDomainStatus>("POST", `/v1/domains/${enc(host)}/dns/repair`, {}),
  manual: (host) => send<DnsDomainStatus>("POST", `/v1/domains/${enc(host)}/dns/manual`, {}),
};

let override: DnsApi | null = null;
let mock: Promise<DnsApi> | null = null;
const backend = (): Promise<DnsApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/dns").then((m) => m.mockDns())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setDnsApi(a: DnsApi | null) {
  override = a;
}

export const dnsApi = new Proxy({} as DnsApi, {
  get: (_, k: keyof DnsApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as DnsApi;

/** After a write: every DNS view asks again (zones, records, drift and the domain rows' plans). */
export const refreshDns = () => queryClient.invalidateQueries({ queryKey: dnsKey.all });

// "Create the records for me" turned off before the domain is applied: the
// server only knows applied domains, so the choice waits here (this browser)
// and the domain row sends it once the domain is live.
const INTENT = "kild.dns.manual-intent";
function readIntent(): string[] {
  try {
    const v = JSON.parse(localStorage.getItem(INTENT) ?? "[]") as unknown;
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}
export const hasManualIntent = (host: string) => readIntent().includes(host);
export function setManualIntent(host: string, on: boolean) {
  const rest = readIntent().filter((h) => h !== host);
  try {
    localStorage.setItem(INTENT, JSON.stringify(on ? [...rest, host] : rest));
  } catch {
    // storage blocked: the switch still shows the choice for this visit
  }
}
