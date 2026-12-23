// The recovery band: solid where every second can be restored, hatched where
// the archive has a gap, its right end the present. A slider picks the moment.
// Built on proven parts: Apple's Time Machine (scrub to a time, look, then
// restore), the Supabase, Railway and AWS RDS (UseLatestRestorableTime) point
// in time pickers (earliest and newest moment always in view), Neon's restore
// and time travel assist (look at a copy before switching), the W3C APG slider
// pattern (keys, aria-valuetext) and NN/g on sliders: they are too coarse for
// an exact value, so there is always a typed field beside one (MomentPicker).
import { Slider } from "@base-ui/react/slider";
import { motion } from "motion/react";
import { useRef, useState, type MouseEvent } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Tip } from "@/ui/tooltip";
import type { PitrStatus, PitrTimeline } from "./api";
import { beforeMark, firstOf, gapText, keyMove, lastOf, settle, thin, type Span } from "./logic";
import { lengthText, offsetText, shortStamp, since, stamp } from "./time";

const HOUR = 3_600_000;
const DAY = 24 * HOUR;
type Zoom = "all" | "day" | "hour";
/** More base backups than this in view would run into each other. */
const MAX_TICKS = 60;

const hatch = "repeating-linear-gradient(135deg, color-mix(in oklab, var(--color-warning) 70%, transparent) 0 3px, color-mix(in oklab, var(--color-warning) 14%, transparent) 3px 8px)";

