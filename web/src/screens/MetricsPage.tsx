// Metrics page (docs/18-ui-design.md "Metrics page"): small multiples of CPU,
// memory and network for every resource in the environment, cursors linked
// across all of them, and a basic log explorer: one service's logs at a time in
// the same LogView as a deployment's (search, levels, time, share).
// shortcut: one service at a time; a merged all-services view needs a cross-resource log query API.
import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, AreaChart, BarChart3, ChartSpline, Cpu, EyeOff, Gpu, LineChart, MemoryStick, Network, RefreshCw, ScrollText, SlidersHorizontal } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useState } from "react";
import type uPlot from "uplot";
import { api } from "@/api/api";
import { useEnvironmentView } from "@/api/queries";
import { chartMention, mentionItem, resourceMention } from "@/assistant/mention-menu";
import { useTopic } from "@/live/LiveProvider";
import { useLogLines } from "@/live/logs";
import { LogView } from "@/logs/LogView";
import { SpinnerScan } from "@/ui/spinners";
import type { Resource } from "@/api/types";
import { whole } from "@/data/ha/parts";
import { gpuCount } from "@/gpu/logic";
import { chartQueries, cpuAndMemory, cpuSeries, gpuSeries, memoryChart, netSeries, RANGES, swaps, useMetricSeries, type Range } from "@/panel/MetricsTab";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { TimeChart, type ChartStyle } from "@/panel/TimeChart";
import { ChartStep } from "@/dashboards/Breakdown";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { openContextMenu } from "@/ui/context-menu";
import { getSetting, useSetting } from "@/settings/store";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { DashboardsList } from "@/dashboards/DashboardsPage";
import { SizingSection } from "@/insight/SizingSection";
import { MetricsTabs } from "./MetricsTabs";
import { Explorer, type ExplorerSearch } from "@/explorer/Explorer";
import { RequestCharts } from "@/explorer/RequestCharts";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { inOrder } from "@/ui/in-order";
import type { MenuEntry } from "@/ui/menu-types";

type Chart = "cpu" | "mem" | "net" | "gpu";
const CHARTS: { id: Chart; label: string; icon: typeof Cpu }[] = [
  { id: "cpu", label: "CPU", icon: Cpu },
  { id: "mem", label: "Memory", icon: MemoryStick },
  { id: "net", label: "Network", icon: Network },
];
/** A service with a GPU has one more. */
const chartsOf = (r: Resource) => (gpuCount(r.config) ? [...CHARTS, { id: "gpu" as const, label: "GPU", icon: Gpu }] : CHARTS);

const STYLES: { id: ChartStyle; label: string; icon: typeof Cpu }[] = [
  { id: "area", label: "Area", icon: AreaChart },
  { id: "line", label: "Line", icon: LineChart },
  { id: "step", label: "Step", icon: ChartStep },
  { id: "bar", label: "Bars", icon: BarChart3 },
];

/** What the page shows, per environment, kept in this browser: hidden services (new ones show), each card's charts and how they are drawn. */
interface Prefs {
  hidden: string[];
  charts: Record<string, Chart[]>;
  style: Record<string, ChartStyle>;
}
const prefsKey = (envId: string) => `kild.metrics.${envId}`;
function readPrefs(envId: string): Prefs {
  try {
    const v = JSON.parse(localStorage.getItem(prefsKey(envId)) ?? "") as Partial<Prefs>;
    return { hidden: v.hidden ?? [], charts: v.charts ?? {}, style: v.style ?? {} };
  } catch {
    return { hidden: [], charts: {}, style: {} };
  }
}
function usePrefs(envId: string) {
  const [prefs, setPrefs] = useState(() => readPrefs(envId));
  const [prefsEnv, setPrefsEnv] = useState(envId);
  if (prefsEnv !== envId) {
    // another environment: reload its prefs during render (react.dev "adjusting state when a prop changes")
    setPrefsEnv(envId);
    setPrefs(readPrefs(envId));
  }
  const update = (f: (p: Prefs) => Prefs) =>
    setPrefs((p) => {
      const next = f(p);
      localStorage.setItem(prefsKey(envId), JSON.stringify(next));
      return next;
    });
  return [prefs, update] as const;
}
const toggle = <T,>(list: T[], v: T) => (list.includes(v) ? list.filter((x) => x !== v) : [...list, v]);

