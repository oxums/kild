// Pure helpers of the Router tab: words for rules, the flat condition model
// the form edits, ids, reordering and the quick-add templates.
import type { Action, ActionType, Cond, Field, Op, Rule } from "./api";
import { describeChallenge, describeRate } from "./gate";

export const terminal = (t: ActionType) => t === "block" || t === "redirect" || t === "respond";

export const actionLabel: Record<ActionType, string> = {
  block: "Block",
  redirect: "Redirect",
  respond: "Respond",
  rewrite: "Rewrite",
  headers: "Headers",
  cache: "Cache",
  route: "Route",
  rate_limit: "Rate limit",
  challenge: "Challenge",
};

export const fieldLabel: Record<Field, string> = {
  path: "Path",
  host: "Host",
  method: "Method",
  query: "Query parameter",
  header: "Header",
  cookie: "Cookie",
  ip: "Client address",
  country: "Country",
  user_agent: "User agent",
};

export const opLabel: Record<Op, string> = {
  equals: "equals",
  glob: "matches",
  prefix: "starts with",
  suffix: "ends with",
  contains: "contains",
  regex: "matches regex",
  in: "is one of",
  cidr: "is in range",
  exists: "exists",
};

/** Operators each field takes (core/router validCond). */
export function opsFor(f: Field): Op[] {
  if (f === "ip") return ["equals", "in", "cidr"];
  if (f === "country" || f === "method") return ["equals", "in"];
  const base: Op[] = ["equals", "glob", "prefix", "suffix", "contains", "regex", "in"];
  return f === "query" || f === "header" || f === "cookie" || f === "user_agent" ? [...base, "exists"] : base;
}

export const keyed = (f?: Field) => f === "query" || f === "header" || f === "cookie";
export const listOp = (o?: Op) => o === "in" || o === "cidr";

/** The form's model: tests joined by one combinator. Nested groups are JSON-only. */
export interface Flat {
  mode: "all" | "any";
  tests: Cond[];
}

/** Reads a rule's condition as a flat list, or null when it nests groups. */
export function flatten(c: Cond | undefined): Flat | null {
  if (!c) return { mode: "all", tests: [] };
  const leaf = (x: Cond) => !x.all?.length && !x.any?.length;
  if (leaf(c)) return { mode: "all", tests: [c] };
  if (c.not) return null;
  const subs = c.all?.length ? c.all : (c.any ?? []);
  if (!subs.every(leaf)) return null;
  return { mode: c.all?.length ? "all" : "any", tests: subs };
}

export function unflatten(f: Flat): Cond | undefined {
  if (f.tests.length === 0) return undefined;
  if (f.tests.length === 1) return f.tests[0];
  return f.mode === "all" ? { all: f.tests } : { any: f.tests };
}

function quote(v?: string) {
  return v === undefined ? "" : `“${v}”`;
}

export function describeTest(c: Cond): string {
  if (c.all?.length || c.any?.length) {
    const subs = (c.all ?? c.any ?? []).map(describeTest);
    const s = subs.join(c.all?.length ? " and " : " or ");
    return c.not ? `not (${s})` : subs.length > 1 ? `(${s})` : s;
  }
  const f = c.field ? fieldLabel[c.field] + (c.key ? ` ${c.key}` : "") : "?";
  const op = c.op ? opLabel[c.op] : "?";
  const val = c.op === "exists" ? "" : listOp(c.op) ? (c.values ?? []).map((v) => quote(v)).join(", ") : quote(c.value);
  return `${f} ${c.not ? "not " : ""}${op}${val ? " " + val : ""}`;
}

/** "When …" in words. */
export const describeWhen = (c?: Cond) => (c ? describeTest(c).replace(/^\((.*)\)$/, "$1") : "Every request");

/** "Then …" in words. */
export function describeAction(a: Action): string {
  switch (a.type) {
    case "block":
      return `Answer ${a.status ?? 403}`;
    case "respond":
      return `Respond ${a.status ?? 200}${a.body ? ` “${a.body.slice(0, 40)}${a.body.length > 40 ? "…" : ""}”` : ""}`;
    case "redirect":
      return `${a.status ?? 302} to ${a.location ?? "?"}`;
    case "rewrite":
      return `Path becomes ${a.path ?? "?"}`;
    case "headers":
      return (a.headers ?? []).map((h) => `${h.op === "remove" ? "Remove" : h.op === "add" ? "Add" : "Set"} ${h.where === "request" ? "request" : "response"} ${h.name}`).join(", ") || "No changes";
    case "cache":
      return a.cache?.mode === "bypass" ? "Never cache" : `${a.cache?.mode === "cdn" ? "CDN caches" : "Cache"} ${ttlText(a.cache?.ttl ?? 0)}`;
    case "route":
      return "Send to another service";
    case "rate_limit":
      return describeRate(a);
    case "challenge":
      return describeChallenge(a);
  }
}

export function ttlText(s: number): string {
  if (s >= 86400 && s % 86400 === 0) return `${s / 86400} d`;
  if (s >= 3600 && s % 3600 === 0) return `${s / 3600} h`;
  if (s >= 60 && s % 60 === 0) return `${s / 60} min`;
  return `${s} s`;
}

/** A fresh id: slug of the name, unique among ids. */
export function newId(ids: string[], name = "rule"): string {
  const base =
    name
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-+|-+$/g, "")
      .slice(0, 32) || "rule";
  let id = base;
  for (let i = 2; ids.includes(id); i++) id = `${base}-${i}`;
  return id;
}

