// /p/$projectId/traces/$traceId: one trace as a waterfall (Jaeger /
// Honeycomb): a span tree on the left, bars on one shared time axis on the
// right, coloured by service, failed spans in red. Subtrees collapse; the
// keyboard walks the tree like a file tree (↑↓ move, ← collapse or go to the
// parent, → expand or go to the first child, Enter details, n / N next and
// previous error). The selected span's details (attributes, resource, events,
// status) slide in over the right edge, so nothing reflows. The trace's log
// lines are underneath.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useVirtualizer } from "@tanstack/react-virtual";
import { ArrowLeft, ChevronRight, ChevronsDownUp, ChevronsUpDown, CircleAlert, Copy, Filter, Grip, Link2, Moon, PanelRightOpen, Radio, ScrollText, TriangleAlert, Unlink, Waypoints, Workflow, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type CSSProperties, type KeyboardEvent, type ReactNode } from "react";
import { setAppContext } from "@/app/context";
import { traceRoute } from "@/app/router";
import { mentionItem, traceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { telemetry } from "./api";
import { errText } from "./http";
import { buildWaterfall, filterValue, fmtUs, isPause, parentIndex, selfTimeUs, stepKind, ticks, visibleRows, type Row } from "./logic";
import { LogRows, openRun, useProjectEnv, useServiceColor } from "./parts";
import { useObsSetting } from "./settings";
import type { Span } from "./types";
import { useSetting } from "@/settings/store";
import { cutsMask, STATUS_LABEL, type Scale } from "@/workflows/logic";
import { StatusGlyph, useClock } from "@/workflows/parts";
import "@/workflows/workflows.css";

export function TraceView() {
  const { projectId, traceId } = traceRoute.useParams();
  const { span: selectedId } = traceRoute.useSearch();
  const navigate = useNavigate({ from: traceRoute.fullPath });
  const select = (id: string | undefined) => void navigate({ search: { span: id }, replace: true });
  const { names } = useProjectEnv(projectId, "all");
  const follow = useObsSetting("ui.traces.follow_interval");
  const idle = useSetting("ui.workflows.idle_width") / 100;
  useEffect(() => setAppContext({ projectId, view: "metrics", selection: [] }), [projectId]);

  const res = useQuery({ queryKey: ["traces", "trace", projectId, traceId], queryFn: () => telemetry.trace(projectId, traceId), staleTime: 30_000, refetchInterval: (x) => !!x.state.data?.run?.running && follow });
  const run = res.data?.run;
  const now = useClock(run?.running ? 1000 : 60_000);
  const wf = res.data ? buildWaterfall(res.data.spans, run && { nowUs: now * 1000, idle }) : null;
  const root = wf?.rows[0]?.span;

  return (
    <div className="mx-auto flex h-full max-w-[1440px] flex-col px-2 pt-5 pb-2 max-[800px]:mx-0 max-[800px]:max-w-[calc(100vw-2.5rem)]">
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; the id has a copy button and the spans have the entry too */}
      <header
        onContextMenu={(e) =>
          openContextMenu(e, [
            ...(run ? [{ kind: "item" as const, label: "Open run", icon: PanelRightOpen, onSelect: () => openRun(projectId, run.id) }] : []),
            mentionItem(traceMention(projectId, { traceId, name: root?.name })),
            { kind: "item", label: "Copy trace id", icon: Copy, onSelect: () => void copy(traceId, "the trace id") },
            { kind: "item", label: "Copy link", icon: Link2, onSelect: () => void copy(`${location.origin}/p/${projectId}/traces/${traceId}`, "the link") },
          ])
        }
        className="flex shrink-0 flex-col gap-1 pb-3"
      >
        <Link to="/p/$projectId/traces" params={{ projectId }} className="inline-flex w-fit items-center gap-1 rounded-xs text-xs text-fg-subtle outline-none k-ring hover:text-fg">
          <ArrowLeft size={12} aria-hidden /> Traces
        </Link>
        <div className="flex min-w-0 items-center gap-3">
          {run && <Workflow size={20} aria-label="Workflow" className="-mr-1 shrink-0 text-fg-subtle" />}
          <h1 className="min-w-0 truncate font-display text-2xl font-semibold">{root?.name ?? (res.isPending ? "\u00a0" : "Trace")}</h1>
          {run?.status && (
            <span className="inline-flex h-6 shrink-0 items-center gap-1.5 rounded-full bg-tint/[0.06] px-2 text-xs text-fg-muted">
              <StatusGlyph status={run.status} size={12} /> {STATUS_LABEL[run.status]}
            </span>
          )}
          {wf && wf.errors > 0 && (
            <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-danger/14 px-2 text-xs leading-6 text-danger">
              <CircleAlert size={12} aria-hidden /> {wf.errors} failed span{wf.errors === 1 ? "" : "s"}
            </span>
          )}
          {run && (
            <Button size="sm" icon={PanelRightOpen} className="ml-auto shrink-0" onClick={() => openRun(projectId, run.id)}>
              Open run
            </Button>
          )}
        </div>
        <div className="flex min-h-5 min-w-0 flex-wrap content-start max-[800px]:min-h-11 items-center gap-x-3 gap-y-1 text-xs text-fg-muted">
          <span className="inline-flex items-center gap-1 font-mono text-2xs">
            {traceId}
            <CopyButton text={traceId} what="the trace id" />
          </span>
          {wf && root && (
            <>
              <span className="tabular-nums">{new Date(wf.startUs / 1000).toLocaleString()}</span>
              <span className="font-mono text-2xs text-fg tabular-nums" title={run?.running ? "So far" : undefined}>
                {fmtUs(wf.durationUs)}
              </span>
              <span className="tabular-nums">{wf.rows.length} spans</span>
              <ServiceLegend services={wf.services} />
            </>
          )}
          {!!res.data?.hidden && (
            <Tip content="Spans of this trace sent by services of other projects. Ask an admin of those projects to see them.">
              <span className="inline-flex items-center gap-1 text-warning">
                <TriangleAlert size={12} aria-hidden /> {res.data.hidden} hidden
              </span>
            </Tip>
          )}
        </div>
      </header>

      {res.error ? (
        <EmptyState icon={Waypoints} title="Couldn't load this trace" body={errText(res.error)} action={<Button onClick={() => res.refetch()}>Try again</Button>} />
      ) : !wf ? (
        <div className="flex flex-col gap-1.5" aria-busy aria-label="Loading trace">
          {Array.from({ length: 10 }, (_, i) => (
            <Skeleton key={i} className="h-6" />
          ))}
        </div>
      ) : (
        <>
          <Waterfall key={traceId} projectId={projectId} rows={wf.rows} scale={wf.scale} durationUs={wf.durationUs} startUs={wf.startUs} spans={res.data!.spans} selectedId={selectedId} onSelect={select} names={names} />
          <TraceLogs projectId={projectId} traceId={traceId} names={names} />
        </>
      )}
    </div>
  );
}

