// The in-browser static sites backend (?mock=1), mirroring core/api/ops_static.go
// closely enough for every screen: the site view (kept deployments, live
// pointer, parsed rules with warnings), a deployment's files, the resumable
// upload (offer, send what is missing with progress, commit), the rollback
// and the build detection. Deployments go through the MockServer, so their
// events reach the canvas and the panel like real ones.
//
// Try: a site whose name contains "big" has 20,000 files (the Files tab's
// virtual list); a repository named like astro, vite, next or hugo is
// detected as that framework; a file named fail.txt in an upload fails its
// first two sends (retries), and offline.txt never arrives (the upload stops
// with Resume).
import { ApiError } from "@/api/api";
import type { Deployment } from "@/api/types";
import { getSetting } from "@/settings/store";
import type { CommitView, Detected, Entry, RuleWarning, StaticApi, StaticDeploy, StaticFile, StaticSite, UploadView } from "@/static/api";
import { mockServer } from "./index";
import type { MockServer } from "./server";

interface Meta {
  files: StaticFile[];
  origin: "upload" | "build";
  by: string;
}

interface Upload {
  id: string;
  site: string;
  entries: Entry[];
  message?: string;
  expiresAt: number;
}

const KEEP = 20;
const LIMITS = { files: 20_000, fileBytes: 25 << 20, siteBytes: 1 << 30 };
const TTL = 24 * 3_600_000;

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function lag() {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  await sleep(lo + Math.random() * Math.max(0, hi - lo));
}

/** A stable fake SHA-256 for a string. */
function fakeHash(s: string): string {
  let out = "";
  let h = 2166136261;
  for (let round = 0; out.length < 64; round++) {
    for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619) >>> 0;
    h = Math.imul(h ^ round, 2654435761) >>> 0;
    out += h.toString(16).padStart(8, "0");
  }
  return out.slice(0, 64);
}

const TYPES: Record<string, string> = {
  html: "text/html; charset=utf-8",
  css: "text/css; charset=utf-8",
  js: "text/javascript; charset=utf-8",
  mjs: "text/javascript; charset=utf-8",
  json: "application/json",
  svg: "image/svg+xml",
  png: "image/png",
  jpg: "image/jpeg",
  webp: "image/webp",
  ico: "image/x-icon",
  woff2: "font/woff2",
  txt: "text/plain; charset=utf-8",
  xml: "application/xml",
  wasm: "application/wasm",
};
const typeOf = (p: string) => TYPES[p.slice(p.lastIndexOf(".") + 1).toLowerCase()] ?? "application/octet-stream";
const compressible = (t: string) => /^(text\/|application\/(javascript|json|xml|wasm)|image\/svg)/.test(t);
const hashedName = (p: string) => /[.-][0-9a-zA-Z_]{8,}\.[a-z0-9]+$/.test(p);

function fileOf(path: string, size: number, hash = fakeHash(path + size)): StaticFile {
  const p = path.startsWith("/") ? path : `/${path}`;
  const type = typeOf(p);
  return { path: p, size, type, hash, gzip: compressible(type) && size >= 1024, immutable: hashedName(p) && p.startsWith("/assets/") };
}

/** A believable Vite build; `big` adds a docs tree up to 20,000 files. */
function demoFiles(seed: string, big: boolean): StaticFile[] {
  const v = fakeHash(seed).slice(0, 8);
  const out = [
    fileOf("index.html", 1_840),
    fileOf("404.html", 1_120),
    fileOf("about.html", 2_310),
    fileOf("pricing.html", 3_990),
    fileOf("favicon.svg", 690),
    fileOf("robots.txt", 64),
    fileOf("sitemap.xml", 1_410),
    fileOf(`assets/index-${v}.js`, 148_210),
    fileOf(`assets/vendor-${fakeHash(seed + "v").slice(0, 8)}.js`, 402_118),
    fileOf(`assets/index-${fakeHash(seed + "c").slice(0, 8)}.css`, 28_744),
    fileOf("assets/hero.webp", 211_402),
    fileOf("assets/inter-var.woff2", 98_412),
    { ...fileOf("assets/logo.svg", 3_022), brotli: true },
  ];
  const n = big ? 20_000 - out.length : 60;
  for (let i = 0; i < n; i++) out.push(fileOf(`docs/${["guide", "api", "blog", "changelog"][i % 4]}/page-${String(i).padStart(5, "0")}.html`, 900 + ((i * 7919) % 14_000)));
  return out.sort((a, b) => (a.path < b.path ? -1 : 1));
}

