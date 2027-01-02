// /p/$projectId/traces: trace search. Filters (environment, service, the
// Kild filter query, minimum duration, errors only, range) live in the URL.
// A duration-over-time scatter sits above the list (Jaeger's search view):
// outliers stand out, hovering a dot highlights its row and clicking opens it.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Box, CircleAlert, Copy, Filter, Globe, Laptop, Link2, PanelRightOpen, ScrollText, Search, Waypoints, Workflow, X } from "lucide-react";
import { useCallback, useEffect, useState, type KeyboardEvent } from "react";
import { setAppContext } from "@/app/context";
import { tracesRoute, type TracesSearch } from "@/app/router";
import { mentionItem, traceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { moveFocus } from "@/notify/parts";
import { copy } from "@/panel/ops";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { telemetry } from "./api";
import { errText } from "./http";
import { fmtUs, isTraceRange, TRACE_RANGES, traceQuerySuggestions, type TraceRange } from "./logic";
import { EnvSelect, openRun, useProjectEnv, useServiceColor } from "./parts";
import { useObsSetting } from "./settings";
import { getSetting } from "@/settings/store";
import { CommandLine } from "@/screens/doctor-parts";
import { MetricsTabs } from "@/screens/MetricsTabs";
import { STATUS_LABEL } from "@/workflows/logic";
import { StatusGlyph, useClock } from "@/workflows/parts";
import type { TraceSummary } from "./types";

export function TracesPage() {
  const { projectId } = tracesRoute.useParams();
  const search = tracesRoute.useSearch();
  const navigate = useNavigate({ from: tracesRoute.fullPath });
  const go = (patch: Partial<TracesSearch>) => void navigate({ search: (s: TracesSearch) => ({ ...s, ...patch }), replace: true });
  const { envs, envId, resources, names, loaded } = useProjectEnv(projectId, search.env);
  const defRange = useObsSetting("ui.traces.default_range");
  const range: TraceRange = search.range ?? (isTraceRange(defRange) ? defRange : "1h");
  const limit = useObsSetting("ui.traces.page_size");
  const follow = useObsSetting("ui.traces.follow_interval");
  useEffect(() => setAppContext({ projectId, envId, view: "metrics", selection: [] }), [projectId, envId]); // a section of Metrics

  // The query box applies after a pause in typing, or at once on Enter.
  const [q, setQ] = useState(search.q ?? "");
  const [seenQ, setSeenQ] = useState(search.q);
  if (seenQ !== search.q) {
    setSeenQ(search.q);
    setQ(search.q ?? "");
  }
  useEffect(() => {
    // A term still being typed (status=) waits for its value or Enter.
    if (q === (search.q ?? "") || /=$/.test(q)) return;
    const t = setTimeout(() => void navigate({ search: (s: TracesSearch) => ({ ...s, q: q || undefined }), replace: true }), 450);
    return () => clearTimeout(t);
  }, [q, search.q, navigate]);
  const [min, setMin] = useState(search.min ? String(search.min) : "");

  const res = useQuery({
    queryKey: ["traces", "search", projectId, envId ?? "", search.service ?? "", search.q ?? "", search.min ?? 0, !!search.errors, search.workflow ?? "", range, limit],
    queryFn: () => {
      const end = Date.now();
      return telemetry.traces(projectId, { environment: envId, service: search.service, q: search.q, minDurationMs: search.min, errors: search.errors, workflow: search.workflow, start: end - TRACE_RANGES[range], end, limit });
    },
    enabled: loaded, // before, the default environment is not known, and this would ask for all of them
    staleTime: 10_000,
    refetchInterval: (x) => x.state.data?.some((t) => t.run?.running) && follow,
    placeholderData: (prev) => prev,
  });
  const items = res.data ?? [];
  const cut = q.length - /\S*$/.exec(q)![0].length;
  const suggestions = traceQuerySuggestions(q, { names: items.map((t) => t.rootName), services: items.flatMap((t) => t.services ?? []) });
  const [hover, setHover] = useState<string | null>(null);
  const filtered = !!(search.service || search.q || search.min || search.errors || search.workflow);
  const open = (t: TraceSummary) => void navigate({ to: "/p/$projectId/traces/$traceId", params: { projectId, traceId: t.traceId }, search: {} });

  return (
    // Same frame and header as the Metrics page, so switching sections moves nothing.
    <div className="flex h-full flex-col px-2 pt-5 pb-2 max-[800px]:max-w-[calc(100vw-2.5rem)]">
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-x-4 gap-y-3 pb-5">
        <div className="flex min-w-0 items-center gap-2">
          <h1 className="font-display text-2xl font-semibold">Metrics</h1>
          <SlowSpinner on={res.isFetching} />
        </div>
        {/* On a phone the ranges and sections scroll by themselves, not the page. */}
        <div className="-m-1 flex max-w-[calc(100%+8px)] items-center gap-2 overflow-x-auto p-1 whitespace-nowrap [scrollbar-width:none]">
          <Segmented size="sm" aria-label="Range" value={range} onChange={(v) => go({ range: v })} items={(Object.keys(TRACE_RANGES) as TraceRange[]).map((r) => ({ value: r, label: r }))} />
          <MetricsTabs projectId={projectId} envId={envId} value="traces" />
        </div>
      </header>

      <div className="flex shrink-0 flex-wrap items-center gap-2 pb-3">
        <div className="relative min-w-72 flex-1">
          <Search aria-hidden size={14} className="pointer-events-none absolute top-1/2 left-2.5 z-10 -translate-y-1/2 text-fg-subtle" />
          <AutocompleteInput
            value={q}
            onChange={setQ}
            items={suggestions}
            label={(s) => s.slice(cut)}
            onKeyDown={(e) => e.key === "Enter" && !e.defaultPrevented && go({ q: q || undefined })}
            placeholder="name=GET @http.route=/orders status=error kind=server"
            aria-label="Filter spans"
            className="pl-8"
            mono
          />
        </div>
        <EnvSelect envs={envs} value={search.env === "all" ? "all" : envId} onChange={(v) => go({ env: v, service: undefined })} />
        <Select
          aria-label="Service"
          className="w-44"
          value={search.service ?? "all"}
          onChange={(v) => go({ service: v === "all" ? undefined : v })}
          items={[{ value: "all", label: "All services" }, ...resources.map((r) => ({ value: r.id, label: r.name, icon: <ResourceIcon icon={r.icon} size={14} name={r.name} /> }))]}
        />
        <div className="relative w-28">
          <Input
            mono
            inputMode="numeric"
            aria-label="Minimum duration in milliseconds"
            placeholder="min"
            value={min}
            onChange={(e) => setMin(e.target.value.replace(/[^\d]/g, ""))}
            onBlur={() => go({ min: Number(min) || undefined })}
            onKeyDown={(e) => e.key === "Enter" && go({ min: Number(min) || undefined })}
            className="pr-8"
          />
          <span className="pointer-events-none absolute top-1/2 right-2.5 -translate-y-1/2 text-2xs text-fg-subtle">ms</span>
        </div>
        <Button size="md" variant={search.errors ? "danger" : "secondary"} icon={CircleAlert} aria-pressed={!!search.errors} onClick={() => go({ errors: search.errors ? undefined : true })}>
          Errors only
        </Button>
        <Button
          size="md"
          variant={search.workflow ? "primary" : "secondary"}
          icon={Workflow}
          aria-pressed={!!search.workflow}
          title={search.workflow && search.workflow !== "*" ? `Runs of ${search.workflow}` : "Only runs of workflows"}
          onClick={() => go({ workflow: search.workflow ? undefined : "*" })}
          className="max-w-52"
        >
          <span className="truncate">{search.workflow && search.workflow !== "*" ? search.workflow : "Workflows"}</span>
        </Button>
        {filtered && (
          <Button
            size="md"
            variant="ghost"
            icon={X}
            onClick={() => {
              setQ("");
              setMin("");
              go({ service: undefined, q: undefined, min: undefined, errors: undefined, workflow: undefined });
            }}
          >
            Clear
          </Button>
        )}
      </div>

      {res.error ? (
        <EmptyState icon={Waypoints} title="Couldn't search traces" body={errText(res.error)} action={<Button onClick={() => res.refetch()}>Try again</Button>} />
      ) : res.data && !items.length ? (
        filtered ? (
          <EmptyState
            icon={Waypoints}
            title="No traces match"
            body={`Nothing in the last ${range} matches these filters. Widen the range, or clear a filter.`}
            action={<Button onClick={() => go({ service: undefined, q: undefined, min: undefined, errors: undefined, workflow: undefined, range: "24h" })}>Clear filters, last 24h</Button>}
          />
        ) : (
          <NoTraces />
        )
      ) : (
        <div className="flex min-h-0 flex-1 flex-col gap-3">
          <Scatter projectId={projectId} items={items} span={TRACE_RANGES[range]} hover={hover} onHover={setHover} onOpen={open} loading={!res.data} />
          <TraceList items={items} loading={!res.data} hover={hover} onHover={setHover} onOpen={open} projectId={projectId} names={names} onFilter={go} />
        </div>
      )}
    </div>
  );
}

/** Nothing yet: the places traces come from. */
function NoTraces() {
  const row = "grid grid-cols-[1.25rem_1fr] items-start gap-x-2.5 px-3 py-2.5 text-[13px] leading-5";
  return (
    <div className="flex flex-col items-center">
      <div className="-mb-6">
        <EmptyState icon={Waypoints} title="No traces yet" />
      </div>
      <ul className="k-rise w-full max-w-96 divide-y divide-line rounded-lg bg-surface shadow-[inset_0_0_0_1px_var(--color-line)]">
        <li className={row}>
          <Globe aria-hidden size={15} strokeWidth={1.8} className="mt-0.5 text-fg-muted" />
          <span className="text-fg-muted">
            <span className="text-fg">Every request</span> to a service, once Request tracing is on in its Router tab
          </span>
        </li>
        <li className={row}>
          <Workflow aria-hidden size={15} strokeWidth={1.8} className="mt-0.5 text-fg-muted" />
          <span className="text-fg-muted">
            <span className="text-fg">Every run</span> of a workflow
          </span>
        </li>
        <li className={row}>
          <Box aria-hidden size={15} strokeWidth={1.8} className="mt-0.5 text-fg-muted" />
          <span className="text-fg-muted">
            <span className="text-fg">OpenTelemetry</span> in a service reports here by itself
          </span>
        </li>
        <li className={row}>
          <Laptop aria-hidden size={15} strokeWidth={1.8} className="mt-0.5 text-fg-muted" />
          <div className="min-w-0 text-fg-muted">
            <span className="text-fg">Your machine</span> can send too, as a service
            <CommandLine command="kild otel <service>" className="mt-1.5" />
          </div>
        </li>
      </ul>
    </div>
  );
}

/** The network spinner, only once a request takes over ui.feedback.spinner_delay (300 ms). */
export function SlowSpinner({ on }: { on: boolean }) {
  const [show, setShow] = useState(false);
  useEffect(() => {
    if (!on) return;
    const t = setTimeout(() => setShow(true), getSetting("ui.feedback.spinner_delay"));
    return () => {
      clearTimeout(t);
      setShow(false);
    };
  }, [on]);
  return <SpinnerFill size={12} className={cn("text-fg-subtle transition-opacity duration-[calc(160ms*var(--k-dur,1))]", show ? "opacity-100" : "opacity-0")} />;
}

// ---------------------------------------------------------------- scatter

function Scatter({ projectId, items, span, hover, onHover, onOpen, loading }: { projectId: string; items: TraceSummary[]; span: number; hover: string | null; onHover: (id: string | null) => void; onOpen: (t: TraceSummary) => void; loading: boolean }) {
  const now = useClock(30_000);
  const [w, setW] = useState(0);
  const box = useCallback((el: HTMLDivElement | null) => {
    if (!el) return;
    const ro = new ResizeObserver(() => setW(el.clientWidth));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  const H = 96;
  const pad = 8;
  const maxD = Math.max(1, ...items.map((t) => t.durationUs));
  const minD = Math.max(1, Math.min(...items.map((t) => t.durationUs)));
  const ly = (d: number) => (maxD === minD ? 0.5 : (Math.log(Math.max(1, d)) - Math.log(minD)) / (Math.log(maxD) - Math.log(minD)));
  const x = (t: number) => pad + ((t - (now - span)) / span) * (w - 2 * pad);
  const y = (d: number) => H - pad - ly(d) * (H - 2 * pad);
  if (loading) return <Skeleton className="h-[96px] w-full shrink-0 rounded-lg" />;
  return (
    <div ref={box} className="relative h-[96px] shrink-0 rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
      <svg width={w} height={H} className="absolute inset-0" role="img" aria-label={`Durations of ${items.length} traces over time; slowest ${fmtUs(maxD)}`}>
        <line x1={pad} x2={w - pad} y1={H - pad} y2={H - pad} stroke="var(--color-line)" />
        {items.map((t) => {
          const on = hover === t.traceId;
          return (
            // oxlint-disable-next-line jsx-a11y/no-static-element-interactions, jsx-a11y/click-events-have-key-events -- the list below is the keyboard path to the same traces
            <circle
              key={t.traceId}
              cx={x(t.startMs)}
              cy={y(t.durationUs)}
              r={on ? 6 : 4}
              // A run in progress is a ring: how long it takes is not known yet.
              fill={t.run?.running ? "var(--color-surface)" : t.error ? "var(--color-danger)" : "var(--color-accent)"}
              fillOpacity={on || t.run?.running ? 1 : 0.55}
              stroke={t.run?.running ? "var(--color-building)" : "var(--color-surface)"}
              strokeWidth={2}
              className="cursor-pointer transition-[r,fill-opacity] duration-[calc(140ms*var(--k-dur,1))] ease-out"
              onMouseEnter={() => onHover(t.traceId)}
              onMouseLeave={() => onHover(null)}
              onClick={() => onOpen(t)}
              onContextMenu={(e) => openContextMenu(e, [{ kind: "item", label: "Open trace", icon: Waypoints, onSelect: () => onOpen(t) }, mentionItem(traceMention(projectId, { traceId: t.traceId, name: t.rootName }))])}
            >
              <title>{`${t.rootName} · ${t.run?.running ? "so far " : ""}${fmtUs(t.durationUs)} · ${ago(t.startMs, now)}`}</title>
            </circle>
          );
        })}
      </svg>
      <span className="pointer-events-none absolute top-1.5 left-2.5 font-mono text-[10px] text-fg-subtle">{fmtUs(maxD)}</span>
      <span className="pointer-events-none absolute bottom-2.5 left-2.5 font-mono text-[10px] text-fg-subtle">{fmtUs(minD)}</span>
    </div>
  );
}

// ---------------------------------------------------------------- list

const COLS = "grid grid-cols-[minmax(0,1fr)_64px_56px] gap-3 @3xl:grid-cols-[minmax(0,1fr)_200px_56px_180px_80px]";

function TraceList({
  items,
  loading,
  hover,
  onHover,
  onOpen,
  projectId,
  names,
  onFilter,
}: {
  items: TraceSummary[];
  loading: boolean;
  hover: string | null;
  onHover: (id: string | null) => void;
  onOpen: (t: TraceSummary) => void;
  projectId: string;
  names: Record<string, string>;
  onFilter: (p: Partial<TracesSearch>) => void;
}) {
  const now = useClock(items.some((t) => t.run?.running) ? 1000 : 30_000);
  const color = useServiceColor();
  const took = (t: TraceSummary) => (t.run?.running ? Math.max(t.durationUs, (now - t.startMs) * 1000) : t.durationUs);
  // A run that slept for days would leave every request a bar of nothing: each has the longest of its kind beside it.
  const most = (runs: boolean) => Math.max(1, ...items.filter((t) => !!t.run === runs).map(took));
  const [longest, longestRun] = [most(false), most(true)];
  const keys = (e: KeyboardEvent<HTMLElement>, t: TraceSummary) => {
    if (moveFocus(e.currentTarget.parentElement, e.key)) return e.preventDefault();
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      onOpen(t);
    }
  };
  const link = (t: TraceSummary) => `${location.origin}/p/${projectId}/traces/${t.traceId}`;
  const menu = (t: TraceSummary) => [
    { kind: "item" as const, label: "Open trace", icon: Waypoints, shortcut: ["enter"], onSelect: () => onOpen(t) },
    ...(t.run ? [{ kind: "item" as const, label: "Open run", icon: PanelRightOpen, onSelect: () => openRun(projectId, t.run!.id) }] : []),
    { kind: "item" as const, label: "Copy trace id", icon: Copy, onSelect: () => void copy(t.traceId, "the trace id") },
    { kind: "item" as const, label: "Copy link", icon: Link2, onSelect: () => void copy(link(t), "the link") },
    mentionItem(traceMention(projectId, { traceId: t.traceId, name: t.rootName })),
    { kind: "separator" as const },
    { kind: "item" as const, label: `Only “${t.rootName}”`, icon: Filter, onSelect: () => onFilter(t.run ? { workflow: t.run.workflow } : { q: `name="${t.rootName}"` }) },
    { kind: "item" as const, label: `Only ${names[t.resourceId ?? ""] ?? t.service}`, icon: Filter, disabled: t.resourceId ? (false as const) : "This trace's root isn't a Kild service", onSelect: () => onFilter({ service: t.resourceId }) },
    { kind: "item" as const, label: "Slower than this", icon: Filter, onSelect: () => onFilter({ min: Math.max(1, Math.floor(t.durationUs / 1000)) }) },
    { kind: "separator" as const },
    { kind: "item" as const, label: "Open with logs", icon: ScrollText, onSelect: () => onOpen(t) },
  ];
  return (
    <div className="@container flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
      <div className={cn(COLS, "shrink-0 border-b border-line px-3 py-1.5 text-2xs font-medium text-fg-subtle")}>
        <span>Trace</span>
        <span className="@max-3xl:hidden">Services</span>
        <span className="text-right @max-3xl:hidden">Spans</span>
        <span className="@max-3xl:text-right">Duration</span>
        <span className="text-right">Started</span>
      </div>
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select */}
      <div role="listbox" aria-label="Traces" className="min-h-0 flex-1 overflow-y-auto p-1">
        {loading
          ? Array.from({ length: 8 }, (_, i) => <Skeleton key={i} className="m-1 h-7" />)
          : items.map((t) => (
              <div
                key={t.traceId}
                // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows; a native option can't hold them
                role="option"
                aria-selected={hover === t.traceId}
                tabIndex={0}
                onClick={() => onOpen(t)}
                onKeyDown={(e) => keys(e, t)}
                onMouseEnter={() => onHover(t.traceId)}
                onMouseLeave={() => onHover(null)}
                onFocus={() => onHover(t.traceId)}
                onContextMenu={(e) => openContextMenu(e, menu(t))}
                className={cn(
                  COLS,
                  "h-8 cursor-default items-center rounded-sm px-2 text-[13px] outline-none k-ring",
                  "transition-colors duration-[calc(120ms*var(--k-dur,1))]",
                  hover === t.traceId ? "bg-tint/[0.05]" : "",
                )}
              >
                <span className="flex min-w-0 items-center gap-2">
                  {t.run ? (
                    <>
                      <span className="grid size-[13px] shrink-0 place-items-center" title={t.run.status ? STATUS_LABEL[t.run.status] : "Its end is not known: the run is not kept any more"}>
                        {t.run.status && <StatusGlyph status={t.run.status} size={13} />}
                        <span className="sr-only">{t.run.status ? STATUS_LABEL[t.run.status] : "Its end is not known"}</span>
                      </span>
                      <Workflow size={13} className="-mr-0.5 shrink-0 text-fg-subtle" aria-label="Workflow" />
                    </>
                  ) : t.error ? (
                    <CircleAlert size={13} className="shrink-0 text-danger" aria-label="Has a failed span" />
                  ) : (
                    <span className="size-[13px] shrink-0" />
                  )}
                  <span className="truncate text-fg">{t.rootName || "(unnamed)"}</span>
                  <span className="truncate text-2xs text-fg-subtle">{t.service}</span>
                </span>
                <span className="flex min-w-0 items-center gap-1 overflow-hidden @max-3xl:hidden">
                  {(t.services ?? [t.service]).slice(0, 4).map((s) => (
                    <span key={s} className="inline-flex max-w-24 shrink-0 items-center gap-1 rounded-full bg-tint/[0.05] px-1.5 text-2xs leading-5 text-fg-muted">
                      <span className="size-1.5 shrink-0 rounded-full" style={{ background: color(s) }} />
                      <span className="truncate">{s}</span>
                    </span>
                  ))}
                  {(t.services?.length ?? 0) > 4 && <span className="text-2xs text-fg-subtle">+{(t.services?.length ?? 0) - 4}</span>}
                </span>
                <span className="text-right font-mono text-2xs text-fg-muted tabular-nums @max-3xl:hidden">{t.spans}</span>
                <span className="flex items-center gap-2">
                  <span className="relative h-1.5 flex-1 overflow-hidden rounded-full bg-tint/[0.05] @max-3xl:hidden">
                    <span className={cn("absolute inset-y-0 left-0 rounded-full", t.run?.running ? "bg-building" : t.error ? "bg-danger" : "bg-accent")} style={{ width: `${Math.max(2, (took(t) / (t.run ? longestRun : longest)) * 100)}%` }} />
                  </span>
                  <span className={cn("w-14 text-right font-mono text-2xs tabular-nums @max-3xl:w-full", t.run?.running ? "text-fg-muted" : "text-fg")} title={t.run?.running ? "So far" : undefined}>
                    {fmtUs(took(t))}
                  </span>
                </span>
                <span className="text-right text-2xs text-fg-subtle tabular-nums" title={new Date(t.startMs).toLocaleString()}>
                  {ago(t.startMs, now)}
                </span>
              </div>
            ))}
      </div>
    </div>
  );
}

