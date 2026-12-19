// Pure helpers of publishing (D126): which publisher a host belongs to, the
// same label under another base, the Tailscale certificate budget in plain
// words, the DNS record a publisher needs, and what a check list asks of the UI.
import { parseScope } from "@/settings/links";
import type { PublishChain, PublishCheck, PublisherView, PublishingView } from "./api";

export type PublisherKind = PublisherView["kind"];

/** The tunnel leg as cloudflared reports it (D168), in one line: "4 connections · ams01, fra06 · QUIC · RTT 23 ms · 0 lost". */
export function tunnelLine(t: NonNullable<PublisherView["tunnel"]>): string {
  const parts = [`${t.connections} ${t.connections === 1 ? "connection" : "connections"}`];
  if (t.locations?.length) parts.push(t.locations.join(", "));
  if (t.protocol) parts.push(t.protocol === "quic" ? "QUIC" : t.protocol === "http2" ? "HTTP/2" : t.protocol);
  if (t.rttMs) parts.push(`RTT ${Math.round(t.rttMs)} ms`);
  if (t.protocol === "quic") parts.push(`${t.lostPackets} lost`);
  return parts.join(" · ");
}

export const KIND_LABEL: Record<PublisherKind, string> = { router: "Router", cf: "Cloudflare Tunnel", ts: "Tailscale" };
/** What each publisher does, for tooltips. */
export const KIND_TIP: Record<PublisherKind, string> = {
  router: "Served by this server's router, with its own certificates. Names need DNS pointing here.",
  cf: "Through Cloudflare Tunnel: Cloudflare serves the name and its certificate; no port open on this host.",
  ts: "On your tailnet, each name a Tailscale Service: only devices your tailnet lets in reach it.",
};

/** ?scope=workspace:<id> → the query GET /v1/publishing resolves the defaults at. */
export function chainOf(scope: string | undefined): PublishChain {
  const s = parseScope(scope);
  if (!s?.id) return {};
  return s.scope === "workspace" ? { workspaceId: s.id } : s.scope === "project" ? { projectId: s.id } : s.scope === "environment" ? { environmentId: s.id } : {};
}

export const publisherOf = (v: PublishingView | undefined, via: string | undefined) => v?.publishers?.find((p) => p.via === via);

/** The publisher a host was made under: its base is everything after the host's first label (longest base wins). */
export function publisherForHost(publishers: readonly PublisherView[] | null | undefined, host: string): PublisherView | undefined {
  const rest = host.slice(host.indexOf(".") + 1).toLowerCase();
  return (publishers ?? []).filter((p) => p.base && rest === p.base.toLowerCase()).sort((a, b) => b.base.length - a.base.length)[0];
}

/** A host as Kild compares names: lower case, no spaces, no trailing dot (core/deploy.CanonHost). */
export const canonHost = (h: string) => h.trim().toLowerCase().replace(/\.$/, "");
const LABEL_RE = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/**
 * The publisher whose wildcard already answers host (D153, core/deploy.WildcardCover): exactly one label under its base,
 * since a wildcard certificate covers one label only (RFC 6125 §6.4.3) and * never matches the apex (RFC 4592).
 * When several share the base, an enabled exposure wins over the router, as the server routes it.
 */
export function wildcardCover(publishers: readonly PublisherView[] | null | undefined, host: string): PublisherView | undefined {
  const h = canonHost(host);
  const dot = h.indexOf(".");
  if (dot < 0 || !LABEL_RE.test(h.slice(0, dot))) return undefined;
  const rest = h.slice(dot + 1);
  const on = (publishers ?? []).filter((p) => p.base && canonHost(p.base) === rest);
  return on.find((p) => p.kind !== "router" && p.enabled) ?? on.find((p) => p.kind === "router");
}

/** Why host is not covered although it sits under a publisher's base: the apex, or more than one level deep (core/deploy.CoverNote). */
export function coverNote(publishers: readonly PublisherView[] | null | undefined, host: string): string | undefined {
  const h = canonHost(host);
  for (const p of publishers ?? []) {
    const b = canonHost(p.base ?? "");
    if (!b) continue;
    if (h === b) return `${h} is the wildcard's own apex: *.${b} doesn't cover it, so it needs its own DNS record.`;
    const head = h.endsWith(`.${b}`) ? h.slice(0, -b.length - 1) : "";
    if (head.includes(".")) return `${h} is more than one level under *.${b}: a wildcard certificate covers one level only, so it needs its own DNS record. ${head.replaceAll(".", "-")}.${b} would be served at once.`;
  }
  return undefined;
}

