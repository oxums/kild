// Pure helpers for the Webhooks tab and capture URLs: status tones, live rows,
// the compare view, the signature warning table and the forms' checks.
import { lineDiff } from "@/screens/diff";
import type { CaptureBody, CaptureDetail, CaptureForwardTarget, CaptureHeader, CapturePage, CaptureQuery, CaptureSummary } from "./types";

export type Tone = "ok" | "redirect" | "client" | "server" | "failed" | "none";

/** The colour family of a row's status. Kild's own failures (unreachable, client left, loop) are "failed" whatever the code. */
export function statusTone(s: Pick<CaptureSummary, "status" | "failed" | "incomplete" | "loop">): Tone {
  if (s.failed || s.incomplete || s.loop) return "failed";
  if (!s.status) return "none";
  if (s.status < 300) return "ok";
  if (s.status < 400) return "redirect";
  if (s.status < 500) return "client";
  return "server";
}

/** The status cell: the code, or why there is none. */
export function statusLabel(s: Pick<CaptureSummary, "status" | "incomplete" | "loop">): string {
  if (s.loop) return "loop";
  if (s.incomplete && !s.status) return "left";
  return s.status ? String(s.status) : "-";
}

/** Whether a live row belongs in a list with this filter (the server applies the same rules). */
export function matches(s: CaptureSummary, q: CaptureQuery): boolean {
  if (q.method && s.method.toUpperCase() !== q.method.toUpperCase()) return false;
  if (q.q && !s.path.toLowerCase().includes(q.q.toLowerCase())) return false;
  switch (q.status) {
    case "failed":
      return statusTone(s) === "failed";
    case "2xx":
    case "3xx":
    case "4xx":
    case "5xx":
      return !s.failed && String(s.status).startsWith(q.status[0]!);
  }
  return true;
}

/** Puts a live row at the top of the first page, once; later pages stay as fetched. */
export function prepend<P extends CapturePage>(pages: P[], s: CaptureSummary): P[] {
  if (!pages.length || pages.some((p) => p.items.some((i) => i.id === s.id))) return pages;
  const [first, ...rest] = pages;
  return [{ ...first!, items: [s, ...first!.items] }, ...rest];
}

/** Every loaded row, newest first, without duplicates (a live row can arrive again in a later page). */
export function flatten(pages: CapturePage[] | undefined): CaptureSummary[] {
  const seen = new Set<string>();
  const out: CaptureSummary[] = [];
  for (const p of pages ?? [])
    for (const i of p.items) {
      if (seen.has(i.id)) continue;
      seen.add(i.id);
      out.push(i);
    }
  return out;
}

/** The row before this one in time (the next in the newest-first list) with the same method and path: what Compare uses. */
export function previousOf(list: CaptureSummary[], id: string): CaptureSummary | undefined {
  const i = list.findIndex((s) => s.id === id);
  if (i < 0) return undefined;
  const me = list[i]!;
  return list.slice(i + 1).find((s) => s.method === me.method && s.path === me.path) ?? list[i + 1];
}

/** A request as text for the compare view: the request line, headers sorted by name, then the body. */
export function requestText(d: CaptureDetail): string {
  const q = (d.query ?? []).map((p) => `${p.name}=${p.value}`).join("&");
  const headers = [...(d.requestHeaders ?? [])].sort((a, b) => a.name.localeCompare(b.name) || a.value.localeCompare(b.value)).map((h) => `${h.name}: ${h.value}`);
  return [`${d.method} ${d.path}${q ? `?${q}` : ""}`, ...headers, "", bodyText(d.request, true)].join("\n");
}

export type DiffRow = ReturnType<typeof lineDiff>[number];

/** The line differences between two requests; JSON bodies are compared pretty-printed. */
export function compare(older: CaptureDetail, newer: CaptureDetail): DiffRow[] {
  return lineDiff(requestText(older), requestText(newer));
}

/** A body as text: JSON pretty-printed when asked, forms and multipart as lines, binary as base64. */
export function bodyText(b: CaptureBody, pretty = false): string {
  switch (b.kind) {
    case "empty":
      return "";
    case "json":
      if (pretty && b.text) {
        try {
          return JSON.stringify(JSON.parse(b.text), null, 2);
        } catch {
          return b.text;
        }
      }
      return b.text ?? "";
    case "form":
      return (b.form ?? []).map((f) => `${f.name}=${f.value}`).join("\n") || (b.text ?? "");
    case "multipart":
      return (b.parts ?? []).map((p) => `--- ${p.name ?? ""}${p.filename ? ` (${p.filename})` : ""}\n${p.text ?? p.base64 ?? ""}`).join("\n");
    case "binary":
      return b.base64 ?? "";
    default:
      return b.text ?? "";
  }
}

/** Header values for the Copy header value submenu: masked ones say so and are left out until revealed. */
export function copyableHeaders(hs: CaptureHeader[] | null | undefined): CaptureHeader[] {
  return (hs ?? []).filter((h) => !h.masked);
}

/** How long each provider accepts a signed request (what a replay of an old one runs into). */
export const signatureWindows: { provider: string; window: string; note: string }[] = [
  { provider: "Stripe", window: "5 minutes", note: "Stripe-Signature signs t= with the body; an older timestamp is refused." },
  { provider: "Slack", window: "5 minutes", note: "X-Slack-Request-Timestamp is part of the signed string." },
  { provider: "Standard Webhooks, Svix", window: "5 minutes", note: "webhook-timestamp is part of the signed string." },
  { provider: "GitHub", window: "No timestamp", note: "X-Hub-Signature-256 signs the body only: a replay verifies as long as the secret is the same." },
];

/** A capture URL target from what the user typed: an http(s) address, or service:<name>[/path]. */
export function parseTarget(s: string): CaptureForwardTarget | { error: string } {
  const t = s.trim();
  if (!t) return { error: "Type an address (https://…) or a service (service:api/hooks)." };
  if (t.startsWith("service:")) {
    const rest = t.slice("service:".length);
    const slash = rest.indexOf("/");
    const service = slash < 0 ? rest : rest.slice(0, slash);
    if (!service) return { error: "Name the service after service: (service:api/hooks)." };
    return slash < 0 ? { service } : { service, path: rest.slice(slash) };
  }
  try {
    const u = new URL(t);
    if (u.protocol !== "https:" && u.protocol !== "http:") return { error: "Only http:// and https:// addresses can be forwarded to." };
    return { url: t };
  } catch {
    return { error: "Not an address: start it with https:// (or service:name for a service of this environment)." };
  }
}

/** A target as shown: the address, or service/path. */
export const targetLabel = (t: CaptureForwardTarget, serviceName = (id: string) => id) => (t.url ? t.url : `${serviceName(t.service ?? "")}${t.path ?? ""}`);

/** The server's check on a capture rule's path pattern (core/inspector ValidateRules), for the form. */
export function rulePathError(p: string): string | null {
  if (!p.startsWith("/")) return "Start the path with / (for example /webhooks/stripe or /hooks/*).";
  if (/[?#\s]/.test(p)) return "A path pattern has no query, fragment or spaces: match /hooks/* and read the query in the recording.";
  return null;
}

/** An address a rule's pattern matches, for the test command: /hooks/* → /hooks/test. */
export const samplePath = (p: string) => p.replaceAll("*", "test");

/** "rule:<service>:<path>" → the rule's path, for the row's tooltip. */
export const rulePath = (source: string) => (source.startsWith("rule:") ? source.slice(source.indexOf(":", 5) + 1) : "");
