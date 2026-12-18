// The in-browser backend of "Also serve Kild through…" (?mock=1), faithful to
// core/api/ops_publish_kild.go: the exposures are the publishing mock's n/cf
// and n/ts (./mock.ts), a name is checked as the server checks it (shape,
// zone or tailnet, one level deep unless under the wildcard, a name in use),
// turning it on needs confirm, and the route goes Publishing → Live a moment
// later. One name is taken (web.<base>) so the refusal can be seen.
import { ApiError } from "@/api/api";
import { getSetting } from "@/settings/store";
import type { KildApi, KildServe, KildServing } from "./kild";
import { normalHost } from "./kild";
import { wildcardBase } from "./logic";
import { mockPublishingApi } from "./mock";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const wait = () => {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  return sleep(lo + Math.random() * Math.max(0, hi - lo));
};

interface State {
  hosts: Record<string, string>;
  /** via → when its route turns Live. */
  liveAt: Record<string, number>;
  publicUrl: string;
}
const seed = (): State => ({ hosts: {}, liveAt: {}, publicUrl: "" });
let state = seed();
/** Tests: back to the seed. */
export const resetKildMock = () => void (state = seed());

const MACHINE = "kild-host";
const zoneOf = (base: string) => base.split(".").slice(-2).join(".");

async function items(): Promise<KildServe[]> {
  const pubs = (await mockPublishingApi(0).get({})).publishers ?? [];
  return pubs
    .filter((p) => p.kind === "cf" || p.kind === "ts")
    .map((p): KildServe => {
      const cf = p.kind === "cf";
      const wildcard = cf ? wildcardBase(p.wildcard) : "";
      const suffixes = cf ? (p.base ? [zoneOf(p.base)] : []) : p.base ? [p.base] : [];
      const host = state.hosts[p.via] ?? "";
      const live = host && Date.now() >= (state.liveAt[p.via] ?? 0);
      return {
        via: p.via,
        name: p.name,
        kind: p.kind as "cf" | "ts",
        component: p.component ?? (cf ? "n/cf" : "n/ts"),
        enabled: p.enabled,
        host,
        url: host ? `https://${host}` : undefined,
        suffixes,
        wildcard: wildcard || undefined,
        suggested: host ? undefined : cf ? (wildcard || suffixes[0] ? `kild.${wildcard || suffixes[0]}` : undefined) : suffixes[0] ? `${MACHINE}.${suffixes[0]}` : undefined,
        reach: cf ? "internet" : "tailnet",
        state: !host ? "off" : !p.enabled ? "error" : live ? "ready" : "pending",
        message: !host ? undefined : !p.enabled ? `${p.component} ${p.name} is disabled, so ${host} is not published. Enable it in Settings › Components, or turn this off.` : live ? undefined : `${host}: publishing the DNS record`,
        isPublicUrl: !!host && state.publicUrl === `https://${host}`,
      };
    });
}

const serving = async (): Promise<KildServing> => ({ items: await items(), publicUrl: state.publicUrl, exposureOnly: true });

const refuse = (code: string, detail: string) => new ApiError(409, "Can't serve Kild there", detail, code);

function check(k: KildServe, host: string) {
  if (!/^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9-]+$/.test(host))
    throw refuse("host_invalid", `${host} is not a DNS name: labels are letters, digits and dashes (not at either end), up to 63 each and 253 in all. Use a name like kild.apps.example.com.`);
  if (!k.enabled) throw refuse("publish_unavailable", `${k.component} ${k.name} is disabled, so it publishes nothing. Enable it in Settings › Components first.`);
  for (const [via, h] of Object.entries(state.hosts)) if (h === host && via !== k.via) throw refuse("host_taken", `${host} is already Kild's name through ${via}, and a name goes through one exposure only. Pick another name here.`);
  if (host.startsWith("web.")) throw refuse("host_taken", `${host} is already published by the service “web”, and a name goes to one place only. Pick another name for Kild (like kild-${host}), or remove that domain first.`);
  const suffix = (k.suffixes ?? [])[0] ?? "";
  if (k.kind === "ts") {
    if (!suffix || !host.endsWith(`.${suffix}`)) throw refuse("host_domain", `${host} is not a name on the tailnet: use <name>.${suffix || "<tailnet>.ts.net"}`);
    const label = host.slice(0, -suffix.length - 1);
    if (label.includes(".")) throw refuse("host_depth", `a tailnet name is one label: use ${label.replaceAll(".", "-")}.${suffix}`);
    return;
  }
  if (!suffix || !host.endsWith(`.${suffix}`)) throw refuse("host_zone", `${host} is outside the zone ${suffix} this tunnel publishes: pick a name ending in .${suffix}, or add another n/cf instance for that zone`);
  const under = k.wildcard && host.endsWith(`.${k.wildcard}`) && !host.slice(0, -k.wildcard.length - 1).includes(".");
  const label = host.slice(0, -suffix.length - 1);
  if (!under && label.includes("."))
    throw refuse("host_depth", `${host} is two or more levels below ${suffix}, which Cloudflare's free certificate does not cover: use one level (like ${label.replaceAll(".", "-")}.${suffix}), or turn on "Allow deeper names" if you have Advanced Certificate Manager`);
}

export function mockKildApi(publishDelay = 2500): KildApi {
  return {
    async get() {
      await wait();
      return serving();
    },
    async set(body) {
      await wait();
      const k = (await items()).find((x) => x.via === body.via);
      if (!k) throw refuse("publish_via_missing", `"${body.via}" is not an n/cf or n/ts instance (it may have been deleted), so Kild can't be served through it. Pick one from GET /v1/publishing/kild.`);
      const host = normalHost(body.host);
      const old = state.hosts[k.via] ?? "";
      if (host) check(k, host);
      let publicUrlChange: "set" | "reset" | "" = "";
      if (!body.dryRun && (host !== old || body.setPublicUrl)) {
        if (host && host !== old && !body.confirm)
          throw new ApiError(428, "Confirmation required", `Serving Kild at https://${host} makes its sign-in page and API reachable there, from outside this machine's network. Repeat the request with "confirm": true to go ahead.`, "confirmation_required");
        if (host) {
          state.hosts[k.via] = host;
          if (host !== old) state.liveAt[k.via] = Date.now() + publishDelay;
        } else delete state.hosts[k.via];
        if (host && body.setPublicUrl) {
          state.publicUrl = `https://${host}`;
          publicUrlChange = "set";
        } else if (old && host !== old && state.publicUrl === `https://${old}`) {
          state.publicUrl = host ? `https://${host}` : "";
          publicUrlChange = host ? "set" : "reset";
        }
      }
      return { serving: await serving(), publicUrlChange };
    },
  };
}