/** The publisher of a generated domain or port: its via when known, else the one whose base holds the host. */
export const publisherOfEntry = (publishers: readonly PublisherView[] | null | undefined, host: string, via?: string) =>
  (via ? publishers?.find((p) => p.via === via) : undefined) ?? publisherForHost(publishers, host);

/** web-ab12.kild.localhost → web-ab12.<base> (the same first label). */
export const relabel = (host: string, base: string) => `${host.split(".")[0]}.${base}`;

/** "in 3 days", "in 5 hours", "in a minute": how long until at. */
export function untilWords(at: Date, now = new Date()): string {
  const ms = at.getTime() - now.getTime();
  if (ms <= 60_000) return "in a minute";
  const h = ms / 3_600_000;
  if (h < 1) return `in ${Math.ceil(ms / 60_000)} minutes`;
  if (h < 36) return `in ${Math.round(h)} ${Math.round(h) === 1 ? "hour" : "hours"}`;
  return `in ${Math.round(h / 24)} days`;
}

/** The Tailscale certificate budget (Let's Encrypt: 50 new certificates a week per tailnet) as a line and a tone. */
export function budgetOf(p: Pick<PublisherView, "certificatesWeek" | "certificateLimit" | "nextCertificateAt">, now = new Date()): { used: number; limit: number; frac: number; text: string; tone: "ok" | "warn" | "full" } | undefined {
  const limit = p.certificateLimit ?? 0;
  if (!limit) return undefined;
  const used = p.certificatesWeek ?? 0;
  const frac = Math.min(1, used / limit);
  const left = Math.max(0, limit - used);
  const next = p.nextCertificateAt ? new Date(p.nextCertificateAt) : undefined;
  const when = next ? `${untilWords(next, now)} (${next.toLocaleDateString(undefined, { weekday: "short", hour: "numeric", minute: "2-digit" })})` : undefined;
  const text =
    left === 0
      ? `All ${limit} certificates of this week are used: new names wait for the next free slot${when ? `, ${when}` : ""}.`
      : `${used} of ${limit} new certificates this week; ${left} left.${frac >= 0.8 && when ? ` The next slot frees ${when}.` : ""}`;
  return { used, limit, frac, text, tone: left === 0 ? "full" : frac >= 0.8 ? "warn" : "ok" };
}

/** The DNS record a publisher needs, to copy: the tunnel's * CNAME, or the router's wildcard A record. */
export function dnsRecordOf(p: PublisherView | undefined, o: { tunnelId?: string; serverAddress?: string } = {}): { text: string } | { why: string } {
  if (!p?.base) return { why: p?.why || "It makes no names yet, so it needs no record." };
  if (p.kind === "cf") {
    const target = p.recordTarget || (o.tunnelId ? `${o.tunnelId}.cfargotunnel.com` : "");
    if (target) return { text: `*.${p.base} CNAME ${target} (proxied)` };
    return { why: p.dnsFree ? "The tunnel isn't made yet: once it is, its record shows here." : "Kild makes this record itself; the tunnel's id isn't known here yet." };
  }
  if (p.kind === "ts") return { why: "Tailscale names need no DNS record: MagicDNS answers them on the tailnet." };
  if (p.base === "localhost" || p.base.endsWith(".localhost")) return { why: "*.localhost names reach this machine in browsers without any record." };
  return { text: `*.${p.base} A ${o.serverAddress || "<this server's public IP>"}` };
}

/** The check of a * DNS record Kild didn't make, when there is one to replace. */
export const foreignRecord = (checks: readonly PublishCheck[]) => checks.find((c) => c.id === "wildcard_record" && (c.state === "warn" || c.state === "error"));

