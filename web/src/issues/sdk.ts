// The pure parts of errors from Sentry's SDKs (D384): which snippet fits a
// service, what the test error looks like, why a line has no original place,
// what happened before an error, and which path a dropped source map is for.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import type { IssueBreadcrumb, IssueFrame, IssueReport, IssueTrace } from "./types";

/** The kinds of resources that run code of yours, so that an SDK can be in them. */
export const RUNS: ReadonlySet<string> = new Set(["service", "static", "function"]);

/** What was typed as the address of a page, without what a page's address has too much. The server judges the rest. */
export function pageOrigin(typed: string): string {
  const t = typed.trim();
  if (t.includes("*")) return t;
  try {
    const u = new URL(/^[a-z][a-z\d+.-]*:\/\//i.test(t) ? t : `https://${t}`);
    return u.protocol === "https:" || u.protocol === "http:" ? u.origin : t;
  } catch {
    return t;
  }
}

// ---------------------------------------------------------------- setup

export type SdkLang = "browser" | "node" | "python" | "go" | "php" | "ruby" | "java";
/** Those that were recorded and are tested (docs/36 F10). */
export const SDK_LANGS: { value: SdkLang; label: string }[] = [
  { value: "browser", label: "Browser" },
  { value: "node", label: "Node" },
  { value: "python", label: "Python" },
  { value: "go", label: "Go" },
  { value: "php", label: "PHP" },
  { value: "ruby", label: "Ruby" },
  { value: "java", label: "Java" },
];

/** Everybody who opens the page has the DSN anyway, so only there it stands in the code. */
export function sdkSnippet(lang: SdkLang, dsn: string): string {
  switch (lang) {
    case "browser":
      return `npm install @sentry/browser

// first, before your own code
import * as Sentry from "@sentry/browser";

Sentry.init({
  dsn: "${dsn}",
});`;
    case "node":
      return `npm install @sentry/node

// instrument.mjs, run with: node --import ./instrument.mjs app.js
import * as Sentry from "@sentry/node";

Sentry.init({ dsn: process.env.SENTRY_DSN });`;
    case "python":
      return `pip install sentry-sdk

# before anything else; it reads SENTRY_DSN
import sentry_sdk

sentry_sdk.init()`;
    case "go":
      return `go get github.com/getsentry/sentry-go

// in main; it reads SENTRY_DSN
sentry.Init(sentry.ClientOptions{AttachStacktrace: true})
defer sentry.Flush(2 * time.Second)

// where an error is handled
sentry.CaptureException(err)`;
    case "php":
      return `composer require sentry/sentry

<?php // after the autoloader
\\Sentry\\init(['dsn' => getenv('SENTRY_DSN')]);`;
    case "ruby":
      return `bundle add sentry-ruby

# before the app starts; it reads SENTRY_DSN
require "sentry-ruby"
Sentry.init`;
    case "java":
      return `implementation("io.sentry:sentry:+")

// first line of main
Sentry.init(o -> o.setDsn(System.getenv("SENTRY_DSN")));`;
  }
}

const HINTS: [SdkLang, RegExp][] = [
  ["python", /python|django|flask|fastapi|uvicorn/],
  ["go", /\bgo(lang)?\b/],
  ["php", /php|laravel|symfony|wordpress/],
  ["ruby", /ruby|rails/],
  ["java", /java\b|openjdk|temurin|spring|kotlin|maven|gradle/],
];
const BY_LANGUAGE: Record<string, SdkLang> = { javascript: "node", python: "python", go: "go", php: "php", ruby: "ruby", java: "java" };

/** What to show first: a site runs in browsers; else what its errors are written in, then its image, its function and its icon. */
export function langOf(r: Pick<Resource, "kind" | "source" | "icon" | "config"> | undefined, seen?: string): SdkLang {
  if (r?.kind === "static") return "browser";
  const known = BY_LANGUAGE[seen ?? ""];
  if (known) return known;
  const said = [r?.source?.image, r?.config?.language, r?.config?.runtime, r?.icon.value].filter((v) => typeof v === "string").join(" ").toLowerCase();
  return HINTS.find(([, re]) => re.test(said))?.[0] ?? "node";
}

// ---------------------------------------------------------------- the test error

export const TEST_TYPE = "KildTestError";

/** "https://key@host/base/123" as where to post and with which key, the way every SDK reads it. */
export function parseDsn(dsn: string): { url: string; origin: string } {
  const u = new URL(dsn);
  const at = u.pathname.lastIndexOf("/");
  return { url: `${u.origin}${u.pathname.slice(0, at)}/api/${u.pathname.slice(at + 1)}/envelope/?sentry_key=${u.username}`, origin: u.origin };
}

export function testEnvelope(dsn: string, now: Date, page: string, agent: string): string {
  const id = crypto.randomUUID().replaceAll("-", "");
  const at = now.toISOString();
  const event = {
    event_id: id,
    timestamp: at,
    platform: "javascript",
    level: "error",
    sdk: { name: "kild.test", version: "1" },
    exception: { values: [{ type: TEST_TYPE, value: "This is a test. It arrived." }] },
    request: { url: page, headers: { "User-Agent": agent } },
    breadcrumbs: [{ timestamp: at, category: "ui.click", message: "Send a test error" }],
  };
  return `${JSON.stringify({ event_id: id, sent_at: at, dsn })}\n{"type":"event"}\n${JSON.stringify(event)}\n`;
}

/** Why the browser got no answer. It does not say so itself, so what is known to stop it is told apart. */
function notReached(to: string, here: string): string {
  if (here.startsWith("https:") && to.startsWith("http:")) return `This page is open over https, and browsers do not let it send to an address without. Errors from servers arrive anyway. Serve Kild over https, and set server.public_url to that address.`;
  const blocked = "An ad blocker may stop it, or the address does not answer from here. Try without the blocker, and open the address in a new tab.";
  return here === to ? blocked : `${blocked} When there is a list of allowed pages, ${here} has to be on it.`;
}

/** wait: how long for an answer, in ms. */
export async function postTest(dsn: string, wait: number): Promise<void> {
  const to = parseDsn(dsn);
  let res: Response;
  try {
    res = await fetch(to.url, { method: "POST", body: testEnvelope(dsn, new Date(), location.origin, navigator.userAgent), credentials: "omit", signal: AbortSignal.timeout(wait) });
  } catch {
    throw new ApiError(0, `Your browser could not send to ${to.origin}`, notReached(to.origin, location.origin), "not_reached");
  }
  if (res.ok) return;
  const p = (await res.json().catch(() => ({}))) as { title?: string; detail?: string; code?: string };
  throw new ApiError(res.status, p.title ?? "Kild did not take it", p.detail ?? `It answered ${res.status}.`, p.code ?? "refused");
}

// ---------------------------------------------------------------- why there is no original place

type NoMap = NonNullable<IssueFrame["noMap"]>;
/** What a person can do something about comes first. */
const NO_MAP: Record<NoMap, string> = {
  none: "This service has no source maps. Turn them on in your build, or upload them. Errors from then on show your code.",
  missing: "This service has others, but not this. Upload what is missing, or raise issues.sourcemaps.keep if the page was opened long ago.",
  off: "Turn on issues.sourcemaps.",
  large: "Too large. Raise issues.sourcemaps.max_file_bytes, or build smaller chunks.",
  broken: "Not readable. Build again and deploy.",
  busy: "Too many were asked for in this minute (issues.sourcemaps.reads). The next occurrence shows your code.",
  outside: "Your build tool added this code, so there is no original.",
  elsewhere: "From another server, and so is the source map.",
};
const ORDER = Object.keys(NO_MAP) as NoMap[];
/** An upload helps. */
export const canUpload = (why: NoMap) => why === "none" || why === "missing";

const base = (file: string) => file.split(/[?#]/)[0]!.split("/").filter(Boolean).at(-1) || file;

export interface MapNote {
  why: NoMap;
  title: string;
  text: string;
}

/**
 * One note for each reason, with the scripts it is about. On a server a script
 * without a source map is mostly the original itself, so there is nothing to say.
 */
export function mapNotes(trace: IssueTrace | undefined, browser: boolean): MapNote[] {
  const files = new Map<NoMap, Set<string>>();
  for (const f of trace?.exceptions.flatMap((e) => e.frames) ?? []) if (f.noMap) files.set(f.noMap, (files.get(f.noMap) ?? new Set()).add(base(f.file ?? f.text)));
  return ORDER.filter((why) => browser || !canUpload(why)).flatMap((why) => {
    const of = [...(files.get(why) ?? [])];
    return of.length ? [{ why, title: `No source map for ${of.length === 1 ? of[0] : `${of.length} scripts`}.`, text: NO_MAP[why] }] : [];
  });
}

export const hasBuilt = (trace: IssueTrace | undefined) => !!trace?.exceptions.some((e) => e.frames.some((f) => f.built));

/** Which lines show their code right away: the app's own, the cause's first. The key is "exception:frame". */
export function openFrames(trace: IssueTrace | undefined, most: number): Set<string> {
  const out = new Set<string>();
  if (!trace) return out;
  const order = [trace.cause, ...trace.exceptions.keys()];
  for (const e of new Set(order)) trace.exceptions[e]?.frames.forEach((f, k) => f.app && f.code?.length && out.size < most && out.add(`${e}:${k}`));
  return out;
}

// ---------------------------------------------------------------- what is around an error

const region = (code: string) => {
  try {
    return new Intl.DisplayNames(undefined, { type: "region" }).of(code) ?? code;
  } catch {
    return code; // not a country
  }
};
/** "Chrome 142 on Windows, Germany". */
export function visitorOf(r: Pick<IssueReport, "browser" | "os" | "country">): string {
  const on = r.browser && r.os ? `${r.browser} on ${r.os}` : (r.browser ?? r.os ?? "");
  return [on, r.country && region(r.country)].filter(Boolean).join(", ");
}

export type CrumbKind = "click" | "page" | "request" | "log" | "query" | "error" | "other";
export function crumbKind(b: IssueBreadcrumb): CrumbKind {
  const c = b.category ?? "";
  if (/^(sentry\.(event|exception)|error|exception)/.test(c)) return "error";
  if (c.startsWith("ui.") || c === "touch") return "click";
  if (c === "navigation") return "page";
  if (/^(fetch|xhr|http|httplib|requests|urllib)/.test(c) || b.url) return "request";
  if (/^(query|db|sql|redis)/.test(c)) return "query";
  if (/^(console|log)/.test(c) || b.level) return "log";
  return "other";
}
export const crumbBad = (b: IssueBreadcrumb) => /^(error|fatal|critical)$/.test(b.level ?? "") || Number(b.status) >= 400;
export function crumbText(b: IssueBreadcrumb): string {
  if (b.from || b.to) return [b.from, b.to].filter(Boolean).join(" → ");
  if (b.url) return [b.method, b.url, b.message].filter(Boolean).join(" ");
  return b.message || b.category || "Something happened";
}
/** "3.2 s": how long before the error. Empty when a clock says something else. */
export function crumbBefore(b: IssueBreadcrumb, error: string): string {
  const ms = Date.parse(error) - Date.parse(b.at ?? "");
  if (!(ms >= 0) || ms > 86_400_000) return "";
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)} s`;
  return ms < 3_600_000 ? `${Math.round(ms / 60_000)} min` : `${Math.round(ms / 3_600_000)} h`;
}

// ---------------------------------------------------------------- source maps

export const isMapFile = (name: string) => /\.[cm]?js\.map$/i.test(name);

/** The path of the script that a file of a dropped folder is for. Next.js serves .next/static under /_next/static. */
export function mapPath(folder: string, rel: string): string {
  const at = rel.replace(/\.map$/i, "").replace(/^\/+/, "");
  if (folder === ".next" && at.startsWith("static/")) return `/_next/${at}`;
  if (folder === "static" && at.startsWith("chunks/")) return `/_next/static/${at}`;
  return `/${at}`;
}
