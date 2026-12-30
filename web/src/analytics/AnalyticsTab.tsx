// A service's Analytics tab (D202, D38): what the router saw, with bots and
// your own checks kept out by the counting filters.
// - Four fixed-size tiles (visitors, requests, latency, errors) with the
//   change against the period just before, as Plausible and Vercel show it.
// - One chart (visitors and counted requests; the filtered ones on demand).
// - Tables for pages, referrers, countries, status codes, user agents and
//   what was filtered, each row a bar proportional to the top row.
// - Every row and the chart have a context menu: "Show these requests" opens
//   the raw requests in the explorer (the rollups keep no cross-dimension
//   detail), "Exclude" stages a filter rule, "Copy" copies the value.
// - Nothing moves when data lands: skeletons match the final sizes, numbers
//   are tabular, the previous range stays on screen while the next loads.
// References: Plausible's dashboard and data policy, Vercel Web Analytics
// filtering (cited in the commit).
/* oxlint-disable jsx-a11y/prefer-tag-over-role -- rows are spring-animated motion.divs with context menus, which <tr> cannot be */
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { AlertTriangle, ArrowUpRight, ChartSpline, Copy, Ellipsis, Eye, EyeOff, Filter, ListRestart, RefreshCw, RotateCw, ShieldOff, Telescope } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { useAppContext } from "@/app/context";
import type { Resource } from "@/api/types";
import { chartMention, mentionItem } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { TimeChart, type ChartSeries } from "@/panel/TimeChart";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { analyticsApi, analyticsKey, RANGES, useAnalyticsLive, type AnalyticsConfig, type AnalyticsCount, type AnalyticsRange, type AnalyticsRule, type AnalyticsView } from "./api";
import { configOf, stageFilters } from "./config";
import { FiltersDialog } from "./FiltersDialog";
import { addRule, change, chartData, count, excludeRule, explorerQuery, percent, removeRule, type Dim } from "./logic";

const seriesBase: ChartSeries[] = [
  { label: "Visitors", color: "ui.color.visitors", fmt: count },
  { label: "Requests", color: "ui.color.pageviews", fmt: count },
];
const filteredSeries: ChartSeries = { label: "Filtered", color: "ui.color.filtered", fmt: count };

export function AnalyticsTab({ envId, resource }: { envId: string; resource: Resource }) {
  useAnalyticsLive(envId, resource.id);
  const initial = useSetting("ui.analytics.default_range");
  const [range, setRange] = useState<AnalyticsRange>(initial);
  const [editing, setEditing] = useState(false);
  const q = useQuery({ queryKey: analyticsKey.view(resource.id, range), queryFn: () => analyticsApi.view(resource.id, range), placeholderData: keepPreviousData });
  const v = q.data;
  const qc = useQueryClient();
  const [turning, setTurning] = useState(false); // to the end of its turn, however fast the answer is
  const refresh = () => {
    setTurning(true);
    void q.refetch();
  };

  const recount = async () => {
    const ok = await confirm({
      title: `Recount ${resource.name} from the logs?`,
      body: "Every hour the raw HTTP logs still hold is counted again with the filters applied now, and its stored counts are replaced. Older hours keep their counts. The current hour keeps counting live.",
      confirmLabel: "Recount",
      danger: true,
    });
    if (!ok) return;
    try {
      await analyticsApi.recount(resource.id);
      await qc.invalidateQueries({ queryKey: analyticsKey.service(resource.id) });
    } catch (e) {
      toast({ tone: "danger", title: "The recount did not start", description: errorText(e) });
    }
  };
  const more: MenuEntry[] = [
    { kind: "item", label: "Counting filters…", icon: Filter, onSelect: () => setEditing(true) },
    { kind: "item", label: "Recount from the logs…", icon: ListRestart, disabled: v?.recount?.state === "running" ? "A recount is running" : false, onSelect: () => void recount() },
    { kind: "separator" },
    { kind: "item", label: "Copy as JSON", icon: Copy, disabled: v ? false : "Still loading", onSelect: () => void copy(JSON.stringify(v, null, 2), "Analytics") },
  ];

  return (
    <div className="flex flex-col gap-4 pb-16">
      <div className="flex h-7 items-center gap-1">
        <Segmented size="sm" aria-label="Period" value={range} onChange={setRange} items={RANGES.map((r) => ({ value: r, label: r }))} />
        <span className="flex-1" />
        <Button size="xs" variant="ghost" icon={Filter} onClick={() => setEditing(true)}>
          Filters
        </Button>
        <IconButton label="Refresh" size="icon-sm" icon={RefreshCw} onClick={refresh} className={cn(turning && "[&_svg]:animate-spin")} onAnimationIteration={() => !q.isFetching && setTurning(false)} />
        <DropdownMenu align="end" entries={more} trigger={<IconButton label="More" size="icon-sm" icon={Ellipsis} />} />
      </div>
      {q.isError && !v ? (
        <EmptyState
          icon={ChartSpline}
          title="Couldn't load analytics"
          body={errorText(q.error)}
          action={
            <Button size="sm" icon={RotateCw} onClick={() => q.refetch()}>
              Try again
            </Button>
          }
        />
      ) : !v ? (
        <Loading />
      ) : (
        <Body range={range} envId={envId} resource={resource} v={v} stale={q.isPlaceholderData} onEdit={() => setEditing(true)} onRecount={() => void recount()} />
      )}
      <FiltersDialog open={editing} onOpenChange={setEditing} envId={envId} resource={resource} view={v} onRecount={() => void recount()} />
    </div>
  );
}

