// The live deployment's _redirects and _headers as the server parsed them,
// in file order with each warning on its line and dropped lines marked. It sits
// under the deployments (Netlify's deploy summary lists the rules each deploy
// processed): rules are files of a deployment, so a rollback changes them too.
// Lines keep their numbers, so a warning reads like a compiler error.
import { ChevronRight, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { settingNode } from "@/settings/SettingLink";
import { writeSetting } from "@/settings/screen-write";
import type { RuleWarning, StaticSite } from "./api";
import { ruleRows, warningsByLine, type RuleRow } from "./logic";
import { useStaticSetting } from "./settings";

export function RulesSection({ site }: { site: StaticSite }) {
  const open = useStaticSetting("ui.static.rules_open");
  const spring = useSpring("gentle");
  const { redirects, headers, warnings } = site.rules;
  const loose = warningsByLine(warnings).loose;
  const count = redirects.length + headers.length;
  const bad = warnings.length;
  return (
    <section aria-label="Redirect and header rules" className="mt-1">
      <div className="relative -mx-4 my-3 flex items-center">
        <span className="h-px flex-1 bg-line-strong" />
        <button
          type="button"
          aria-expanded={open}
          onClick={() => void writeSetting("ui.static.rules_open", !open)}
          className="mx-2 inline-flex h-6 items-center gap-1 rounded-full px-2 text-2xs font-medium text-fg-subtle transition-[color,background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] hover:text-fg-muted active:scale-[0.96]"
        >
          <ChevronRight size={12} className={cn("transition-transform duration-200 ease-out", open && "rotate-90")} />
          Rules
          <span className="tabular">{count}</span>
          {bad > 0 && (
            <span className="inline-flex items-center gap-0.5 text-warning">
              <TriangleAlert size={10} aria-hidden />
              <span className="tabular">{bad}</span>
            </span>
          )}
        </button>
        <span className="h-px w-4 bg-line-strong" />
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div key="rules" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
            {!site.live ? (
              <p className="pb-1 text-xs text-fg-subtle">Rules show once a deployment is live.</p>
            ) : !count && !bad ? (
              <p className="pb-1 text-xs text-pretty text-fg-subtle">
                No _redirects or _headers in the live deployment. Put them at the site's root (next to index.html) to redirect, rewrite or set headers; Netlify's and Cloudflare Pages' formats both work.
              </p>
            ) : (
              <div className="flex flex-col gap-3 pb-1">
                {loose.length > 0 && <Warnings ws={loose} />}
                <RulesFile name="_redirects" rows={ruleRows("_redirects", redirects, headers, warnings)} />
                <RulesFile name="_headers" rows={ruleRows("_headers", redirects, headers, warnings)} />
              </div>
            )}
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

function Warnings({ ws }: { ws: RuleWarning[] }) {
  return (
    <ul className="flex flex-col gap-1">
      {ws.map((w, i) => (
        <li key={i} className="flex gap-1.5 text-2xs text-warning">
          <TriangleAlert size={11} className="mt-px shrink-0" aria-hidden />
          <span className="text-pretty">{settingNode(w.text)}</span>
        </li>
      ))}
    </ul>
  );
}

function RulesFile({ name, rows }: { name: string; rows: RuleRow[] }) {
  if (!rows.length) return null;
  const rules = rows.filter((r) => r.kind !== "bad").length;
  const unit = name === "_redirects" ? (rules === 1 ? "rule" : "rules") : rules === 1 ? "path" : "paths";
  return (
    <div className="overflow-hidden rounded-md bg-canvas/60 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-7 items-center gap-2 border-b border-line px-2.5 text-2xs">
        <span className="font-mono text-fg">{name}</span>
        <span className="text-fg-subtle tabular">
          {rules} {unit}
        </span>
      </div>
      <ol className="py-1 font-mono text-[11px] leading-[18px]">
        {rows.map((r) => (
          <li key={`${r.kind}-${r.line}`} className={cn("grid grid-cols-[2.25rem_1fr] pr-2.5", r.warnings.length > 0 && "bg-warning/[0.05]")}>
            <span className={cn("pr-2 text-right text-fg-faint select-none tabular", r.kind === "bad" && "text-danger")}>{r.line}</span>
            <span className="min-w-0">
              <Line r={r} />
              {r.warnings.map((w, i) => (
                <span key={i} className={cn("flex gap-1 font-sans text-2xs leading-4", r.kind === "bad" ? "text-danger" : "text-warning")}>
                  <TriangleAlert size={10} className="mt-[3px] shrink-0" aria-hidden />
                  <span className="text-pretty">{settingNode(w.text)}</span>
                </span>
              ))}
            </span>
          </li>
        ))}
      </ol>
    </div>
  );
}

function Line({ r }: { r: RuleRow }) {
  if (r.kind === "bad") return <span className="text-fg-subtle italic line-through decoration-danger/60">line not used</span>;
  if (r.kind === "redirect") {
    const x = r.rule;
    const q = x.query ? Object.entries(x.query).map(([k, v]) => ` ${k}=${v}`).join("") : "";
    return (
      <span className="flex min-w-0 gap-2">
        <span className="truncate text-fg" title={`${x.host ?? ""}${x.from}${q}`}>
          {x.host && <span className="text-fg-subtle">{x.host}</span>}
          {x.from}
          {q && <span className="text-fg-subtle">{q}</span>}
        </span>
        <span className="text-fg-faint" aria-hidden>
          →
        </span>
        <span className="min-w-0 flex-1 truncate text-fg-muted" title={x.to}>
          {x.to}
        </span>
        <span className={cn("shrink-0 tabular", x.status === 200 ? "text-live" : x.status >= 400 ? "text-warning" : "text-fg-subtle")}>
          {x.status}
          {x.force ? "!" : ""}
        </span>
      </span>
    );
  }
  const h = r.rule;
  return (
    <span className="block min-w-0">
      <span className="block truncate text-fg" title={`${h.host ?? ""}${h.path}`}>
        {h.host && <span className="text-fg-subtle">{h.host}</span>}
        {h.path}
      </span>
      {(h.set ?? []).map(([k, v], i) => (
        <span key={`s${i}`} className="block truncate pl-3 text-fg-muted" title={`${k}: ${v}`}>
          <span className="text-fg-subtle">{k}:</span> {v}
        </span>
      ))}
      {(h.detach ?? []).map((k) => (
        <span key={`d${k}`} className="block truncate pl-3 text-fg-subtle">
          ! {k}
        </span>
      ))}
    </span>
  );
}
