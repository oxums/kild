// The web application firewall's REST seam (core/api/ops_waf.go, D217): the
// bundled rule list, a service's firewall view, and "add an exclusion", which
// stages config.waf in the caller's draft.
// Mock (?mock=1): an in-memory backend below.
// shortcut: hand-written like gateApi.ts; swap for sdk.gen calls once the router seam moves.
import { bootMode } from "@/app/boot";
import { call } from "./api";

export interface WafExclusion {
  rules: number[];
  /** "" or "/*": every path; "/a/*": under /a/; otherwise exactly that path. */
  path?: string;
}

export interface WafPolicy {
  enabled?: boolean;
  mode?: "detect" | "block" | "";
  paranoia?: number;
  threshold?: number;
  exclusions?: WafExclusion[];
}

export interface WafConfig {
  mode: "detect" | "block";
  paranoia: number;
  threshold: number;
  methods?: string;
  inspectBytes: number;
  onOversize: string;
  onError: string;
  exclusions?: WafExclusion[];
}

export interface WafView {
  policy: WafPolicy;
  own: boolean;
  effective: WafConfig;
  on: boolean;
  inherited: WafConfig;
  inheritedOn: boolean;
  flag: boolean;
  routersWithout: string[] | null;
  engines: number;
  enginesMax: number;
  version: string;
  canEdit: boolean;
}

export interface WafRule {
  id: number;
  message: string;
  category: string;
  severity?: string;
  paranoia: number;
  file: string;
  line: number;
  docs: string;
}

export interface WafApi {
  rules(): Promise<{ version: string; rules: WafRule[] }>;
  view(resourceId: string): Promise<WafView>;
  addExclusion(resourceId: string, e: WafExclusion): Promise<WafView>;
}

const enc = encodeURIComponent;

/** Where "Open rule docs" goes: the server redirects to waf.rule_docs_url. */
export const ruleDocs = (id: number) => `/v1/waf/rules/${id}/docs`;

const live: WafApi = {
  rules: () => call("GET", "/v1/waf/rules"),
  view: (rid) => call("GET", `/v1/resources/${enc(rid)}/waf`),
  addExclusion: (rid, e) => call("POST", `/v1/resources/${enc(rid)}/waf/exclusions`, e),
};

// ---- mock ----

function mockWaf(): WafApi {
  const rules: WafRule[] = [
    [913100, "Found User-Agent associated with security scanner", "Scanner detection", 1],
    [930100, "Path Traversal Attack (/../) or (/.../)", "Local file inclusion", 1],
    [932100, "Remote Command Execution: Unix Command Injection", "Remote code execution", 1],
    [941100, "XSS Attack Detected via libinjection", "Cross-site scripting", 1],
    [942100, "SQL Injection Attack Detected via libinjection", "SQL injection", 1],
    [942190, "Detects MSSQL code execution and information gathering attempts", "SQL injection", 1],
    [942430, "Restricted SQL Character Anomaly Detection (args): # of special characters exceeded (12)", "SQL injection", 2],
  ].map(([id, message, category, paranoia]) => ({ id: id as number, message: message as string, category: category as string, paranoia: paranoia as number, severity: "CRITICAL", file: `REQUEST-${String(id).slice(0, 3)}.conf`, line: 1, docs: "https://coreruleset.org/docs/" }));
  const inherited: WafConfig = { mode: "detect", paranoia: 1, threshold: 5, inspectBytes: 131072, onOversize: "pass", onError: "pass" };
  const policies = new Map<string, WafPolicy>();
  const view = (rid: string): WafView => {
    const p = policies.get(rid) ?? {};
    return {
      policy: p,
      own: policies.has(rid),
      effective: { ...inherited, mode: p.mode || inherited.mode, paranoia: p.paranoia || inherited.paranoia, threshold: p.threshold || inherited.threshold, exclusions: p.exclusions },
      on: p.enabled ?? false,
      inherited,
      inheritedOn: false,
      flag: true,
      routersWithout: [],
      engines: 1,
      enginesMax: 16,
      version: "v4.30.0",
      canEdit: true,
    };
  };
  return {
    rules: async () => ({ version: "v4.30.0", rules }),
    view: async (rid) => view(rid),
    addExclusion: async (rid, e) => {
      const p = { ...policies.get(rid) };
      const ex = [...(p.exclusions ?? [])];
      const i = ex.findIndex((x) => (x.path ?? "") === (e.path ?? ""));
      if (i < 0) ex.push(e);
      else ex[i] = { ...ex[i]!, rules: [...new Set([...ex[i]!.rules, ...e.rules])] };
      policies.set(rid, { ...p, exclusions: ex });
      return view(rid);
    },
  };
}

// ---- pick the backend ----

let override: WafApi | null = null;
let mock: WafApi | null = null;
const backend = (): WafApi => override ?? (bootMode() === "mock" ? (mock ??= mockWaf()) : live);

/** Tests: replace the backend. */
export function setWafApi(a: WafApi | null) {
  override = a;
}

export const wafApi = new Proxy({} as WafApi, {
  get:
    (_, k: keyof WafApi) =>
    (...args: unknown[]) =>
      (backend()[k] as (...a: unknown[]) => unknown)(...args),
}) as WafApi;

export const wafRulesKey = ["waf.rules"] as const;
export const wafViewKey = (rid: string) => ["waf.view", rid] as const;