export function move<T>(list: T[], from: number, to: number): T[] {
  if (from === to || from < 0 || to < 0 || from >= list.length || to >= list.length) return list;
  const out = list.slice();
  const [x] = out.splice(from, 1);
  out.splice(to, 0, x!);
  return out;
}

/** Quick-add starting points, from the common Cloudflare, Vercel and Netlify recipes. */
// `next` is a second rule added right after `rule`; `top` puts them first, ahead of rules that block or answer.
export const templates: { label: string; description: string; rule: Omit<Rule, "id">; next?: Omit<Rule, "id">; top?: boolean }[] = [
  {
    label: "Allow CORS",
    description: "Any origin may call it; answers preflight (OPTIONS) requests",
    top: true,
    // Headers first: their response changes also apply to the preflight answer below.
    rule: {
      name: "CORS headers",
      then: {
        type: "headers",
        headers: [
          { where: "response", op: "set", name: "Access-Control-Allow-Origin", value: "*" },
          { where: "response", op: "set", name: "Access-Control-Expose-Headers", value: "*" },
        ],
      },
    },
    next: {
      name: "CORS preflight",
      when: { field: "method", op: "equals", value: "OPTIONS" },
      then: {
        type: "respond",
        status: 204,
        headers: [
          { where: "response", op: "set", name: "Access-Control-Allow-Methods", value: "GET, POST, PUT, PATCH, DELETE, OPTIONS" },
          { where: "response", op: "set", name: "Access-Control-Allow-Headers", value: "*" },
          { where: "response", op: "set", name: "Access-Control-Max-Age", value: "86400" },
        ],
      },
    },
  },
  {
    label: "Block a path",
    description: "Answer 403 to /admin and below",
    rule: { name: "Block admin", when: { field: "path", op: "prefix", value: "/admin" }, then: { type: "block", status: 403 } },
  },
  {
    label: "Allow only my addresses",
    description: "Block everyone outside a range",
    rule: { name: "Office only", when: { field: "ip", op: "cidr", values: ["203.0.113.0/24"], not: true }, then: { type: "block", status: 403 } },
  },
  {
    label: "Redirect a path",
    description: "Keep the rest of the path ($1)",
    rule: { name: "Old blog", when: { field: "path", op: "prefix", value: "/blog/" }, then: { type: "redirect", status: 301, pattern: "^/blog/(.*)$", location: "/posts/$1" } },
  },
  {
    label: "Cache static files",
    description: "Images, scripts and styles for a day",
    rule: { name: "Static assets", when: { field: "path", op: "regex", value: "\\.(css|js|png|jpg|svg|woff2)$" }, then: { type: "cache", cache: { mode: "set", ttl: 86400 } } },
  },
  {
    label: "Security headers",
    description: "HSTS and nosniff on every response",
    rule: {
      name: "Security headers",
      then: {
        type: "headers",
        headers: [
          { where: "response", op: "set", name: "Strict-Transport-Security", value: "max-age=31536000; includeSubDomains" },
          { where: "response", op: "set", name: "X-Content-Type-Options", value: "nosniff" },
        ],
      },
    },
  },
  {
    label: "Rate limit sign-in",
    description: "10 attempts a minute per address, then 429",
    rule: { name: "Sign-in limit", when: { field: "path", op: "prefix", value: "/login" }, then: { type: "rate_limit", key: "ip", rate: 10, per: "minute", burst: 5, over: "reject" } },
  },
  {
    label: "Challenge visitors",
    description: "A quick human check before the site (Cap)",
    rule: { name: "Human check", when: { field: "path", op: "prefix", value: "/api/", not: true }, then: { type: "challenge", mode: "auto" } },
  },
  {
    label: "Health check answer",
    description: "Respond 200 at /healthz without the app",
    rule: { name: "Health", when: { field: "path", op: "equals", value: "/healthz" }, then: { type: "respond", status: 200, body: "ok" } },
  },
  {
    label: "Send /api to a service",
    description: "Route a path to another service",
    rule: { name: "API", when: { field: "path", op: "prefix", value: "/api/" }, then: { type: "route", service: "" } },
  },
];

/** Default action fields when the type changes. */
export function actionDefaults(t: ActionType, prev: Action): Action {
  switch (t) {
    case "block":
      return { type: t, status: 403 };
    case "respond":
      return { type: t, status: 200, body: prev.body ?? "" };
    case "redirect":
      return { type: t, status: 302, location: prev.location ?? "/" };
    case "rewrite":
      return { type: t, path: prev.path ?? "/" };
    case "headers":
      return { type: t, headers: prev.headers?.length ? prev.headers : [{ where: "response", op: "set", name: "", value: "" }] };
    case "cache":
      return { type: t, cache: { mode: "set", ttl: 3600 } };
    case "route":
      return { type: t, service: prev.service ?? "" };
    case "rate_limit":
      return { type: t, key: "ip", rate: 100, per: "minute", burst: 20, over: "reject" };
    case "challenge":
      return { type: t, mode: "auto" };
  }
}

/** Errors (JSON pointers under the rules array) for rule i. */
export function errorsFor(errors: { path: string; message: string }[] | undefined, i: number) {
  return (errors ?? []).filter((e) => e.path === `/${i}` || e.path.startsWith(`/${i}/`));
}