function Loading() {
  const height = useSetting("ui.analytics.chart_height");
  return (
    <div className="flex flex-col gap-4">
      <div className="grid grid-cols-2 gap-2">
        {[0, 1, 2, 3].map((i) => (
          <Skeleton key={i} className="h-[62px] rounded-[10px]" />
        ))}
      </div>
      <div style={{ height: height + 24 }}>
        <Skeleton className="h-full rounded-md" />
      </div>
      <Skeleton className="h-40 rounded-md" />
    </div>
  );
}

function Body({ envId, resource, v, range, stale, onEdit, onRecount }: { envId: string; resource: Resource; v: AnalyticsView; range: AnalyticsRange; stale: boolean; onEdit: () => void; onRecount: () => void }) {
  const height = useSetting("ui.analytics.chart_height");
  const showDefault = useSetting("ui.analytics.show_filtered");
  const [withFiltered, setWithFiltered] = useState<boolean | null>(null);
  const filtered = withFiltered ?? showDefault;
  const { projectId } = useAppContext();
  const navigate = useNavigate();
  const t = v.totals;
  const p = v.previous;
  const cfg = configOf(resource, v);

  const explore = (q: string) => projectId && void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { q } });
  const chartMenu = useContextMenu(() => [
    mentionItem(chartMention(`Requests of ${resource.name}`, `http{service=${resource.id}} rollup count | rate`, { projectId, environmentId: envId, resourceId: resource.id, range })),
    { kind: "item", label: filtered ? "Hide filtered requests" : "Show filtered requests", icon: filtered ? EyeOff : Eye, onSelect: () => setWithFiltered(!filtered) },
    { kind: "item", label: "Show these requests", icon: Telescope, disabled: projectId ? false : "Open a project first", onSelect: () => explore(`http{service=${resource.id}} rollup count | rate`) },
    { kind: "separator" },
    { kind: "item", label: "Copy as CSV", icon: Copy, onSelect: () => void copy(toCSV(v), "Chart data") },
  ]);
  const stageRule = async (list: "exclude" | "alwaysCount", r: AnalyticsRule) => {
    const next = { ...cfg, [list]: addRule(cfg[list], r) };
    if (await stageFilters(envId, resource, next))
      toast({ tone: "success", title: list === "exclude" ? "Exclusion staged" : "Always-count rule staged", description: "It counts from the moment the change is applied. Recount to apply it to past hours.", action: { label: "Recount", onClick: onRecount } });
  };

  return (
    <div className={cn("flex flex-col gap-4 transition-opacity duration-150", stale && "opacity-60")}>
      <Notices v={v} cfg={cfg} onEdit={onEdit} onRecount={onRecount} />
      <div className="grid grid-cols-2 gap-2">
        <Tile label="Visitors" value={count(t.visitors)} delta={change(t.visitors, p.visitors)} hint="Distinct visitors per day, summed: someone who came on two days counts twice. Estimated, within about 2%." />
        <Tile label="Requests" value={count(t.requests)} delta={change(t.requests, p.requests)} hint={`${count(t.filtered)} more were kept out by the counting filters.`} />
        <Tile label="Latency" value={t.requests ? `${duration(t.p50Ms)}` : "–"} sub={t.requests ? `p95 ${duration(t.p95Ms)}` : undefined} delta={change(t.p50Ms, p.p50Ms)} worseUp hint="Median time to the last byte; p95 under it." />
        <Tile label="Errors" value={t.requests ? percent(t.errorShare) : "–"} sub={t.requests ? `${count(t.status5xx)} answered 5xx` : undefined} delta={change(t.errorShare, p.errorShare)} worseUp hint="Share of counted requests answered with a 5xx status." />
      </div>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- right-click shortcut only: every entry is also reachable from the header */}
      <div onContextMenu={chartMenu}>
        <TimeChart title={v.step === "day" ? "Per day" : "Per hour"} data={chartData(v.series, filtered)} series={filtered ? [...seriesBase, filteredSeries] : seriesBase} height={height} />
      </div>
      <Table title="Pages" dim="path" rows={v.paths} resource={resource} onExplore={explore} onRule={stageRule} />
      <Table title="Referrers" dim="referrer" rows={v.referrers} resource={resource} onExplore={explore} onRule={stageRule} />
      <Table
        title="Countries"
        dim="country"
        rows={v.countries}
        resource={resource}
        onExplore={explore}
        onRule={stageRule}
        footer={v.geoipFix ? <SettingText text={`Countries show as (unknown): ${v.geoipFix}`} /> : undefined}
      />
      <Table title="Status codes" dim="status" rows={v.statuses} resource={resource} onExplore={explore} onRule={stageRule} />
      <Table title="User agents" dim="ua" rows={v.userAgents} resource={resource} onExplore={explore} onRule={stageRule} />
      <FilteredTable v={v} cfg={cfg} envId={envId} resource={resource} onEdit={onEdit} />
      <Footer v={v} />
    </div>
  );
}

