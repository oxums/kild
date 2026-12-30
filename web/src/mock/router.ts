// Mock router backend (?mock=1): maintenance, pages and certificates in
// memory, and a small evaluator for Try a request (path, method and header
// tests; the server's evaluator is core/router/eval.go).
import { ApiError } from "@/api/api";
import type { Certificate, Cond, MaintenanceView, Pages, RouterApi, RouterFormat, Rule, TryResult } from "@/router/api";

const builtin = (h: string, p: string) => `<!doctype html><meta charset="utf-8"><body style="font:15px system-ui;display:grid;place-items:center;min-height:100vh"><main><h1>${h}</h1><p>${p}</p><small>{{status}} · request {{request_id}}</small></main>`;

const format: RouterFormat = {
  fields: ["path", "host", "method", "query", "header", "cookie", "ip", "country", "user_agent"],
  ops: ["equals", "glob", "prefix", "suffix", "contains", "regex", "in", "cidr", "exists"],
  actions: ["block", "redirect", "respond", "rewrite", "headers", "cache", "route"],
  terminal: ["block", "redirect", "respond"],
  supported: { fields: null, actions: null },
  placeholders: ["{path}", "{query}", "{uri}", "{host}"],
  pagePlaceholders: ["{{service}}", "{{retry_after}}", "{{request_id}}", "{{status}}", "{{state}}", "{{accent}}"],
  limits: { maxRules: 50, maxConditions: 20, maxValues: 100, maxBodyBytes: 65536, maxPattern: 512, maxPageBytes: 65536, maxBypass: 50 },
  builtinPages: {
    upstreamError: builtin("{{status}}", "{{service}} could not answer. Try again in a moment."),
    deploying: builtin("{{service}} is starting", "Try again in {{retry_after}} seconds."),
    waking: builtin("Starting", "{{service}} was asleep after a while without traffic and is starting again."),
    maintenance: builtin("{{service}} is down for maintenance", "Back shortly. Try again in {{retry_after}} seconds."),
    failed: builtin("Deploy failed", "The latest deploy of {{service}} failed. Its owner can open the deploy's logs in Kild."),
    crashed: builtin("Crashed", "{{service}} stopped: its process exited and was not restarted. Its owner can open its logs in Kild, then deploy again."),
    paused: builtin("Paused", "{{service}} is paused, so nothing answers here right now. It answers again once its owner resumes it in Kild."),
    offline: builtin("Offline", "{{service}} is paused, so nothing answers here right now. This page checks again by itself; its owner can resume it in Kild (Sandboxes › Resume)."),
    building: `<!doctype html><meta charset="utf-8"><body style="margin:0;min-height:100vh;background:#111112;color:#f4f4f5;font:16px system-ui;display:flex;flex-direction:column;justify-content:space-between;padding:48px;box-sizing:border-box"><h1 style="margin:0;font-size:72px">{{state}}</h1><p>Retrying in <b style="color:{{accent}}">{{retry_after}}s</b></p>`,
  },
  building: { enabled: true, enabledFrom: "default", retryAfter: 5, accent: "#8f86f7" },
  tracing: false,
};

function test(c: Cond, req: { method: string; path: string; headers: Record<string, string> }): boolean {
  if (c.all?.length) return c.all.every((x) => test(x, req)) !== !!c.not;
  if (c.any?.length) return c.any.some((x) => test(x, req)) !== !!c.not;
  const v = c.field === "path" ? req.path : c.field === "method" ? req.method : c.field === "header" ? (req.headers[c.key ?? ""] ?? "") : "";
  const ok =
    c.op === "equals" ? v === c.value
    : c.op === "prefix" ? v.startsWith(c.value ?? "")
    : c.op === "suffix" ? v.endsWith(c.value ?? "")
    : c.op === "contains" ? v.includes(c.value ?? "")
    : c.op === "in" ? (c.values ?? []).includes(v)
    : c.op === "exists" ? v !== ""
    : c.op === "regex" ? new RegExp(c.value ?? "").test(v)
    : false;
  return ok !== !!c.not;
}

