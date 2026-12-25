// Mock egress backend (?mock=1): one project policy per project in memory,
// a gateway instance and a Tailscale exit node, a made-up hourly usage curve
// and one Cloudflare Tunnel exposure.
import { ApiError } from "@/api/api";
import type { EgressApi, EgressInstance, EgressView, Exposure, UsageWindow } from "@/egress/api";

const instances: EgressInstance[] = [
  { id: "eg_gateway", name: "Frankfurt gateway", component: "e/gateway", enabled: true, kinds: ["l3"], stableIp: true, exitNode: false, privateDest: false, publicAddress: "203.0.113.9" },
  { id: "eg_ts", name: "Office exit node", component: "e/ts", enabled: true, kinds: ["l7"], stableIp: true, exitNode: true, privateDest: true },
];

const hours: Record<UsageWindow, number> = { "1h": 1, "24h": 24, "7d": 168, "30d": 720, "90d": 2160 };

export function mockEgress(): EgressApi {
  const views = new Map<string, EgressView>();
  const changed = new Map<string, number>(); // when, to show how a change arrives
  const view = (pid: string): EgressView => {
    let v = views.get(pid);
    if (!v) {
      v = { projectId: pid, mode: "open", allow: [], instance: "", sources: { mode: "default", allow: "default", instance: "default" }, instances, checkUrl: "https://api.ipify.org" };
      views.set(pid, v);
    }
    const inst = instances.find((i) => i.id === v.instance);
    const age = Date.now() - (changed.get(pid) ?? 0);
    return {
      ...v,
      instances: instances.map((i) => (i === inst ? { ...i, ready: true } : i)),
      applying: age < 1500,
      pending: changed.has(pid) && age >= 1500 ? [{ node: "nd_nyc", name: "nyc-1", services: ["res_worker"], why: "It is not connected. It gets the policy as soon as it is back; until then its services run under the one they had." }] : [],
    };
  };
  return {
    get: async (pid) => view(pid),
    async update(pid, u) {
      const v = view(pid);
      if (u.allow?.some((a) => /\s/.test(a))) throw new ApiError(422, "That entry isn't a name or range", "Use a DNS name (api.stripe.com, *.github.com) or a CIDR range (203.0.113.0/24).");
      const next: EgressView = { ...v, ...(u.mode ? { mode: u.mode } : {}), ...(u.allow ? { allow: u.allow } : {}), ...(u.instance !== undefined ? { instance: u.instance } : {}) };
      for (const k of ["mode", "allow", "instance"] as const) if (u[k] !== undefined) next.sources = { ...next.sources, [k]: "override" };
      for (const k of u.reset ?? []) {
        next.sources = { ...next.sources, [k]: "default" };
        if (k === "mode") next.mode = "open";
        if (k === "allow") next.allow = [];
        if (k === "instance") next.instance = "";
      }
      views.set(pid, next);
      changed.set(pid, Date.now());
      return view(pid);
    },
    async check(pid) {
      await new Promise((r) => setTimeout(r, 700));
      const v = view(pid);
      const inst = instances.find((i) => i.id === v.instance);
      const observed = inst?.publicAddress ?? "198.51.100.20";
      return { network: "net_bridge", observed, expected: inst?.publicAddress, match: !!inst?.publicAddress, status: 200, url: v.checkUrl, tookMs: 412 };
    },
    async usage(_pid, w) {
      const n = Math.min(hours[w], 168);
      const now = Math.floor(Date.now() / 3_600_000) * 3_600_000;
      const hs = Array.from({ length: n }, (_, i) => {
        const t = (n - 1 - i) % 24;
        const tx = Math.round((40 + 30 * Math.sin((t / 24) * Math.PI * 2)) * 1_048_576 * (0.6 + ((i * 7919) % 13) / 20));
        return { hour: new Date(now - (n - 1 - i) * 3_600_000).toISOString(), txBytes: tx, rxBytes: tx * 4 };
      });
      const tx = hs.reduce((a, h) => a + h.txBytes, 0);
      return {
        since: new Date(now - hours[w] * 3_600_000).toISOString(),
        txBytes: tx,
        rxBytes: tx * 4,
        services: [
          { environmentId: "env_prod", resourceId: "res_api", txBytes: Math.round(tx * 0.7), rxBytes: Math.round(tx * 2.9) },
          { environmentId: "env_prod", resourceId: "res_worker", txBytes: Math.round(tx * 0.3), rxBytes: Math.round(tx * 1.1) },
        ],
        hours: hs,
      };
    },
    async setup(id) {
      if (id !== "eg_gateway") return { script: "", help: "", paths: [] };
      return {
        script: "#!/bin/sh\n# Run as root on the gateway host (mock).\nset -eu\napt-get install -y wireguard nftables\n# …\nwg show kild public-key\n",
        help: "Run it as root on the gateway, then paste the public key it prints into the instance's peerPublicKey setting.",
        paths: [{ projectId: "prj_demo", pathId: "gw-eg_gateway", ready: true, publicAddress: "203.0.113.9" }],
      };
    },
    exposures: async (): Promise<Exposure[]> => [
      {
        id: "ex_cf",
        name: "Cloudflare Tunnel",
        component: "n/cf",
        enabled: true,
        isDefault: true,
        hostSuffixes: ["example.com"],
        wildcard: "*.apps.example.com",
        dnsFree: false,
        routes: [{ routeId: "res_api_0", resourceId: "res_api", state: "ready", publicUrls: ["https://api.example.com"] }],
      },
    ],
  };
}
