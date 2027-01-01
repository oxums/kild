// The in-browser analytics backend (?mock=1) of core/api/ops_analytics.go: a
// week-shaped curve made from the service's id, so a reload shows the same
// numbers. Filters are read from the applied config; the numbers of a preview
// move with how many rules it has. A recount is done at once.
import { ApiError } from "@/api/api";
import type { AnalyticsApi, AnalyticsConfig, AnalyticsCount, AnalyticsPreset, AnalyticsRange, AnalyticsTotals } from "@/analytics/api";
import { mockServer } from "./index";

const HOUR = 3_600_000;
const SPAN: Record<AnalyticsRange, number> = { "24h": 24, "7d": 168, "30d": 720, "90d": 2160, "12m": 8760 };
const VERSION = "2026-12-01";
const PRESETS: AnalyticsPreset[] = [
  { id: "bots", name: "Known bots", description: "Search engines, link previews and monitors.", version: VERSION, default: true, emptyUserAgent: true, userAgents: ["bot", "crawler", "spider", "uptime"] },
  { id: "kild", name: "Kild internal", description: "Kild's own health checks and screenshots.", version: VERSION, default: true, exact: ["kild"] },
  { id: "private", name: "Private networks", description: "Requests from private addresses.", version: VERSION, default: false, ranges: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"] },
];
const DEFAULTS = PRESETS.filter((p) => p.default).map((p) => p.id);
const iso = (t: number) => new Date(t).toISOString();
const split = (n: number, parts: [string, number][]): AnalyticsCount[] => parts.map(([key, share]) => ({ key, n: Math.round(n * share) }));

export function mockAnalytics(): AnalyticsApi {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const recounted = new Map<string, number>();

  const serviceOf = (id: string) => {
    const r = server.findResource(id).resource;
    if (r.kind !== "service" && r.kind !== "static") throw new ApiError(422, "No analytics here", `${r.name} is a ${r.kind}. Services and static sites have web analytics. Open one that has a domain.`, "no_analytics");
    return r;
  };
  const requestsAt = (id: string, t: number) => {
    const seed = [...id].reduce((a, c) => (a * 31 + c.charCodeAt(0)) % 997, 7);
    const h = Math.floor(t / HOUR);
    return Math.round((60 + (seed % 90)) * (1.2 + Math.sin((h % 24) / 3.8 - 2)) * (1 + ((h * seed) % 13) / 30));
  };
  const totals = (requests: number): AnalyticsTotals => ({
    requests, visitors: Math.round(requests / 7), filtered: Math.round(requests * 0.18), bytesOut: requests * 21_400, errorShare: 0.004, p50Ms: 38, p95Ms: 210,
    status4xx: Math.round(requests * 0.021), status5xx: Math.round(requests * 0.004),
  });
  const sum = (id: string, from: number, hours: number) => Array.from({ length: hours }, (_, i) => requestsAt(id, from + i * HOUR)).reduce((a, b) => a + b, 0);
  const shareOf = (c: AnalyticsConfig, lines: number) => {
    const rules = (c.presets ?? DEFAULTS).length + (c.exclude?.length ?? 0) - (c.alwaysCount?.length ?? 0);
    const share = c.count === "only-allowlisted" ? 0.9 : Math.min(0.8, Math.max(0, rules * 0.08));
    return { share, filtered: Math.round(lines * share), by: split(lines * share, [["bots", 0.9], ["kild", 0.1]]) };
  };

  return {
    view: async (id, range) => {
      const r = serviceOf(id);
      const config = ((r.config as { analytics?: AnalyticsConfig }).analytics ?? {}) as AnalyticsConfig;
      const step = SPAN[range] > 168 ? 24 : 1;
      const to = (Math.floor(Date.now() / HOUR) + 1) * HOUR;
      const from = to - SPAN[range] * HOUR;
      const series = Array.from({ length: SPAN[range] / step }, (_, i) => {
        const t = from + i * step * HOUR;
        const n = sum(id, t, step);
        return { t: iso(t), requests: n, visitors: Math.round(n / 7), filtered: Math.round(n * 0.18) };
      });
      const now = totals(series.reduce((a, p) => a + p.requests, 0));
      const at = recounted.get(id);
      return {
        config, enabled: true, from: iso(from), to: iso(to), step: step === 1 ? "hour" : "day", retentionDays: 400, since: iso(to - 400 * 24 * HOUR), series,
        totals: now, previous: totals(sum(id, from - SPAN[range] * HOUR, SPAN[range])),
        paths: split(now.requests, [["/", 0.41], ["/pricing", 0.17], ["/docs", 0.14], ["/login", 0.08], ["/blog/hello-world", 0.05]]),
        referrers: split(now.visitors, [["google.com", 0.3], ["news.ycombinator.com", 0.12], ["github.com", 0.09]]),
        countries: split(now.visitors, [["DE", 0.34], ["US", 0.27], ["FR", 0.11], ["JP", 0.06]]),
        userAgents: split(now.requests, [["Chrome", 0.58], ["Safari", 0.24], ["Firefox", 0.11]]),
        statuses: split(now.requests, [["200", 0.93], ["304", 0.045], ["404", 0.021], ["500", 0.004]]),
        filtered: split(now.filtered, [["bots", 0.9], ["kild", 0.1]]).map((c) => ({ ...c, name: PRESETS.find((p) => p.id === c.key)!.name })),
        status: {
          asnDb: false, countryDb: true, defaulted: !config.presets, emptyAllowlist: config.count === "only-allowlisted" && !config.alwaysCount?.length, flushEverySeconds: 10, presetUpdates: [],
          presets: config.presets ?? DEFAULTS.map((p) => ({ id: p })), stats: { dropped: 0, queued: 0, seen: now.requests }, unusedAsnRules: !!config.exclude?.some((x) => x.kind === "asn"),
        },
        ...(at ? { recount: { state: "done", started: iso(at), finished: iso(at), from: iso(at - 168 * HOUR), until: iso(at), cursor: iso(at), done: 168, total: 168 } as const } : {}),
      };
    },
    presets: async () => ({ presets: PRESETS, defaults: DEFAULTS, yourAddress: "203.0.113.7" }),
    test: async (id, { userAgent = "", address = "", config }) => {
      serviceOf(id);
      const on = config?.presets?.map((p) => p.id) ?? DEFAULTS;
      const hit = PRESETS.find((p) => on.includes(p.id) && ((!userAgent && p.emptyUserAgent) || p.userAgents?.some((u) => userAgent.toLowerCase().includes(u)) || p.exact?.includes(userAgent.toLowerCase())));
      return hit ? { counted: false, address, by: hit.id, byName: hit.name, list: "exclude", why: `The preset ${hit.name} matches it.` } : { counted: true, address, list: "", why: "Nothing excludes it." };
    },
    preview: async (id, config) => {
      const applied = ((serviceOf(id).config as { analytics?: AnalyticsConfig }).analytics ?? {}) as AnalyticsConfig;
      const to = Date.now();
      const lines = sum(id, to - 24 * HOUR, 24);
      return { complete: true, from: iso(to - 24 * HOUR), to: iso(to), lines, current: shareOf(applied, lines), proposed: shareOf(config, lines) };
    },
    recount: async (id) => {
      serviceOf(id);
      const at = Date.now();
      recounted.set(id, at);
      return { state: "done", started: iso(at), finished: iso(at), from: iso(at - 168 * HOUR), until: iso(at), cursor: iso(at), done: 168, total: 168 };
    },
  };
}
