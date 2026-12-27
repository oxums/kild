// How often one error occurred, with a mark where each deployment was made: the
// question it answers is "which deployment started this, and which ended it".
// One series, so one colour and no legend; what is pointed at is said in the
// line above, which is always there. Marks for deploys follow Grafana's
// annotations (https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/annotate-visualizations/).
import { Rocket } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { barsOf, full, marksOf, shaOf, since, times } from "./logic";
import type { IssueChart, IssueDeployment } from "./types";

const H = 72;
const BARS = 56;
const day = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const hour = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

export function Chart({ chart, deployments }: { chart: IssueChart; deployments: IssueDeployment[] }) {
  const [said, setSaid] = useState<string | null>(null);
  const bars = barsOf(chart, BARS);
  if (!bars.length) return null;
  const from = bars[0]!.from;
  const until = bars.at(-1)!.until;
  const max = Math.max(1, ...bars.map((b) => b.count));
  const sum = bars.reduce((n, b) => n + b.count, 0);
  const marks = marksOf(deployments, from, until);
  const total = `${sum ? times(sum) : "Not once"} in ${since(new Date(from).toISOString(), until)}`;
  return (
    <section aria-label="Over time" className="flex flex-col gap-1.5">
      <div className="flex h-5 items-baseline gap-3">
        <h3 className="shrink-0 text-xs font-medium text-fg-muted">Over time</h3>
        <p className="tabular min-w-0 flex-1 truncate text-right text-2xs text-fg-subtle">{said ?? total}</p>
      </div>
      <div onPointerLeave={() => setSaid(null)}>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a chart of bars, read as one sentence */}
        <div role="img" aria-label={`${total}, at most ${full(max)} at once`} className="flex items-end border-b border-line" style={{ height: H }}>
          {bars.map((b) => (
            <span key={b.from} className="group flex h-full min-w-0 flex-1 items-end px-px" onPointerEnter={() => setSaid(`${hour.format(b.from)} to ${hour.format(b.until)}: ${b.count ? times(b.count) : "none"}`)}>
              <span className={cn("block w-full rounded-t-[2px] transition-opacity duration-[calc(120ms*var(--k-dur,1))] group-hover:opacity-70", b.count ? "bg-accent" : "")} style={{ height: b.count ? Math.max(2, (b.count / max) * (H - 4)) : 0 }} />
            </span>
          ))}
        </div>
        {/* Below the axis, so a mark never covers a bar. */}
        <div className="relative h-5">
          {marks.map(({ d, at }) => {
            const words = `Deployed ${shaOf(d)}, ${hour.format(Date.parse(d.createdAt))}${d.count ? `: ${times(d.count)} in it` : ": not in it"}`;
            return (
              <span
                key={d.id}
                // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon with its words
                role="img"
                aria-label={words}
                onPointerEnter={() => setSaid(words)}
                className={cn("absolute top-0 grid h-5 w-4 -translate-x-1/2 place-items-center transition-[scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:scale-125", d.count ? "text-fg" : "text-fg-subtle")}
                style={{ left: `clamp(8px, ${at * 100}%, calc(100% - 8px))` }}
              >
                <span aria-hidden className="absolute -top-1 h-1.5 w-px bg-current" />
                <Rocket size={11} aria-hidden />
              </span>
            );
          })}
        </div>
        <div className="flex justify-between text-2xs text-fg-subtle">
          <span>{day.format(from)}</span>
          <span>Now</span>
        </div>
      </div>
    </section>
  );
}