function toCSV(v: AnalyticsView) {
  return ["time,visitors,requests,filtered", ...(v.series ?? []).map((p) => `${p.t},${p.visitors},${p.requests},${p.filtered}`)].join("\n");
}

function Tile({ label, value, sub, delta, worseUp, hint }: { label: string; value: string; sub?: string; delta: number | null; worseUp?: boolean; hint: string }) {
  const reduce = useReduce();
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => [{ kind: "item", label: `Copy ${label.toLowerCase()}`, icon: Copy, onSelect: () => void copy(sub ? `${value} (${sub})` : value, label) }]);
  const bad = delta != null && (worseUp ? delta > 0.005 : delta < -0.005);
  const good = delta != null && (worseUp ? delta < -0.005 : delta > 0.005);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- right-click shortcut only: Copy is also a text selection
    <div onContextMenu={menu} title={hint} className="flex h-[62px] min-w-0 flex-col justify-between rounded-[10px] bg-surface-2 px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2 text-2xs text-fg-subtle">
        <span className="truncate">{label}</span>
        <span className="flex-1" />
        <span className={cn("font-mono tabular", good && "text-live", bad && "text-danger")}>{delta == null ? "" : `${delta > 0 ? "+" : ""}${Math.round(delta * 100)}%`}</span>
      </div>
      <div className="flex min-w-0 items-baseline gap-2">
        <motion.span key={value} initial={reduce ? false : { opacity: 0, y: 3 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="font-display text-lg leading-6 text-fg tabular">
          {value}
        </motion.span>
        {sub && <span className="truncate font-mono text-2xs text-fg-subtle tabular">{sub}</span>}
      </div>
    </div>
  );
}

