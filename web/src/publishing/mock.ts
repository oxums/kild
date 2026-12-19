// The in-browser publishing backend (?mock=1), faithful to
// core/api/ops_publishing.go: the router, a Cloudflare Tunnel with a wildcard
// and a verified certificate, and a Tailscale with a certificate budget. Check
// answers plausible check lists (Cloudflare finds a * record it didn't make),
// PUT changes the state and refuses what a check fails, migrate lists or
// stages a few moves. Sandbox ports and generated domains in the mock read
// their base from here (mockBaseOf, fillGenerated).
import { ApiError } from "@/api/api";
import { getSetting } from "@/settings/store";
import type { PublishCheck, PublishCreate, PublisherView, PublishingApi, PublishingView } from "./api";
import { wildcardBase, wildcardError } from "./logic";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const wait = (extra = 0) => {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  return sleep(lo + Math.random() * Math.max(0, hi - lo) + extra);
};
const day = 86_400_000;

interface MockPublisher extends PublisherView {
  zone?: string;
  /** The * record Kild didn't make (n/cf), until replaced. */
  foreign?: string;
  haveCertificate?: boolean;
  /** DNS-free (D137): when the admin's * record "appears" (the mock verifies it then). */
  recordAt?: number;
}

interface State {
  via: string;
  sandboxVia: string;
  publishers: MockPublisher[];
  stale: number;
  seq: number;
}

const seed = (): State => ({
  via: "router",
  sandboxVia: "",
  stale: 3,
  seq: 2,
  publishers: [
    { via: "router", kind: "router", name: "Router", enabled: true, base: "kild.localhost", example: "https://web-ab12.kild.localhost", problems: [] },
    {
      via: "cmp_cf1",
      kind: "cf",
      name: "Cloudflare",
      component: "n/cf",
      enabled: true,
      base: "apps.example.com",
      wildcard: "*.apps.example.com",
      zone: "example.com",
      foreign: "*.apps.example.com A 203.0.113.7 (TTL auto, not proxied)",
      example: "https://web-ab12.apps.example.com",
      certificate: "ok",
      dnsRecords: 41,
      dnsRecordsKild: 3,
      recordTarget: "6f1c2a9e-4b7d-4e0a-9a51-3c2d8e7f1b04.cfargotunnel.com",
      tunnel: { connections: 4, locations: ["ams01", "fra06"], protocol: "quic", rttMs: 23.4, lostPackets: 0, metricsUrl: "http://127.0.0.1:20241/metrics" },
      problems: [],
    },
    {
      via: "cmp_ts1",
      kind: "ts",
      name: "Tailscale",
      component: "n/ts",
      enabled: true,
      base: "tail4c2e.ts.net",
      example: "https://web-ab12.tail4c2e.ts.net",
      certificatesWeek: 41,
      certificateLimit: 50,
      nextCertificateAt: new Date(Date.now() + 2.4 * day).toISOString(),
      problems: [
        {
          code: "certificate_budget",
          severity: "warning",
          what: "41 of 50 certificates used this week",
          why: "Each new Tailscale Service gets its own Let's Encrypt certificate, and ts.net allows 50 new ones a week per tailnet.",
          fix: "Reuse names (removing and adding the same name needs no new certificate), or publish sandbox ports through Cloudflare or the router.",
        },
      ],
    },
  ],
});

let state = seed();
/** Tests: back to the seed. */
export const resetPublishingMock = () => void (state = seed());

const view = (chain: { projectId?: string; environmentId?: string } = {}): PublishingView => {
  const def = state.publishers.find((p) => p.via === state.via);
  const stale = (chain.projectId || chain.environmentId) && state.stale > 0 && def && def.kind !== "router" ? { count: state.stale, base: def.base, from: ["kild.localhost"] } : undefined;
  return structuredClone({
    via: state.via,
    sandboxVia: state.sandboxVia || state.via,
    exposureOnly: true,
    stale,
    publishers: state.publishers.map(({ zone: _z, foreign: _f, haveCertificate: _h, recordAt, ...p }) => {
      if (!p.dnsFree) return p;
      // DNS-free: the admin's record "appears" a little after the switch, so the card shows Not found → Verified.
      const made = recordAt !== undefined && Date.now() >= recordAt;
      return {
        ...p,
        wildcardRecord: made ? "ok" : "missing",
        problems: made
          ? p.problems
          : [
              ...(p.problems ?? []),
              {
                code: "wildcard_record_missing",
                severity: "error",
                what: `Cloudflare has no *.${p.base} record`,
                why: "DNS-free mode: Kild makes no DNS records, so names under the wildcard don't reach the tunnel until you create it.",
                fix: `In Cloudflare › DNS › Records, add: Type CNAME, Name *.${p.base}, Target ${p.recordTarget}, Proxy status Proxied.`,
                command: `*.${p.base} CNAME ${p.recordTarget} (proxied)`,
              },
            ],
      };
    }),
  });
};

