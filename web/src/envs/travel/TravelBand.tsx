// The past of an environment as a band: a dot per point in time (a ring per
// backup, where that is all there is), solid where an archive has every second,
// dotted where only the points can be gone back to,
// and above it what happened. Built on proven parts: Apple's Time Machine
// (support.apple.com/guide/mac-help/mh15136/mac), snapping while scrubbing with
// a key that turns it off (Blender's timeline), semantic zoom instead of
// non-linear time, which hurts reading (eprints.soton.ac.uk/264548), and the W3C
// slider pattern. Dragging has its equal without it (WCAG 2.5.7): the typed
// time, the chips, the keys and the list of points.
import { Camera, CalendarClock, TriangleAlert } from "lucide-react";
import { motion } from "motion/react";
import { useId, useState, type ReactNode } from "react";
import { instantsOf, shortStamp, stamp, toWall } from "@/backups/pitr/time";
import { Track, type Mark, type View } from "@/backups/pitr/Track";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import type { Point, State } from "./api";
import { backupTimes, donePoints, firstOf, groups, keyMove, lacks, lastOf, names, picksOf, pointName, restAt, scheduleText, spansOf, withData, type Happened, type Reach } from "./logic";
import { takePoint } from "./ops";
import { useServerTime } from "./queries";
import { Why } from "./PlanView";

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const dotted = "radial-gradient(circle, var(--color-fg-faint) 1px, transparent 1.2px)";

