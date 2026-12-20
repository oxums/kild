// Mock DNS providers (?mock=1, D201): a fake provider holding example.com and
// example.org, a second one that also holds example.org (so that zone needs a
// pick), and a third whose zones can't be listed. Domains whose zone is held
// go through the three steps on a clock (records after a moment, public DNS,
// then the certificate); shop.example.com is changed by hand (drift),
// api.example.com has a record in the way (conflict). Mirrors core/dns closely
// enough for the UI to reach every branch.
import { ApiError } from "@/api/api";
import type { DnsApi, DnsDriftItem, DnsZoneInfo, DnsZoneRecord, PlanInput } from "@/dns/api";
import type { DnsDomainStatus, DnsRec } from "@/gen/api/types.gen";
import { getSetting } from "@/settings/store";

const FAKE = { instance: "cmp_dns_fake", instanceName: "Fake DNS", component: "dns/fake" };
const CF = { instance: "cmp_dns_cf", instanceName: "Cloudflare (staging)", component: "dns/cloudflare" };
const R53 = { instance: "cmp_dns_r53", instanceName: "Route 53", component: "dns/route53" };
const TARGET = "app.kild.example";

/** Milliseconds from the first plan to each step, so the steps tick in the demo. */
export const MOCK_STEPS = { created: 1500, visible: 4000, certificate: 7000 };

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function lag() {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  await sleep(lo + Math.random() * Math.max(0, hi - lo));
}

const canon = (h: string) => h.trim().toLowerCase().replace(/\.$/, "");
const rel = (host: string, zone: string) => (host === zone ? "@" : host.slice(0, -zone.length - 1));

