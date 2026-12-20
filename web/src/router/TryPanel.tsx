// Try a request: type a method, URL, headers and client address, and see
// which rule would match and why, before staging (Cloudflare's Trace, Vercel's
// "test a redirect"). The server's own evaluator answers; no router needed.
// It re-runs as you type (ui.router.try_debounce) and doubles as the draft's
// validation: its errors mark the rule cards.
import { FlaskConical } from "lucide-react";
import { useEffect, useState } from "react";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Input, Textarea } from "@/ui/input";
import { Select } from "@/ui/select";
import { routerApi, type Rule, type TryResult } from "./api";
import { SettingText } from "@/settings/SettingLink";

const methods = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"];

function parseHeaders(s: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const line of s.split("\n")) {
    const i = line.indexOf(":");
    if (i > 0) out[line.slice(0, i).trim()] = line.slice(i + 1).trim();
  }
  return out;
}

const outcomeText = { service: "Reaches the service", block: "Blocked", redirect: "Redirected", respond: "Answered by the router", rate_limit: "Rate limited", challenge: "Challenged" } as const;

export function TryPanel({ resourceId, rules, onResult }: { resourceId: string; rules: Rule[]; onResult(r: TryResult | null): void }) {
  const startUrl = useSetting("ui.router.try_url");
  const debounce = useSetting("ui.router.try_debounce");
  const [method, setMethod] = useState("GET");
  const [url, setUrl] = useState(startUrl);
  const [headers, setHeaders] = useState("");
  const [ip, setIp] = useState("");
  const [res, setRes] = useState<TryResult | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const rulesKey = JSON.stringify(rules);

  useEffect(() => {
    let live = true;
    const t = setTimeout(() => {
      routerApi
        .tryRequest(resourceId, { method, url, headers: parseHeaders(headers), ip: ip || undefined }, rules)
        .then((r) => {
          if (!live) return;
          setRes(r);
          setErr(null);
          onResult(r);
        })
        .catch((e: unknown) => live && setErr(errorText(e)));
    }, debounce);
    return () => {
      live = false;
      clearTimeout(t);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [resourceId, method, url, headers, ip, rulesKey, debounce]);

  const r = res?.result;
  return (
    <section aria-labelledby="try-h" className="flex flex-col gap-2 rounded-[14px] bg-surface-2 p-3 shadow-[0_0_0_1px_var(--color-line)]">
      <h3 id="try-h" className="flex items-center gap-1.5 text-sm font-semibold">
        <FlaskConical size={14} strokeWidth={1.75} /> Try a request
      </h3>
      <div className="flex gap-1.5">
        <Select<string> aria-label="Method" value={method} onChange={setMethod} items={methods.map((m) => ({ value: m, label: m }))} className="w-28" />
        <Input value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://app.example.com/path?x=1" mono className="flex-1" aria-label="URL" />
        <Input value={ip} onChange={(e) => setIp(e.target.value)} placeholder="Client IP" mono className="w-36" aria-label="Client address" />
      </div>
      <Textarea value={headers} onChange={(e) => setHeaders(e.target.value)} placeholder={"Headers, one per line\nCookie: session=abc"} mono aria-label="Headers" className="min-h-12" />

      {/* Reserved height: the answer swaps in place as you type. */}
      <div className="min-h-24 rounded-[10px] bg-surface-3/50 p-2.5 text-xs" aria-live="polite">
        {err ? (
          <p className="text-danger">
            <SettingText text={err} />
          </p>
        ) : res && !res.valid ? (
          <div className="flex flex-col gap-1">
            <p className="font-medium text-danger">The rules can't run yet</p>
            <ul className="list-disc pl-4 text-fg-muted">
              {res.errors?.map((e) => (
                <li key={e.path + e.message}>
                  <span className="font-mono">{e.path || "/"}</span> <SettingText text={e.message} />
                </li>
              ))}
            </ul>
          </div>
        ) : r ? (
          <div className="flex flex-col gap-2">
            <div className="flex flex-wrap items-baseline gap-2">
              <span className={cn("rounded-full px-2 text-2xs leading-5 font-medium", r.outcome === "service" ? "bg-live/15 text-live" : r.outcome === "block" ? "bg-danger/14 text-danger" : "bg-accent/14 text-accent")}>
                {outcomeText[r.outcome]}
                {r.status ? ` · ${r.status}` : ""}
              </span>
              {r.location && <span className="font-mono text-fg-muted">→ {r.location}</span>}
              {r.outcome === "service" && (
                <span className="font-mono text-fg-muted">
                  {r.path}
                  {r.service ? ` (routed to another service)` : ""}
                </span>
              )}
            </div>
            <ol className="flex flex-col gap-1">
              {r.steps.map((s) => (
                <li key={s.ruleId} className={cn("flex flex-col", s.skipped && "opacity-50")}>
                  <span>
                    <span className={cn("font-medium", s.matched ? "text-fg" : "text-fg-muted")}>{s.name || s.ruleId}</span>
                    <span className="text-fg-subtle"> {s.skipped ? "· skipped" : s.matched ? `· ${s.effect ?? "matched"}` : "· no match"}</span>
                  </span>
                  {!s.skipped && s.why?.length ? <span className="pl-3 font-mono text-2xs text-fg-subtle">{s.why.join("  ")}</span> : null}
                </li>
              ))}
            </ol>
            {r.responseHeaders && (
              <p className="font-mono text-2xs text-fg-subtle">
                Response headers:{" "}
                {Object.entries(r.responseHeaders)
                  .map(([k, v]) => (v ? `${k}: ${v}` : `${k} removed`))
                  .join(" · ")}
              </p>
            )}
          </div>
        ) : (
          <p className="text-fg-subtle">Checking…</p>
        )}
      </div>
    </section>
  );
}
