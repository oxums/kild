// The query explorer at the top of the Metrics page (D155): the query bar with
// highlighting and autocomplete, range and Run, suggestion and saved-query
// chips (saved queries live on the server: ./SavedQueries.tsx), the "1 series · 30s step · unit ms" line, the live badge and the view switcher,
// Add to dashboard, and the query plan. The query, range and view live in the
// address, so a link opens the same chart. Primary actions are also on the
// chart's context menu. The query runs by itself once typing pauses
// (ui.query.autorun_delay) when it has no errors, and the spark button beside
// the bar writes or changes it from plain words (D166). A query may hold
// several graphs (kQL, D392): each has its own view and menu, the plus under
// them adds one or compares with an earlier time, and dragging over any of
// them zooms all.
import { useQueryClient } from "@tanstack/react-query";
import { Activity, ArrowDown, ArrowUp, BellPlus, Bookmark, ChevronDown, CircleAlert, Copy, Download, Ellipsis, History, LayoutDashboard, LineChart, Link2, Maximize2, Play, Plus, Radio, Shapes, SquarePen, Trash2, Workflow, X, ZoomOut } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useRef, useState } from "react";
import { queryMention } from "./mention";
import { mentionItem } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { MonitorEditor } from "@/monitors/Editor";
import { blank } from "@/monitors/logic";
import type { Resource } from "@/api/types";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Hold, Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Truncated } from "@/ui/tooltip";
import { problemText, QueryError, type Diagnostic, type QueryResult } from "./api";
import { AddToDashboard } from "./AddToDashboard";
import { CreateMetric, LogMetricsDialog } from "./LogMetrics";
import { LINE_KEYS, parseLines, type LineKey } from "./heat";
import { durationMs, fmtEarlier, fmtStep, forService, graphTexts, joinGraphs, parseChips, readCompare, serviceOf, setCompare, splitParts, type Chip } from "./lang";
import { canJoin, graphsIn, graphsOf, isJoined, keepViews, titleOf as graphTitle, vizList, vizParam } from "./graphs";
import { Graphs } from "./GraphStack";
import { checkQuery, isQRange, QRANGES, useQlSchema, useQueryCheck, useQueryRun, type QRange, type Span } from "./queries";
import { QueryBar } from "./QueryBar";
import { SaveDialog, SavedRow, type SavedActions } from "./SavedQueries";
import { importItems, LOCAL_SAVED, localChips, refreshSaved, savedApi, takeOffer, useSavedQueries, type SavedQueryView } from "./saved";
import { StatsRow, VIZ, vizFor, vizItems, type Viz } from "./ResultView";

export interface ExplorerSearch {
  q?: string;
  range?: string;
  /** A view, or one per graph separated by commas (graphs.ts vizList). */
  viz?: string;
  /** The part of the time zoomed into, in ms. */
  from?: number;
  to?: number;
}

const zoomFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
/** The place of every part, counted through all graphs. */
const numbered = (graphs: string[][]) => {
  let n = 0;
  return graphs.map((parts) => parts.map(() => n++));
};