export function Band({
  spans,
  timeline,
  status,
  now,
  tz,
  value,
  held,
  onHold,
  onPick,
  onEnter,
  menu,
}: {
  spans: Span[];
  timeline: PitrTimeline | undefined;
  status: PitrStatus;
  now: number;
  tz: string;
  value: number | null;
  /** While dragging: the caller keeps `now` and `spans` still. */
  held: boolean;
  onHold(v: boolean): void;
  onPick(t: number): void;
  onEnter(): void;
  /** The menu for a moment: the one right-clicked, else the chosen one. */
  menu(t: number | null): MenuEntry[];
}) {
  const snappy = useSpring("snappy");
  const spring = held ? { duration: 0 } : snappy;
  const [chosen, setZoom] = useState<Zoom | null>(null);
  // The middle of the view; null follows the present.
  const [center, setCenter] = useState<number | null>(null);
  const track = useRef<HTMLDivElement>(null);

  const first = firstOf(spans);
  const newest = lastOf(spans);
  // Until one is chosen: the closest that shows the whole archive, so one of a few minutes isn't a sliver.
  const age = first === null ? Infinity : now - first;
  const zoom = chosen ?? (age <= HOUR ? "hour" : age <= DAY && status.windowMs > DAY ? "day" : "all");
  const width = zoom === "hour" ? HOUR : zoom === "day" ? DAY : Math.max(DAY, status.windowMs);
  // The present moves in steps far smaller than a pixel, not on every tick.
  const grain = Math.max(1000, Math.floor(width / 2_000_000) * 1000);
  const end = Math.ceil(now / grain) * grain;
  const view = (c: number | null): [number, number] => {
    const b = c === null ? end : Math.min(end, Math.floor((c + width / 2) / 1000) * 1000);
    return [b - width, b];
  };
  // An archive that ended before the view is shown where it ended.
  const [a, b] = view(center ?? (newest !== null && newest < end - width ? newest : null));
  const pct = (t: number) => Math.min(100, Math.max(0, ((t - a) / width) * 100));
  const inView = (t: number) => t >= a && t <= b;
  const clip = (from: number, to: number) => `inset(0% ${100 - pct(to)}% 0% ${pct(from)}%)`;

  const at = value ?? newest ?? b;
  const pick = (t: number | null) => t !== null && onPick(t);
  // Typed or picked outside the view, or left behind by the present: show it.
  if (value !== null && !held && !inView(value) && center !== value) setCenter(value);

  const setView = (z: Zoom) => {
    setZoom(z);
    setCenter(value);
  };
  // A right-click chooses the moment under the pointer, then opens the menu for it.
  const onContextMenu = (e: MouseEvent) => {
    const r = track.current?.getBoundingClientRect();
    const x = r && e.button === 2 && e.clientY <= r.bottom && e.clientY >= r.top ? (e.clientX - r.left) / r.width : -1;
    const t = x >= 0 && x <= 1 ? settle(Math.round((a + x * width) / 1000) * 1000, spans) : null;
    pick(t);
    openContextMenu(e, () => menu(t ?? value));
  };
  const say = (t: number) => `${stamp(t, tz)} ${offsetText(t, tz)}`;
  const zooms = [{ value: "all" as const, label: lengthText(Math.max(DAY, status.windowMs)).replace(/ days?$/, "d").replace(/ hours$/, "h") }, ...(status.windowMs > DAY ? [{ value: "day" as const, label: "24h" }] : []), { value: "hour" as const, label: "1h" }];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- right-click; the same menu is behind the card's More button and Shift+F10 on the slider
    <div onContextMenu={onContextMenu} className="flex flex-col gap-1">
      <div className="flex h-7 items-center gap-2">
        <LiveEdge status={status} newest={timeline ? newest : undefined} now={now} tz={tz} />
        <Segmented<Zoom> size="sm" aria-label="Zoom" value={zoom} onChange={setView} items={zooms} />
      </div>
      <Slider.Root
        value={Math.min(b, Math.max(a, at))}
        min={a}
        max={b}
        step={1000}
        disabled={!spans.length}
        onValueChange={(v, d) => {
          if (d.reason === "drag" || d.reason === "track-press") {
            onHold(true);
            onPick(v);
          } else pick(settle(v, spans, Math.sign(v - at))); // a screen reader's own steps
        }}
        onValueCommitted={(v, d) => {
          if (d.reason !== "drag" && d.reason !== "track-press") return;
          onHold(false);
          pick(settle(v, spans));
        }}
      >
        <Slider.Control className="relative flex h-12 w-full touch-none items-end select-none">
          {/* Marks: a click goes to one second before what happened. */}
          {timeline?.marks.map((m) => {
            const t = Date.parse(m.at);
            return (
              inView(t) && (
                <motion.div key={`${m.kind}${m.at}`} className="pointer-events-none absolute inset-0 z-20" initial={false} animate={{ x: `${pct(t)}%` }} transition={spring}>
                  <Tip content={`${shortStamp(t, tz, now)}: ${m.text}${m.detail ? ` · ${m.detail}` : ""}`}>
                    <button
                      type="button"
                      tabIndex={-1}
                      aria-label={`Just before: ${m.text}, ${stamp(t, tz)}`}
                      onPointerDown={(e) => e.stopPropagation()}
                      onClick={() => onPick(beforeMark(m.at))}
                      className="group pointer-events-auto absolute top-0 left-0 grid size-3.5 -translate-x-1/2 place-items-center"
                    >
                      <span className={cn("size-1.5 rounded-full transition-[scale] duration-150 ease-out group-hover:scale-150 group-active:scale-125", m.kind === "deployment" ? "bg-accent" : "bg-ram")} />
                    </button>
                  </Tip>
                </motion.div>
              )
            );
          })}
          <Slider.Track ref={track} className="relative h-8 w-full">
            <div className="absolute inset-0 overflow-hidden rounded-md bg-surface-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
              {spans.map((s, i) => (
                <motion.div key={i} data-span className="absolute inset-0 bg-live/45" initial={false} animate={{ clipPath: clip(s.from, s.quiet?.from ?? s.to) }} transition={spring} />
              ))}
              {spans.map((s, i) => s.quiet && <motion.div key={i} className="absolute inset-0 bg-live/18" initial={false} animate={{ clipPath: clip(s.quiet.from, s.to) }} transition={spring} />)}
              {timeline?.gaps.map((g) => (
                <Tip key={g.from} content={gapText(g, tz, now)}>
                  {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a hatched stretch of the band, clipped by a spring; not an image file */}
                  <motion.div data-gap role="img" aria-label={gapText(g, tz, now)} className="absolute inset-0" style={{ backgroundImage: hatch }} initial={false} animate={{ clipPath: clip(Date.parse(g.from), Date.parse(g.to)) }} transition={spring} />
                </Tip>
              ))}
              {thin(timeline?.bases.filter((x) => inView(Date.parse(x.at))) ?? [], MAX_TICKS).map((x) => (
                <motion.div key={x.backupId} className="pointer-events-none absolute inset-0" initial={false} animate={{ x: `${pct(Date.parse(x.at))}%` }} transition={spring}>
                  <Tip content={`Base backup, ${shortStamp(Date.parse(x.at), tz, now)}${x.pinned ? ", pinned" : ""}`}>
                    <span className={cn("pointer-events-auto absolute bottom-0 left-0 h-2.5 w-1 rounded-t-[1px]", x.pinned ? "bg-warning" : "bg-fg/60")} />
                  </Tip>
                </motion.div>
              ))}
            </div>
            {newest !== null && status.state === "protected" && inView(newest) && (
              <motion.span className="pointer-events-none absolute inset-0" aria-hidden initial={false} animate={{ x: `${pct(newest)}%` }} transition={spring}>
                <span className="absolute top-1/2 left-0 size-2 -translate-1/2 rounded-full bg-live">
                  <span className="absolute inset-0 rounded-full bg-live opacity-50 motion-safe:animate-ping" />
                </span>
              </motion.span>
            )}
            <motion.span className="pointer-events-none absolute inset-0 z-10" aria-hidden data-playhead initial={false} animate={{ x: `${pct(at)}%`, opacity: value === null ? 0 : 1 }} transition={spring}>
              <span className={cn("absolute -inset-y-1 left-0 w-0.5 -translate-x-1/2 rounded-full bg-fg shadow-[0_0_0_1px_var(--color-bg)] transition-[scale] duration-150 ease-out", held && "scale-x-150")} />
            </motion.span>
            <Slider.Thumb
              aria-label="Moment to restore to"
              getAriaValueText={() => (value === null ? `No moment chosen. ${newest === null ? "Nothing can be restored yet" : `The newest is ${say(newest)}`}` : say(value))}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  onEnter();
                } else if (e.key === "F10" && e.shiftKey) {
                  e.preventDefault();
                  openContextMenu({ clientX: 0, clientY: 0, currentTarget: e.currentTarget.parentElement }, () => menu(value));
                } else {
                  const t = keyMove(e.key, e.shiftKey, at, spans);
                  if (t === null) return;
                  e.preventDefault(); // also keeps the slider from its own step
                  pick(t);
                }
              }}
              className={cn("z-10 h-10 w-3 cursor-ew-resize rounded-full has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-1 has-[:focus-visible]:outline-(--color-focus)", value === null && "pointer-events-none")}
            />
          </Slider.Track>
        </Slider.Control>
      </Slider.Root>
      <div className="flex h-4 items-center justify-between font-mono text-2xs text-fg-subtle tabular">
        <span>{shortStamp(a, tz, now)}</span>
        <span>{b === end ? "now" : shortStamp(b, tz, now)}</span>
      </div>
    </div>
  );
}

/** "Up to 14:32:07, 12 s ago", ticking. newest is undefined until the archive is loaded. */
function LiveEdge({ status, newest, now, tz }: { status: PitrStatus; newest: number | null | undefined; now: number; tz: string }) {
  const covered = status.coveredAt ? Math.min(now, Date.parse(status.coveredAt)) : null;
  const text =
    covered === null || newest === null
      ? "Waiting for the first base backup"
      : status.state === "asleep" || status.state === "stopped"
        ? `Up to ${shortStamp(covered, tz, now)}, ${status.state}: nothing is missing`
        : status.enabled
          ? `Up to ${shortStamp(covered, tz, now)}, ${since(now - covered)}`
          : `Turned off. Reaches ${shortStamp(covered, tz, now)}`;
  return <span className="min-w-0 flex-1 truncate text-xs text-fg-muted tabular">{text}</span>;
}