const REDIRECTS = [
  { line: 1, from: "/blog/*", to: "/news/:splat", status: 301 },
  { line: 2, from: "/docs", to: "/docs/guide/page-00000.html", status: 302 },
  { line: 4, from: "/api/*", to: "https://api.example.com/:splat", status: 200, force: true },
  { line: 5, from: "/*", to: "/index.html", status: 200 },
];
const HEADERS = [
  { line: 1, path: "/*", set: [["X-Frame-Options", "DENY"], ["Referrer-Policy", "strict-origin-when-cross-origin"]] as [string, string][] },
  { line: 5, path: "/assets/*", set: [["Cache-Control", "public, max-age=31536000, immutable"]] as [string, string][] },
];
const WARNINGS: RuleWarning[] = [
  { file: "_redirects", line: 3, text: "Line 3 has a status Kild doesn't know (307x): write 301, 302, 303, 307, 308, 200 (a rewrite) or 404." },
  { file: "_redirects", line: 5, text: "This rule rewrites every path to /index.html: for a single-page app, turn on Settings › Serving › Single-page app instead; it leaves missing files with an extension as 404." },
  { file: "_headers", text: "2 dot files were left out (.env, .DS_Store): static.dotfiles serves only .well-known." },
];

/** A deployment's preview address, as core/static.PreviewHost makes it ({deployment}--{site}.<ui.forms.domains.base>, D308). */
export function mockPreviewUrl(deploymentId: string, generatedHost: string | undefined, name: string): string {
  const site = (generatedHost?.split(".")[0] || name)
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  const id = deploymentId.replace(/^dep_/, "").toLowerCase().replace(/[^a-z0-9-]/g, "");
  const label = `${id}--${site.slice(0, Math.max(0, 61 - id.length))}`.replace(/-+$/, "");
  return `https://${label}.kild.localhost`;
}

let instance: StaticApi | null = null;

export function mockStatic(): StaticApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockStatic(server));
}