export function MetricsPage({
  projectId,
  envId,
  tab,
  focus,
  onFocused,
  explorer = {},
  onExplorer = () => undefined,
}: {
  projectId: string;
  envId: string;
  tab?: "dashboards";
  /** Right-sizing: the service whose suggestions open first (D214). */
  focus?: string;
  /** The suggestions are in view and the page has settled, or the person scrolled. */
  onFocused?(): void;
  /** The query explorer's query, range and view, from the address. */
  explorer?: ExplorerSearch;
  onExplorer?(patch: ExplorerSearch): void;
}) {
  const showExplorer = useSetting("ui.query.explorer");
  const showRequests = useSetting("ui.query.request_charts");
  const chartHeight = useSetting("ui.metrics.chart_height");
  const { data: view, isPending, error, refetch } = useEnvironmentView(envId);
  const initial = useSetting("ui.metrics.default_range");
  const [range, setRange] = useState<Range>(initial);
  const resources = whole(view?.resources ?? []).filter((r) => r.kind !== "volume");
  const defaultStyle = useSetting("ui.metrics.chart_style");
  const [prefs, setPrefs] = usePrefs(envId);
  const shown = resources.filter((r) => !prefs.hidden.includes(r.id));
  const serviceMenu: MenuEntry[] = [
    { kind: "label", label: "Show on this page" },
    ...resources.map(
      (r): MenuEntry => ({
        kind: "item",
        label: r.name,
        icon: () => <ResourceIcon icon={r.icon} size={14} name={r.name} />,
        checked: !prefs.hidden.includes(r.id),
        onSelect: () => setPrefs((p) => ({ ...p, hidden: toggle(p.hidden, r.id) })),
      }),
    ),
    { kind: "separator" },
    { kind: "item", label: "Show all", disabled: prefs.hidden.length ? false : "All services are shown", onSelect: () => setPrefs((p) => ({ ...p, hidden: [] })) },
  ];

  const [slot, setSlot] = useState<HTMLDivElement | null>(null);
  const queryClient = useQueryClient();
  // Re-reads every chart's history on the page; the live tail keeps streaming meanwhile.
  const refresh = () => queryClient.refetchQueries({ queryKey: ["metrics"], type: "active" });

  return (
    <div ref={inOrder} className="flex h-full flex-col gap-5 overflow-y-auto px-2 pt-5 pb-16">
      <header className="flex items-center justify-between gap-4">
        <h1 className="font-display text-2xl font-semibold">Metrics</h1>
        {/* The tab switch sits at the far right so it stays put while the controls beside it change per tab. */}
        <div className="flex flex-1 items-center justify-end gap-2">
          {tab === "dashboards" ? (
            <div ref={setSlot} className="flex items-center gap-2" />
          ) : (
            <>
              {shown.length > 0 && <IconButton label="Refresh charts" size="icon-sm" icon={RefreshCw} onClick={refresh} />}
              {resources.length > 0 && (
                <DropdownMenu
                  align="end"
                  entries={serviceMenu}
                  trigger={
                    <Button size="sm" variant="secondary" icon={SlidersHorizontal}>
                      Services
                    </Button>
                  }
                />
              )}
              <Segmented size="sm" aria-label="Range" value={range} onChange={setRange} items={RANGES.map((r) => ({ value: r, label: r }))} />
            </>
          )}
          <MetricsTabs projectId={projectId} envId={envId} value={tab === "dashboards" ? "dashboards" : "services"} />
        </div>
      </header>
      {tab !== "dashboards" && showExplorer && <Explorer projectId={projectId} envId={envId} resources={resources} search={explorer} onSearch={onExplorer} />}
      {tab !== "dashboards" && showRequests && (
        <section className="flex flex-col gap-3" aria-label="Requests">
          <h2 className="font-display text-[15px] font-semibold text-fg-muted">Requests</h2>
          <RequestCharts
            projectId={projectId}
            envId={envId}
            range={range}
            height={chartHeight}
            onOpen={(q) => {
              onExplorer({ q, viz: undefined, from: undefined, to: undefined });
              document.querySelector('[aria-label="Query explorer"]')?.scrollIntoView({ behavior: "smooth", block: "start" });
            }}
          />
        </section>
      )}
      {tab === "dashboards" ? (
        <DashboardsList projectId={projectId} embedded actionsSlot={slot} />
      ) : isPending ? (
        <div className="grid grid-cols-1 gap-3 xl:grid-cols-2">
          {[0, 1].map((i) => (
            <Skeleton key={i} className="h-[180px] rounded-lg" />
          ))}
        </div>
      ) : !view ? (
        <EmptyState icon={AlertTriangle} title="Couldn't load this environment" body={error?.message} action={<Button size="sm" onClick={() => refetch()}>Try again</Button>} />
      ) : resources.length === 0 ? (
        <EmptyState icon={ChartSpline} title="No services yet" body="Charts appear here once something runs in this environment." />
      ) : shown.length === 0 ? (
        <EmptyState
          icon={EyeOff}
          title="Every service is hidden"
          body="Pick the services to chart from the Services menu."
          action={
            <Button size="sm" variant="primary" onClick={() => setPrefs((p) => ({ ...p, hidden: [] }))}>
              Show all
            </Button>
          }
        />
      ) : (
        <div className="grid grid-flow-dense grid-cols-1 gap-3 xl:grid-cols-2">
          {shown.map((r) => (
            <ResourceCharts
              key={r.id}
              projectId={projectId}
              r={r}
              range={range}
              envId={envId}
              charts={prefs.charts[r.id] ?? chartsOf(r).map((c) => c.id)}
              onCharts={(c) => setPrefs((p) => ({ ...p, charts: { ...p.charts, [r.id]: c } }))}
              style={prefs.style[r.id] ?? defaultStyle}
              onStyle={(st) => setPrefs((p) => ({ ...p, style: { ...p.style, [r.id]: st } }))}
              onExplore={
                showExplorer
                  ? () => {
                      onExplorer({ q: cpuAndMemory(r.name), range, viz: undefined, from: undefined, to: undefined });
                      document.querySelector('[aria-label="Query explorer"]')?.scrollIntoView({ behavior: "smooth", block: "start" });
                    }
                  : undefined
              }
              onHide={() => setPrefs((p) => ({ ...p, hidden: [...p.hidden, r.id] }))}
            />
          ))}
        </div>
      )}
      {/* With the charts above them: earlier they would say "No logs yet" and then jump down. */}
      {tab !== "dashboards" && !isPending && <LogExplorer resources={resources} />}
      {tab !== "dashboards" && !isPending && <SizingSection envId={envId} focus={focus} onFocused={onFocused} />}
    </div>
  );
}

