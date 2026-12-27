// The graphs of one query under each other (D392): one time axis (plots start
// and end at the same x), one cursor across all, the time under it once at
// the top, and the clock times once at the bottom. Each graph keeps its own
// unit and scale. A graph that could not be read says why in its place.
// With the view "indexed" the lines of all of them are one chart from 100.
import { CircleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type MouseEvent, type ReactNode } from "react";
import { AxisGroup } from "@/dashboards/axisGroup";
import { colorCount } from "@/dashboards/logic";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { useObsSetting } from "@/traces/settings";
import { Button } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { problemText, type Diagnostic, type QueryResult, type ResultGraph } from "./api";
import { follow, graphsOf, isJoined, joined, timeSpan, titleOf, vizList } from "./graphs";
import type { LineKey } from "./heat";
import { readCompare } from "./lang";
import { colorOrder, ResultView, type Viz } from "./ResultView";

let serial = 0;

export function Graphs({
  r,
  viz,
  lines,
  names,
  syncKey,
  size,
  pending = 0,
  onZoom,
  onFix,
  trail,
  onContextMenu,
}: {
  r: QueryResult;
  /** The view of each graph (vizList), or one for all. */
  viz: string | undefined;
  lines: LineKey[];
  names: Record<string, string>;
  syncKey?: string;
  /** px. each: every graph is this tall. least: they share the parent's height, and it scrolls once each would get less. */
  size: { each: number } | { least: number };
  /** Graphs that were asked for and are not in this answer yet. */
  pending?: number;
  onZoom?(from: number, to: number): void;
  /** Runs a query a problem's fix offers. */
  onFix?(q: string): void;
  /** A graph's buttons, at the end of its top row; -1 is the joined one. */
  trail?(i: number): ReactNode;
  onContextMenu?(e: MouseEvent, i: number): void;
}) {
  const [axes] = useState(() => new AxisGroup());
  const synced = useSetting("ui.metrics.cursor_sync");
  const palette = useObsSetting("ui.dashboards.palette");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const all = graphsOf(r);
  // one graph without a name is what it always was: no title, no menu of its own
  const lone = all.length === 1 && !pending && !all[0]!.name && !!all[0]!.result && !all[0]!.errors.length;
  // each graph keeps its chart while it moves, is compared, or its text is edited in place
  const texts = all.map((g) => readCompare(g.query).bare.trim());
  const [slots, setSlots] = useState(() => texts.map((text) => ({ text, id: ++serial })));
  if (slots.length !== texts.length || slots.some((s, i) => s.text !== texts[i])) {
    const from = follow(slots.map((s) => s.text), texts);
    setSlots(texts.map((text, i) => ({ text, id: slots[from[i]!]?.id ?? ++serial })));
  }

  const together = isJoined(all, viz);
  const views = vizList(all, viz);
  const one: ResultGraph[] = together ? [{ name: "Every line starts at 100", query: "", parts: [], errors: all.flatMap((g) => (g.result ? g.errors : [])), result: joined(all) }] : [];
  const items: { g: ResultGraph; v: Viz; i: number }[] = [
    ...one.map((g) => ({ g, v: "indexed" as const, i: -1 })),
    ...all.map((g, i) => ({ g, v: views[i]!, i })).filter((x) => !together || x.v !== "indexed" || !x.g.result),
  ];
  const drawn = (v: Viz) => ["line", "bar", "stacked", "step", "indexed"].includes(v);
  const timed = items.filter(({ g, v }) => g.result && (drawn(v) || v === "heatmap"));
  const span = timed.length > 1 || !lone ? timeSpan(timed.map((x) => x.g.result!), timed.some((x) => x.v === "heatmap")) : undefined;
  // one without data draws no times and knows none under the pointer
  const filled = timed.filter((x) => timeSpan([x.g.result!], false));
  const clock = filled.find((x) => x.v !== "heatmap");
  // with more lines than colours each graph starts the palette anew: lines beside each other matter more than those apart
  const order = colorOrder(all.map((g) => g.result?.series ?? []));
  const colorAt = together || order.size > colorCount(palette) ? undefined : order;
  const each = "each" in size ? { height: size.each } : {};
  // one alone takes what there is, however low
  const box = "least" in size ? { flex: items.length + pending > 1 ? `1 0 ${size.least}px` : "1 1 0px", minHeight: 0 } : undefined;

  return (
    <div className={cn("flex flex-col gap-2", "least" in size && "h-full overflow-y-auto")}>
      <AnimatePresence initial={false} mode="popLayout">
        {items.map((x) => {
          const { g, v, i } = x;
          const title = titleOf(g);
          const buttons = lone ? undefined : trail?.(i);
          const lead = lone ? undefined : (
            // a legend beside it needs its half of the row
            <span className={cn("flex min-w-0 items-center gap-1.5", g.result && drawn(v) && "max-w-[45%] shrink-0")}>
              <span className={cn("truncate", g.name ? "text-xs font-medium text-fg-muted" : "font-mono text-2xs text-fg-subtle")} title={title}>
                {title}
              </span>
              {g.result && g.errors.length > 0 && (
                <Tip content={problemText(g.errors[0]!)}>
                  <CircleAlert size={12} className="shrink-0 text-danger" aria-label={problemText(g.errors[0]!)} />
                </Tip>
              )}
            </span>
          );
          return (
            <motion.section
              key={i < 0 ? "joined" : (slots[i]?.id ?? `new ${i}`)}
              aria-label={title}
              layout={reduce ? false : "position"}
              initial={{ opacity: 0, scale: reduce ? 1 : 0.98, ...each }}
              animate={{ opacity: 1, scale: 1, ...each }}
              exit={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
              transition={spring}
              className="min-w-0 shrink-0"
              style={box}
              onContextMenu={onContextMenu && !lone ? (e) => onContextMenu(e, i) : undefined}
            >
              {g.result ? (
                <ResultView
                  r={g.result}
                  viz={v}
                  lines={lines}
                  names={names}
                  syncKey={syncKey}
                  lead={lead}
                  trail={buttons}
                  axes={axes}
                  span={span}
                  clock={!synced || !syncKey || x === clock}
                  ticks={x === filled.at(-1)}
                  onZoom={onZoom}
                  colorAt={colorAt}
                />
              ) : (
                <Failed diags={g.errors} lead={lead} trail={buttons} onFix={onFix} />
              )}
            </motion.section>
          );
        })}
        {Array.from({ length: pending }, (_, k) => (
          <motion.div key={`pending ${k}`} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="shrink-0" style={{ ...box, ...each }}>
            <Skeleton className="h-full w-full rounded-md" />
          </motion.div>
        ))}
      </AnimatePresence>
    </div>
  );
}

/** A graph that could not be read: why and what to do, in its place. */
function Failed({ diags, lead, trail, onFix }: { diags: Diagnostic[]; lead: ReactNode; trail?: ReactNode; onFix?(q: string): void }) {
  return (
    <div className="flex h-full min-h-0 flex-col gap-1">
      <div className={cn("flex min-w-0 shrink-0 items-center gap-3 text-2xs", trail ? "h-6" : "h-4")}>
        {lead}
        <span className="flex-1" />
        {trail}
      </div>
      <div role="alert" className="flex min-h-0 flex-1 flex-col gap-1.5 overflow-y-auto rounded-md bg-surface-2 p-2.5">
        {diags.map((d, k) => (
          <div key={k} className="flex flex-col gap-0.5">
            <p className="text-xs text-pretty text-fg">
              <span className="mr-2 font-mono text-2xs text-danger">{d.code}</span>
              {d.message}
            </p>
            {d.fix && <p className="text-2xs text-pretty text-fg-muted">{d.fix}</p>}
            {onFix && (d.fixes?.length ?? 0) > 0 && (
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
    </div>
  );
}
