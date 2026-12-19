// The query explorer at the top of the Metrics page (D155): the query bar with
// highlighting and autocomplete, range and Run, suggestion and saved-query
// chips, the "1 series · 30s step · unit ms · live" line, the view switcher,
// Add to dashboard, and the query plan. The query, range and view live in the
// address, so a link opens the same chart. Primary actions are also on the
// chart's context menu. The query runs by itself once typing pauses
// (ui.query.autorun_delay) when it has no errors, and the spark button beside
// the bar writes or changes it from plain words (D166).
import { useQueryClient } from "@tanstack/react-query";
import { BellPlus, Bookmark, BookmarkMinus, ChevronDown, Copy, LayoutDashboard, Link2, Play, Radio, Workflow, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { MonitorEditor } from "@/monitors/Editor";
import { blank } from "@/monitors/logic";
import type { Resource } from "@/api/types";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { queryApi, QueryError, type Diagnostic, type QueryResult } from "./api";
import { AddToDashboard } from "./AddToDashboard";
import { LINE_KEYS, parseLines, type LineKey } from "./heat";
import { fmtStep, parseChips, type Chip } from "./lang";
import { isQRange, qk, QRANGES, useQlSchema, useQueryCheck, useQueryRun, type QRange } from "./queries";
import { QueryBar } from "./QueryBar";
import { ResultView, StatsRow, vizFor, vizItems, type Viz } from "./ResultView";

export interface ExplorerSearch {
  q?: string;
  range?: string;
  viz?: string;
}

const HISTORY = "kild.query.history";
const SAVED = "kild.query.saved";
const readList = <T,>(k: string): T[] => {
  try {
    const v = JSON.parse(localStorage.getItem(k) ?? "[]");
    return Array.isArray(v) ? v : [];
  } catch {
    return [];
  }
};

export function Explorer({
  projectId,
  envId,
  resources,
  search,
  onSearch,
}: {
  projectId: string;
  envId: string;
  resources: Resource[];
  search: ExplorerSearch;
  onSearch(patch: ExplorerSearch): void;
}) {
  const qc = useQueryClient();
  const fallback = useSetting("ui.query.default");
  const defRange = useSetting("ui.query.default_range");
  const chipSpec = useSetting("ui.query.chips");
  const linesSpec = useSetting("ui.query.percentile_lines");
  const height = useSetting("ui.query.chart_height");
  const historyMax = useSetting("ui.query.history_max");
  const autorunMs = useSetting("ui.query.autorun_delay");
  const spring = useSpring("snappy");
  const reduce = useReduce();

  const ran = search.q ?? fallback;
  const range: QRange = isQRange(search.range) ? search.range : (defRange as QRange);
  const [draft, setDraft] = useState(ran);
  const [lines, setLines] = useState<LineKey[]>(() => parseLines(linesSpec));
  const [live, setLive] = useState(true);
  const [planOpen, setPlanOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const [alerting, setAlerting] = useState(false);
  const [history, setHistory] = useState<string[]>(() => readList<string>(HISTORY));
  const [saved, setSaved] = useState<Chip[]>(() => readList<Chip>(SAVED));
  // the URL changed under us (back, a link): show its query. A run of our own
  // (own) keeps the draft: a run while typing must not eat what was typed since.
  const [seen, setSeen] = useState(ran);
  const [own, setOwn] = useState<string>();
  if (seen !== ran) {
    setSeen(ran);
    if (ran === own) setOwn(undefined);
    else setDraft(ran);
  }
  const autoTop = useRef(false); // the newest history entry came from a run while typing

  const names = Object.fromEntries(resources.map((r) => [r.id, r.name]));
  const { data: schema } = useQlSchema();
  const check = useQueryCheck(projectId, envId, draft);
  const res = useQueryRun({ projectId, envId, query: ran, range, live });
  const r: QueryResult | undefined = res.data;
  const runErr = res.error instanceof QueryError ? res.error : null;
  const diagnostics: Diagnostic[] = draft === ran && runErr ? runErr.diagnostics : (check.data ?? []);
  const kinds = vizFor(r?.kind);
  const viz: Viz = kinds.includes(search.viz as Viz) ? (search.viz as Viz) : kinds[0]!;

  const run = async (q = draft, o: { viz?: string; auto?: boolean } = {}) => {
    const query = q.trim();
    if (!query) return;
    if (!o.auto) setDraft(query);
    if (historyMax > 0) {
      // runs while typing keep one entry: each replaces the one before it, so the history is not every pause
      const next = [query, ...history.filter((h, i) => h !== query && !(o.auto && autoTop.current && i === 0))].slice(0, historyMax);
      autoTop.current = !!o.auto;
      setHistory(next);
      localStorage.setItem(HISTORY, JSON.stringify(next));
    }
    if (query === ran) {
      if (o.viz) onSearch({ viz: o.viz });
      await res.refetch();
    } else {
      setOwn(query);
      onSearch({ q: query, viz: o.viz });
    }
  };
  // Run once typing pauses, when the query differs from the one on the chart
  // and its check finds no error. Typing again drops the pending run.
  const runLatest = useRef(run);
  useEffect(() => {
    runLatest.current = run;
  });
  useEffect(() => {
    const q = draft.trim();
    if (autorunMs <= 0 || !q || q === ran.trim()) return;
    let pending = true;
    const t = setTimeout(() => {
      // the check the editor made while typing answers from the cache
      qc.fetchQuery({ queryKey: [...qk.check, projectId, envId, draft], queryFn: () => queryApi.validate(projectId, draft, envId), staleTime: 60_000 }).then(
        (ds) => {
          if (pending && !ds.some((d) => d.severity === "error")) void runLatest.current(q, { auto: true });
        },
        () => undefined, // the check could not be made: Enter and Run still run it
      );
    }, autorunMs);
    return () => {
      pending = false;
      clearTimeout(t);
    };
  }, [draft, ran, autorunMs, projectId, envId, qc]);
  const chips = [...parseChips(chipSpec), ...saved];
  const isSaved = saved.some((c) => c.query === ran);
  const toggleSaved = () => {
    const next = isSaved ? saved.filter((c) => c.query !== ran) : [...saved, { title: ran.length > 28 ? `${ran.slice(0, 26)}…` : ran, query: ran }];
    setSaved(next);
    localStorage.setItem(SAVED, JSON.stringify(next));
    toast({ tone: "success", title: isSaved ? "Removed from saved queries" : "Saved", description: isSaved ? undefined : "It is a chip under the query bar now, in this browser." });
  };
  const copy = (text: string, what: string) => void navigator.clipboard.writeText(text).then(() => toast({ tone: "success", title: `Copied ${what}` }));
  const link = () => {
    const u = new URL(location.href);
    u.searchParams.set("q", ran);
    u.searchParams.set("range", range);
    return u.toString();
  };
  const menu: MenuEntry[] = [
    { kind: "item", label: "Add to dashboard…", icon: LayoutDashboard, disabled: r ? false : "Run the query first", onSelect: () => setAdding(true) },
    { kind: "item", label: "Create alert…", icon: BellPlus, disabled: r && r.kind !== "histogram" && r.kind !== "rows" ? false : "Alerts need numbers: read one from the histogram (| p95) or roll the rows up", onSelect: () => setAlerting(true) },
    { kind: "separator" },
    { kind: "item", label: "Copy query", icon: Copy, onSelect: () => copy(ran, "the query") },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => copy(link(), "a link to this chart") },
    { kind: "item", label: isSaved ? "Remove from saved" : "Save as a chip", icon: isSaved ? BookmarkMinus : Bookmark, onSelect: toggleSaved },
    { kind: "separator" },
    { kind: "item", label: "Live", icon: Radio, checked: live, onSelect: () => setLive((l) => !l) },
    { kind: "item", label: "Query plan", icon: Workflow, checked: planOpen, onSelect: () => setPlanOpen((o) => !o) },
  ];

  const unit = r?.unit && r.unit !== "1" ? r.unit : undefined;
  const series = r ? (r.kind === "histogram" ? Math.max(1, r.heat.length) : r.kind === "rows" ? r.rows.length : r.series.length) : 0;
  return (
    <section className="flex flex-col gap-2" aria-label="Query explorer">
      <div className="flex items-start gap-2">
        <QueryBar
          value={draft}
          onChange={setDraft}
          onRun={(q) => void run(q)}
          diagnostics={diagnostics}
          schema={schema}
          services={resources.map((x) => x.name)}
          history={history}
          projectId={projectId}
          envId={envId}
          viz={viz}
          onWritten={(a) => void run(a.query, { viz: a.viz || undefined })}
        />
        <Segmented size="sm" aria-label="Range" value={range} onChange={(v) => onSearch({ range: v })} items={QRANGES.map((v) => ({ value: v, label: v }))} className="mt-1" />
        <Button size="sm" variant="primary" icon={Play} onClick={() => run()} className="mt-1">
          Run
        </Button>
      </div>

      {chips.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5">
          {chips.map((c) => (
            <button
              key={`${c.title}:${c.query}`}
              type="button"
              title={c.query}
              onClick={() => void run(c.query)}
              onContextMenu={(e) =>
                openContextMenu(e, [
                  { kind: "item", label: "Run", icon: Play, onSelect: () => void run(c.query) },
                  { kind: "item", label: "Edit in the bar", onSelect: () => setDraft(c.query) },
                  { kind: "item", label: "Copy query", icon: Copy, onSelect: () => copy(c.query, "the query") },
                  ...(saved.includes(c) ? [{ kind: "separator" as const }, { kind: "item" as const, label: "Remove", icon: X, onSelect: () => (setSaved(saved.filter((x) => x !== c)), localStorage.setItem(SAVED, JSON.stringify(saved.filter((x) => x !== c)))) }] : []),
                ])
              }
              className={cn(
                "h-6 cursor-pointer rounded-full px-2.5 text-2xs transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
                c.query === ran ? "bg-fg text-bg" : "bg-surface-3 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              {saved.includes(c) && <Bookmark size={10} className="mr-1 inline -translate-y-px" aria-hidden />}
              {c.title}
            </button>
          ))}
        </div>
      )}

      <div className="flex min-h-7 flex-wrap items-center gap-x-3 gap-y-1">
        <p className="flex items-center gap-1.5 font-mono text-2xs text-fg-subtle tabular-nums">
          {r ? (
            <>
              <span>
                {series} {r.kind === "rows" ? (series === 1 ? "row" : "rows") : series === 1 ? "series" : "series"}
              </span>
              <span aria-hidden>·</span>
              <span>{fmtStep(r.stepMs)} step</span>
              {unit && (
                <>
                  <span aria-hidden>·</span>
                  <span>unit {unit}</span>
                </>
              )}
              {r.plan.source === "preaggregated" && (
                <>
                  <span aria-hidden>·</span>
                  <span title={r.plan.note}>from request metrics</span>
                </>
              )}
              {live && (
                <>
                  <span aria-hidden>·</span>
                  <span className="inline-flex items-center gap-1 text-[var(--color-live)]">
                    <span className={cn("size-1.5 rounded-full bg-[var(--color-live)]", !reduce && "animate-pulse")} />
                    live
                  </span>
                </>
              )}
            </>
          ) : (
            <span>{res.isFetching ? "Running…" : " "}</span>
          )}
        </p>
        <span className="flex-1" />
        {r?.kind === "histogram" && viz !== "histogram" && viz !== "number" && (
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a toolbar group of toggles; a fieldset would bring its own box and legend
          <div className="flex items-center gap-1" role="group" aria-label={viz === "heatmap" ? "Lines over the heatmap" : "Chart as a line"}>
            <span className="mr-1 text-2xs text-fg-subtle">{viz === "heatmap" ? "Lines" : "Chart as a line"}</span>
            {LINE_KEYS.map((k) => {
              const on = lines.includes(k);
              return (
                <button
                  key={k}
                  type="button"
                  aria-pressed={on}
                  onClick={() => setLines((l) => (on ? l.filter((x) => x !== k) : [...l, k]))}
                  className={cn("h-6 cursor-pointer rounded-xs px-1.5 font-mono text-2xs transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.95]", on ? "bg-tint/[0.12] text-fg" : "text-fg-subtle hover:text-fg")}
                >
                  {k}
                </button>
              );
            })}
          </div>
        )}
        {r && <Segmented size="sm" aria-label="View" value={viz} onChange={(v) => onSearch({ viz: v })} items={vizItems(r.kind)} showLabel="active" />}
        <Button size="sm" icon={LayoutDashboard} onClick={() => setAdding(true)} disabled={!r}>
          Add to dashboard
        </Button>
        <DropdownMenu align="end" entries={menu} trigger={<IconButton label="More" size="icon-sm" icon={ChevronDown} />} />
      </div>

      {r && r.warnings.length > 0 && (
        <ul className="flex flex-col gap-0.5 text-2xs text-[var(--color-warning)]">
          {r.warnings.slice(0, 3).map((w, i) => (
            <li key={i} className="text-pretty">
              {w.message}. <span className="text-fg-subtle">{w.fix}</span>
            </li>
          ))}
        </ul>
      )}

      <div
        className="relative rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]"
        style={{ height }}
        onContextMenu={(e) => r && openContextMenu(e, menu)}
      >
        {runErr && draft === ran ? (
          <Problems diags={runErr.diagnostics} onFix={(q) => void run(q)} />
        ) : res.error && !r ? (
          <p role="alert" className="text-xs text-pretty text-danger">
            {errText(res.error)}
          </p>
        ) : r ? (
          <div className={cn("h-full transition-opacity duration-200", res.isFetching && !res.isRefetching && "opacity-60")}>
            <ResultView r={r} viz={viz} lines={lines} names={names} height={height - 24} syncKey={`explorer-${envId}`} />
          </div>
        ) : (
          <Skeleton className="h-full w-full rounded-md" />
        )}
      </div>
      {r?.kind === "histogram" && viz !== "number" && <StatsRow r={r} />}

      <AnimatePresence initial={false}>
        {planOpen && r && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <PlanView r={r} onCopy={(t) => copy(t, "the store query")} />
          </motion.div>
        )}
      </AnimatePresence>

      <AddToDashboard open={adding} onClose={() => setAdding(false)} projectId={projectId} query={ran} viz={viz} title={chips.find((c) => c.query === ran)?.title ?? "Query"} />
      <MonitorEditor
        open={alerting}
        projectId={projectId}
        monitor={null}
        preset={{ ...blank("query", { environmentId: envId }), name: chips.find((c) => c.query === ran)?.title ?? "", query: ran, threshold: r?.series[0]?.points.at(-1)?.[1] ? Number((r.series[0].points.at(-1)![1] * 1.5).toPrecision(2)) : 0 }}
        envs={[]}
        resources={resources}
        onClose={() => setAlerting(false)}
        onSaved={(m) => {
          setAlerting(false);
          void qc.invalidateQueries({ queryKey: ["monitors"] });
          toast({ tone: "success", title: `Created “${m.name}”`, description: "It runs the query every interval and alerts past the threshold." });
        }}
      />
    </section>
  );
}

/** A query that cannot run: each problem, why, how to fix it, and one-click fixes. */
function Problems({ diags, onFix }: { diags: Diagnostic[]; onFix(q: string): void }) {
  return (
    <div role="alert" className="flex h-full flex-col gap-3 overflow-y-auto">
      {diags.map((d, i) => (
        <div key={i} className="flex flex-col gap-1">
          <p className="text-[13px] text-fg">
            <span className="mr-2 font-mono text-2xs text-danger">{d.code}</span>
            {d.message}
          </p>
          {d.why && <p className="text-xs text-pretty text-fg-muted">{d.why}</p>}
          {d.fix && <p className="text-xs text-pretty text-fg-muted">{d.fix}</p>}
          {(d.fixes?.length ?? 0) > 0 && (
            <div className="flex flex-wrap gap-1.5 pt-1">
              {d.fixes!.map((f) => (
                <Button key={f.query} size="xs" onClick={() => onFix(f.query)} title={f.query}>
                  {f.label}
                </Button>
              ))}
            </div>
          )}
        </div>
      ))}
    </div>
  );
}

/** What the query ran: each store call with its native query, step, series and time. */
function PlanView({ r, onCopy }: { r: QueryResult; onCopy(t: string): void }) {
  return (
    <div className="flex flex-col gap-2 rounded-lg bg-surface-2 p-3 text-xs shadow-[0_0_0_1px_var(--color-line)]">
      <p className="text-fg-muted">
        {r.plan.source === "preaggregated" ? "Read from request metrics" : r.plan.source === "metrics" ? "Read from the metrics store" : r.plan.source === "mixed" ? "Read from logs and metrics" : "Read from raw records"} in {r.plan.tookMs} ms.
        {r.plan.note && <span className="block text-2xs text-pretty text-fg-subtle">{r.plan.note}</span>}
      </p>
      {r.plan.steps.map((s, i) => (
        <div key={i} className="flex flex-col gap-1 border-t border-line pt-2">
          <div className="flex items-center gap-2">
            <span className="min-w-0 flex-1 truncate font-mono text-fg">{s.what}</span>
            <span className="font-mono text-2xs text-fg-subtle tabular-nums">
              {s.call} · {fmtStep(s.stepMs)} · {s.series} series · {s.tookMs} ms
            </span>
          </div>
          {s.native && (
            <div className="group relative">
              <pre className="overflow-x-auto rounded-sm bg-bg/40 px-2 py-1.5 font-mono text-2xs whitespace-pre-wrap text-fg-muted">{s.native}</pre>
              <IconButton label="Copy" size="icon-sm" icon={Copy} onClick={() => onCopy(s.native)} className="absolute top-1 right-1 opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100" />
            </div>
          )}
          <p className="font-mono text-2xs text-fg-subtle">filter: {s.filter}</p>
        </div>
      ))}
    </div>
  );
}