export function mockRouter(): RouterApi {
  const maint = new Map<string, MaintenanceView>();
  const pages = new Map<string, Pages>();
  const now = Date.now();
  const certs: Certificate[] = [
    {
      id: "cert_demo",
      projectId: "",
      name: "example.com (EV)",
      hosts: ["example.com", "www.example.com"],
      subject: "CN=example.com",
      issuer: "CN=DigiCert EV RSA CA G2",
      notBefore: new Date(now - 300 * 86_400_000).toISOString(),
      notAfter: new Date(now + 12 * 86_400_000).toISOString(),
      fingerprint: "9f2c…",
      keyType: "RSA 2048",
      selfSigned: false,
      trusted: true,
      chainLength: 2,
      inUse: ["www.example.com"],
      createdAt: new Date(now - 300 * 86_400_000).toISOString(),
      updatedAt: new Date(now - 300 * 86_400_000).toISOString(),
    },
  ];
  return {
    format: async () => format,
    async tryRequest(_rid, r, rules: Rule[] = []): Promise<TryResult> {
      const u = new URL(r.url || "/", "http://example.invalid");
      const req = { method: (r.method ?? "GET").toUpperCase(), path: u.pathname, headers: r.headers ?? {} };
      const steps: NonNullable<TryResult["result"]>["steps"] = [];
      let decided: Rule | undefined;
      for (const rule of rules) {
        if (rule.disabled || decided) {
          steps.push({ ruleId: rule.id, name: rule.name, matched: false, skipped: true });
          continue;
        }
        const m = !rule.when || test(rule.when, req);
        steps.push({ ruleId: rule.id, name: rule.name, matched: m, why: [m ? "✓ matched (mock)" : "✗ no match (mock)"] });
        if (m && ["block", "redirect", "respond"].includes(rule.then.type)) decided = rule;
      }
      const t = decided?.then;
      return {
        valid: true,
        result: {
          outcome: t ? (t.type as "block" | "redirect" | "respond") : "service",
          decidedBy: decided?.id,
          status: t ? (t.status ?? (t.type === "block" ? 403 : t.type === "redirect" ? 302 : 200)) : undefined,
          location: t?.location,
          path: u.pathname + u.search,
          steps,
        },
      };
    },
    hits: async (_rid, hours) => ({ since: new Date(Date.now() - hours * 3_600_000).toISOString(), hits: {} }),
    maintenance: async (rid) => maint.get(rid) ?? { enabled: false, active: false, teamBypass: false, teamDefault: false, teamDefaultFrom: "default" },
    async setMaintenance(rid, m) {
      const v: MaintenanceView = {
        ...m,
        active: m.enabled && (!m.startsAt || new Date(m.startsAt).getTime() <= Date.now()),
        updatedAt: new Date().toISOString(),
        teamBypass: m.allowTeam ?? false,
        teamDefault: false,
        teamDefaultFrom: "default",
      };
      maint.set(rid, v);
      return v;
    },
    async bypassLink(rid, path = "/") {
      const m = maint.get(rid);
      if (!m?.enabled) throw new ApiError(409, "Maintenance is off", "This service is not in maintenance, so its address already reaches the app. Open it directly.");
      if (!m.teamBypass) throw new ApiError(409, "Team members don't get through", 'Turn on "Team members get through" in the Router tab first.');
      return { url: `https://example.com${path}${path.includes("?") ? "&" : "?"}kild_bypass=mock`, expiresAt: new Date(Date.now() + 12 * 3_600_000).toISOString() };
    },
    projectPages: async (pid) => pages.get(pid) ?? {},
    async setProjectPages(pid, p) {
      pages.set(pid, p);
      return p;
    },
    certificates: async (pid) => certs.map((c) => ({ ...c, projectId: pid })),
    async uploadCertificate() {
      throw new ApiError(422, "Not in the mock", "Uploading checks the chain on the server; run `kild server` to try it.");
    },
    async replaceCertificate() {
      throw new ApiError(422, "Not in the mock", "Uploading checks the chain on the server; run `kild server` to try it.");
    },
    async createCSR(pid, hosts) {
      const c: Certificate = { ...certs[0]!, id: `cert_${certs.length}`, projectId: pid, name: hosts[0] ?? "request", hosts, pending: true, csr: "-----BEGIN CERTIFICATE REQUEST-----\nMIIB…(mock)\n-----END CERTIFICATE REQUEST-----\n", inUse: [] };
      certs.push(c);
      return c;
    },
    async deleteCertificate(id) {
      const i = certs.findIndex((c) => c.id === id);
      if (i >= 0) certs.splice(i, 1);
    },
  };
}