const HISTORY = "kild.query.history";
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
  const graphHeight = useSetting("ui.query.graph_height");
  const addSpec = useSetting("ui.query.add_graphs");
  const compareSpec = useSetting("ui.query.compare_with");
  const historyMax = useSetting("ui.query.history_max");
  const autorunMs = useSetting("ui.query.autorun_delay");
  const searchFrom = useSetting("ui.query.saved_search_from");
  const zoomMin = useSetting("ui.query.zoom_min_range");
  const spring = useSpring("snappy");
  const reduce = useReduce();

  const ran = search.q ?? fallback;
  const range: QRange = isQRange(search.range) ? search.range : (defRange as QRange);
  const span: Span | undefined = search.from && search.to && search.to - search.from >= zoomMin ? [search.from, search.to] : undefined;
  const [draft, setDraft] = useState(ran);
  const [lines, setLines] = useState<LineKey[]>(() => parseLines(linesSpec));
  const [live, setLive] = useState(true);
  const [planOpen, setPlanOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const [alerting, setAlerting] = useState(false);
  const [history, setHistory] = useState<string[]>(() => readList<string>(HISTORY));
  const { data: savedList, isPending: savedPending } = useSavedQueries(projectId);
  const saved = savedList ?? [];
  // the saved query the dialogs act on; undefined: the explorer's own query
  const [target, setTarget] = useState<SavedQueryView>();
  // or one graph of the explorer's query
  const [scope, setScope] = useState<{ query: string; title: string; viz: Viz; value?: number }>();
  const [dialog, setDialog] = useState<"save" | "rename" | "metric" | "metrics">();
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
  const problemId = useId();
  const res = useQueryRun({ projectId, envId, query: ran, range, span, live: live && !span });
  const r: QueryResult | undefined = res.data;
  const runErr = res.error instanceof QueryError ? res.error : null;
  const diagnostics: Diagnostic[] = draft === ran && runErr ? runErr.diagnostics : check;
  // what keeps the typed query from running; one that ran and failed says so in the chart's place
  const problem = draft.trim() === ran.trim() ? undefined : diagnostics.find((d) => d.severity === "error");
  const graphs = r ? graphsOf(r) : [];
  const vizs = vizList(graphs, search.viz);
  const several = graphs.length > 1;
  const together = r ? isJoined(graphs, search.viz) : search.viz === "indexed" && graphsIn(ran) > 1;
  const viz: Viz = vizs[0] ?? "line";
  /** The views as an address or a dashboard panel keeps them. */
  const vizNow = together ? "indexed" : several ? vizParam(graphs, vizs) : viz;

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
      if ("viz" in o) onSearch({ viz: o.viz });
      await res.refetch();
    } else {
      setOwn(query);
      onSearch({ q: query, viz: "viz" in o ? o.viz : keepViews(search.viz, ran, query, res.isPlaceholderData ? undefined : r?.graphs) });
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
      qc.fetchQuery(checkQuery(projectId, envId, draft)).then(
        ({ diags }) => {
          if (pending && !diags.some((d) => d.severity === "error")) void runLatest.current(q, { auto: true });
        },
        () => undefined, // the check could not be made: Enter and Run still run it
      );
    }, autorunMs);
    return () => {
      pending = false;
      clearTimeout(t);
    };
  }, [draft, ran, autorunMs, projectId, envId, qc]);
  const chips: Chip[] = parseChips(chipSpec);
  const savedHere = saved.find((c) => c.query === ran);
  const titleOf = (q: string) => saved.find((c) => c.query === q)?.name ?? chips.find((c) => c.query === q)?.title;
  // The chips this browser saved before saved queries moved to the server:
  // offered once, and kept in the menu until imported.
  const [local, setLocal] = useState(() => localChips());
  const importLocal = async () => {
    const items = importItems(local, saved);
    try {
      const done = items.length ? await savedApi.import(projectId, items) : { created: [], skipped: [] };
      // the old list stays under another key, so nothing the browser held is lost
      localStorage.setItem(`${LOCAL_SAVED}.imported`, localStorage.getItem(LOCAL_SAVED) ?? "[]");
      localStorage.removeItem(LOCAL_SAVED);
      setLocal([]);
      await refreshSaved(qc, projectId);
      const skipped = done.skipped ?? [];
      toast({
        tone: skipped.length ? "info" : "success",
        title: `Imported ${done.created?.length ?? 0} saved ${done.created?.length === 1 ? "query" : "queries"}`,
        description: skipped.length ? `Skipped ${skipped.map((x) => `“${x.query.length > 40 ? `${x.query.slice(0, 38)}…` : x.query}” (${x.why})`).join(", ")}.` : "They are private to you; right-click one to share it.",
      });
    } catch (err) {
      toast({ tone: "danger", title: "Couldn't import the saved chips", description: `${errText(err)}. They are still in this browser: try again from the explorer's menu.` });
    }
  };
  const importRef = useRef(importLocal);
  useEffect(() => {
    importRef.current = importLocal;
  });
  useEffect(() => {
    if (savedList && takeOffer())
      toast({ title: "Move your saved chips to Kild?", description: "Saved queries now live on the server: on every device, shareable, and dashboards can follow them.", duration: Infinity, action: { label: "Import", onClick: () => void importRef.current() } });
  }, [savedList]);
  const actions: SavedActions = {
    run: (q) => void run(q.query),
    edit: (q) => setDraft(q.query),
    rename: (q) => (setTarget(q), setDialog("rename")),
    pin: (q) => (setTarget(q), setScope(undefined), setAdding(true)),
    metric: (q) => (setTarget(q), setScope(undefined), setDialog("metric")),
    monitor: (q) => (setTarget(q), setScope(undefined), setAlerting(true)),
  };
  const forRan = (f: () => void) => () => (setTarget(undefined), setScope(undefined), f());
  const link = () => {
    const u = new URL(location.href);
    u.searchParams.set("q", ran);
    u.searchParams.set("range", range);
    return u.toString();
  };

  // ---- the graphs of the query, edited from their menus ----
  // The text the menus change: what is in the bar while it has no problem and at most one part of it is not on the chart yet, else the query on the chart.
  const whole = !diagnostics.some((d) => d.severity === "error") && !!draft.trim();
  const [typed, asked] = [splitParts(draft), splitParts(ran)];
  const near = whole && typed.length === asked.length && typed.every((p, i) => p.sep === asked[i]!.sep) && typed.filter((p, i) => p.text !== asked[i]!.text).length < 2;
  const text = near ? draft : ran;
  const texts = (near ? typed : asked).map((p) => p.text);
  // a query that failed as a whole has no graphs, but its text can still be changed
  const failed = !r && !!res.error;
  const groups = failed ? numbered(graphTexts(ran)) : graphs.map((g) => g.parts);
  const total = groups.flat().length;
  // the answer is still the one of the query before: no edits by place
  const stale: string | false = (!r && !failed) || res.isPlaceholderData || texts.length !== total ? "The graphs are still loading" : false;
  const textsOf = (i: number) => (groups[i] ?? []).map((k) => texts[k] ?? "");
  /** Brings back the chart and the bar as they are now. */
  const undo = () => {
    const was = { ran, viz: search.viz, draft };
    return { label: "Undo", onClick: () => (void runLatest.current(was.ran, { viz: was.viz }), setDraft(was.draft)) };
  };
  /** Says so when a menu changed the query on the chart and what was being typed is gone. */
  const tellLost = (from: string) => {
    if (from.trim() !== draft.trim() && draft.trim()) toast({ title: "Changed the query on the chart", description: "The text in the query bar was not finished, so it was left out.", action: undo() });
  };
  /** Writes these graphs as the query, each with its view. */
  const write = (next: { texts: string[]; viz?: Viz; of?: number }[], quiet = false) => {
    if (!quiet) tellLost(text);
    return run(joinGraphs(next.map((n) => n.texts)), { viz: together && next.length > 1 ? "indexed" : next.length > 1 ? vizParam(next.map((n) => (n.of == null ? undefined : graphs[n.of])), next.map((n) => n.viz)) : next[0]?.viz });
  };
  const current = groups.map((_, i) => ({ texts: textsOf(i), viz: vizs[i], of: i }));
  const move = (i: number, by: number) => {
    const next = [...current];
    [next[i], next[i + by]] = [next[i + by]!, next[i]!];
    void write(next);
  };
  const remove = (i: number) => {
    toast({ title: `Removed “${graphTitle(graphs[i]!)}”`, action: undo() });
    void write(current.filter((_, k) => k !== i), true);
  };
  const setViz = (i: number, v: Viz) => onSearch({ viz: several ? (vizParam(graphs, vizs.map((x, k) => (k === i ? v : x))) ?? undefined) : v });
  const presets = compareSpec.split(",").map(durationMs).filter((ms) => ms > 0);
  const comparable = (i: number) => failed || (!!graphs[i]?.result && vizFor(graphs[i].result.kind).includes("stacked"));
  /** Compare with an earlier time: for one graph, or for all that have lines. */
  const compareItems = (of: number[]): MenuEntry[] => {
    const lines = of.filter(comparable);
    const backs = lines.flatMap((i) => textsOf(i).map((t) => readCompare(t).back));
    return presets.map((ms) => {
      const on = backs.length > 0 && backs.every((b) => b.includes(ms));
      return {
        kind: "item",
        label: { 3_600_000: "The previous hour", 86_400_000: "The previous day", 604_800_000: "The previous week" }[ms] ?? fmtEarlier(ms),
        icon: History,
        checked: on,
        disabled: stale || (lines.length ? false : "Only lines can be compared: read a number from the histogram (| p95) or roll the rows up"),
        onSelect: () =>
          void write(
            current.map((c) => ({
              ...c,
              texts: lines.includes(c.of) ? c.texts.map((t) => setCompare(t, on ? readCompare(t).back.filter((b) => b !== ms) : [...new Set([...readCompare(t).back, ms])])) : c.texts,
            })),
          ),
      };
    });
  };
  const graphMenu = (i: number): MenuEntry[] => {
    const g = graphs[i]!;
    const q = stale ? g.query : joinGraphs([textsOf(i)]);
    const last = g.result?.series.find((s) => !s.compareMs)?.points.at(-1)?.[1];
    const pick = (f: () => void) => () => {
      setTarget(undefined);
      setScope({ query: q, title: graphTitle(g), viz: vizs[i]!, value: last });
      f();
    };
    return [
      { kind: "submenu", label: "Show as", icon: Shapes, disabled: g.result ? false : "This graph could not be read", items: vizFor(g.result?.kind).map((v): MenuEntry => ({ kind: "item", label: VIZ[v].label, icon: VIZ[v].icon, checked: vizs[i] === v, onSelect: () => setViz(i, v) })) },
      { kind: "submenu", label: "Compare with", icon: History, items: compareItems([i]) },
      { kind: "separator" },
      { kind: "item", label: "Open this graph alone", icon: Maximize2, disabled: stale || (several ? false : "It is the only graph"), onSelect: () => void write([current[i]!]) },
      { kind: "item", label: "Move up", icon: ArrowUp, disabled: stale || (i > 0 ? false : "It is the first graph"), onSelect: () => move(i, -1) },
      { kind: "item", label: "Move down", icon: ArrowDown, disabled: stale || (i < graphs.length - 1 ? false : "It is the last graph"), onSelect: () => move(i, 1) },
      { kind: "separator" },
      { kind: "item", label: "Copy query", icon: Copy, onSelect: () => copy(q, "the query of this graph") },
      mentionItem(queryMention(graphTitle(g), q, { projectId, environmentId: envId, range }, g.result, names)),
      { kind: "item", label: "Add to dashboard…", icon: LayoutDashboard, disabled: g.result ? false : "This graph could not be read", onSelect: pick(() => setAdding(true)) },
      { kind: "item", label: "Create alert…", icon: BellPlus, disabled: !comparable(i) ? "Alerts need numbers: read one from the histogram (| p95) or roll the rows up" : g.parts.length > 1 ? "An alert watches one line, and this graph draws several queries" : false, onSelect: pick(() => (setScope((s) => s && { ...s, query: readCompare(s.query).bare }), setAlerting(true))) },
      { kind: "separator" },
      { kind: "item", label: "Remove graph", icon: Trash2, danger: true, disabled: stale || (several ? false : "It is the only graph"), onSelect: () => remove(i) },
    ];
  };
  const service = serviceOf(text);
  const add = (q: string) => {
    const base = whole ? draft : ran;
    tellLost(base);
    void run(joinGraphs([...graphTexts(base), ...graphTexts(q)]));
  };
  const root = useRef<HTMLElement>(null);
  const addMenu: MenuEntry[] = [
    { kind: "label", label: service ? `Add a graph for ${service}` : "Add a graph" },
    ...parseChips(addSpec).map((c): MenuEntry => {
      const q = forService(c.query, service);
      return { kind: "item", label: c.title, icon: LineChart, disabled: stale || (texts.includes(q) ? "It is here already" : false), onSelect: () => add(q) };
    }),
    ...(schema?.ready?.length
      ? [
          {
            kind: "submenu" as const,
            label: "Workflows",
            icon: Workflow,
            disabled: stale,
            items: schema.ready.flatMap((x, i, all): MenuEntry[] => {
              const q = forService(x.insert, service);
              return [...(i && x.kind !== all[i - 1]!.kind ? [{ kind: "separator" as const }] : []), { kind: "item", label: x.name, disabled: texts.includes(q) && "It is here already", onSelect: () => add(q) }];
            }),
          },
        ]
      : []),
    ...(saved.length ? [{ kind: "submenu" as const, label: "A saved query", icon: Bookmark, disabled: stale, items: saved.map((s): MenuEntry => ({ kind: "item", label: s.name, onSelect: () => add(s.query) })) }] : []),
    {
      kind: "item",
      label: "Write it in the query bar",
      icon: SquarePen,
      onSelect: () => {
        setDraft(joinGraphs([[(draft.trim() || ran).replace(/\s*;$/, "")], [""]]));
        requestAnimationFrame(() => {
          const el = root.current?.querySelector("textarea");
          el?.focus();
          el?.setSelectionRange(el.value.length, el.value.length);
        });
      },
    },
    { kind: "separator" },
    { kind: "label", label: "Compare with" },
    ...compareItems(groups.map((_, i) => i)),
  ];
  const resetZoom = () => onSearch({ from: undefined, to: undefined });
  const menu = (): MenuEntry[] => [
    { kind: "item", label: "Add to dashboard…", icon: LayoutDashboard, disabled: r ? false : "Run the query first", onSelect: forRan(() => setAdding(true)) },
    { kind: "item", label: "Create alert…", icon: BellPlus, disabled: several ? "An alert watches one graph: use the menu of that graph" : total > 1 ? "An alert watches one line, and this graph draws several queries" : r && r.kind !== "histogram" && r.kind !== "rows" ? false : "Alerts need numbers: read one from the histogram (| p95) or roll the rows up", onSelect: forRan(() => setAlerting(true)) },
    { kind: "separator" },
    { kind: "item", label: "Copy query", icon: Copy, onSelect: () => copy(ran, "the query") },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => copy(link(), "a link to this chart") },
    mentionItem(queryMention(titleOf(ran), ran, { projectId, environmentId: envId, range }, r, names)),
    savedHere
      ? { kind: "item", label: `Saved as “${savedHere.name}”…`, icon: Bookmark, checked: true, disabled: savedHere.canEdit ? false : "Someone else saved it; save your own copy from its menu", onSelect: () => actions.rename(savedHere) }
      : { kind: "item", label: "Save query…", icon: Bookmark, onSelect: forRan(() => setDialog("save")) },
    { kind: "separator" },
    { kind: "item", label: "Create metric…", icon: Activity, disabled: total > 1 ? "A metric counts one thing: open one graph alone first" : /^\s*(logs|http)\b/.test(ran) ? false : "Metrics come from log lines: start the query with logs{…} or http{…}", onSelect: forRan(() => setDialog("metric")) },
    { kind: "item", label: "Log metrics…", icon: LineChart, onSelect: () => setDialog("metrics") },
    ...(local.length ? [{ kind: "item" as const, label: `Import ${local.length} saved ${local.length === 1 ? "chip" : "chips"} from this browser`, icon: Download, onSelect: () => void importLocal() }] : []),
    { kind: "separator" },
    { kind: "item", label: "Reset zoom", icon: ZoomOut, disabled: span ? false : "Drag over a graph to zoom in", onSelect: resetZoom },
    { kind: "item", label: "Live", icon: Radio, checked: live && !span, disabled: span ? "A zoomed graph shows a fixed time: reset the zoom first" : false, onSelect: () => setLive((l) => !l) },
    { kind: "item", label: "Query plan", icon: Workflow, checked: planOpen, onSelect: () => setPlanOpen((o) => !o) },
  ];

  const unit = r?.unit && r.unit !== "1" ? r.unit : undefined;
  const series = r ? (r.kind === "histogram" ? Math.max(1, r.heat.length) : r.kind === "rows" ? r.rows.length : r.series.length) : 0;
  const lined = graphs.findIndex((g, i) => g.result?.kind === "histogram" && (vizs[i] === "heatmap" || vizs[i] === "line"));
  const slots = Math.max(graphs.length, graphsIn(ran));
  const joinedToo = together ? graphs.filter((g, i) => vizs[i] !== "indexed" || !g.result).length : 0;
  // Its height is known from the query, before the answer: nothing jumps when it comes.
  const boxHeight = slots < 2 ? height : together ? height + joinedToo * (height - 16) : slots * graphHeight + (slots - 1) * 8 + 24;
  const latest = scope ? scope.value : r?.series[0]?.points.at(-1)?.[1];
  // an alert watches today's line; without its compare a saved query is another one
  const watched = readCompare(target?.query ?? scope?.query ?? ran).bare;
  const viewButton = "-my-0.5 size-6";
  return (
    <section ref={root} className="flex flex-col gap-2" aria-label="Query explorer">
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
          viz={vizNow}
          describedBy={problem && problemId}
          onWritten={(a) => void run(a.query, a.viz ? { viz: a.viz } : {})}
        />
        <Segmented size="sm" aria-label="Range" value={range} onChange={(v) => onSearch({ range: v, from: undefined, to: undefined })} items={QRANGES.map((v) => ({ value: v, label: v }))} className="mt-1" />
        <Button size="sm" variant="primary" icon={Play} onClick={() => run()} className="mt-1">
          Run
        </Button>
      </div>

      {savedPending && <Hold />}
      {chips.length + saved.length > 0 && (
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
                  mentionItem(queryMention(c.title, c.query, { projectId, environmentId: envId, range })),
                  { kind: "item", label: "Save query…", icon: Bookmark, onSelect: () => (setTarget(undefined), setDraft(c.query), void run(c.query), setDialog("save")) },
                ])
              }
              className={cn(
                "h-6 cursor-pointer rounded-full px-2.5 text-2xs transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
                c.query === ran ? "bg-fg text-bg" : "bg-surface-3 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              {c.title}
            </button>
          ))}
          <SavedRow list={saved} current={ran} actions={actions} searchFrom={searchFrom} />
        </div>
      )}

      <div className="flex min-h-7 flex-wrap items-center gap-x-3 gap-y-1">
        {problem ? (
          // it takes the room that is left, so a long one never breaks the row
          <motion.div id={problemId} initial={{ opacity: 0 }} animate={{ opacity: 1 }} transition={spring} className="flex min-w-40 grow-[999] basis-0 items-center gap-1.5 text-2xs text-danger">
            <CircleAlert size={12} className="shrink-0" aria-hidden />
            <Truncated className="first-letter:uppercase">{problemText(problem)}</Truncated>
            {problem.fixes?.[0] && (
              <Button size="xs" className="shrink-0" title={problem.fixes[0].query} onClick={() => void run(problem.fixes![0]!.query)}>
                {problem.fixes[0].label}
              </Button>
            )}
          </motion.div>
        ) : (
          <p className="flex items-center gap-1.5 font-mono text-2xs text-fg-subtle tabular-nums">
            {r ? (
              <>
                {several && (
                  <>
                    <span>{graphs.length} graphs</span>
                    <span aria-hidden>·</span>
                  </>
                )}
                {!several && <span>
                  {series} {r.kind === "rows" ? (series === 1 ? "row" : "rows") : "series"}
                </span>}
                {!several && <span aria-hidden>·</span>}
                <span>{fmtStep(r.stepMs)} step</span>
                {unit && !several && (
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
              </>
            ) : (
              <span>
                {res.isFetching ? "Running…" : " "}
                {res.isLoading && <Hold />}
              </span>
            )}
          </p>
        )}
        <AnimatePresence initial={false}>
          {span && (
            <motion.button
              type="button"
              initial={{ opacity: 0, scale: reduce ? 1 : 0.92 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: reduce ? 1 : 0.92 }}
              transition={spring}
              onClick={resetZoom}
              aria-label="Reset zoom"
              title="Back to the whole range (or double-click a graph)"
              className="inline-flex h-6 cursor-pointer items-center gap-1.5 rounded-full bg-surface-3 pr-1.5 pl-2.5 text-2xs text-fg-muted tabular-nums shadow-[0_0_0_1px_var(--color-line)] outline-none k-ring hover:text-fg"
            >
              {zoomFmt.formatRange(span[0], span[1])}
              <X size={12} aria-hidden />
            </motion.button>
          )}
        </AnimatePresence>
        <span className="flex-1" />
        {lined >= 0 && (
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a toolbar group of toggles; a fieldset would bring its own box and legend
          <div className="flex items-center gap-1" role="group" aria-label={vizs[lined] === "heatmap" ? "Lines over the heatmap" : "Chart as a line"}>
            <span className="mr-1 text-2xs text-fg-subtle">{vizs[lined] === "heatmap" ? "Lines" : "Chart as a line"}</span>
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
        {r && live && !span && (
          <span className="inline-flex items-center gap-1 font-mono text-2xs text-[var(--color-live)]">
            <span className={cn("size-1.5 rounded-full bg-[var(--color-live)]", !reduce && "animate-pulse")} />
            live
          </span>
        )}
        {r && !several && <Segmented size="sm" aria-label="View" value={viz} onChange={(v) => onSearch({ viz: v })} items={vizItems(graphs[0]?.result?.kind ?? r.kind)} showLabel="active" />}
        {several && canJoin(graphs) && (
          <Segmented
            size="sm"
            aria-label="Graphs"
            value={together ? "indexed" : "apart"}
            onChange={(v) => onSearch({ viz: v === "indexed" ? "indexed" : undefined })}
            items={[
              { value: "apart", label: "Apart", title: "Each graph with its own unit" },
              { value: "indexed", label: "Indexed", title: "All lines in one graph, each starting at 100, to compare their form" },
            ]}
          />
        )}
        <Button size="sm" icon={LayoutDashboard} onClick={forRan(() => setAdding(true))} disabled={!r}>
          Add to dashboard
        </Button>
        <DropdownMenu align="end" entries={menu} trigger={<IconButton label="More" size="icon-sm" icon={ChevronDown} />} />
      </div>

      {r && r.warnings.length > 0 && (
        <ul className="flex flex-col gap-0.5 text-2xs text-[var(--color-warning)]">
          {r.warnings.filter((w) => !(together && w.code === "W_DIFFERENT_UNITS")).slice(0, 3).map((w, i) => (
            <li key={i} className="text-pretty first-letter:uppercase">
              {w.message}. <span className="text-fg-subtle">{w.fix}</span>
            </li>
          ))}
        </ul>
      )}

      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- shortcuts: the menus have buttons, and Reset zoom is one above */}
      <motion.div
        className="relative overflow-hidden rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]"
        initial={false}
        animate={{ height: boxHeight }}
        transition={spring}
        onContextMenu={(e) => r && openContextMenu(e, menu)}
        onDoubleClick={() => span && resetZoom()}
      >
        {runErr && draft === ran ? (
          <Problems diags={runErr.diagnostics} onFix={(q) => void run(q)} />
        ) : res.error && !r ? (
          <p role="alert" className="text-xs text-pretty text-danger">
            {errText(res.error)}
          </p>
        ) : r ? (
          <div className={cn("h-full transition-opacity duration-200", res.isFetching && !res.isRefetching && "opacity-60")}>
            <Graphs
              r={r}
              viz={vizNow}
              lines={lines}
              names={names}
              syncKey={`explorer-${envId}`}
              size={{ each: together || slots < 2 ? height - 24 : graphHeight }}
              pending={res.isPlaceholderData ? slots - graphs.length : 0}
              onZoom={(from, to) => to - from >= zoomMin && onSearch({ from, to })}
              onFix={(q) => void run(q)}
              onContextMenu={(e, i) => {
                if (i < 0) return; // the joined graph has the explorer's menu
                e.stopPropagation();
                openContextMenu(e, graphMenu(i));
              }}
              trail={(i) =>
                i < 0 ? null : (
                  <span className="flex shrink-0 items-center">
                    {graphs[i]?.result && (
                      <DropdownMenu
                        align="end"
                        entries={vizFor(graphs[i].result.kind).map((v): MenuEntry => ({ kind: "item", label: VIZ[v].label, icon: VIZ[v].icon, checked: vizs[i] === v, onSelect: () => setViz(i, v) }))}
                        trigger={<IconButton label={`Show “${graphTitle(graphs[i])}” as`} size="icon-sm" icon={VIZ[vizs[i]!].icon as typeof Copy} className={viewButton} />}
                      />
                    )}
                    <DropdownMenu align="end" entries={graphMenu(i)} trigger={<IconButton label={`Actions for “${graphTitle(graphs[i]!)}”`} size="icon-sm" icon={Ellipsis} className={viewButton} />} />
                  </span>
                )
              }
            />
          </div>
        ) : (
          <Skeleton className="h-full w-full rounded-md" />
        )}
      </motion.div>
      <div className="flex justify-center">
        <DropdownMenu
          align="center"
          entries={addMenu}
          trigger={
            <Button size="xs" variant="ghost" icon={Plus} className="text-fg-muted">
              Add a graph
            </Button>
          }
        />
      </div>
      {!several && r?.kind === "histogram" && viz !== "number" && <StatsRow r={r} />}

      <AnimatePresence initial={false}>
        {planOpen && r && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <PlanView r={r} onCopy={(t) => copy(t, "the store query")} />
          </motion.div>
        )}
      </AnimatePresence>

      <AddToDashboard
        open={adding}
        onClose={() => setAdding(false)}
        projectId={projectId}
        query={target?.query ?? scope?.query ?? ran}
        savedQuery={target?.id ?? (scope ? undefined : savedHere?.id)}
        viz={target ? undefined : scope ? scope.viz : vizNow}
        title={target?.name ?? scope?.title ?? titleOf(ran) ?? (graphs.flatMap((g) => g.name ?? []).join(", ").slice(0, 120) || "Query")}
      />
      <SaveDialog open={dialog === "save" || dialog === "rename"} onClose={() => setDialog(undefined)} projectId={projectId} envId={envId} range={range} query={ran} edit={dialog === "rename" ? target : undefined} />
      <CreateMetric
        open={dialog === "metric"}
        onClose={() => setDialog(undefined)}
        projectId={projectId}
        envId={envId}
        query={target?.query ?? ran}
        title={target?.name ?? titleOf(ran) ?? "lines"}
        savedQuery={target?.id ?? savedHere?.id}
        onChart={(q) => void run(q)}
      />
      <LogMetricsDialog open={dialog === "metrics"} onClose={() => setDialog(undefined)} projectId={projectId} onChart={(q) => void run(q)} />
      <MonitorEditor
        open={alerting}
        projectId={projectId}
        monitor={null}
        preset={{ ...blank("query", { environmentId: envId }), name: target?.name ?? scope?.title ?? titleOf(ran) ?? "", query: watched, savedQuery: watched === (target ?? savedHere)?.query && !scope ? (target ?? savedHere)?.id : undefined, threshold: latest ? Number((latest * 1.5).toPrecision(2)) : 0 }}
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
