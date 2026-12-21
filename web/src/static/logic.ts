// Pure logic of the static site screens, tested in logic.test.ts.
import type { DeploymentState } from "@/api/types";
import type { HeaderRule, ProxyRule, Redirect, RuleWarning, StaticDeploy, StaticFile } from "./api";

/** In flight: not finished, not live. */
export const IN_FLIGHT: ReadonlySet<DeploymentState> = new Set(["queued", "waiting", "building", "deploying"]);

/** Whether "Roll back to this" is offered, and if not, why (the disabled menu row's reason). */
export function rollbackBlock(d: StaticDeploy, keep: number): string | false {
  if (d.live) return "This deployment is live already";
  if (IN_FLIGHT.has(d.state)) return "It is still on its way";
  if (!d.kept) return `Its files were cleaned up: Kild keeps the newest ${keep} deployments (static.deployments.keep)`;
  if (!d.canRollback) return d.state === "failed" ? "It failed, so it never went live" : "It never went live";
  return false;
}

/** Whether the deployment has a preview address, and if not, why (the disabled menu row's reason). */
export function previewBlock(d: Pick<StaticDeploy, "previewUrl" | "kept" | "live" | "state">, site: { previewsOff?: string; keep: number }): string | false {
  if (d.previewUrl) return false;
  if (site.previewsOff) return site.previewsOff;
  if (IN_FLIGHT.has(d.state)) return "It gets one once its files are stored";
  if (d.state === "failed" || d.state === "cancelled") return "It stored no files to preview";
  if (!d.kept && !d.live) return `Its files were cleaned up: Kild keeps the newest ${site.keep} deployments (static.deployments.keep)`;
  return "It is older than static.previews.max_age";
}

/** The row's state: the live deployments list is fresher than the site view, when it knows the deployment. */
export function mergeStates(rows: StaticDeploy[], fresh: { id: string; state: DeploymentState }[] | undefined): StaticDeploy[] {
  if (!fresh?.length) return rows;
  const by = new Map(fresh.map((d) => [d.id, d.state]));
  return rows.map((r) => {
    const s = by.get(r.deploymentId);
    return s && s !== r.state ? { ...r, state: s } : r;
  });
}

/** "upload", "main · 3f2a1b9", "build". */
export function originLabel(d: Pick<StaticDeploy, "origin" | "commit" | "branch">): string {
  if (d.origin === "upload") return "Upload";
  const sha = d.commit?.slice(0, 7);
  if (d.branch && sha) return `${d.branch} · ${sha}`;
  return sha ?? d.branch ?? (d.origin === "build" ? "Build" : "");
}

/** "1 file", "1,204 files". */
export const filesLabel = (n: number) => `${n.toLocaleString("en-US")} ${n === 1 ? "file" : "files"}`;

/** A file's kind for the Files tab's Type column: the content type's short form. */
export function typeLabel(t: string, path: string): string {
  const ct = t.split(";")[0]!.trim().toLowerCase();
  const short: Record<string, string> = {
    "text/html": "HTML",
    "text/css": "CSS",
    "text/javascript": "JS",
    "application/javascript": "JS",
    "application/json": "JSON",
    "application/manifest+json": "Manifest",
    "application/xml": "XML",
    "text/xml": "XML",
    "text/plain": "Text",
    "image/svg+xml": "SVG",
    "application/wasm": "Wasm",
    "font/woff2": "WOFF2",
    "font/woff": "WOFF",
  };
  if (short[ct]) return short[ct]!;
  if (ct.startsWith("image/")) return ct.slice(6).toUpperCase();
  if (ct.startsWith("font/")) return ct.slice(5).toUpperCase();
  const ext = path.includes(".") ? path.slice(path.lastIndexOf(".") + 1) : "";
  return ext && ext.length <= 5 ? ext.toUpperCase() : ct || "File";
}

/**
 * Files matching the filter: every space-separated word must appear in the
 * path (case-insensitive); a word starting with "." matches the extension, and
 * "is:hashed", "is:gzip", "is:br" pick by badge.
 */
export function filterFiles(files: StaticFile[], q: string): StaticFile[] {
  const words = q.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return files;
  return files.filter((f) => {
    const p = f.path.toLowerCase();
    return words.every((w) => {
      if (w === "is:hashed" || w === "is:immutable") return !!f.immutable;
      if (w === "is:gzip") return !!f.gzip;
      if (w === "is:br" || w === "is:brotli") return !!f.brotli;
      if (w.startsWith(".") && !w.includes("/")) return p.endsWith(w);
      return p.includes(w);
    });
  });
}