/** The base a sandbox port or generated domain gets under via ("" = the default); refuses like the server. */
export function mockBaseOf(via: string | undefined, surface: "services" | "sandbox_ports" = "services"): { via: string; base: string } {
  const id = via || (surface === "sandbox_ports" ? state.sandboxVia || state.via : state.via);
  const p = state.publishers.find((x) => x.via === id);
  if (!p) throw new ApiError(422, "No such publisher", `“${id}” is not the router or an n/cf or n/ts instance. Pick one in Settings › Networking › Publishing.`, "invalid");
  if (!p.base)
    throw new ApiError(
      409,
      `${p.name} can't make names`,
      p.why || "It has no base yet. Set its wildcard in Settings › Networking › Publishing, or publish through the router.",
      p.kind === "cf" ? "no_wildcard" : "unavailable",
    );
  return { via: p.via, base: p.base };
}

const rand = () => Array.from({ length: getSetting("ui.forms.domains.suffix_length") }, () => "abcdefghijklmnopqrstuvwxyz0123456789"[Math.floor(Math.random() * 36)]).join("");
const slug = (s: string) => s.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 40) || "app";

/** Generated domains staged with no host get <name>-<random>.<their publisher's base>, as the server does on staging. */
export function fillGenerated(domains: unknown, name: string): unknown {
  if (!Array.isArray(domains)) return domains;
  return domains.map((d: { kind?: string; host?: string; via?: string }) => {
    if (d?.kind !== "generated" || d.host) return d;
    const { via, base } = mockBaseOf(d.via);
    const tail = rand();
    return { ...d, via, host: `${slug(name)}${tail ? `-${tail}` : ""}.${base}` };
  });
}

function cfChecks(o: { token?: string; zone: string; wildcard: string; foreign?: string; haveCertificate?: boolean; existing: boolean }): PublishCheck[] {
  const base = wildcardBase(o.wildcard);
  const shape = wildcardError(base, o.zone);
  const deep = base !== o.zone;
  const badToken = o.token !== undefined && (o.token.length < 8 || /bad|wrong/i.test(o.token));
  const skip = (id: string, what: string): PublishCheck => ({ id, state: "skipped", what, why: "An earlier check failed." });
  if (badToken)
    return [
      {
        id: "token",
        state: "error",
        what: "Cloudflare refused the API token",
        why: "It is mistyped, expired or revoked (Cloudflare answered 401 to /user/tokens/verify).",
        fix: "Create a token at dash.cloudflare.com › My Profile › API Tokens with Zone › DNS › Edit, Zone › SSL and Certificates › Read and Account › Cloudflare Tunnel › Edit, then paste it here.",
      },
      skip("zone", "The zone"),
      skip("tunnel", "Tunnel permission"),
    ];
  const out: PublishCheck[] = [
    { id: "token", state: "ok", what: "The API token is active" },
    { id: "zone", state: "ok", what: `The token sees the zone ${o.zone}` },
    { id: "tunnel", state: "ok", what: "It may create and configure tunnels" },
    shape
      ? { id: "wildcard_shape", state: "error", what: `*.${base || "…"} is not a wildcard Kild can use`, why: shape, fix: `Use *.${o.zone} or *.<name>.${o.zone}, e.g. *.apps.${o.zone}.` }
      : { id: "wildcard_shape", state: "ok", what: `*.${base} is in the zone` },
  ];
  if (shape) return out;
  out.push(
    o.foreign
      ? {
          id: "wildcard_record",
          state: "warn",
          what: `A * record Kild didn't make: ${o.foreign}`,
          why: `*.${base} already has a record (no Kild comment tag), so Kild won't change it. Until it is replaced, each name gets a record of its own, which counts toward the zone's record limit.`,
          fix: "Replace it with the tunnel's record (Kild asks first), or delete it in the Cloudflare dashboard.",
        }
      : { id: "wildcard_record", state: "ok", what: `No other * record under ${base}` },
    { id: "exact_records", state: "ok", what: `No record of yours shadows names under ${base}` },
    !deep
      ? { id: "certificate", state: "ok", what: "Universal SSL covers first-level names of the zone" }
      : o.existing
        ? { id: "certificate", state: "ok", what: `An active advanced certificate covers *.${base}` }
        : o.haveCertificate
          ? { id: "certificate", state: "ok", what: `You said you have a certificate for *.${base}` }
          : {
              id: "certificate",
              state: "warn",
              what: "Kild can't tell whether Cloudflare has a certificate for it",
              why: `*.${base} is deeper than the zone, so Universal SSL doesn't cover it, and this token can't read certificate packs (403).`,
              fix: "Give the token Zone › SSL and Certificates › Read and check again, or tick “I have a certificate” if you ordered one (Advanced Certificate Manager or Total TLS).",
            },
    { id: "records", state: "ok", what: "41 of 200 DNS records in the zone" },
    { id: "cloudflared", state: "ok", what: "cloudflared 2026.11.0 is installed" },
  );
  return out;
}

