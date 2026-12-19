// Metrics tab of a sandbox: live readouts (CPU, memory against its limit,
// network, disk I/O, processes) over the same uPlot charts as a service's
// Metrics tab. History comes from GET /v1/sandboxes/{id}/metrics; new samples
// ride env.<id>.metrics (the collector reports sandboxes like services, every
// telemetry.collect.stats_interval) into metricsStore, nothing polls.
import { useQuery } from "@tanstack/react-query";
import { ChartSpline, Pause, Play, RotateCw } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import type uPlot from "uplot";
import { bytes, cores, rate } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { metricsStore } from "@/live/stores";
import { useTopic } from "@/live/LiveProvider";
import { cpuSeries, memSeries, netSeries } from "@/panel/MetricsTab";
import { TimeChart, type ChartSeries } from "@/panel/TimeChart";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { CommandLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { resumeSandbox } from "./actions";
import { BootLine, BootSpinner } from "./Booting";
import { sandboxesApi, type Sandbox, type SandboxMetricsRange } from "./api";
import { messageParts } from "./logic";
import { append, emptySeries, fromApi, metricsView, share, windowed, type SbSeries } from "./metrics";

const RANGES: SandboxMetricsRange[] = ["1m", "5m", "10m", "30m", "1h"];
const RANGE_MS: Record<SandboxMetricsRange, number> = { "1m": 6e4, "5m": 3e5, "10m": 6e5, "30m": 18e5, "1h": 36e5 };

const diskSeries: ChartSeries[] = [
  { label: "Read", color: "ui.color.disk_read", fmt: rate },
  { label: "Write", color: "ui.color.disk_write", fmt: rate },
];
const pidSeries: ChartSeries[] = [{ label: "Processes", color: "ui.color.cpu", fmt: (v) => String(Math.round(v)) }];

/** History plus the live tail for a running sandbox; the tail belongs to one fetched history. */
function useSandboxSeries(s: Sandbox, range: SandboxMetricsRange, live: boolean) {
  const query = useQuery({ queryKey: ["sandbox-metrics", s.id, range], queryFn: () => sandboxesApi.metrics(s.id, range) });
  useTopic(live ? `env.${s.environmentId}.metrics` : null);
  const base = query.data;
  const [tail, setTail] = useState<{ of?: unknown; s: SbSeries; memLimit: number }>({ s: emptySeries(), memLimit: 0 });
  useEffect(() => {
    if (!live || !base) return;
    return metricsStore.subscribe(s.id, () => {
      const w = metricsStore.get(s.id);
      const i = w.latest();
      if (i < 0) return;
      const x = { t: w.t[i]!, cpu: w.cpu[i]!, mem: w.mem[i]!, rx: w.netIn[i]!, tx: w.netOut[i]!, ioRead: w.ioRead, ioWrite: w.ioWrite, pids: w.pids };
      setTail((prev) => ({ of: base, s: append(prev.of === base ? prev.s : emptySeries(), x), memLimit: w.memLimit }));
    });
  }, [s.id, base, live]);
  const own = tail.of === base ? tail : { s: emptySeries(), memLimit: 0 };
  const series = base ? windowed(fromApi(base), own.s, RANGE_MS[range]) : undefined;
  return { query, series, memLimit: own.memLimit || base?.memLimit || s.memoryBytes, reason: base?.reason, liveNow: own.s.t.length > 0 || !!base?.live };
}

export function SandboxMetrics({ s }: { s: Sandbox }) {
  const view = metricsView(s);
  const [range, setRange] = useState<SandboxMetricsRange>(useSetting("ui.sandboxes.metrics_range"));
  if (view.kind === "booting")
    return (
      <Centered>
        <BootSpinner s={s} size={28} />
        <div className="text-[13px] text-fg-muted">Booting {s.name}…</div>
        <BootLine s={s} />
        <div className="max-w-80 text-2xs text-pretty text-fg-subtle">Metrics start with its first reading once it runs.</div>
      </Centered>
    );
  if (view.kind === "busy")
    return (
      <Centered>
        <SpinnerClassic size={20} className="text-fg-muted" />
        <div className="text-[13px] text-fg-muted">{view.text}</div>
      </Centered>
    );
  if (view.kind === "gone") return <EmptyState icon={ChartSpline} title={view.title} body={view.text} />;
  return <Charts s={s} range={range} onRange={setRange} paused={view.kind === "paused"} />;
}

function Charts({ s, range, onRange, paused }: { s: Sandbox; range: SandboxMetricsRange; onRange(r: SandboxMetricsRange): void; paused: boolean }) {
  const height = useSetting("ui.metrics.chart_height");
  const { query, series, memLimit, reason, liveNow } = useSandboxSeries(s, range, !paused);
  const last = series && series.t.length ? series.t.length - 1 : -1;
  const v = (col: keyof SbSeries) => (last >= 0 && !paused ? series![col][last]! : undefined);
  const sync = `sb-${s.id}`;
  const pids = pidsLabel(s.backend);
  return (
    <div className="flex h-full flex-col gap-4 overflow-y-auto p-4">
      {paused ? (
        <Notice
          icon={<Pause size={14} />}
          action={
            <Button size="sm" icon={Play} onClick={() => resumeSandbox(s).catch(() => {})}>
              Resume
            </Button>
          }
        >
          Paused: nothing runs, so there are no new readings. The history up to the pause is below.
        </Notice>
      ) : (
        !liveNow &&
        reason && (
          <Notice icon={<span className="size-1.5 animate-pulse rounded-full bg-building" />}>
            <Reason text={reason} />
          </Notice>
        )
      )}
      <div className="grid grid-cols-[repeat(auto-fill,minmax(9.5rem,1fr))] gap-2">
        <Tile label="CPU" value={v("cpu") === undefined ? undefined : cores(v("cpu")!)} sub={`of ${s.cpu} vCPU`} bar={share(v("cpu") ?? 0, s.cpu)} color="var(--color-cpu)" />
        <Tile label="Memory" value={v("mem") === undefined ? undefined : bytes(v("mem")!)} sub={`of ${bytes(memLimit)}`} bar={share(v("mem") ?? 0, memLimit)} color="var(--color-ram)" />
        <Tile label="Network" value={v("rx") === undefined ? undefined : `↓ ${rate(v("rx")!)}`} sub={v("tx") === undefined ? "in · out" : `↑ ${rate(v("tx")!)}`} />
        <Tile label="Disk" value={v("ioRead") === undefined ? undefined : `R ${rate(v("ioRead")!)}`} sub={v("ioWrite") === undefined ? "read · write" : `W ${rate(v("ioWrite")!)}`} />
        <Tile label={pids.label} value={v("pids") === undefined ? undefined : String(v("pids"))} sub={pids.sub} title={pids.title} />
      </div>
      <div className="flex items-center justify-between">
        <span className="text-xs text-fg-subtle">Last {range}</span>
        <Segmented size="sm" aria-label="Range" value={range} onChange={onRange} items={RANGES.map((r) => ({ value: r, label: r }))} />
      </div>
      {query.error ? (
        <EmptyState
          icon={ChartSpline}
          title="Couldn't load metrics"
          body={errText(query.error)}
          action={
            <Button size="sm" icon={RotateCw} onClick={() => query.refetch()}>
              Try again
            </Button>
          }
        />
      ) : !series ? (
        [0, 1, 2, 3, 4].map((i) => (
          <div key={i} style={{ height: height + 24 }}>
            <Skeleton className="h-full rounded-md" />
          </div>
        ))
      ) : (
        <>
          <TimeChart title="CPU" data={[series.t, series.cpu] as uPlot.AlignedData} series={cpuSeries} height={height} syncKey={sync} />
          <TimeChart title="Memory" data={[series.t, series.mem] as uPlot.AlignedData} series={memSeries} height={height} syncKey={sync} />
          <TimeChart title="Network" data={[series.t, series.rx, series.tx] as uPlot.AlignedData} series={netSeries} height={height} syncKey={sync} />
          <TimeChart title="Disk I/O" data={[series.t, series.ioRead, series.ioWrite] as uPlot.AlignedData} series={diskSeries} height={height} syncKey={sync} />
          <TimeChart title={pids.label} data={[series.t, series.pids] as uPlot.AlignedData} series={pidSeries} height={height} syncKey={sync} />
        </>
      )}
    </div>
  );
}

/**
 * What the pids count means: on gVisor it is the host threads of the sandbox's
 * own kernel (the Sentry), not the processes inside it (D148).
 */
function pidsLabel(backend: string): { label: string; sub: string; title?: string } {
  // shortcut: guessed from the backend instance id (agent:gvisor, c-gvisor…); use the backend's component once the sandbox view carries it.
  if (/gvisor/i.test(backend))
    return { label: "Threads", sub: "gVisor host threads", title: "On gVisor this counts the host threads of the sandbox's own kernel (the Sentry), not the processes inside the sandbox." };
  return { label: "Processes", sub: "and threads" };
}

/** A reason as prose and the commands it quotes in backticks, each command on its own line with a copy button. */
function Reason({ text }: { text: string }) {
  return (
    <span className="flex flex-col gap-1.5">
      {messageParts(text).map((p, i) =>
        p.command ? (
          <CommandLine key={i} command={p.text} />
        ) : (
          <span key={i} className="select-text">
            <SettingText text={p.text} />
          </span>
        ),
      )}
    </span>
  );
}

/** One live readout: fixed height and tabular digits, so a new reading never moves anything. */
function Tile({ label, value, sub, bar, color, title }: { label: string; value?: string; sub: string; bar?: number; color?: string; title?: string }) {
  const spring = useSpring("snappy");
  return (
    <Tip content={title} disabled={!title}>
      <div className="flex h-[4.25rem] flex-col justify-between rounded-md bg-surface-2 px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
        <span className="flex items-baseline justify-between gap-2 text-2xs text-fg-subtle">
          {label}
          {bar !== undefined && <span className="truncate tabular-nums">{sub}</span>}
        </span>
        <span className="truncate font-mono text-[13px] text-fg tabular-nums">{value ?? "—"}</span>
        {bar !== undefined ? (
          <span className="relative h-1 overflow-hidden rounded-full bg-tint/[0.08]">
            <motion.span className="absolute inset-0 origin-left rounded-full" style={{ background: color }} initial={false} animate={{ scaleX: value === undefined ? 0 : bar }} transition={spring} />
          </span>
        ) : (
          <span className="truncate text-2xs text-fg-subtle tabular-nums">{sub}</span>
        )}
      </div>
    </Tip>
  );
}

function Notice({ icon, children, action }: { icon: ReactNode; children: ReactNode; action?: ReactNode }) {
  return (
    <output className="k-rise flex items-center gap-2.5 rounded-md bg-surface-2 px-3 py-2 text-[12.5px] text-pretty text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-4 shrink-0 place-items-center">{icon}</span>
      <span className="min-w-0 flex-1">{children}</span>
      {action}
    </output>
  );
}

function Centered({ children }: { children: ReactNode }) {
  return (
    <div className="grid h-full place-items-center">
      <div className="flex flex-col items-center gap-3 text-center">{children}</div>
    </div>
  );
}