/** The site URL for a path: "https://a.example" + "/b c.html" with each segment escaped. */
export function fileUrl(site: string | undefined, path: string): string | undefined {
  if (!site) return undefined;
  const p = path
    .split("/")
    .map((s) => encodeURIComponent(s))
    .join("/");
  return site.replace(/\/+$/, "") + (p.startsWith("/") ? p : `/${p}`);
}

/** Warnings by file and line ("_redirects:4"), and the ones without a line. */
export function warningsByLine(ws: RuleWarning[]): { at: Map<string, RuleWarning[]>; loose: RuleWarning[] } {
  const at = new Map<string, RuleWarning[]>();
  const loose: RuleWarning[] = [];
  for (const w of ws) {
    if (!w.line) {
      loose.push(w);
      continue;
    }
    const k = `${base(w.file)}:${w.line}`;
    at.set(k, [...(at.get(k) ?? []), w]);
  }
  return { at, loose };
}

const base = (f: string) => f.replace(/^\/+/, "");

export type RuleRow =
  | { kind: "redirect"; line: number; rule: Redirect; warnings: RuleWarning[] }
  | { kind: "header"; line: number; rule: HeaderRule; warnings: RuleWarning[] }
  /** A line the server could not use: only its warnings are known. */
  | { kind: "bad"; file: string; line: number; warnings: RuleWarning[] };

/** One file's rows in line order: its rules, with the warnings on their lines, and the lines that were dropped. */
export function ruleRows(file: "_redirects" | "_headers", redirects: Redirect[], headers: HeaderRule[], warnings: RuleWarning[]): RuleRow[] {
  const { at } = warningsByLine(warnings.filter((w) => base(w.file) === file));
  const rows: RuleRow[] = [];
  const used = new Set<number>();
  if (file === "_redirects")
    for (const r of redirects) {
      rows.push({ kind: "redirect", line: r.line, rule: r, warnings: at.get(`${file}:${r.line}`) ?? [] });
      used.add(r.line);
    }
  else
    for (const h of headers) {
      rows.push({ kind: "header", line: h.line, rule: h, warnings: at.get(`${file}:${h.line}`) ?? [] });
      used.add(h.line);
    }
  for (const [k, ws] of at) {
    const line = Number(k.slice(k.lastIndexOf(":") + 1));
    if (!used.has(line)) rows.push({ kind: "bad", file, line, warnings: ws });
  }
  return rows.sort((a, b) => a.line - b.line);
}

/** A proxy row's problem, or "" (the server's static.Config.Check). */
export function proxyPathError(path: string): string {
  const p = path.trim();
  if (!p) return "Write a path, like /api/*";
  if (!p.startsWith("/")) return "Start the path with /, like /api/*";
  if (/[\s\\?#]/.test(p)) return "A path has no spaces, \\, ? or #";
  if (p.slice(0, -1).includes("*")) return "A * goes only at the end, like /api/*";
  return "";
}

/** Every row's problem, by index: a bad path, a missing service, or a path given twice. */
export function proxyErrors(rows: ProxyRule[], services: ReadonlySet<string> | undefined): Record<number, { path?: string; service?: string }> {
  const out: Record<number, { path?: string; service?: string }> = {};
  const seen = new Map<string, number>();
  rows.forEach((r, i) => {
    const e: { path?: string; service?: string } = {};
    const pe = proxyPathError(r.path);
    if (pe) e.path = pe;
    else {
      const k = r.path.trim();
      if (seen.has(k)) e.path = `Row ${seen.get(k)! + 1} already sends ${k}`;
      else seen.set(k, i);
    }
    if (!r.service) e.service = "Pick the service that answers";
    else if (services && !services.has(r.service)) e.service = "Not a service or function of this environment any more";
    if (e.path || e.service) out[i] = e;
  });
  return out;
}

/**
 * The folder to deploy when the one dropped has no index.html at its root
 * but a usual build folder inside it does (people drop the project, not dist).
 */
export function suggestRoot(paths: readonly string[]): string | null {
  const set = new Set(paths);
  if (set.has("index.html")) return null;
  for (const d of ["dist", "build", "out", "public", "_site", "site", "www"]) if (set.has(`${d}/index.html`)) return d;
  return null;
}

/** "3 of 12 files · 1.2 MB of 4 MB" style numbers for the upload row, as a 0..1 share. */
export function share(done: number, total: number): number {
  if (total <= 0) return 1;
  return Math.min(1, Math.max(0, done / total));
}