function Notice({ tone = "warning", what, why, fix, action }: { tone?: "warning" | "danger" | "info"; what: string; why?: string; fix?: string; action?: ReactNode }) {
  return (
    <div role="note" className={cn("flex gap-2 rounded-md px-3 py-2.5 text-xs leading-[18px] text-pretty", tone === "danger" ? "bg-danger/8" : tone === "info" ? "bg-accent/8" : "bg-warning/8")}>
      <AlertTriangle aria-hidden size={14} className={cn("mt-0.5 shrink-0", tone === "danger" ? "text-danger" : tone === "info" ? "text-accent" : "text-warning")} />
      <div className="flex min-w-0 flex-1 flex-col gap-1 select-text">
        <p className="font-medium text-fg">{what}</p>
        {why && (
          <p className="text-fg-muted">
            <SettingText text={why} />
          </p>
        )}
        {fix && (
          <p className="text-fg-muted">
            <span className="text-fg-subtle">Fix: </span>
            <SettingText text={fix} />
          </p>
        )}
      </div>
      {action && <div className="shrink-0 self-center">{action}</div>}
    </div>
  );
}

function Notices({ v, cfg, onEdit, onRecount }: { v: AnalyticsView; cfg: AnalyticsConfig; onEdit: () => void; onRecount: () => void }) {
  const s = v.status;
  const rc = v.recount;
  const reduce = useReduce();
  const spring = useSpring("snappy");
  return (
    <>
      {!v.enabled && <Notice what="Analytics is off for this project" why="analytics.enabled is off, so the router's requests are not counted." fix="Turn analytics.enabled on in the project's settings." />}
      {cfg.off && (
        <Notice
          what="Counting is off for this service"
          why="Its counting filters have Off set: requests to it are not counted."
          action={
            <Button size="xs" variant="ghost" onClick={onEdit}>
              Filters
            </Button>
          }
        />
      )}
      {s.emptyAllowlist && (
        <Notice
          tone="danger"
          what="Nothing is counted"
          why="Only requests on the always-count list count, and that list is empty."
          fix="Add entries under Always count, or count everything except the excluded."
          action={
            <Button size="xs" variant="ghost" onClick={onEdit}>
              Fix
            </Button>
          }
        />
      )}
      {s.unusedAsnRules && <Notice what="Network (ASN) rules match nothing" why="There is no ASN database, so no request has a network number." fix="Set geoip.asn.path to a GeoLite2 or DB-IP ASN database (.mmdb)." />}
      {(s.presetUpdates?.length ?? 0) > 0 && (
        <Notice
          tone="info"
          what={`${s.presetUpdates!.length === 1 ? "A preset has" : `${s.presetUpdates!.length} presets have`} a newer list`}
          why="This service keeps the lists it was set up with until you move to the new ones."
          action={
            <Button size="xs" variant="ghost" onClick={onEdit}>
              Review
            </Button>
          }
        />
      )}
      {rc?.state === "failed" && (
        <Notice
          tone="danger"
          what="The recount stopped"
          why={rc.error}
          fix="Recount again; hours it already finished keep their new counts."
          action={
            <Button size="xs" variant="ghost" onClick={onRecount}>
              Recount
            </Button>
          }
        />
      )}
      {rc?.state === "running" && (
        <div className="flex h-9 items-center gap-2.5 rounded-md bg-surface-2 px-3 text-xs shadow-[0_0_0_1px_var(--color-line)]" aria-live="polite">
          <SpinnerScan size={14} />
          <span className="shrink-0">Recounting from the logs</span>
          <span className="relative h-1 min-w-0 flex-1 overflow-hidden rounded-full bg-surface-3">
            <motion.span
              className="absolute inset-0 origin-left rounded-full bg-accent"
              initial={false}
              animate={{ scaleX: rc.total ? rc.done / rc.total : 0 }}
              transition={reduce ? { duration: 0 } : spring}
            />
          </span>
          <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">
            {rc.done}/{rc.total} h
          </span>
        </div>
      )}
    </>
  );
}

