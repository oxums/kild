// A bucket's public access and CORS rules (D164), the pure parts: presets,
// the S3 JSON and XML forms the raw view shows and reads (aws s3api
// put-bucket-cors, the R2 dashboard and Cloudflare API shapes are accepted
// too), validation that mirrors the server's (core/s3gw/access.go), the
// first-match tester, and public object URLs.
import type { Resource } from "@/api/types";

export const CORS_METHODS = ["GET", "HEAD", "PUT", "POST", "DELETE"] as const;
export type CorsMethod = (typeof CORS_METHODS)[number];

/** One rule, as the bucket's config.cors holds it (S3's CORSRule in camelCase). */
export interface CorsRule {
  id?: string;
  allowedOrigins: string[];
  allowedMethods: string[];
  allowedHeaders?: string[];
  exposeHeaders?: string[];
  /** Absent: setting s3.gateway.cors.max_age. */
  maxAgeSeconds?: number;
}

/** The access part of a bucket resource's config. */
export interface AccessConfig {
  publicRead: boolean;
  publicList: boolean;
  publicPrefixes: string[];
  cors: CorsRule[];
}

export function accessOf(config: Record<string, unknown> | undefined): AccessConfig {
  const c = (config ?? {}) as Partial<AccessConfig>;
  return { publicRead: !!c.publicRead, publicList: !!c.publicList, publicPrefixes: Array.isArray(c.publicPrefixes) ? c.publicPrefixes : [], cors: Array.isArray(c.cors) ? c.cors : [] };
}

// ---- presets ----

export interface CorsPreset {
  id: string;
  label: string;
  description: string;
  rules(o: { origins: string[] }): CorsRule[];
}

/** `https://<host>` of every web domain the environment serves (wildcard domains stay wildcards, one * as S3 allows). */
export function appOrigins(resources: Pick<Resource, "appliedDomains">[]): string[] {
  const out = new Set<string>();
  for (const r of resources) for (const d of r.appliedDomains ?? []) if (d.host) out.add(`https://${d.host}`);
  return [...out].sort();
}

export const corsPresets: CorsPreset[] = [
  {
    id: "read-any",
    label: "Any origin, read only",
    description: "Any site can fetch objects from a browser: fonts, images, JSON for a public bucket.",
    rules: () => [{ allowedOrigins: ["*"], allowedMethods: ["GET", "HEAD"], allowedHeaders: ["*"], exposeHeaders: ["ETag", "Content-Length", "Content-Type"] }],
  },
  {
    id: "my-apps",
    label: "My app's domains",
    description: "This environment's domains can read and upload with presigned URLs, multipart included (ETag exposed).",
    rules: ({ origins }) => [
      { allowedOrigins: origins.length ? origins : ["https://app.example.com"], allowedMethods: ["GET", "HEAD", "PUT", "POST", "DELETE"], allowedHeaders: ["*"], exposeHeaders: ["ETag", "x-amz-version-id"] },
    ],
  },
  {
    id: "dev",
    label: "Local development",
    description: "localhost and 127.0.0.1 on any port can read and upload.",
    rules: () => [{ allowedOrigins: ["http://localhost:*", "http://127.0.0.1:*"], allowedMethods: ["GET", "HEAD", "PUT", "POST", "DELETE"], allowedHeaders: ["*"], exposeHeaders: ["ETag"] }],
  },
];

// ---- validation (mirrors core/s3gw/access.go) ----

