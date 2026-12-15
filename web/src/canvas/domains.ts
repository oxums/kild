// A service card's public addresses (D75): the web domains of the applied
// configuration (Resource.appliedDomains, never staged edits), generated
// first, then custom. Older servers send none: the legacy `url` stands in.
import type { AppliedDomain, PublicDomain, Resource } from "@/api/types";

export interface CardLink {
  host: string;
  url: string;
  kind?: AppliedDomain["kind"];
}

/** `https://<host>`; a wildcard custom domain opens its bare domain, as Settings › Networking does. */
export const webUrl = (host: string) => `https://${host.replace(/^\*\./, "")}`;

/** Opens a service's address in a new tab, with no opener or referrer. */
export const openUrl = (url: string) => void window.open(url, "_blank", "noopener,noreferrer");

/** The links a card shows, in order: the first is the card's own, the rest sit behind +N. */
export function cardLinks(r: Pick<Resource, "appliedDomains" | "url"> | undefined): CardLink[] {
  if (r?.appliedDomains?.length) return r.appliedDomains.map((d) => ({ host: d.host, url: webUrl(d.host), kind: d.kind }));
  return r?.url ? [{ host: r.url.replace(/^https?:\/\//, "").replace(/\/$/, ""), url: r.url }] : [];
}

/** A config's web domains as the server derives appliedDomains (core/api appliedDomains); the mock uses it. */
export function appliedDomainsOf(domains: unknown): AppliedDomain[] {
  const list = Array.isArray(domains) ? (domains as PublicDomain[]) : [];
  const seen = new Set<string>();
  const out: AppliedDomain[] = [];
  for (const kind of ["generated", "custom"] as const)
    for (const d of list)
      if (d?.kind === kind && d.host && !seen.has(d.host)) {
        seen.add(d.host);
        out.push({ kind, host: d.host });
      }
  return out;
}