const DIM_COPY: Record<Dim, string> = { path: "Copy path", referrer: "Copy referrer", country: "Copy country code", status: "Copy status", ua: "Copy user agent" };

function Table({
  title,
  dim,
  rows,
  resource,
  onExplore,
  onRule,
  footer,
}: {
  title: string;
  dim: Dim;
  rows: AnalyticsCount[] | null;
  resource: Resource;
  onExplore: (q: string) => void;
  onRule: (list: "exclude" | "alwaysCount", r: AnalyticsRule) => Promise<void>;
  footer?: ReactNode;
}) {
  const list = rows ?? [];
  const max = list[0]?.n ?? 0;
  const host = resource.appliedDomains?.[0]?.host;
  const entries = (c: AnalyticsCount): MenuEntry[] => {
    const q = explorerQuery(resource.id, dim, c.key);
    const ex = excludeRule(dim, c.key);
    const out: MenuEntry[] = [{ kind: "item", label: "Show these requests", icon: Telescope, disabled: q ? false : "This row groups several values: there is no single filter for it", onSelect: () => q && onExplore(q) }];
    if (dim === "path") out.push({ kind: "item", label: "Open page", icon: ArrowUpRight, disabled: host ? (c.key.startsWith("/") ? false : "Not a single page") : "The service has no domain", onSelect: () => window.open(`https://${host}${c.key}`, "_blank", "noopener") });
    if (dim === "referrer") out.push({ kind: "item", label: "Open site", icon: ArrowUpRight, disabled: c.key.startsWith("(") ? "Not a site" : false, onSelect: () => window.open(`https://${c.key}`, "_blank", "noopener") });
    if (dim === "ua") {
      out.push({ kind: "separator" });
      out.push({ kind: "item", label: "Exclude this user agent", icon: EyeOff, disabled: ex ? false : "There is no user agent to match", onSelect: () => ex && void onRule("exclude", ex) });
      out.push({ kind: "item", label: "Always count this user agent", icon: Eye, disabled: ex ? false : "There is no user agent to match", onSelect: () => ex && void onRule("alwaysCount", ex) });
    }
    out.push({ kind: "separator" }, { kind: "item", label: DIM_COPY[dim], icon: Copy, onSelect: () => void copy(c.key, title) });
    return out;
  };
  return (
    <section aria-label={title} className="flex flex-col">
      <div className="flex h-7 items-center justify-between border-b border-line px-1 text-2xs text-fg-subtle">
        <span className="font-medium text-fg-muted">{title}</span>
        <span>Requests</span>
      </div>
      {list.length === 0 ? (
        <p className="flex h-8 items-center px-1 text-xs text-fg-subtle">Nothing in this period.</p>
      ) : (
        <div role="table" aria-label={title} className="flex flex-col pt-1">
          <AnimatePresence initial={false}>
            {list.map((c) => (
              <Row key={c.key} label={c.name || c.key} n={c.n} max={max} entries={() => entries(c)} mono={dim === "path" || dim === "ua" || dim === "status"} />
            ))}
          </AnimatePresence>
        </div>
      )}
      {footer && <p className="px-1 pt-1.5 text-2xs text-fg-subtle">{footer}</p>}
    </section>
  );
}