function tsChecks(o: { creds: boolean; budget?: { used: number; limit: number } }): PublishCheck[] {
  const used = o.budget?.used ?? 0;
  const limit = o.budget?.limit ?? 50;
  return [
    { id: "tailscaled", state: "ok", what: "tailscaled is up and logged in" },
    { id: "https", state: "ok", what: "HTTPS certificates are on for the tailnet" },
    { id: "tagged", state: "ok", what: "This host is tagged tag:kild" },
    o.creds
      ? { id: "credentials", state: "ok", what: "The OAuth client may define Services" }
      : {
          id: "credentials",
          state: "error",
          what: "No Tailscale API credentials",
          why: "Kild defines a Tailscale Service for each name through the API, which needs an OAuth client (or an API access token).",
          fix: "Create an OAuth client in the admin console › Settings › Trust credentials with the scope services (write), then paste its id and secret.",
        },
    {
      id: "auto_approve",
      state: "warn",
      what: "No autoApprovers rule for tag:kild",
      why: "Each new Service waits until an admin approves this host for it in the admin console › Services.",
      fix: 'Add to your tailnet policy file: "autoApprovers": { "services": { "tag:kild": ["tag:kild"] } }',
      command: '"autoApprovers": { "services": { "tag:kild": ["tag:kild"] } }',
    },
    used >= limit * 0.8
      ? { id: "certificates", state: "warn", what: `${used} of ${limit} certificates used this week`, why: "ts.net allows 50 new Let's Encrypt certificates a week per tailnet.", fix: "New names past the limit wait for a free slot." }
      : { id: "certificates", state: "ok", what: `${used} of ${limit} certificates used this week` },
  ];
}

const cfg = (c?: PublishCreate) => (c?.config ?? {}) as Record<string, string | undefined>;

function checksFor(via: string | undefined, create: PublishCreate | undefined, wildcard?: string, haveCertificate?: boolean): PublishCheck[] {
  if (create?.component === "n/cf") {
    const c = cfg(create);
    const zone = (c.zone ?? "").trim().toLowerCase();
    if (!zone) throw new ApiError(422, "Which zone?", "Type the Cloudflare zone (the domain), like example.com.", "invalid");
    return cfChecks({ token: c.apiToken ?? "", zone, wildcard: c.wildcard ?? "", foreign: zone === "example.org" || c.dnsFree ? undefined : `*.${wildcardBase(c.wildcard)} A 203.0.113.7`, haveCertificate, existing: false });
  }
  if (create?.component === "n/ts") {
    const c = cfg(create);
    return tsChecks({ creds: !!((c.oauthClientId && c.oauthClientSecret) || c.apiKey) });
  }
  const p = state.publishers.find((x) => x.via === via);
  if (!p) throw new ApiError(404, "No such publisher", `“${via}” is not the router or an n/cf or n/ts instance.`, "not_found");
  if (p.kind === "router") return [{ id: "router", state: "ok", what: `The router serves names under ${p.base}` }];
  if (p.kind === "ts") return tsChecks({ creds: true, budget: { used: p.certificatesWeek ?? 0, limit: p.certificateLimit ?? 50 } });
  const w = wildcard ?? p.wildcard ?? "";
  return cfChecks({ zone: p.zone ?? "example.com", wildcard: w, foreign: p.foreign, haveCertificate: haveCertificate ?? p.haveCertificate, existing: w === p.wildcard && p.certificate === "ok" });
}

const refuse = (checks: PublishCheck[]) => {
  const bad = checks.find((c) => c.state === "error");
  if (bad) throw new ApiError(409, bad.what, [bad.why, bad.fix].filter(Boolean).join(" "), bad.id);
};

