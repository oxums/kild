// Pure helpers of publishing (D126): which publisher a host belongs to, the
// same label under another base, the Tailscale certificate budget in plain
// words, the DNS record a publisher needs, and what a check list asks of the UI.
import { parseScope } from "@/settings/links";
import type { PublishChain, PublishCheck, PublisherView, PublishingView } from "./api";

export type PublisherKind = PublisherView["kind"];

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
  if (p.kind === "cf")
    return o.tunnelId ? { text: `*.${p.base} CNAME ${o.tunnelId}.cfargotunnel.com (proxied)` } : { why: "Kild makes this record itself; the tunnel's id isn't known here yet." };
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