function Row({ label, n, max, entries, mono, dim }: { label: string; n: number; max: number; entries: () => MenuEntry[]; mono?: boolean; dim?: boolean }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const menu = useContextMenu(entries);
  return (
    <motion.div
      role="row"
      layout={reduce ? false : "position"}
      initial={reduce ? false : { opacity: 0 }}
      animate={{ opacity: 1 }}
      exit={{ opacity: 0, transition: { duration: 0.1 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn("group/row relative grid h-7 grid-cols-[minmax(0,1fr)_auto_24px] items-center gap-2 rounded-sm px-1 text-xs", dim && "text-fg-subtle")}
    >
      <motion.span
        aria-hidden
        className="absolute inset-y-0.5 left-0 w-full origin-left rounded-sm bg-accent/10 group-hover/row:bg-accent/15"
        initial={reduce ? false : { scaleX: 0 }}
        animate={{ scaleX: max ? n / max : 0 }}
        transition={spring}
      />
      <span role="cell" title={label} className={cn("relative truncate", mono && "font-mono")}>
        {label}
      </span>
      <span role="cell" className="relative font-mono text-fg-muted tabular">
        {count(n)}
      </span>
      <span role="cell" className="relative flex justify-end opacity-0 transition-opacity group-hover/row:opacity-100 focus-within:opacity-100">
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label="More" size="icon-sm" icon={Ellipsis} />} />
      </span>
    </motion.div>
  );
}

/** What the filters kept out, by preset or rule; "Stop filtering this" stages the change. */
function FilteredTable({ v, cfg, envId, resource, onEdit }: { v: AnalyticsView; cfg: AnalyticsConfig; envId: string; resource: Resource; onEdit: () => void }) {
  const list = v.filtered ?? [];
  const max = list[0]?.n ?? 0;
  const presets = v.status.presets ?? [];
  const stop = async (key: string) => {
    let next: AnalyticsConfig | null = null;
    if (key.startsWith("rule:")) {
      const [kind, ...rest] = key.slice(5).split(":");
      next = { ...cfg, exclude: removeRule(cfg.exclude, { kind: kind as AnalyticsRule["kind"], value: rest.join(":") }) };
    } else if (presets.some((p) => p.id === key)) {
      next = { ...cfg, presets: presets.filter((p) => p.id !== key) };
    }
    if (!next) return;
    if (await stageFilters(envId, resource, next)) toast({ tone: "success", title: "Filter change staged", description: "Those requests count from the moment the change is applied." });
  };
  const entries = (c: AnalyticsCount): MenuEntry[] => [
    { kind: "item", label: "Stop filtering this", icon: ShieldOff, disabled: c.key === "not-allowlisted" || c.key === "(other)" ? "Change the counting mode or the list in Filters" : false, onSelect: () => void stop(c.key) },
    { kind: "item", label: "Edit filters…", icon: Filter, onSelect: onEdit },
    { kind: "separator" },
    { kind: "item", label: "Copy", icon: Copy, onSelect: () => void copy(c.name || c.key, "Filter") },
  ];
  return (
    <section aria-label="Filtered" className="flex flex-col">
      <div className="flex h-7 items-center justify-between border-b border-line px-1 text-2xs text-fg-subtle">
        <span className="font-medium text-fg-muted">Kept out by the filters</span>
        <span className="font-mono tabular">{count(v.totals.filtered)}</span>
      </div>
      {list.length === 0 ? (
        <p className="flex h-8 items-center px-1 text-xs text-fg-subtle">Nothing was filtered in this period.</p>
      ) : (
        <div role="table" aria-label="Filtered" className="flex flex-col pt-1">
          <AnimatePresence initial={false}>
            {list.map((c) => (
              <Row key={c.key} label={c.name || c.key} n={c.n} max={max} entries={() => entries(c)} dim />
            ))}
          </AnimatePresence>
        </div>
      )}
    </section>
  );
}

function Footer({ v }: { v: AnalyticsView }) {
  const s = v.status;
  const parts = [
    v.since ? `Counting since ${new Date(v.since).toLocaleDateString()}` : "Nothing stored yet",
    `kept ${v.retentionDays} days`,
    `updates every ${s.flushEverySeconds} s`,
  ];
  return (
    <div className="flex flex-col gap-0.5 px-1 text-2xs text-fg-subtle">
      <p>{parts.join(" · ")}</p>
      {s.stats.dropped > 0 && <SettingText text={`${count(s.stats.dropped)} access lines arrived faster than they could be counted and were skipped since Kild started. Raise analytics.ingest.buffer if this keeps growing.`} />}
    </div>
  );
}