function ServiceLegend({ services }: { services: string[] }) {
  const color = useServiceColor();
  return (
    <span className="flex min-w-0 items-center gap-2 overflow-hidden">
      {services.slice(0, 6).map((s) => (
        <span key={s} className="inline-flex shrink-0 items-center gap-1">
          <span className="size-2 rounded-full" style={{ background: color(s) }} />
          {s}
        </span>
      ))}
      {services.length > 6 && <span className="text-fg-subtle">+{services.length - 6}</span>}
    </span>
  );
}

// ---------------------------------------------------------------- waterfall

function Waterfall({
  projectId,
  rows,
  scale,
  durationUs,
  startUs,
  spans,
  selectedId,
  onSelect,
  names,
}: {
  projectId: string;
  rows: Row[];
  scale: Scale;
  durationUs: number;
  startUs: number;
  spans: Span[];
  selectedId: string | undefined;
  onSelect: (id: string | undefined) => void;
  names: Record<string, string>;
}) {
  "use no memo"; // @tanstack/react-virtual returns a mutable instance the React Compiler must not memoise
  const rowH = useObsSetting("ui.traces.row_height");
  const nameW = `min(${useObsSetting("ui.traces.name_width")}px, 55%)`; // a phone keeps room for the bars
  const color = useServiceColor();
  const navigate = useNavigate();
  const [collapsed, setCollapsed] = useState<Set<string>>(() => new Set());
  const [find, setFind] = useState("");
  const [cursor, setCursor] = useState<string | undefined>(selectedId ?? rows[0]?.span.spanId);
  const [detailsOpen, setDetailsOpen] = useState(!!selectedId);
  const visible = visibleRows(rows, collapsed);
  const scroller = useRef<HTMLDivElement>(null);
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({ count: visible.length, getScrollElement: () => scroller.current, estimateSize: () => rowH, overscan: 12 });
  const cur = Math.max(0, visible.findIndex((r) => r.span.spanId === cursor));
  const selected = rows.find((r) => r.span.spanId === selectedId);
  const needle = find.trim().toLowerCase();
  const hit = (r: Row) => !needle || r.span.name.toLowerCase().includes(needle) || r.span.service.toLowerCase().includes(needle) || Object.values(r.span.attributes ?? {}).some((x) => x.toLowerCase().includes(needle));
  const hits = needle ? rows.filter(hit).length : 0;

  const moveTo = (i: number) => {
    const r = visible[Math.max(0, Math.min(visible.length - 1, i))];
    if (!r) return;
    setCursor(r.span.spanId);
    v.scrollToIndex(visible.indexOf(r), { align: "auto" });
    if (detailsOpen) onSelect(r.span.spanId);
  };
  const toggle = (id: string, open?: boolean) =>
    setCollapsed((s) => {
      const n = new Set(s);
      if (open ?? n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });
  const errorRows = rows.filter((r) => r.span.error);
  const jumpError = (dir: 1 | -1) => {
    if (!errorRows.length) return;
    const order = rows.findIndex((r) => r.span.spanId === cursor);
    const next = dir === 1 ? (errorRows.find((r) => rows.indexOf(r) > order) ?? errorRows[0]!) : ([...errorRows].reverse().find((r) => rows.indexOf(r) < order) ?? errorRows.at(-1)!);
    // Expand every collapsed ancestor so the error is visible.
    setCollapsed((s) => {
      const n = new Set(s);
      let p = next.span.parentSpanId;
      while (p) {
        n.delete(p);
        p = rows.find((r) => r.span.spanId === p)?.span.parentSpanId;
      }
      return n;
    });
    setCursor(next.span.spanId);
    onSelect(next.span.spanId);
    setDetailsOpen(true);
    requestAnimationFrame(() => v.scrollToIndex(visibleRows(rows, collapsed).findIndex((r) => r.span.spanId === next.span.spanId), { align: "center" }));
  };

  const keys = (e: KeyboardEvent<HTMLDivElement>) => {
    const r = visible[cur];
    if (!r) return;
    switch (e.key) {
      case "ArrowDown":
      case "j":
        moveTo(cur + 1);
        break;
      case "ArrowUp":
      case "k":
        moveTo(cur - 1);
        break;
      case "Home":
        moveTo(0);
        break;
      case "End":
        moveTo(visible.length - 1);
        break;
      case "ArrowLeft":
      case "h":
        if (r.children && !collapsed.has(r.span.spanId)) toggle(r.span.spanId, false);
        else moveTo(parentIndex(visible, cur));
        break;
      case "ArrowRight":
      case "l":
        if (r.children && collapsed.has(r.span.spanId)) toggle(r.span.spanId, true);
        else if (r.children) moveTo(cur + 1);
        break;
      case "Enter":
      case " ":
        if (detailsOpen && selectedId === r.span.spanId) {
          setDetailsOpen(false);
          onSelect(undefined);
        } else {
          setDetailsOpen(true);
          onSelect(r.span.spanId);
        }
        break;
      case "Escape":
        if (!detailsOpen) return;
        setDetailsOpen(false);
        onSelect(undefined);
        break;
      case "n":
        jumpError(1);
        break;
      case "N":
        jumpError(-1);
        break;
      default:
        return;
    }
    e.preventDefault();
  };

  const menu = (r: Row): MenuEntry[] => [
    { kind: "item", label: "Show details", icon: ScrollText, shortcut: ["enter"], onSelect: () => (setDetailsOpen(true), onSelect(r.span.spanId)) },
    { kind: "item", label: collapsed.has(r.span.spanId) ? "Expand" : "Collapse", icon: collapsed.has(r.span.spanId) ? ChevronsUpDown : ChevronsDownUp, disabled: r.children ? false : "No child spans", onSelect: () => toggle(r.span.spanId) },
    { kind: "item", label: "Collapse siblings' subtrees", icon: ChevronsDownUp, onSelect: () => setCollapsed((s) => new Set([...s, ...rows.filter((x) => x.span.parentSpanId === r.span.parentSpanId && x.children && x !== r).map((x) => x.span.spanId)])) },
    ...childRun(r.span).map((id): MenuEntry => ({ kind: "item", label: "Open its run", icon: PanelRightOpen, onSelect: () => openRun(projectId, id) })),
    { kind: "separator" },
    { kind: "item", label: "Copy span name", icon: Copy, onSelect: () => void copy(r.span.name, "the span name") },
    { kind: "item", label: "Copy span id", icon: Copy, onSelect: () => void copy(r.span.spanId, "the span id") },
    { kind: "item", label: "Copy link to this span", icon: Link2, onSelect: () => void copy(`${location.origin}/p/${projectId}/traces/${r.span.traceId}?span=${r.span.spanId}`, "the link") },
    mentionItem(traceMention(projectId, { traceId: r.span.traceId, name: rows[0]?.span.name })),
    { kind: "separator" },
    { kind: "item", label: `Traces with “${r.span.name}”`, icon: Filter, onSelect: () => void navigate({ to: "/p/$projectId/traces", params: { projectId }, search: { q: `name="${r.span.name}"` } }) },
    {
      kind: "item",
      label: `Open ${names[r.span.resourceId ?? ""] ?? r.span.service} on the canvas`,
      icon: Grip,
      disabled: r.span.resourceId && r.span.environmentId ? false : "Not sent by a Kild service",
      onSelect: () => void navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId: r.span.environmentId! }, search: { sel: r.span.resourceId } }),
    },
  ];

  // With stretches drawn short, even marks would stand on top of each other: those say how long they are instead.
  const cuts = scale.cuts;
  const tk = cuts.length ? [] : ticks(durationUs, 6);
  const kidsOf = (id: string) => spans.filter((s) => s.parentSpanId === id);

  return (
    <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]" style={{ "--k-cuts": cutsMask(cuts) } as CSSProperties}>
      <div className="flex shrink-0 items-center gap-1 border-b border-line px-2 py-1.5">
        <SearchInput value={find} onChange={setFind} placeholder="Find spans" aria-label="Find spans by name, service or attribute" className="w-64" />
        <span className="w-20 text-2xs text-fg-subtle tabular-nums max-[800px]:w-auto">{needle ? `${hits} match${hits === 1 ? "" : "es"}` : ""}</span>
        <span className="flex-1" />
        <IconButton label="Previous error" shortcut={["shift", "n"]} icon={ChevronRight} className="rotate-180" size="icon-sm" disabled={!errorRows.length} onClick={() => jumpError(-1)} />
        <IconButton label="Next error" shortcut={["n"]} icon={CircleAlert} size="icon-sm" disabled={!errorRows.length} onClick={() => jumpError(1)} />
        <IconButton label="Expand all" icon={ChevronsUpDown} size="icon-sm" onClick={() => setCollapsed(new Set())} />
        <IconButton label="Collapse all" icon={ChevronsDownUp} size="icon-sm" onClick={() => setCollapsed(new Set(rows.filter((r) => r.children && r.depth > 0).map((r) => r.span.spanId)))} />
      </div>
      {/* Time axis */}
      <div className="flex shrink-0 border-b border-line text-[10px] text-fg-subtle" style={{ height: 22 }}>
        <div className="flex shrink-0 items-center px-3 text-2xs font-medium" style={{ width: nameW }}>
          Span
        </div>
        <div className="relative mr-16 flex-1">
          {tk.map((t) => (
            <span key={t} className="absolute top-0 flex h-full items-center border-l border-line pl-1 font-mono tabular-nums" style={{ left: `${(t / durationUs) * 100}%` }}>
              {fmtUs(t)}
            </span>
          ))}
          {cuts.length > 0 && <span className="k-cut absolute inset-0" aria-hidden />}
          {cuts.filter((c) => c.to - c.from > 0.055).map((c) => (
            <Tip key={c.from} content={`${fmtUs(c.ms)} without work, drawn shorter`}>
              <span className="absolute inset-y-0 grid place-items-center overflow-hidden" style={{ left: `${c.from * 100}%`, width: `${(c.to - c.from) * 100}%` }}>
                <span className="relative rounded-xs bg-surface px-0.5 font-mono leading-4 whitespace-nowrap tabular-nums">{fmtUs(c.ms)}</span>
              </span>
            </Tip>
          ))}
        </div>
      </div>
      <div
        ref={scroller}
        role="tree"
        aria-label="Spans"
        aria-activedescendant={cursor ? `span-${cursor}` : undefined}
        tabIndex={0}
        onKeyDown={keys}
        className="relative min-h-0 flex-1 overflow-y-auto outline-none focus-visible:shadow-[inset_0_0_0_1px_var(--color-accent)]"
      >
        <div style={{ height: v.getTotalSize(), position: "relative" }}>
          {v.getVirtualItems().map((it) => {
            const r = visible[it.index]!;
            const s = r.span;
            const isCur = s.spanId === cursor;
            const isSel = s.spanId === selectedId;
            const open = !collapsed.has(s.spanId);
            const c = s.error ? "var(--color-danger)" : color(s.service);
            const dim = needle && !hit(r);
            return (
              // oxlint-disable-next-line jsx-a11y/click-events-have-key-events -- the tree handles keys for every row (aria-activedescendant)
              <div
                key={s.spanId}
                id={`span-${s.spanId}`}
                role="treeitem"
                tabIndex={-1}
                aria-level={r.depth + 1}
                aria-expanded={r.children ? open : undefined}
                aria-selected={isSel}
                onClick={() => {
                  setCursor(s.spanId);
                  setDetailsOpen(true);
                  onSelect(s.spanId);
                }}
                onContextMenu={(e) => {
                  setCursor(s.spanId);
                  openContextMenu(e, menu(r));
                }}
                className={cn(
                  "absolute inset-x-0 flex cursor-default items-center text-xs transition-[background-color,opacity] duration-[calc(120ms*var(--k-dur,1))]",
                  isSel ? "bg-accent/12" : isCur ? "bg-tint/[0.05]" : "hover:bg-tint/[0.03]",
                  dim && "opacity-35",
                )}
                style={{ top: it.start, height: rowH }}
              >
                <div className="flex h-full min-w-0 shrink-0 items-center gap-1 pr-2" style={{ width: nameW, paddingLeft: 6 + r.depth * 14 }}>
                  {r.children ? (
                    <button
                      type="button"
                      tabIndex={-1}
                      aria-label={open ? `Collapse ${s.name}` : `Expand ${s.name}`}
                      onClick={(e) => {
                        e.stopPropagation();
                        toggle(s.spanId);
                      }}
                      className="grid size-4 shrink-0 place-items-center rounded-xs text-fg-subtle hover:bg-tint/10 hover:text-fg"
                    >
                      <ChevronRight size={12} className={cn("transition-transform duration-[calc(180ms*var(--k-dur,1))] ease-[var(--ease-out)]", open && "rotate-90")} />
                    </button>
                  ) : (
                    <span className="size-4 shrink-0" />
                  )}
                  <span className="h-3.5 w-[3px] shrink-0 rounded-full" style={{ background: color(s.service) }} />
                  {isPause(s) && <PauseIcon kind={stepKind(s)!} />}
                  <span className="min-w-0 truncate text-fg">{s.name}</span>
                  <span className="min-w-0 shrink truncate text-2xs text-fg-subtle max-[800px]:hidden">{s.service}</span>
                  {s.error && <CircleAlert size={12} className="shrink-0 text-danger" aria-label="Failed" />}
                  {r.orphan && (
                    <Tip content="Its parent span isn't in this trace (not sent, dropped, or from another project), so it's shown at the top level.">
                      <Unlink size={11} className="shrink-0 text-warning" aria-label="Parent missing" />
                    </Tip>
                  )}
                  {!open && r.descendants > 0 && <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 text-fg-muted tabular-nums">+{r.descendants}</span>}
                </div>
                <div className="relative mr-16 h-full flex-1">
                  {tk.map((t) => (
                    <span key={t} aria-hidden className="absolute top-0 h-full border-l border-line/50" style={{ left: `${(t / durationUs) * 100}%` }} />
                  ))}
                  {cuts.length > 0 && <span className="k-cut absolute inset-0" aria-hidden />}
                  <span
                    className={cn("absolute top-1/2 h-[10px] -translate-y-1/2 rounded-[3px] transition-[left,width] duration-[calc(320ms*var(--k-dur,1))] ease-out motion-reduce:transition-none", isPause(s) && "h-[4px]", s.running && !isPause(s) && "k-busy", s.error && "ring-1 ring-danger/60")}
                    style={{ left: `min(${r.left * 100}%, calc(100% - 2px))`, width: `max(2px, ${r.width * 100}%)`, background: isPause(s) && !s.error ? "color-mix(in oklab, var(--color-tint) 24%, transparent)" : c, opacity: isSel || isCur ? 1 : 0.85 }}
                  >
                    {(s.events ?? []).map((ev, i) => (
                      <span key={i} aria-hidden className="absolute top-[-2px] h-[14px] w-px bg-fg" style={{ left: `${r.width ? ((scale.at(ev.timeUs) - r.left) / r.width) * 100 : 0}%` }} />
                    ))}
                  </span>
                  <span
                    className="absolute top-1/2 -translate-y-1/2 pl-1.5 font-mono text-[10px] whitespace-nowrap text-fg-muted tabular-nums"
                    style={r.left + r.width > 0.82 ? { right: `${(1 - r.left) * 100}%`, paddingRight: 6 } : { left: `${(r.left + r.width) * 100}%` }}
                  >
                    {fmtUs(s.durationUs)}
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      </div>
      <AnimatePresence>
        {detailsOpen && selected && (
          <SpanDetails
            key="details"
            row={selected}
            traceStartUs={startUs}
            selfUs={selfTimeUs(selected.span, kidsOf(selected.span.spanId))}
            names={names}
            projectId={projectId}
            onClose={() => {
              setDetailsOpen(false);
              onSelect(undefined);
              scroller.current?.focus();
            }}
          />
        )}
      </AnimatePresence>
    </div>
  );
}

const PAUSE = { sleep: [Moon, "Sleeps"], wait: [Radio, "Waits for an event"], call: [Workflow, "Waits for another run"] } as const;
function PauseIcon({ kind }: { kind: string }) {
  const [Icon, label] = PAUSE[kind as keyof typeof PAUSE];
  return <Icon size={11} className="shrink-0 text-fg-subtle" aria-label={label} />;
}

/** The run that a step started, which has a trace of its own. */
const childRun = (s: Span) => [s.attributes?.["kild.workflow.child.run.id"]].filter((id) => !!id) as string[];

// ---------------------------------------------------------------- details

function SpanDetails({ row, traceStartUs, selfUs, names, projectId, onClose }: { row: Row; traceStartUs: number; selfUs: number; names: Record<string, string>; projectId: string; onClose: () => void }) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const color = useServiceColor();
  const navigate = useNavigate();
  const s = row.span;
  return (
    <motion.aside
      aria-label={`Span ${s.name}`}
      initial={reduce ? { opacity: 0 } : { opacity: 0, x: 24 }}
      animate={{ opacity: 1, x: 0 }}
      exit={reduce ? { opacity: 0 } : { opacity: 0, x: 24, transition: { duration: 0.14 } }}
      transition={spring}
      className="absolute inset-y-0 right-0 z-10 flex w-[min(420px,45%)] max-[800px]:w-[88%] flex-col border-l border-line bg-surface-2/95 shadow-float backdrop-blur-md"
    >
      <div className="flex shrink-0 items-start gap-2 px-4 pt-3 pb-2">
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-1.5 text-2xs text-fg-muted">
            <span className="size-2 rounded-full" style={{ background: color(s.service) }} />
            {s.service}
            {s.resourceId && names[s.resourceId] && names[s.resourceId] !== s.service && <span className="text-fg-subtle">({names[s.resourceId]})</span>}
            {s.kind && <span className="rounded-full bg-tint/[0.06] px-1.5 leading-4">{s.kind}</span>}
          </div>
          <h2 className="mt-0.5 font-display text-[15px] leading-5 break-words text-fg">{s.name}</h2>
        </div>
        <IconButton label="Close" shortcut={["esc"]} icon={X} size="icon-sm" onClick={onClose} />
      </div>
      <div className="grid shrink-0 grid-cols-3 gap-2 px-4 pb-3">
        <Stat label={s.running ? "So far" : "Duration"} value={fmtUs(s.durationUs)} />
        <Stat label="Self time" value={fmtUs(selfUs)} />
        <Stat label="Starts at" value={`+${fmtUs(s.startUs - traceStartUs)}`} />
      </div>
      {s.error && (
        <output className="mx-4 mb-3 flex shrink-0 items-start gap-2 rounded-sm bg-danger/10 px-2.5 py-2 text-xs">
          <CircleAlert size={13} className="mt-px shrink-0 text-danger" />
          <div className="min-w-0">
            <div className="font-medium text-danger">This span failed</div>
            <p className="text-pretty break-words text-fg-muted">{s.statusMessage || "It set status ERROR without a message. Set one in your code (span.setStatus) to see why here."}</p>
          </div>
        </output>
      )}
      <div className="min-h-0 flex-1 overflow-y-auto px-4 pb-4">
        {childRun(s).map((id) => (
          <Button key={id} size="xs" icon={PanelRightOpen} className="mb-3" onClick={() => openRun(projectId, id)}>
            Open its run
          </Button>
        ))}
        <Section title="Ids">
          <KV k="span" v={s.spanId} />
          {s.parentSpanId && <KV k="parent" v={s.parentSpanId} note={row.orphan ? "missing from this trace" : undefined} />}
          {s.deploymentId && <KV k="deployment" v={s.deploymentId} />}
        </Section>
        <Section title={`Attributes`} count={Object.keys(s.attributes ?? {}).length}>
          {Object.entries(s.attributes ?? {})
            .sort(([a], [b]) => a.localeCompare(b))
            .map(([k, v]) => (
              <KV key={k} k={k} v={v} onFilter={() => void navigate({ to: "/p/$projectId/traces", params: { projectId }, search: { q: `@${k}=${filterValue(v)}` } })} />
            ))}
        </Section>
        <Section title="Events" count={s.events?.length ?? 0}>
          {(s.events ?? []).map((ev, i) => (
            <div key={i} className="mb-2 rounded-sm bg-tint/[0.03] px-2 py-1.5">
              <div className="flex items-baseline gap-2 text-xs">
                <span className="font-mono text-2xs text-fg-subtle tabular-nums">+{fmtUs(ev.timeUs - s.startUs)}</span>
                <span className={cn("font-medium", ev.name === "exception" ? "text-danger" : "text-fg")}>{ev.name}</span>
              </div>
              {Object.entries(ev.attributes ?? {}).map(([k, v]) => (
                <KV key={k} k={k} v={v} />
              ))}
            </div>
          ))}
        </Section>
        <Section title="Resource" count={Object.keys(s.resource ?? {}).length}>
          {Object.entries(s.resource ?? {})
            .sort(([a], [b]) => a.localeCompare(b))
            .map(([k, v]) => (
              <KV key={k} k={k} v={v} />
            ))}
        </Section>
      </div>
    </motion.aside>
  );
}

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <div className="rounded-sm bg-tint/[0.04] px-2 py-1.5">
      <div className="text-[10px] text-fg-subtle">{label}</div>
      <div className="font-mono text-xs text-fg tabular-nums">{value}</div>
    </div>
  );
}