function originProblem(o: string): string | undefined {
  if (o === "*") return undefined;
  if ((o.match(/\*/g) ?? []).length > 1) return `${o} has more than one *; S3 allows one (https://*.example.com).`;
  const m = /^([a-z][a-z0-9+.-]*):\/\/(.+)$/i.exec(o);
  if (!m) return `${o} is not scheme://host[:port]; write it like https://app.example.com.`;
  if (/[/?#]/.test(m[2]!)) return `${o} has a path; an origin is only scheme://host[:port], so drop everything after the host.`;
  return undefined;
}

/** What is wrong with a rule, field by field (empty: fine). */
export function ruleProblems(r: CorsRule): Partial<Record<"id" | "allowedOrigins" | "allowedMethods" | "allowedHeaders" | "exposeHeaders" | "maxAgeSeconds", string>> {
  const p: ReturnType<typeof ruleProblems> = {};
  if ((r.id ?? "").length > 255) p.id = "At most 255 characters.";
  if (!r.allowedOrigins.length) p.allowedOrigins = "Add an origin like https://app.example.com, or * for any.";
  else for (const o of r.allowedOrigins) p.allowedOrigins ??= originProblem(o);
  if (!r.allowedMethods.length) p.allowedMethods = "Pick at least one method.";
  else for (const m of r.allowedMethods) if (!(CORS_METHODS as readonly string[]).includes(m)) p.allowedMethods ??= `${m} is not one of GET, HEAD, PUT, POST, DELETE.`;
  for (const h of r.allowedHeaders ?? []) if (!h.trim() || (h.match(/\*/g) ?? []).length > 1) p.allowedHeaders ??= `${h || "(empty)"}: a header name with at most one * (x-amz-*, or * for any).`;
  for (const h of r.exposeHeaders ?? []) if (!h.trim() || h.includes("*")) p.exposeHeaders ??= `${h || "(empty)"}: a header name without * (S3 refuses wildcards here), e.g. ETag.`;
  if (r.maxAgeSeconds !== undefined && (!Number.isInteger(r.maxAgeSeconds) || r.maxAgeSeconds < 0)) p.maxAgeSeconds = "Whole seconds, 0 or more.";
  return p;
}

/** The first problem of a rule list, "Rule 2: …", or undefined. */
export function corsProblem(rules: CorsRule[], maxRules = 100): string | undefined {
  if (rules.length > maxRules) return `${rules.length} rules, over the limit of ${maxRules} (s3.gateway.cors.max_rules). Merge rules that share origins.`;
  for (const [i, r] of rules.entries()) {
    const first = Object.values(ruleProblems(r)).find(Boolean);
    if (first) return `Rule ${i + 1}: ${first}`;
  }
  return undefined;
}

/** Why a public prefix can't be used, or undefined. */
export function prefixProblem(p: string, existing: string[]): string | undefined {
  if (!p) return "Type a folder like assets/.";
  if (p.startsWith("/")) return "S3 keys have no leading slash: write assets/, not /assets/.";
  if (existing.includes(p)) return `${p} is already public.`;
  if (existing.some((e) => p.startsWith(e))) return `Already covered by ${existing.find((e) => p.startsWith(e))}.`;
  return undefined;
}

// ---- matching (S3: the first rule whose origin, method and headers all match) ----

/** pattern with at most one *, case-insensitive. */
export function wildMatch(pattern: string, s: string): boolean {
  const p = pattern.toLowerCase();
  const v = s.toLowerCase();
  const star = p.indexOf("*");
  if (star < 0) return p === v;
  const pre = p.slice(0, star);
  const suf = p.slice(star + 1);
  return v.length >= pre.length + suf.length && v.startsWith(pre) && v.endsWith(suf);
}

/** Index of the rule that answers, or -1 (the browser is refused). */
export function matchCors(rules: CorsRule[], origin: string, method: string, headers: string[] = []): number {
  return rules.findIndex(
    (r) =>
      r.allowedOrigins.some((o) => wildMatch(o, origin)) &&
      r.allowedMethods.some((m) => m.toUpperCase() === method.toUpperCase()) &&
      headers.every((h) => (r.allowedHeaders ?? []).some((a) => wildMatch(a, h))),
  );
}

// ---- raw forms ----

const pascal = { id: "ID", allowedOrigins: "AllowedOrigins", allowedMethods: "AllowedMethods", allowedHeaders: "AllowedHeaders", exposeHeaders: "ExposeHeaders", maxAgeSeconds: "MaxAgeSeconds" } as const;

const clean = (r: CorsRule): CorsRule => {
  const out: CorsRule = { allowedOrigins: r.allowedOrigins, allowedMethods: r.allowedMethods };
  if (r.id) out.id = r.id;
  if (r.allowedHeaders?.length) out.allowedHeaders = r.allowedHeaders;
  if (r.exposeHeaders?.length) out.exposeHeaders = r.exposeHeaders;
  if (r.maxAgeSeconds !== undefined) out.maxAgeSeconds = r.maxAgeSeconds;
  return out;
};

/** The aws CLI's form: `aws s3api put-bucket-cors --cors-configuration file://cors.json`. */
export function toS3Json(rules: CorsRule[]): string {
  const CORSRules = rules.map((r) => Object.fromEntries(Object.entries(clean(r)).map(([k, v]) => [pascal[k as keyof typeof pascal], v])));
  return JSON.stringify({ CORSRules }, null, 2);
}

const esc = (s: string) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
const unesc = (s: string) => s.replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&quot;/g, '"').replace(/&apos;/g, "'").replace(/&amp;/g, "&");

/** S3's CORSConfiguration XML (PutBucketCors' body). */
export function toXml(rules: CorsRule[]): string {
  const tag = (n: string, v: string | number) => `    <${n}>${esc(String(v))}</${n}>`;
  const body = rules
    .map((r) => {
      const c = clean(r);
      const lines = [
        ...(c.id ? [tag("ID", c.id)] : []),
        ...c.allowedOrigins.map((o) => tag("AllowedOrigin", o)),
        ...c.allowedMethods.map((m) => tag("AllowedMethod", m)),
        ...(c.allowedHeaders ?? []).map((h) => tag("AllowedHeader", h)),
        ...(c.exposeHeaders ?? []).map((h) => tag("ExposeHeader", h)),
        ...(c.maxAgeSeconds !== undefined ? [tag("MaxAgeSeconds", c.maxAgeSeconds)] : []),
      ];
      return `  <CORSRule>\n${lines.join("\n")}\n  </CORSRule>`;
    })
    .join("\n");
  return `<CORSConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">\n${body}${body ? "\n" : ""}</CORSConfiguration>`;
}

const strs = (v: unknown): string[] | undefined => (v === undefined || v === null ? undefined : (Array.isArray(v) ? v : [v]).map(String));

function ruleFrom(o: Record<string, unknown>): CorsRule {
  const get = (camel: keyof typeof pascal) => o[camel] ?? o[pascal[camel]];
  const allowed = (o.allowed ?? {}) as Record<string, unknown>; // Cloudflare API: { allowed: { origins, methods, headers } }
  const age = get("maxAgeSeconds");
  const r: CorsRule = {
    allowedOrigins: strs(get("allowedOrigins") ?? allowed.origins) ?? [],
    allowedMethods: (strs(get("allowedMethods") ?? allowed.methods) ?? []).map((m) => m.toUpperCase()),
  };
  const id = get("id");
  if (id) r.id = String(id);
  const ah = strs(get("allowedHeaders") ?? allowed.headers);
  if (ah?.length) r.allowedHeaders = ah;
  const eh = strs(get("exposeHeaders"));
  if (eh?.length) r.exposeHeaders = eh;
  if (age !== undefined && age !== null && age !== "") r.maxAgeSeconds = Number(age);
  return r;
}

function parseXml(text: string): CorsRule[] {
  if (!/<CORSConfiguration[\s>]/.test(text) && !/<CORSRule>/.test(text)) throw new Error("Expected <CORSConfiguration> with <CORSRule> elements, as PutBucketCors takes.");
  const rules: CorsRule[] = [];
  for (const m of text.matchAll(/<CORSRule>([\s\S]*?)<\/CORSRule>/g)) {
    const o: Record<string, string[]> = {};
    for (const t of m[1]!.matchAll(/<(\w+)>([\s\S]*?)<\/\1>/g)) (o[t[1]!] ??= []).push(unesc(t[2]!.trim()));
    rules.push(
      ruleFrom({
        ID: o.ID?.[0],
        AllowedOrigins: o.AllowedOrigin,
        AllowedMethods: o.AllowedMethod,
        AllowedHeaders: o.AllowedHeader,
        ExposeHeaders: o.ExposeHeader,
        MaxAgeSeconds: o.MaxAgeSeconds?.[0],
      }),
    );
  }
  return rules;
}

/** Reads rules from JSON (a list, {CORSRules}, {rules} or {corsRules}; camelCase or PascalCase) or S3 XML. */
export function parseCors(text: string): { rules: CorsRule[] } | { error: string } {
  const t = text.trim();
  if (!t) return { rules: [] };
  try {
    if (t.startsWith("<")) return { rules: parseXml(t) };
    const v: unknown = JSON.parse(t);
    const list = Array.isArray(v) ? v : ((v as Record<string, unknown>).CORSRules ?? (v as Record<string, unknown>).corsRules ?? (v as Record<string, unknown>).rules ?? (v as Record<string, unknown>).cors);
    if (!Array.isArray(list)) return { error: 'Expected a list of rules, or {"CORSRules": [...]} as the aws CLI writes it.' };
    return { rules: list.map((r) => ruleFrom((r ?? {}) as Record<string, unknown>)) };
  } catch (e) {
    return { error: `Can't read it: ${e instanceof Error ? e.message : String(e)}. Paste JSON or S3 XML.` };
  }
}

// ---- public URLs ----

/** `<base><key>`, each path segment percent-encoded (slashes kept). */
export function publicObjectUrl(base: string, key: string): string {
  return (base.endsWith("/") ? base : `${base}/`) + key.split("/").map(encodeURIComponent).join("/");
}

/** Whether an object is reachable without a key under the bucket's current (applied) access. */
export function isPublicKey(a: Pick<AccessConfig, "publicRead" | "publicPrefixes">, key: string): boolean {
  return a.publicRead && (!a.publicPrefixes.length || a.publicPrefixes.some((p) => key.startsWith(p)));
}

// ---- what a change exposes ----

const list = (xs: string[]) => xs.join(", ");

/**
 * The confirmation a change needs when it exposes more than before (making
 * the bucket public, public listing, a new public folder, or dropping the
 * last folder so the whole bucket is public), or undefined when it exposes
 * nothing new. Narrowing access never asks.
 */
export function widening(name: string, cur: AccessConfig, next: AccessConfig): { title: string; body: string; confirmLabel: string } | undefined {
  if (!next.publicRead) return undefined;
  const scope = next.publicPrefixes.length ? `only objects under ${list(next.publicPrefixes)}` : "every object in the bucket";
  const listing = next.publicList ? `, and anyone can list ${next.publicPrefixes.length ? "the keys under those folders" : "every key name"}` : ". Listing stays private";
  if (!cur.publicRead)
    return {
      title: `Make ${name} public?`,
      body: `Once deployed, anyone who knows an object's URL can download it without a key (anonymous GET and HEAD): ${scope}${listing}. Writes always need a key. Don't do this for uploads, backups or anything personal; share single files with presigned links instead.`,
      confirmLabel: "Make public",
    };
  if (next.publicList && !cur.publicList)
    return {
      title: "Allow public listing?",
      body: `Once deployed, anyone can list ${next.publicPrefixes.length ? `the keys under ${list(next.publicPrefixes)}` : "every key name in the bucket"} without a key, so hidden file names stop being hidden. Reading objects is already public.`,
      confirmLabel: "Allow listing",
    };
  if (cur.publicPrefixes.length && !next.publicPrefixes.length)
    return {
      title: "Make the whole bucket public?",
      body: `With no public folders left, every object in ${name} becomes public once deployed, not just those under ${list(cur.publicPrefixes)}.`,
      confirmLabel: "Make all public",
    };
  const added = cur.publicPrefixes.length ? next.publicPrefixes.filter((p) => !cur.publicPrefixes.some((c) => p.startsWith(c))) : [];
  if (added.length)
    return {
      title: `Make ${list(added)} public?`,
      body: `Once deployed, anyone with a URL can download objects under ${list(added)} without a key${next.publicList ? ", and list their keys" : ""}.`,
      confirmLabel: "Make public",
    };
  return undefined;
}