export function mockDns(now: () => number = Date.now): DnsApi {
  const zones: DnsZoneInfo[] = [
    { ...FAKE, zone: "example.com" },
    { ...FAKE, zone: "example.org" },
    { ...CF, zone: "example.org" },
  ];
  const picked = new Map<string, string>(); // zone → instance
  const manual = new Set<string>();
  const started = new Map<string, number>(); // host → when Kild started writing
  const targets = new Map<string, string>();
  const zoneRecs = new Map<string, DnsZoneRecord[]>([
    [
      "example.com",
      [
        { name: "@", type: "A", data: "203.0.113.10", ttl: 3600, managed: false },
        { name: "@", type: "MX", data: "10 mail.example.com", ttl: 3600, managed: false },
        { name: "@", type: "TXT", data: '"v=spf1 include:_spf.example.com ~all"', ttl: 3600, managed: false },
        { name: "@", type: "CAA", data: '0 issue "letsencrypt.org"', ttl: 3600, managed: false },
        { name: "www", type: "CNAME", data: "example.com", ttl: 3600, managed: false },
        { name: "api", type: "A", data: "198.51.100.20", ttl: 300, managed: false },
        { name: "shop", type: "A", data: "198.51.100.7", ttl: 300, managed: false },
        { name: "_kild.shop", type: "TXT", data: '"kild-owner=demo"', ttl: 300, managed: true, host: "shop.example.com" },
      ],
    ],
    ["example.org", [{ name: "@", type: "A", data: "203.0.113.30", ttl: 3600, managed: false }]],
  ]);
  const at = new Date(now() - 3_600_000).toISOString();
  const drift = new Map<string, DnsDriftItem>([
    [
      "shop.example.com",
      {
        host: "shop.example.com",
        zone: "example.com",
        instance: FAKE.instance,
        name: "shop",
        state: "drift",
        owned: true,
        at,
        projectId: "prj_demo",
        environmentId: "env_prod",
        resourceId: "res_web",
        records: [{ name: "shop", type: "CNAME", data: TARGET, ttl: 300 }],
        found: [{ name: "shop", type: "A", data: "198.51.100.7", ttl: 300 }],
        message:
          "shop.example.com was changed by hand at Fake DNS: it is A 198.51.100.7, Kild wrote CNAME app.kild.example. Repair puts Kild's record back (kild dns repair shop.example.com), or manage it by hand: kild dns manual shop.example.com.",
      },
    ],
    [
      "api.example.com",
      {
        host: "api.example.com",
        zone: "example.com",
        instance: FAKE.instance,
        name: "api",
        state: "conflict",
        owned: false,
        at,
        projectId: "prj_demo",
        environmentId: "env_prod",
        resourceId: "res_api",
        records: [{ name: "api", type: "CNAME", data: TARGET, ttl: 300 }],
        found: [{ name: "api", type: "A", data: "198.51.100.20", ttl: 300 }],
        message:
          "A record Kild did not create is in the way: api.example.com A 198.51.100.20. Kild never changes records it did not make. Delete it at your DNS provider (or in Settings › Domains and DNS) and Kild creates CNAME api → app.kild.example at the next check; or keep it and manage this domain's records by hand: kild dns manual api.example.com.",
      },
    ],
    [
      "old.example.com",
      { host: "old.example.com", zone: "example.com", instance: FAKE.instance, name: "old", state: "orphan", owned: true, at, records: [{ name: "old", type: "CNAME", data: TARGET, ttl: 300 }], message: "The domain was removed; Kild deletes its record once Fake DNS answers again." },
    ],
  ]);

  const holders = (host: string) => {
    let best: DnsZoneInfo[] = [];
    for (const z of zones) {
      if (host !== z.zone && !host.endsWith(`.${z.zone}`)) continue;
      if (!best.length || z.zone.length > best[0]!.zone.length) best = [z];
      else if (z.zone.length === best[0]!.zone.length) best.push(z);
    }
    return best;
  };
  const zoneOf = (host: string): { z?: DnsZoneInfo; ambiguous?: string } => {
    const best = holders(host);
    if (best.length <= 1) return { z: best[0] };
    const pick = best.find((z) => z.instance === picked.get(best[0]!.zone));
    if (pick) return { z: pick };
    return {
      z: best[0],
      ambiguous: `Two DNS providers hold the zone ${best[0]!.zone}: ${best.map((z) => `${z.instanceName} (${z.instance})`).join(" and ")}. Kild writes nothing until you pick one: kild dns use ${best[0]!.zone} <instance>, or Settings › Domains and DNS.`,
    };
  };
  const valid = (host: string) => {
    const h = canon(host);
    if (!/^(\*\.)?([a-z0-9-]+\.)+[a-z]{2,}$/.test(h)) throw new ApiError(422, "Not a domain name", `${host} is not a domain name: use letters, digits, dashes and dots, e.g. shop.example.com.`, "invalid_domain");
    return h;
  };

  const status = (host: string, target: string, probe: boolean): DnsDomainStatus => {
    const { z, ambiguous } = zoneOf(host);
    const fallback: DnsRec[] = [{ name: host, type: "CNAME", data: target }];
    if (!z) return { host, mode: "none", state: "none", fallback, created: false, visible: false, certificate: false };
    const name = rel(host, z.zone);
    const records: DnsRec[] = [
      { name, type: name === "@" ? "ALIAS" : "CNAME", data: target, ttl: 300 },
      { name: name === "@" ? "_kild" : `_kild.${name}`, type: "TXT", data: '"kild-owner=demo"', ttl: 300 },
    ];
    const base = { host, zone: z, records, fallback, created: false, visible: false, certificate: false };
    if (manual.has(host)) {
      const t = started.get(host);
      return { ...base, mode: "manual", state: "manual", visible: probe && t !== undefined && now() - t > MOCK_STEPS.visible };
    }
    if (ambiguous) return { ...base, mode: "auto", state: "ambiguous", message: ambiguous };
    const d = drift.get(host);
    if (d && d.state !== "orphan")
      return { ...base, mode: "auto", state: d.state, message: d.message, found: d.found, created: d.state === "drift", visible: d.state === "drift", certificate: d.state === "drift" };
    if (!started.has(host)) started.set(host, now());
    const age = now() - started.get(host)!;
    const created = age > MOCK_STEPS.created;
    const visible = probe && created && age > MOCK_STEPS.visible;
    return {
      ...base,
      mode: "auto",
      state: created ? "created" : "pending",
      created,
      visible,
      visibleNote: created && !visible ? `${host} does not resolve yet; new records usually show within minutes (up to dns.propagation.timeout).` : undefined,
      certificate: visible && age > MOCK_STEPS.certificate,
    };
  };

  return {
    async zones(fresh) {
      await lag();
      if (fresh) await sleep(400); // asking the providers takes a moment
      return {
        zones: zones.map((z) => ({ ...z })),
        errors: [
          {
            ...R53,
            error:
              "Route 53 refused to list the hosted zones: AccessDenied (the access key's policy lacks route53:ListHostedZones). Give the key route53:ListHostedZones, ListResourceRecordSets and ChangeResourceRecordSets, then press Refresh.",
          },
        ],
      };
    },
    async setProvider(zone, instance) {
      await lag();
      if (!zones.some((z) => z.zone === zone && z.instance === instance))
        throw new ApiError(422, "That instance does not hold the zone", `instance ${instance} holds no zone ${zone}: kild dns zones lists who holds what`, "invalid_instance");
      picked.set(zone, instance);
    },
    async records(domain) {
      await lag();
      const { z } = zoneOf(valid(domain));
      if (!z) throw new ApiError(404, "No connected zone holds this domain", `No DNS provider reaches a zone that holds ${domain}. Connect the provider that hosts it in Settings › Networking, or check the zone's name at your provider.`, "not_found");
      const recs = [...(zoneRecs.get(z.zone) ?? [])];
      for (const [host, t] of started) {
        if (manual.has(host) || now() - t <= MOCK_STEPS.created || zoneOf(host).z?.zone !== z.zone) continue;
        const st = status(host, targets.get(host) ?? TARGET, false);
        for (const r of st.records ?? []) recs.push({ ...r, managed: true, host });
      }
      return { zone: z, records: recs };
    },
    async drift() {
      await lag();
      return [...drift.values()];
    },
    async plan(host, input: PlanInput = {}) {
      await lag();
      const h = valid(host);
      if (input.target) targets.set(h, input.target);
      return status(h, targets.get(h) ?? input.target ?? TARGET, !!input.probe);
    },
    async apply(host) {
      await lag();
      const h = valid(host);
      manual.delete(h);
      if (!started.has(h)) started.set(h, now());
      return status(h, targets.get(h) ?? TARGET, false);
    },
    async repair(host) {
      await lag();
      const h = valid(host);
      const d = drift.get(h);
      if (d?.state === "conflict")
        throw new ApiError(409, "Kild did not make that record", d.message, "dns_conflict");
      if (d?.state === "drift") {
        drift.delete(h);
        const recs = zoneRecs.get(d.zone) ?? [];
        zoneRecs.set(d.zone, [...recs.filter((r) => r.name !== d.name), ...(d.records ?? []).map((r) => ({ ...r, managed: true, host: h }))]);
      }
      started.set(h, now() - MOCK_STEPS.certificate - 1);
      return status(h, targets.get(h) ?? TARGET, true);
    },
    async manual(host) {
      await lag();
      const h = valid(host);
      manual.add(h);
      drift.delete(h);
      return status(h, targets.get(h) ?? TARGET, false);
    },
  };
}