function Section({ title, count, children }: { title: string; count?: number; children: ReactNode }) {
  if (count === 0) return null;
  return (
    <section className="mb-3">
      <h3 className="mb-1 flex items-center gap-1.5 text-2xs font-medium text-fg-muted">
        {title}
        {count !== undefined && <span className="text-fg-subtle tabular-nums">{count}</span>}
      </h3>
      <div className="flex flex-col">{children}</div>
    </section>
  );
}

/** One key/value line; right-click (or the row's menu) copies or filters by it. */
function KV({ k, v, note, onFilter }: { k: string; v: string; note?: string; onFilter?: () => void }) {
  const long = v.length > 80 || v.includes("\n");
  return (
    <div
      onContextMenu={(e) =>
        openContextMenu(e, [
          { kind: "item", label: "Copy value", icon: Copy, onSelect: () => void copy(v, k) },
          { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copy(k, "the key") },
          ...(onFilter ? [{ kind: "item" as const, label: "Traces with this value", icon: Filter, onSelect: onFilter }] : []),
        ])
      }
      className="group grid grid-cols-[minmax(90px,38%)_1fr] items-baseline gap-2 rounded-xs px-1 py-0.5 hover:bg-tint/[0.04]"
    >
      <span className="truncate font-mono text-[10.5px] text-fg-subtle" title={k}>
        {k}
      </span>
      <span className={cn("min-w-0 font-mono text-[10.5px] text-fg", long ? "break-words whitespace-pre-wrap" : "truncate")} title={long ? undefined : v}>
        {v}
        {note && <span className="ml-1 font-sans text-warning">({note})</span>}
      </span>
    </div>
  );
}