function ResourceCharts({
  projectId,
  r,
  range,
  envId,
  charts,
  onCharts,
  style,
  onStyle,
  onExplore,
  onHide,
}: {
  projectId: string;
  r: Resource;
  range: Range;
  envId: string;
  charts: Chart[];
  onCharts(c: Chart[]): void;
  style: ChartStyle;
  onStyle(s: ChartStyle): void;
  /** Opens the service's CPU and memory in the query explorer. */
  onExplore?(): void;
  onHide(): void;
}) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const height = useSetting("ui.metrics.page_chart_height");
  const { series } = useMetricSeries(r.id, range);
  const key = `page-${envId}`;
  const mine = chartsOf(r);
  const chosen = mine.filter((c) => charts.includes(c.id));
  const on = chosen.length ? chosen : mine; // only GPU was chosen, and it has none any more
  const shown = on.map((c) => c.id);
  // Three fit beside each other. Four take the whole width, and two rows where that is narrow.
  const wide = on.length > 3;
  const grid = cn("grid gap-3", wide && "grid-cols-2 xl:grid-cols-4");
  const cols = wide ? undefined : { gridTemplateColumns: `repeat(${Math.max(on.length, 1)}, minmax(0, 1fr))` };
  const own: MenuEntry[] = [
    ...(onExplore ? [{ kind: "item" as const, label: "CPU and memory in one graph", icon: ChartSpline, onSelect: onExplore }, { kind: "separator" as const }] : []),
    { kind: "label", label: "Charts" },
    ...mine.map(
      (c): MenuEntry => ({
        kind: "item",
        label: c.label,
        icon: c.icon,
        checked: shown.includes(c.id),
        // an empty card says nothing: keep one chart
        disabled: on.length === 1 && shown.includes(c.id) ? "A card shows at least one chart" : false,
        onSelect: () => onCharts(mine.map((x) => x.id).filter((id) => toggle(shown, c.id).includes(id))),
      }),
    ),
    { kind: "separator" },
    { kind: "label", label: "Draw as" },
    ...STYLES.map((st): MenuEntry => ({ kind: "item", label: st.label, icon: st.icon, checked: style === st.id, onSelect: () => onStyle(st.id) })),
    { kind: "separator" },
    { kind: "item", label: "Hide from this page", icon: EyeOff, onSelect: onHide },
  ];
  const menu = () => [mentionItem(resourceMention(envId, r.id, r.name)), ...own];
  const chart = (title: string, q: string) => () => [mentionItem(chartMention(`${title} of ${r.name}`, q, { projectId, environmentId: envId, resourceId: r.id, range })), ...own];
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every entry is also in the card's menu button
    <article onContextMenu={(e) => openContextMenu(e, menu)} className={cn("flex flex-col gap-3 rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]", wide && "xl:col-span-2")}>
      <header className="flex items-center gap-2">
        <h2 className="flex min-w-0 flex-1 items-center gap-2 font-display text-[15px] font-semibold">
          <ResourceIcon icon={r.icon} size={18} name={r.name} />
          <span className="truncate">{r.name}</span>
        </h2>
        {onExplore && <IconButton label="CPU and memory in one graph" size="icon-sm" icon={ChartSpline} onClick={onExplore} />}
        <DropdownMenu
          align="end"
          entries={menu}
          trigger={<Button size="icon-sm" variant="ghost" icon={SlidersHorizontal} aria-label={`Charts for ${r.name}`} title="Choose charts" />}
        />
      </header>
      {series ? (
        // keyed by style: a new style settles in with a spring; the card keeps its height
        <motion.div key={style} initial={reduce ? false : { opacity: 0, scale: 0.985 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className={grid} style={cols}>
          {shown.includes("cpu") && <TimeChart title="CPU" data={[series.t, series.cpu] as uPlot.AlignedData} series={cpuSeries} height={height} syncKey={key} compact style={style} menu={chart("CPU", chartQueries(r.id).cpu)} />}
          {shown.includes("mem") && <TimeChart title="Memory" {...memoryChart(series)} height={height} syncKey={key} compact style={style} menu={chart("Memory", swaps(series) ? chartQueries(r.id).memoryAndSwap : chartQueries(r.id).memory)} />}
          {shown.includes("net") && <TimeChart title="Network" data={[series.t, series.rx, series.tx] as uPlot.AlignedData} series={netSeries} height={height} syncKey={key} compact style={style} menu={chart("Network", chartQueries(r.id).network)} />}
          {shown.includes("gpu") && <TimeChart title="GPU" data={[series.t, series.gpu ?? series.t.map(() => 0)] as uPlot.AlignedData} series={gpuSeries} height={height} syncKey={key} compact style={style} menu={chart("GPU", chartQueries(r.id).gpu)} />}
        </motion.div>
      ) : (
        <div className={grid} style={{ ...cols, gridAutoRows: height + 24 }}>
          {on.map((c) => (
            <Skeleton key={c.id} className="h-full rounded-md" />
          ))}
        </div>
      )}
    </article>
  );
}

