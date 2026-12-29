// Metrics: the last samples (GET /metrics, one every queue.metrics.interval)
// plus each live queue.stats sample as it arrives. Three charts with one axis
// each (never two scales on one chart): depth stacked ready / in flight / dead
// with ready at the bottom (the stacked-area rule: stack only when the total
// matters, most important series on the baseline), the oldest waiting
// message's age (the backlog signal SQS and Pub/Sub alert on), and publish,
// ack and fail rates. Queue states wear the app's state colours: waiting
// grey, in progress purple, failed red.
import { useMemo, type ReactNode } from "react";
import type uPlot from "uplot";
import { getAppContext } from "@/app/context";
import { chartMention, mentionItem } from "@/assistant/mention-menu";
import { useCompat } from "@/compat/api";
import { CompatTraffic } from "@/compat/Traffic";
import { bytes } from "@/lib/format";
import { cn } from "@/lib/cn";
import { TimeChart, type ChartSeries } from "@/panel/TimeChart";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Skeleton } from "@/ui/skeleton";
import { ageShort, compact, perSecond } from "./logic";
import { Tick } from "./parts";
import { useQueue, useQueueMetrics } from "./queries";

const depth: ChartSeries[] = [
  { label: "Ready", color: "ui.color.queued", fmt: compact },
  { label: "In flight", color: "ui.color.building", fmt: compact },
  { label: "Dead", color: "ui.color.crashed", fmt: compact },
];
const age: ChartSeries[] = [{ label: "Oldest", color: "ui.color.queued", fmt: (v) => ageShort(v) }];
const rates: ChartSeries[] = [
  { label: "Published", color: "ui.color.requests", fmt: perSecond },
  { label: "Acked", color: "ui.color.live", fmt: perSecond },
  { label: "Failed", color: "ui.color.crashed", fmt: perSecond },
];

function Stat({ label, value, tone, hint }: { label: string; value: string; tone?: "warn" | "danger"; hint?: ReactNode }) {
  return (
    <div className="rounded-lg bg-surface px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="text-2xs text-fg-subtle">{label}</div>
      <Tick value={value} className={cn("mt-0.5 font-mono text-[15px]", tone === "warn" ? "text-warning" : tone === "danger" ? "text-danger" : "text-fg")} />
      <div className="h-4 truncate text-2xs text-fg-subtle">{hint}</div>
    </div>
  );
}

export function QueueMetricsTab({ envId, queueId }: { envId: string; queueId: string }) {
  const sqs = !!useCompat(envId, queueId).data?.enabled;
  const v = useQueue(queueId).data;
  const m = useQueueMetrics(queueId);
  const height = useSetting("ui.queues.chart_height");
  const warnAfter = useSetting("ui.queues.age_warn");
  const data = useMemo(() => {
    const l = m.data ?? [];
    const t = l.map((s) => Date.parse(s.at));
    return {
      depth: [t, l.map((s) => s.ready), l.map((s) => s.inflight), l.map((s) => s.dead)] as uPlot.AlignedData,
      age: [t, l.map((s) => s.oldestAgeMs)] as uPlot.AlignedData,
      rates: [t, l.map((s) => s.published), l.map((s) => s.acked), l.map((s) => s.failed)] as uPlot.AlignedData,
    };
  }, [m.data]);
  const s = v?.stats;
  // No query reads these: the assistant asks the queue itself.
  const menu = (title: string) => () => [mentionItem(chartMention(`${title} of ${v?.name ?? "the queue"}`, "", { projectId: getAppContext().projectId, environmentId: envId, resourceId: queueId }))];
  const old = !!s && s.ready > 0 && warnAfter > 0 && s.oldestAgeMs > warnAfter;

  return (
    <div className="flex flex-col gap-4">
      <div className="grid grid-cols-3 gap-2">
        <Stat label="Ready" value={s ? compact(s.ready) : "–"} hint={s?.delayed ? `+${compact(s.delayed)} delayed` : undefined} />
        <Stat label="In flight" value={s ? compact(s.inflight) : "–"} />
        <Stat label="Dead" value={s ? compact(s.dead) : "–"} tone={s?.dead ? "danger" : undefined} />
        <Stat label="Oldest waiting" value={s ? (s.ready ? ageShort(s.oldestAgeMs) : "none") : "–"} tone={old ? "warn" : undefined} hint={old ? "Is anything consuming?" : undefined} />
        <Stat label="Throughput" value={s ? perSecond(s.acked) : "–"} hint={s ? `${perSecond(s.published)} in` : undefined} />
        <Stat label="Stored" value={s ? bytes(s.sizeBytes, 1) : "–"} hint={v ? `${compact(v.total)} messages` : undefined} />
      </div>
      {m.isPending ? (
        <div className="flex flex-col gap-4" aria-busy aria-label="Loading metrics">
          {[0, 1, 2].map((i) => (
            <div key={i} style={{ height: height + 24 }}>
              <Skeleton className="size-full" />
            </div>
          ))}
        </div>
      ) : (
        <>
          <TimeChart title="Depth" data={data.depth} series={depth} height={height} syncKey={`queue-${queueId}`} stacked menu={menu("Depth")} />
          <TimeChart title="Oldest waiting message" data={data.age} series={age} height={height} syncKey={`queue-${queueId}`} style="line" menu={menu("Oldest waiting message")} />
          <TimeChart title="Rates" data={data.rates} series={rates} height={height} syncKey={`queue-${queueId}`} style="line" menu={menu("Rates")} />
          <p className="text-2xs text-fg-subtle">
            <SettingText text="One sample every queue.metrics.interval, the last queue.metrics.points of them; new ones arrive live." />
          </p>
        </>
      )}
      {sqs && (
        <section className="flex flex-col gap-3 border-t border-line pt-4">
          <h3 className="text-xs font-medium text-fg-muted">Connection string (SQS clients)</h3>
          <CompatTraffic kind="queue" id={queueId} />
        </section>
      )}
    </div>
  );
}
