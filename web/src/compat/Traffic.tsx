// Traffic through a connection string, apart from the data API's: requests
// and refusals a second, open connections of a store, and the commands or
// actions clients tried that Kild does not have, most tried first.
import { useMemo } from "react";
import type uPlot from "uplot";
import { ago } from "@/lib/format";
import { TimeChart, type ChartSeries } from "@/panel/TimeChart";
import { compact, perSecond } from "@/queues/logic";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Skeleton } from "@/ui/skeleton";
import { notDeployed, useCompatTraffic } from "./api";
import type { CompatKind } from "./logic";

const requests: ChartSeries[] = [
  { label: "Requests", color: "ui.color.requests", fmt: perSecond },
  { label: "Refused", color: "ui.color.crashed", fmt: perSecond },
];
const clients: ChartSeries[] = [{ label: "Clients", color: "ui.color.live", fmt: compact }];

export function CompatTraffic({ kind, id }: { kind: CompatKind; id: string }) {
  const q = useCompatTraffic(id, kind);
  const height = useSetting("ui.queues.chart_height");
  const what = kind === "kv" ? "command" : "action";
  const points = q.data?.points;
  const data = useMemo(() => {
    const l = points ?? [];
    const t = l.map((p) => Date.parse(p.at));
    return { requests: [t, l.map((p) => p.requests), l.map((p) => p.refused)] as uPlot.AlignedData, clients: [t, l.map((p) => p.clients)] as uPlot.AlignedData };
  }, [points]);
  if (q.isPending) return <Skeleton className="h-32 w-full" />;
  if (!q.data)
    return (
      <p className="text-2xs text-pretty text-fg-subtle">
        {notDeployed(q.error) ? "Nothing yet: deploy it first." : "Couldn't load the traffic of the connection string. It is read again by itself; if this stays, reload the page."}
      </p>
    );
  const refused = q.data.refused;
  const sync = kind === "queue" ? `queue-${id}` : `compat-${id}`;
  return (
    <div className="flex flex-col gap-4">
      <TimeChart title={kind === "kv" ? "Commands" : "Requests"} data={data.requests} series={requests} height={height} syncKey={sync} style="line" />
      {kind === "kv" && <TimeChart title="Open connections" data={data.clients} series={clients} height={height} syncKey={sync} style="step" />}
      <div className="flex flex-col gap-1">
        <h4 className="text-2xs font-medium text-fg-muted">Tried but not supported</h4>
        {refused.length ? (
          <ul>
            {refused.map((r) => (
              <li key={r.name} className="flex h-7 items-center gap-3 border-b border-line/60 text-xs last:border-0">
                <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg" title={r.name}>
                  {r.name}
                </span>
                <span className="font-mono text-2xs text-fg-muted tabular">{compact(r.count)}×</span>
                <span className="w-[8ch] text-right text-2xs text-fg-subtle tabular" title={new Date(r.last).toLocaleString()}>
                  {ago(r.last)}
                </span>
              </li>
            ))}
          </ul>
        ) : (
          <p className="text-2xs text-pretty text-fg-subtle">None. A {what} Kild does not have shows here with how often it was tried; the client gets an error that says what to use instead.</p>
        )}
      </div>
      <p className="text-2xs text-pretty text-fg-subtle">
        <SettingText text="One sample every kv.metrics.interval, the last compat.metrics.points of them, since Kild started. Data API requests are not counted here." />
      </p>
    </div>
  );
}
