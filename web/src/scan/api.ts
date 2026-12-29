// Image scanning REST seam (core/api/ops_scan.go, D203). Same transport as
// envs: session cookie, Idempotency-Key on POST, problems as ApiError with
// the server's what / why / fix. Live: scan.report on env.<id>, scan.tool on
// instance.
import { bootMode } from "@/app/boot";
import { call, enc, get, send } from "@/envs/api";
import type {
  ScanCounts,
  ScanDeploymentScan,
  ScanEnvironmentScan,
  ScanFinding,
  ScanIgnore,
  ScanProblem,
  ScanServiceScan,
  ScanTool,
  ScanToolsView,
} from "@/gen/api/types.gen";

export type { ScanCounts, ScanDeploymentScan, ScanEnvironmentScan, ScanFinding, ScanIgnore, ScanProblem, ScanServiceScan, ScanTool, ScanToolsView };
export type Severity = ScanFinding["severity"];
export type IgnoreReason = ScanIgnore["reason"];
export type SbomFormat = "spdx" | "cyclonedx" | "syft";

/** Most severe first, as the report sorts them. */
export const SEVERITIES: Severity[] = ["critical", "high", "medium", "low", "negligible", "unknown"];

/** Dependabot's dismissal reasons (the server accepts exactly these). */
export const REASONS: { value: IgnoreReason; label: string; hint: string }[] = [
  { value: "not_used", label: "Not used", hint: "The vulnerable code is never reached" },
  { value: "tolerable_risk", label: "Tolerable risk", hint: "The risk is acceptable here" },
  { value: "inaccurate", label: "Inaccurate", hint: "The scanner matched the wrong package or version" },
  { value: "fix_started", label: "Fix started", hint: "An update is on its way" },
  { value: "no_bandwidth", label: "No bandwidth", hint: "Not now; look again at the expiry" },
];

export const scanKey = {
  deployment: (id: string) => ["scan", "deployment", id] as const,
  env: (id: string) => ["scan", "env", id] as const,
  ignores: (projectId: string) => ["scan", "ignores", projectId] as const,
  tools: ["scan", "tools"] as const,
};

/** ?mock=1: one service of the demo project has findings, so its card shows the shield. */
const mockEnvironment = async (id: string): Promise<ScanEnvironmentScan> => ({
  enabled: true,
  policy: "warn",
  severity: "high",
  services: id === "env_prod" ? [{ resourceId: "res_redis", deploymentId: "dep_redis_2", state: "done", flagged: 3, counts: { critical: 1, high: 2, medium: 4, low: 9, negligible: 0, unknown: 0, total: 16, fixable: 5 } }] : [],
});

export const scanApi = {
  deployment: (id: string) => get<ScanDeploymentScan>(`/v1/deployments/${enc(id)}/scan`),
  rescan: (id: string) => send<ScanDeploymentScan>("POST", `/v1/deployments/${enc(id)}/scan`, {}),
  environment: (id: string) => (bootMode() === "mock" ? mockEnvironment(id) : get<ScanEnvironmentScan>(`/v1/environments/${enc(id)}/scan`)),
  ignores: async (projectId: string) => (await get<{ ignores: ScanIgnore[] | null }>(`/v1/projects/${enc(projectId)}/scan/ignores`)).ignores ?? [],
  ignore: (projectId: string, body: { vuln: string; reason: IgnoreReason; note?: string; expires: string }) =>
    send<ScanIgnore>("POST", `/v1/projects/${enc(projectId)}/scan/ignores`, body),
  unignore: (projectId: string, id: string) => send<void>("DELETE", `/v1/projects/${enc(projectId)}/scan/ignores/${enc(id)}`),
  tools: () => get<ScanToolsView>("/v1/scan/tools"),
  download: (name: ScanTool["name"]) => send<ScanToolsView>("POST", `/v1/scan/tools/${enc(name)}/download`, {}),
  downloadAll: () => send<ScanToolsView>("POST", "/v1/scan/tools/download-all", {}),
  removeTool: (name: ScanTool["name"]) => send<ScanToolsView>("DELETE", `/v1/scan/tools/${enc(name)}`),
  checkTool: (name: ScanTool["name"]) => send<ScanTool>("POST", `/v1/scan/tools/${enc(name)}/check`, {}),
  /** Downloads a bill of materials as a file (the browser saves it). */
  async sbom(digest: string, platform: string, format: SbomFormat) {
    const res = await call(`/v1/images/${enc(digest)}/sbom?format=${format}&platform=${enc(platform)}`);
    const url = URL.createObjectURL(await res.blob());
    const a = Object.assign(document.createElement("a"), { href: url, download: `${digest.replace("sha256:", "").slice(0, 12)}.${format}.json` });
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 0);
  },
};