// ---------------------------------------------------------------- logs

function TraceLogs({ projectId, traceId, names }: { projectId: string; traceId: string; names: Record<string, string> }) {
  const height = useObsSetting("ui.traces.logs_height");
  const limit = useObsSetting("ui.traces.logs_limit");
  const [open, setOpen] = useState(true);
  const spring = useSpring("snappy");
  const qc = useQueryClient();
  const res = useQuery({ queryKey: ["traces", "logs", projectId, traceId, limit], queryFn: () => telemetry.logs(projectId, { traceId, limit, ascending: true }), staleTime: 30_000 });
  const n = res.data?.items.length ?? 0;
  return (
    <section className="mt-3 flex shrink-0 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        className="flex h-8 shrink-0 items-center gap-2 px-3 text-left text-xs font-medium text-fg-muted outline-none k-ring hover:text-fg"
      >
        <ChevronRight size={12} className={cn("transition-transform duration-[calc(180ms*var(--k-dur,1))] ease-[var(--ease-out)]", open && "rotate-90")} />
        <ScrollText size={13} aria-hidden />
        Logs of this trace
        <span className="text-fg-subtle tabular-nums">{res.data ? `${n}${res.data.next ? "+" : ""}` : ""}</span>
        {res.isFetching && <SpinnerScan size={12} className="text-fg-subtle" />}
      </button>
      <motion.div initial={false} animate={{ height: open ? height : 0 }} transition={spring} className="overflow-hidden">
        <div className="h-full overflow-y-auto border-t border-line py-1" style={{ height }}>
          {res.error ? (
            <div className="flex items-center gap-2 px-3 py-2 text-xs text-fg-muted">
              <CircleAlert size={13} className="text-danger" /> {errText(res.error)}
              <Button size="xs" onClick={() => void qc.invalidateQueries({ queryKey: ["traces", "logs", projectId, traceId] })}>
                Try again
              </Button>
            </div>
          ) : res.data && !n ? (
            <p className="px-3 py-2 text-xs text-pretty text-fg-subtle">
              No log lines carry this trace id. Logs link to traces when they include the trace context: OpenTelemetry log bridges add trace_id automatically, or log the traceparent header's id as trace_id.
            </p>
          ) : res.data ? (
            <LogRows items={res.data.items} projectId={projectId} names={names} currentTrace={traceId} dense />
          ) : (
            <div className="flex items-center gap-2 px-3 py-2 text-xs text-fg-subtle">
              <SpinnerScan size={14} /> Fetching logs…
            </div>
          )}
        </div>
      </motion.div>
    </section>
  );
}