export function createMockStatic(server: MockServer): StaticApi {
  const meta = new Map<string, Meta>();
  const known = new Map<string, Set<string>>(); // site → hashes it has
  const uploads = new Map<string, Upload>();
  const failures = new Map<string, number>();

  const resource = (id: string) => {
    const r = server.headResource(id);
    if (!r) throw new ApiError(404, "Site not found", `No static site with id ${id} is deployed here. Deploy the staged changes first.`, "not_found");
    if (r.kind !== "static") throw new ApiError(400, "Not a static site", `${r.name} is a ${r.kind}, not a static site.`, "invalid");
    return r;
  };
  const deps = (id: string) => server.state.deployments.filter((d) => d.resourceId === id).sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));

  /** A deployment's files: what it uploaded, else a build of the repository, else the files it replaced (a redeploy). */
  const metaOf = (d: Deployment, all: Deployment[]): Meta | undefined => {
    const m = meta.get(d.id);
    if (m) return m;
    if (d.state === "failed" || d.state === "cancelled" || d.state === "skipped") return undefined;
    const r = server.headResource(d.resourceId);
    if (d.rollbackOf) {
      const from = all.find((x) => x.id === d.rollbackOf);
      const fm = from && metaOf(from, all);
      if (fm) meta.set(d.id, fm);
      return fm;
    }
    if (r?.source?.repo) {
      const made: Meta = { files: demoFiles(d.id, r.name.toLowerCase().includes("big")), origin: "build", by: d.triggeredByName ?? d.triggeredBy ?? "" };
      meta.set(d.id, made);
      return made;
    }
    const older = all.find((x) => Date.parse(x.createdAt) < Date.parse(d.createdAt) && meta.has(x.id));
    const prev = older && meta.get(older.id);
    if (prev) meta.set(d.id, prev);
    return prev;
  };

  const view = (id: string): StaticSite => {
    const r = resource(id);
    const all = deps(id);
    const live = all.find((d) => d.state === "active" && metaOf(d, all));
    let kept = 0;
    const rows: StaticDeploy[] = [];
    const generated = r.appliedDomains?.find((x) => x.kind === "generated")?.host;
    const previewsOff = r.name.toLowerCase().includes("nopreview") ? "Deployment previews are off (static.previews.enabled). Turn them on: kild config set static.previews.enabled true" : undefined;
    for (const d of all) {
      const m = metaOf(d, all);
      const isKept = !!m && kept < KEEP && d.state !== "failed";
      if (isKept) kept++;
      const inFlight = ["queued", "waiting", "building", "deploying"].includes(d.state);
      if (!isKept && !inFlight && d.state !== "failed") continue;
      const isLive = d.id === live?.id;
      rows.push({
        deploymentId: d.id,
        state: d.state,
        title: d.title,
        message: d.message,
        createdAt: d.createdAt,
        by: m?.by || d.triggeredByName || d.triggeredBy,
        live: isLive,
        kept: isKept,
        canRollback: isKept && !isLive && !inFlight && d.state !== "failed",
        files: m?.files.length ?? 0,
        bytes: m?.files.reduce((n, f) => n + f.size, 0) ?? 0,
        origin: m?.origin ?? (r.source?.repo ? "build" : "upload"),
        commit: d.commitSha,
        branch: r.source?.branch || (r.source?.repo ? "main" : undefined),
        previewUrl: !previewsOff && m && (isKept || isLive || inFlight) ? mockPreviewUrl(d.id, generated, r.name) : undefined,
      });
    }
    const host = r.appliedDomains?.[0]?.host;
    const withRules = !!live && !r.name.toLowerCase().includes("plain");
    return {
      id,
      name: r.name,
      environmentId: r.environmentId,
      url: host ? `https://${host}` : r.url,
      repo: r.source?.repo,
      live: rows.find((x) => x.live),
      deployments: rows,
      rules: withRules ? { redirects: REDIRECTS, headers: HEADERS, warnings: WARNINGS } : { redirects: [], headers: [], warnings: [] },
      serve: { running: !r.name.toLowerCase().includes("down"), addr: "127.0.0.1:7391", pid: 4242, version: "dev", since: new Date(Date.now() - 3_600_000).toISOString(), reason: r.name.toLowerCase().includes("down") ? "kild static-serve exited 3 times in a minute: the address 127.0.0.1:7391 is in use. Free the port, or set static.serve.addr to another and restart Kild." : undefined },
      limits: LIMITS,
      keep: KEEP,
      settings: (r.config ?? {}) as StaticSite["settings"],
      previewsOff,
    };
  };

  const uploadView = (u: Upload): UploadView => {
    const have = known.get(u.site) ?? new Set();
    const missing: string[] = [];
    let missingBytes = 0;
    const seen = new Set<string>();
    for (const e of u.entries) {
      if (have.has(e.hash) || seen.has(e.hash)) continue;
      seen.add(e.hash);
      missing.push(e.hash);
      missingBytes += e.size;
    }
    return { deploy: u.id, missing, missingBytes, files: u.entries.length, bytes: u.entries.reduce((n, e) => n + e.size, 0), expiresAt: new Date(u.expiresAt).toISOString() };
  };
  const getUpload = (site: string, id: string) => {
    const u = uploads.get(id);
    if (!u || u.site !== site || u.expiresAt < Date.now())
      throw new ApiError(404, "Upload not found", "This upload is unknown, belongs to another site, or expired (static.upload.ttl). Start it again: only what the server lacks is sent.", "no_upload");
    return u;
  };

  return {
    async site(id) {
      await lag();
      return view(id);
    },
    async files(id, deployment) {
      await lag();
      const v = view(id);
      const dep = deployment || v.live?.deploymentId;
      if (!dep) throw new ApiError(404, "Nothing is live", "This site has no live deployment yet. Deploy it first: kild up --static ./dist, or connect a repository.", "not_live");
      const row = v.deployments.find((d) => d.deploymentId === dep);
      const m = meta.get(dep);
      if (!row?.kept || !m) throw new ApiError(404, "Files not kept", `Kild keeps the files of the newest ${KEEP} deployments (static.deployments.keep); this one's were cleaned up.`, "not_kept");
      return { deploymentId: dep, files: m.files, bytes: m.files.reduce((n, f) => n + f.size, 0) };
    },
    async start(id, files, message) {
      await lag();
      resource(id);
      if (files.length > LIMITS.files) throw new ApiError(413, "Over a limit", `The upload has ${files.length} files; a site may have ${LIMITS.files} (static.files.max).`, "too_large");
      const big = files.find((f) => f.size > LIMITS.fileBytes);
      if (big) throw new ApiError(413, "Over a limit", `${big.path} is ${big.size} bytes; the largest file a site may serve is ${LIMITS.fileBytes} (static.file.max_bytes). Put large media in a bucket.`, "too_large");
      const bad = files.find((f) => !f.path || f.path.split("/").some((s) => s === ".." || s === "." || s === "") || f.path.includes("\\"));
      if (bad) throw new ApiError(400, "Bad file list", `The path "${bad.path}" is not a clean relative path: send paths like assets/app.js.`, "bad_files");
      const u: Upload = { id: server.newId("upl"), site: id, entries: files, message, expiresAt: Date.now() + TTL };
      uploads.set(u.id, u);
      return uploadView(u);
    },
    async upload(id, deploy) {
      await lag();
      return uploadView(getUpload(id, deploy));
    },
    async put(hash, deploy, body, o) {
      const u = uploads.get(deploy);
      if (!u) throw new ApiError(404, "Upload not found", "Name a started upload with ?deploy=. It may have expired (static.upload.ttl): start it again.", "no_upload");
      const e = u.entries.find((x) => x.hash === hash);
      if (!e) throw new ApiError(400, "Not in this upload", "Send only files the upload listed (its missing hashes).", "not_in_upload");
      if (body.size !== e.size) throw new ApiError(400, "Wrong size", `The upload listed this file as ${e.size} bytes; the request sends ${body.size}.`, "bad_size");
      const steps = Math.max(1, Math.min(8, Math.ceil(body.size / 65_536)));
      for (let i = 1; i <= steps; i++) {
        if (o?.signal?.aborted) throw new DOMException("Upload cancelled", "AbortError");
        await sleep(40 + Math.random() * 80);
        o?.onProgress?.(Math.round((body.size * i) / steps));
      }
      const name = e.path.slice(e.path.lastIndexOf("/") + 1);
      if (name === "offline.txt") throw new ApiError(0, "Can't reach the Kild server", "The file's upload was cut off. Check your connection; the upload retries and resumes on its own.");
      if (name === "fail.txt" && (failures.get(hash) ?? 0) < 2) {
        failures.set(hash, (failures.get(hash) ?? 0) + 1);
        throw new ApiError(503, "Server busy", "The server is restarting. Try again in a moment.", "unavailable");
      }
      const have = known.get(u.site) ?? new Set<string>();
      have.add(hash);
      known.set(u.site, have);
    },
    async commit(id, deploy): Promise<CommitView> {
      await lag();
      const u = getUpload(id, deploy);
      const v = uploadView(u);
      if (v.missing.length) {
        const paths = u.entries.filter((e) => v.missing.includes(e.hash)).map((e) => e.path);
        throw new ApiError(409, "Files not sent", `${paths.length} files were not sent: ${paths.slice(0, 3).join(", ")}${paths.length > 3 ? "…" : ""}. Send them and commit again.`, "missing_files");
      }
      const warnings: RuleWarning[] = [];
      const files = u.entries
        .filter((e) => {
          const dot = e.path.split("/").some((s) => s.startsWith(".")) && !e.path.startsWith(".well-known/");
          if (dot) warnings.push({ file: e.path, text: `${e.path} was left out: static.dotfiles serves only .well-known.` });
          return !dot && e.path !== "_redirects" && e.path !== "_headers";
        })
        .map((e) => fileOf(e.path, e.size, e.hash));
      const d = server.createDeployment(id, { title: u.message || `Upload by ${server.state.user.name}`, skipBuild: true });
      meta.set(d.id, { files, origin: "upload", by: server.state.user.name });
      uploads.delete(deploy);
      const site = server.headResource(id);
      return { deployment: d, warnings, previewUrl: site?.name.toLowerCase().includes("nopreview") ? undefined : mockPreviewUrl(d.id, site?.appliedDomains?.find((x) => x.kind === "generated")?.host, site?.name ?? "site") };
    },
    async rollback(id, deployment) {
      await lag();
      const v = view(id);
      const t = v.deployments.find((d) => d.deploymentId === deployment);
      if (!t) throw new ApiError(400, "Not this site's deployment", `Pick a deployment from this site's Deployments tab (GET /v1/static/${id}).`, "other_site");
      if (!t.kept) throw new ApiError(409, "Files not kept", `Kild keeps the files of the newest ${KEEP} deployments (static.deployments.keep); this one's were cleaned up, so it cannot be rolled back to.`, "not_kept");
      const d = server.createDeployment(id, { title: `Rollback to ${t.title}`, rollbackOf: deployment, skipBuild: true, commitSha: t.commit });
      const m = meta.get(deployment);
      if (m) meta.set(d.id, m);
      return d;
    },
    async detect(input): Promise<Detected> {
      await lag();
      await lag();
      const n = input.repo.toLowerCase();
      const fw = ["astro", "vite", "next", "nuxt", "hugo", "docusaurus", "sveltekit", "gatsby", "eleventy"].find((f) => n.includes(f)) ?? (n.includes("site") || n.includes("web") ? "vite" : "");
      const out: Record<string, string> = { astro: "dist", vite: "dist", next: "out", nuxt: ".output/public", hugo: "public", docusaurus: "build", sveltekit: "build", gatsby: "public", eleventy: "_site" };
      const notes: string[] = [];
      if (fw === "next") notes.push("Next.js builds a static site only with output: 'export' in next.config.js; without it the build has no out folder. Pages that need a server (API routes, server actions) need a service instead.");
      if (fw === "hugo") notes.push("hugo is not in the default build image (Node). Set Settings > Build > Build image to one that has it, e.g. hugomods/hugo.");
      if (!fw) notes.push("No framework was found. If the repository holds the finished site, set Output directory to the folder with index.html (. for the root) and leave the build command empty.");
      return {
        framework: fw || undefined,
        buildCommand: fw === "hugo" ? "hugo --minify" : fw === "nuxt" ? "npx nuxi generate" : fw ? "npm run build" : undefined,
        outputDirectory: out[fw] ?? "dist",
        notes,
      };
    },
  };
}