/** checkDelay: how much longer a check takes than other calls (the server asks Cloudflare or Tailscale); tests pass 0. */
export function mockPublishingApi(checkDelay = 900): PublishingApi {
  return {
    async get(chain) {
      await wait();
      return view(chain);
    },
    async check(body) {
      await wait(checkDelay);
      const checks = checksFor(body.via, body.create, body.wildcard, body.haveCertificate);
      return { ok: !checks.some((c) => c.state === "error"), checks: structuredClone(checks) };
    },
    async set(body) {
      await wait(checkDelay / 2);
      const e = body.exposure;
      if (e?.replaceWildcardRecord && !body.confirm)
        throw new ApiError(428, "Confirm replacing the * DNS record Kild didn't make", 'Send "confirm": true.', "confirmation_required");
      let checks: PublishCheck[] = [];
      let created = "";
      if (body.create) {
        checks = checksFor(undefined, body.create);
        refuse(checks);
        const c = cfg(body.create);
        const cf = body.create.component === "n/cf";
        const base = cf ? wildcardBase(c.wildcard) : "tail9f1a.ts.net";
        created = `cmp_${cf ? "cf" : "ts"}${++state.seq}`;
        state.publishers.push({
          via: created,
          kind: cf ? "cf" : "ts",
          name: body.create.name || (cf ? "Cloudflare" : "Tailscale"),
          component: body.create.component,
          enabled: true,
          base,
          example: `https://web-ab12.${base}`,
          problems: [],
          ...(cf
            ? {
                wildcard: `*.${base}`,
                zone: c.zone,
                certificate: base === c.zone ? "ok" : "unknown",
                dnsRecords: 12,
                dnsRecordsKild: c.dnsFree ? 0 : 1,
                recordTarget: "0b9e7d4c-2f1a-4c3b-8e6d-5a4f3e2d1c0b.cfargotunnel.com",
                ...(c.dnsFree ? { dnsFree: true, recordAt: Date.now() + 20_000 } : { foreign: `*.${base} A 203.0.113.7` }),
              }
            : { certificatesWeek: 0, certificateLimit: 50 }),
        });
      }
      if (e) {
        const p = state.publishers.find((x) => x.via === e.id && x.kind === "cf");
        if (!p) throw new ApiError(404, "No such Cloudflare Tunnel", `${e.id} is not an n/cf instance.`, "not_found");
        if (e.wildcard !== undefined || e.haveCertificate !== undefined) {
          checks = checksFor(p.via, undefined, e.wildcard ?? p.wildcard, e.haveCertificate);
          refuse(checks);
          if (e.wildcard !== undefined) {
            p.wildcard = e.wildcard || undefined;
            p.base = wildcardBase(e.wildcard);
            p.why = p.base ? undefined : "It has no wildcard: set one (like *.apps.example.com) to make names through it.";
            p.example = p.base ? `https://web-ab12.${p.base}` : undefined;
          }
          if (e.haveCertificate !== undefined) {
            p.haveCertificate = e.haveCertificate;
            if (p.certificate !== "ok") p.certificate = e.haveCertificate ? "override" : "unknown";
          }
        }
        if (e.dnsFree !== undefined) {
          // The server asks only when names outside the wildcard would stop; the mock's tunnel always has one (api.example.com).
          if (e.dnsFree && !p.dnsFree && !body.confirm)
            throw new ApiError(
              428,
              "Confirmation required",
              `Turning DNS-free on for ${p.name} stops publishing 1 name(s) the wildcard *.${p.base} doesn't cover: api.example.com. Kild publishes only names one label under the wildcard in DNS-free mode. Move generated names under the wildcard first (POST /v1/publishing/migrate), or repeat the request with "confirm": true to go ahead.`,
              "confirmation_required",
            );
          if (e.dnsFree && !p.base) throw new ApiError(409, "DNS-free mode needs a wildcard", "Kild publishes only names under the * record you made, and none is set. Set a wildcard first.", "wildcard_shape");
          p.dnsFree = e.dnsFree || undefined;
          p.recordAt = e.dnsFree ? Date.now() + 20_000 : undefined;
          if (e.dnsFree) p.foreign = undefined; // the admin's own record replaces it
        }
        if (e.replaceWildcardRecord) {
          p.foreign = undefined;
          checks = checksFor(p.via, undefined);
        }
      }
      for (const [k, v] of [["via", body.via], ["sandboxVia", body.sandboxVia]] as const) {
        if (v === undefined) continue;
        const via = v === "new" ? created : v;
        if (via) mockBaseOf(via); // refuses a publisher that can't make names
        if (k === "via") state.via = via || "router";
        else state.sandboxVia = via;
      }
      const chain = body.scope === "project" ? { projectId: body.scopeId } : body.scope === "environment" ? { environmentId: body.scopeId } : {};
      return { publishing: view(chain), checks: structuredClone(checks) };
    },
    async migrate(body) {
      await wait(checkDelay / 3);
      const def = state.publishers.find((p) => p.via === (body.via || state.via))!;
      const env = body.environmentId ?? "env_prod";
      const names = ["web", "api", "docs"].slice(0, state.stale);
      const changes = names.map((n, i) => ({ environmentId: env, resourceId: `res_${n}`, resourceName: n, from: `${n}-${["k3f9", "x81q", "m2ze"][i]}.kild.localhost`, to: `${n}-${["k3f9", "x81q", "m2ze"][i]}.${def.base}` }));
      if (body.dryRun) return { changes, staged: [] };
      state.stale = 0;
      return { changes, staged: changes.length ? [env] : [] };
    },
  };
}