export function TravelBand({
  envId,
  made,
  state,
  past,
  unread,
  at,
  noTake,
  onPick,
  onQuestion,
  onOpen,
  onSchedule,
  menu,
  cover,
}: {
  envId: string;
  /** When the environment was made. */
  made: number | null;
  state: State | undefined;
  past: Happened[];
  /** Why the deployments are not in it. */
  unread: string;
  at: number | null;
  /** Why no point can be taken now. */
  noTake: string | false;
  onPick(m: { at: number; point?: string }): void;
  /** A typed time that exists twice, or never. */
  onQuestion(wall: string): void;
  onOpen(): void;
  onSchedule(): void;
  menu(at: number | null, point: Point | undefined): MenuEntry[];
  /** Instead of the band: it loads, there is nothing yet, or it can't be had. */
  cover?: ReactNode;
}) {
  const ids = useId();
  const tz = localZone();
  const tick = useServerTime(1000);
  const snap = useSetting("ui.travel.snap");
  const close = useSetting("ui.travel.cluster");
  const chips = useSetting("ui.travel.quick_picks");
  // While dragging, the present stands still under the pointer, and nobody else hears of it.
  const [held, setHeld] = useState<{ now: number; at: number | null } | null>(null);
  const [wall, setWall] = useState<string | null>(null);
  const [fits, setFits] = useState<string | null>(null);
  const now = held?.now ?? Math.floor(tick / 1000) * 1000;
  const value = held?.at ?? at;

  // What is covered is not drawn: nothing shines through the words.
  const shown = cover ? undefined : state;
  const points = donePoints(shown);
  const spans = spansOf(shown, made, now);
  const backups = backupTimes(shown);
  const reach: Reach = { spans, points: [...points.map((p) => Date.parse(p.at)), ...backups].sort((a, b) => a - b) };
  const first = firstOf(reach);
  const last = lastOf(reach);
  const pointAt = (t: number) => points.find((p) => Date.parse(p.at) === t);
  const pick = (t: number, dragging = false) => {
    setWall(null);
    if (dragging) return setHeld((h) => ({ now: h?.now ?? now, at: t }));
    onPick({ at: t, point: pointAt(t)?.id });
  };
  const type = (v: string) => {
    const all = instantsOf(v, tz);
    if (all?.length === 1) return pick(all[0]!);
    setWall(v);
    if (all) onQuestion(v);
  };

  // All that can be reached, in steps, so that it doesn't grow with every second.
  const age = first === null ? DAY : Math.max(HOUR, now - first);
  const grain = 2 ** Math.floor(Math.log2(age / 24));
  const zooms = [
    { key: "all", label: "All", ms: Math.ceil((age * 1.04) / grain) * grain },
    ...(age > 10 * DAY ? [{ key: "week", label: "7d", ms: 7 * DAY }] : []),
    ...(age > 1.2 * DAY ? [{ key: "day", label: "24h", ms: DAY }] : []),
    ...(age > 1.2 * HOUR ? [{ key: "hour", label: "1h", ms: HOUR }] : []),
  ];
  // It starts as close as a few points or an archive can be seen, and stays there while time goes on.
  const some = (width: number) => reach.points.filter((t) => now - t < width).length > 2 || spans.some((s) => s.who.length > 0 && now - s.to < width);
  if (shown && !fits) setFits(zooms.findLast((z) => z.ms >= DAY && some(z.ms))?.key ?? "all");
  const total = withData(state).length;
  const span = (who: string[], all: boolean) => (!who.length ? "Nothing in it has data: any moment will do" : `Every second of ${names(who)}${all || who.length === total ? "" : ". The rest as of the point before"}`);

  const marks = (v: View): Mark[] =>
    groups(shown ? past.filter((h) => v.inView(h.at)) : [], (h) => h.at, v.perPx * close).map((g) => ({
      key: g[0]!.key,
      at: g[0]!.at,
      n: g.length > 1 ? g.length : undefined,
      tone: g.some((h) => h.kind === "deploy") ? "deploy" : "change",
      to: g[0]!.before,
      label: g.length > 1 && v.closer ? `${g.length} changes: look closer` : `Just before: ${g[0]!.text}, ${stamp(g[0]!.at, tz, now)}`,
      tip: (
        <span className="flex min-w-0 flex-col">
          {g.slice(0, 3).map((h) => (
            <span key={h.key} className="truncate">
              <span className="text-fg-subtle tabular">{shortStamp(h.at, tz, now)}</span> {h.text}
            </span>
          ))}
          {g.length > 3 && <span className="text-fg-subtle">and {g.length - 3} more</span>}
        </span>
      ),
    }));

  const dots = (v: View) => {
    const all: { key: string; t: number; p?: Point }[] = [...(shown?.points ?? []).filter((p) => p.state !== "deleting").map((p) => ({ key: p.id, t: Date.parse(p.at), p })), ...backups.map((t) => ({ key: `b${t}`, t }))];
    return groups(all.filter((x) => v.inView(x.t)), (x) => x.t, v.perPx * close).map((g) => {
      const [a, b] = [g[0]!.t, g.at(-1)!.t];
      const p = g[0]!.p;
      const what = g.every((x) => x.p) ? "points" : g.some((x) => x.p) ? "points and backups" : "backups";
      // The number sits on the playhead when that is on one of them.
      const x = g.some((d) => d.t === value) ? value! : (a + b) / 2;
      return (
        <motion.div key={g.at(-1)!.key} className={cn("pointer-events-none absolute inset-0", g.length > 1 && "z-20")} initial={false} animate={{ x: `${v.pct(x)}%` }} transition={v.spring}>
          {g.length > 1 ? (
            <Tip content={`${g.length} ${what}, ${shortStamp(a, tz, now)} to ${shortStamp(b, tz, now)}`}>
              <button
                type="button"
                tabIndex={-1}
                aria-label={v.closer ? `${g.length} ${what}: look closer` : `The newest of ${g.length} ${what}`}
                onPointerDown={(e) => e.stopPropagation()}
                onClick={() => (v.closer ? v.closer((a + b) / 2) : pick(b))}
                className="group pointer-events-auto absolute top-0 left-0 grid h-8 min-w-6 -translate-x-1/2 place-items-center"
              >
                <span className="grid h-4 min-w-4 place-items-center rounded-full bg-fg px-1 text-[10px] leading-none font-semibold text-bg tabular transition-[scale] duration-150 ease-out group-hover:scale-110 group-active:scale-95">{g.length}</span>
              </button>
            </Tip>
          ) : !p ? (
            <Tip content={`Backup · ${shortStamp(a, tz, now)}`}>
              <span data-backup className="pointer-events-auto absolute top-0 left-0 grid h-8 w-3 -translate-x-1/2 place-items-center">
                <span className={cn("size-2 rounded-full shadow-[inset_0_0_0_1.5px_var(--color-fg-subtle)] transition-[scale] duration-200 ease-[cubic-bezier(0.34,1.5,0.64,1)]", a === value && "scale-140")} />
              </span>
            </Tip>
          ) : (
            <Tip content={p.state === "taking" ? "Being taken" : [pointName(p), shortStamp(a, tz, now), lacks(p)].filter(Boolean).join(" · ")}>
              <span data-point={p.id} className="pointer-events-auto absolute top-0 left-0 grid h-8 w-3 -translate-x-1/2 place-items-center">
                <span
                  className={cn(
                    "relative size-2 rounded-full transition-[scale] duration-200 ease-[cubic-bezier(0.34,1.5,0.64,1)]",
                    p.missed.length || p.wide ? "shadow-[inset_0_0_0_1.5px_var(--color-warning)]" : "bg-fg",
                    p.kept && "outline-[1.5px] outline-offset-[1.5px] outline-accent",
                    a === value && "scale-140",
                  )}
                >
                  {p.state === "taking" && <span className="absolute inset-0 rounded-full bg-fg opacity-60 motion-safe:animate-ping" />}
                </span>
              </span>
            </Tip>
          )}
        </motion.div>
      );
    });
  };

  const problem = state?.paused ?? state?.failed;
  return (
    <section aria-label="Points in time" className="rounded-lg bg-surface-2/60 px-3 pt-2.5 pb-3">
      <div className="relative">
        <Track
          zooms={zooms}
          fits={fits ?? "all"}
          blank={!state}
          first={first}
          newest={last}
          now={now}
          tz={tz}
          value={value}
          held={!!held}
          disabled={!!cover || first === null}
          onHold={(on) => setHeld(on ? { now, at } : null)}
          onPick={pick}
          onEnter={onOpen}
          menu={(t) => menu(t, t === null ? undefined : pointAt(t))}
          rest={(t, o) => restAt(Math.min(t, now), reach, snap * o.perPx, { free: o.free, dragging: o.live })}
          move={(key, shift, t) => keyMove(key, shift, t, reach)}
          label="Moment to go back to"
          valueText={() => (value === null ? "No moment chosen" : [stamp(value, tz, now), pointAt(value) && pointName(pointAt(value)!)].filter(Boolean).join(", "))}
          head={
            <div className="flex min-w-0 flex-1 items-center gap-1.5">
              <Tip content={problem ? problem.what : "When points are taken, and how long they stay"}>
                <Button size="xs" variant="ghost" onClick={onSchedule} disabled={!state} className="-ml-2 min-w-0 shrink [&>span]:min-w-0">
                  {problem ? <TriangleAlert className="text-warning" aria-label="Needs you" /> : <CalendarClock aria-hidden />}
                  <span className="truncate">{state ? scheduleText(state.schedule.schedule) : "Schedule"}</span>
                </Button>
              </Tip>
              <span className="min-w-0 flex-1 truncate text-2xs text-fg-subtle tabular max-sm:hidden">{state && state.usedBytes > 0 && bytes(state.usedBytes)}</span>
              <span className="flex-1 sm:hidden" />
              <Why no={noTake}>
                <IconButton label="Take a point now" size="icon-sm" icon={Camera} disabled={!state || !!noTake} onClick={() => takePoint(envId)} />
              </Why>
            </div>
          }
          marks={marks}
          layers={(v) => (
            <>
              {!spans.some((s) => s.all) && reach.points.length > 0 && (
                <motion.div className="absolute inset-0 bg-[length:8px_4px] bg-[position:0_50%] bg-repeat-x" style={{ backgroundImage: dotted }} initial={false} animate={{ clipPath: v.clip(reach.points[0]!, now) }} transition={v.spring} />
              )}
              {spans.map((s) => (
                <Tip key={s.from} content={span(s.who, s.all)}>
                  <motion.div data-span={s.all ? "all" : "some"} className={cn("absolute inset-0", s.all ? "bg-live/40" : "bg-live/18")} initial={false} animate={{ clipPath: v.clip(s.from, s.to) }} transition={v.spring} />
                </Tip>
              ))}
            </>
          )}
          over={dots}
        />
        {cover && <div className="absolute inset-x-0 top-12 z-30 grid h-8 place-items-center rounded-md">{cover}</div>}
      </div>
      <div className="mt-2 flex items-center gap-1.5 max-sm:flex-col-reverse max-sm:items-stretch max-sm:gap-2">
        {/* Fades at both ends, in the padding while nothing is scrolled, which also leaves room for the focus ring. */}
        <fieldset
          className="-my-1 -ml-3 flex h-8 min-w-0 flex-1 scroll-pr-6 scroll-pl-3 gap-1.5 overflow-x-auto overflow-y-hidden py-1 pr-6 pl-3 [mask-image:linear-gradient(to_right,transparent,#000_12px,#000_calc(100%-24px),transparent)] [scrollbar-width:none]"
          aria-label="Quick picks"
        >
          {picksOf(chips, reach, past, now, unread).map((p, i) => (
            <span key={p.label} className="shrink-0">
              <Tip content={p.why ?? stamp(p.t!, tz, now)}>
                <button
                  type="button"
                  aria-disabled={!!p.why || !!cover || undefined}
                  aria-describedby={p.why && `${ids}-${i}`}
                  onClick={() => !p.why && !cover && pick(p.t!)}
                  className="k-ring h-6 rounded-full bg-tint/[0.05] px-2.5 text-xs text-fg-muted transition-[background-color,color,scale] duration-150 ease-out not-aria-disabled:hover:bg-tint/[0.09] not-aria-disabled:hover:text-fg not-aria-disabled:active:scale-[0.96] aria-disabled:cursor-not-allowed aria-disabled:opacity-45"
                >
                  {p.label}
                </button>
              </Tip>
              {p.why && (
                <span id={`${ids}-${i}`} hidden>
                  {p.why}
                </span>
              )}
            </span>
          ))}
        </fieldset>
        <Input
          type="datetime-local"
          step={1}
          aria-label={`Moment to go back to, in ${tz}`}
          title={`Date and time in ${tz}, to the second`}
          disabled={!!cover}
          value={wall ?? (value === null ? "" : toWall(value, tz))}
          onChange={(e) => type(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && onOpen()}
          mono
          className="h-7 w-52 shrink-0 max-sm:w-full"
        />
      </div>
    </section>
  );
}