/** "I have a certificate" is offered only when Kild can't tell (the token can't read certificate packs). */
export function certificateUnknown(checks: readonly PublishCheck[], p?: PublisherView): boolean {
  const c = checks.find((x) => x.id === "certificate");
  if (c) return c.state === "skipped" || (c.state === "warn" && !/missing|no certificate/i.test(c.what));
  return p?.certificate === "unknown" || p?.certificate === "override";
}

/** Error first, then warnings, keeping the server's order within each. */
export const failedFirst = (checks: readonly PublishCheck[]) => {
  const rank = { error: 0, warn: 1, ok: 2, skipped: 3 } as const;
  return checks.map((c, i) => ({ c, i })).sort((a, b) => rank[a.c.state] - rank[b.c.state] || a.i - b.i).map((x) => x.c);
};

/** "*.apps.example.com" → "apps.example.com"; "" stays "". */
export const wildcardBase = (w: string | undefined) => (w ?? "").trim().toLowerCase().replace(/^\*\./, "").replace(/\.$/, "");

/** Whether a wildcard base is a name under the zone (apps.example.com under example.com, or the zone itself). */
export function wildcardError(base: string, zone?: string): string | null {
  if (!base) return "Type the names' base, like apps.example.com";
  if (!/^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/.test(base)) return "Use a name like apps.example.com (letters, digits, “-”, dots)";
  if (zone && base !== zone && !base.endsWith(`.${zone}`)) return `It must be ${zone} or a name under it`;
  return null;
}

/** The * record a DNS-free tunnel (D137) needs, field by field as Cloudflare's "Add record" form asks: the name relative to the zone. */
export function wildcardRecordFields(p: Pick<PublisherView, "base" | "recordTarget"> | undefined, zone?: string): { type: "CNAME"; name: string; fullName: string; target: string; text: string } | undefined {
  if (!p?.base || !p.recordTarget) return undefined;
  const fullName = `*.${p.base}`;
  const name = zone && p.base === zone ? "*" : zone && p.base.endsWith(`.${zone}`) ? `*.${p.base.slice(0, -zone.length - 1)}` : fullName;
  return { type: "CNAME", name, fullName, target: p.recordTarget, text: `${fullName} CNAME ${p.recordTarget} (proxied)` };
}

/** How the * record a DNS-free tunnel checks looks, in a word and a tone. */
export const RECORD_STATE: Record<"ok" | "missing" | "wrong" | "unknown", { label: string; tone: "ok" | "bad" | "warn"; tip: string }> = {
  ok: { label: "Verified", tone: "ok", tip: "Cloudflare has this record, proxied, pointing at the tunnel." },
  missing: { label: "Not found", tone: "bad", tip: "Cloudflare has no record at this name yet: names under it don't reach the tunnel." },
  wrong: { label: "Points elsewhere", tone: "bad", tip: "A record is there, but it isn't a proxied CNAME to the tunnel." },
  unknown: { label: "Unverified", tone: "warn", tip: "The token can't read the zone's DNS, so Kild can't look. Names are published as long as the record is there." },
};

/** Whether host is exactly one label under base (what a * record at base serves). */
export const underWildcard = (host: string, base: string) => {
  const h = host.toLowerCase();
  const b = base.toLowerCase();
  return !!b && h.endsWith(`.${b}`) && !!h.slice(0, -b.length - 1) && !/[.*]/.test(h.slice(0, -b.length - 1));
};

/** The same first label under base: app.example.com → app.apps.example.com. */
export const suggestUnder = (host: string, base: string) => `${host.split(".")[0]?.replace(/\*/g, "") || "app"}.${base}`;

/** Why a DNS-free tunnel (D137) can't publish host, or null: it publishes only names one label under its wildcard. */
export function dnsFreeHostError(host: string, x: { name: string; wildcard?: string }): string | null {
  const base = wildcardBase(x.wildcard);
  if (!base) return `${x.name} is DNS-free but has no wildcard yet: set one in Settings › Networking › Publishing.`;
  if (underWildcard(host, base)) return null;
  return `${x.name} is DNS-free: Kild makes no DNS records there, so it publishes only names one label under *.${base} (the record you made), like ${suggestUnder(host, base)}. Or turn DNS-free off in Settings › Networking › Publishing.`;
}
