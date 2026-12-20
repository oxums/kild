// Pure helpers of the DNS providers UI (D201): the three steps of adding a
// domain, record names and zone-file lines, providers grouped with their
// zones, and the zones two providers hold. No React, so they are unit tested.
import type { DnsDomainStatus, DnsInstanceError, DnsRec, DnsZoneInfo } from "@/gen/api/types.gen";

export type StepKey = "created" | "visible" | "certificate";
export interface Step {
  key: StepKey;
  label: string;
  done: boolean;
  /** The step being waited on now: the first one not done. */
  active: boolean;
  note?: string;
}

const STEP_LABEL: Record<StepKey, string> = { created: "Records created", visible: "Visible in public DNS", certificate: "Certificate issued" };

/** The three live steps after Kild writes a domain's records, in order. */
export function stepsOf(s: Pick<DnsDomainStatus, "created" | "visible" | "certificate" | "visibleNote">): Step[] {
  const keys: StepKey[] = ["created", "visible", "certificate"];
  const first = keys.find((k) => !s[k]);
  return keys.map((key) => ({
    key,
    label: STEP_LABEL[key],
    done: !!s[key],
    active: key === first,
    note: key === "visible" && s.created && !s.visible && s.visibleNote ? s.visibleNote : undefined,
  }));
}

export const allDone = (s: Pick<DnsDomainStatus, "created" | "visible" | "certificate">) => s.created && s.visible && s.certificate;

/** True while the domain row should keep asking: Kild writes the records itself and not every step is done yet. */
export function shouldPoll(s: DnsDomainStatus | undefined): boolean {
  if (!s) return false;
  if (s.mode === "none") return false;
  if (s.mode === "manual") return !s.visible;
  return !allDone(s);
}

/** A record name as a full domain: relative names (@ the apex) join the zone; fallback records are absolute already. */
export function absName(name: string, zone?: string): string {
  const n = name.replace(/\.$/, "");
  if (!zone) return n;
  if (n === "@" || n === "") return zone;
  if (n === zone || n.endsWith(`.${zone}`)) return n;
  return `${n}.${zone}`;
}

// Types whose value ends in a host name, which a zone file writes fully qualified (trailing dot).
const HOST_VALUE = new Set(["CNAME", "ALIAS", "ANAME", "NS", "PTR", "MX", "SRV"]);

/** The record as one RFC 1035 zone-file line: `name. ttl IN TYPE value`, ready to paste into a zone or BIND import. */
export function zoneLine(r: DnsRec, zone?: string): string {
  const type = r.type.toUpperCase();
  let data = r.data.trim();
  if (HOST_VALUE.has(type) && data && !data.endsWith(".")) data += ".";
  if (type === "TXT" && !data.startsWith('"')) data = `"${data.replace(/"/g, '\\"')}"`;
  return [`${absName(r.name, zone)}.`, ...(r.ttl ? [String(r.ttl)] : []), "IN", type, data].join("\t");
}

/** The record people copy first: the first address record Kild writes, else the first fallback one. */
export function primaryRecord(s: Pick<DnsDomainStatus, "records" | "fallback" | "mode" | "zone">): { rec: DnsRec; zone?: string } | null {
  const own = s.mode === "auto" ? s.records?.find((r) => !isMarker(r)) : undefined;
  if (own) return { rec: own, zone: s.zone?.zone };
  const fb = s.fallback?.[0];
  return fb ? { rec: fb } : null;
}

/** The ownership marker Kild writes beside a domain's records (the _kild TXT record, last in the list). */
export const isMarker = (r: DnsRec) => r.type.toUpperCase() === "TXT" && /(^|\.)_kild(\.|$)/.test(r.name);

export interface ProviderZone {
  zone: string;
  /** Other provider instances that hold the same zone: Kild writes nothing there until one is picked. */
  others: DnsZoneInfo[];
}
export interface ProviderGroup {
  instance: string;
  name: string;
  component: string;
  zones: ProviderZone[];
  /** Listing its zones failed: what, why and the fix. */
  error?: string;
}

/** Zone name → the provider instances that hold it, for zones more than one holds. */
export function ambiguousZones(zones: DnsZoneInfo[]): Map<string, DnsZoneInfo[]> {
  const by = new Map<string, DnsZoneInfo[]>();
  for (const z of zones) by.set(z.zone, [...(by.get(z.zone) ?? []), z]);
  for (const [k, v] of by) if (new Set(v.map((x) => x.instance)).size < 2) by.delete(k);
  return by;
}

/**
 * The providers in the order they come, each with its zones (sorted) and its
 * error; instances (every dns/* component, also those with no zone yet) add
 * the providers that answered nothing.
 */
export function groupZones(zones: DnsZoneInfo[], errors: DnsInstanceError[] = [], instances: { id: string; name: string; component: string }[] = []): ProviderGroup[] {
  const amb = ambiguousZones(zones);
  const out = new Map<string, ProviderGroup>();
  const at = (instance: string, name: string, component: string) => {
    let g = out.get(instance);
    if (!g) out.set(instance, (g = { instance, name, component, zones: [] }));
    return g;
  };
  for (const i of instances) at(i.id, i.name, i.component);
  for (const z of zones) {
    const g = at(z.instance, z.instanceName, z.component);
    if (!g.zones.some((x) => x.zone === z.zone)) g.zones.push({ zone: z.zone, others: (amb.get(z.zone) ?? []).filter((o) => o.instance !== z.instance) });
  }
  for (const e of errors) at(e.instance, e.instanceName, e.component).error = e.error;
  for (const g of out.values()) g.zones.sort((a, b) => a.zone.localeCompare(b.zone));
  return [...out.values()];
}

const PROVIDER: Record<string, { label: string; permission: string }> = {
  "dns/cloudflare": { label: "Cloudflare", permission: "Zone, DNS, Edit on the zones Kild may write" },
  "dns/route53": { label: "Route 53", permission: "route53:ListHostedZones, ListResourceRecordSets, ChangeResourceRecordSets" },
  "dns/hetzner": { label: "Hetzner DNS", permission: "a Read & Write API token of the project that holds the zones" },
  "dns/digitalocean": { label: "DigitalOcean", permission: "domain:read, domain:create, domain:update, domain:delete" },
  "dns/rfc2136": { label: "RFC 2136", permission: "a TSIG key the server's update-policy allows for the zone" },
  "dns/fake": { label: "Fake (testing)", permission: "nothing: it keeps records in memory" },
};

/** The providers Connect a provider offers, in that order. */
export const PROVIDERS = Object.entries(PROVIDER)
  .filter(([id]) => id !== "dns/fake")
  .map(([id, p]) => ({ id, label: p.label }));

export const providerLabel = (component: string) => PROVIDER[component]?.label ?? component;

/** The least permission that is enough: the provider's own words (its capabilities) when it says, else the known one per component. */
export function permissionOf(component: string, capabilities?: Record<string, unknown>): string | undefined {
  const own = capabilities?.permissions;
  return typeof own === "string" && own.trim() ? own.trim() : PROVIDER[component]?.permission;
}

export type DriftState = "conflict" | "drift" | "orphan" | "pending" | "created";
export const DRIFT_WORD: Record<DriftState, string> = {
  conflict: "In the way",
  drift: "Changed by hand",
  orphan: "Waiting to delete",
  pending: "Pending",
  created: "Created",
};