function LogExplorer({ resources }: { resources: Resource[] }) {
  const height = useSetting("ui.metrics.log_height");
  const [picked, setPicked] = useState<string | null>(null);
  const r = resources.find((x) => x.id === picked) ?? resources[0];
  return (
    <section className="flex flex-col gap-3">
      <header className="flex items-center justify-between gap-3">
        <h2 className="flex items-center gap-2 font-display text-[15px] font-semibold">
          <ScrollText size={16} className="text-fg-muted" aria-hidden />
          Logs
        </h2>
        {r && (
          <Select
            aria-label="Service"
            className="w-56"
            value={r.id}
            onChange={setPicked}
            items={resources.map((x) => ({ value: x.id, label: x.name, icon: <ResourceIcon icon={x.icon} size={14} name={x.name} /> }))}
          />
        )}
      </header>
      <div style={{ minHeight: height }}>
        {r ? (
          <ServiceLogs key={r.id} r={r} />
        ) : (
          <EmptyState icon={ScrollText} title="No logs yet" body="Logs show up here once a service runs." />
        )}
      </div>
    </section>
  );
}

function ServiceLogs({ r }: { r: Resource }) {
  useTopic(`resource.${r.id}.logs`);
  const { lines } = useLogLines(r.id);
  const [waited, setWaited] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setWaited(true), getSetting("ui.live.pill_delay"));
    return () => clearTimeout(t);
  }, []);
  return (
    <LogView
      viewKey={`metrics:${r.id}`}
      lines={lines}
      resourceId={r.id}
      name={`${r.name} logs`}
      loadOlder={(beforeSeq, q) => api.logs(r.id, { ...q, beforeSeq })}
      className="h-full"
      empty={
        <div className="flex flex-col items-center gap-2 text-xs text-fg-subtle">
          {!waited && <SpinnerScan size={20} className="text-fg-muted" />}
          {waited ? `No logs from ${r.name} yet. New lines show up here as it writes them.` : `Fetching ${r.name}'s logs…`}
        </div>
      }
    />
  );
}
