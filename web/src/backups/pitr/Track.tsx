// A stretch of time as a slider: a track that ends in the present, what
// happened as small marks above it, a playhead, a zoom, and a step back and
// forth in time. What lies on the track is the caller's: ./Band.tsx (the archive
// of a database), envs/travel/TravelBand.tsx (the points of an environment).
// The research behind it is in ./Band.tsx.
import { Slider } from "@base-ui/react/slider";
import { ChevronLeft, ChevronRight } from "lucide-react";
import { motion, type Transition } from "motion/react";
import { useLayoutEffect, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Tip } from "@/ui/tooltip";
import { shortStamp } from "./time";

export interface Zoom {
  key: string;
  label: string;
  ms: number;
}

/** The part of time that is in view, for what the caller draws on the track. */
export interface View {
  from: number;
  to: number;
  /** A pixel in milliseconds; 0 until the track was measured. */
  perPx: number;
  pct(t: number): number;
  inView(t: number): boolean;
  /** A clip path that leaves only this stretch. */
  clip(from: number, to: number): string;
  spring: Transition;
  /** One step closer, around t; null at the closest. */
  closer: ((t: number) => void) | null;
}

/** Something that happened; a click goes to the moment right before it. n: that many in one, a click looks closer while that is possible. */
export interface Mark {
  key: string;
  at: number;
  n?: number;
  tone: "deploy" | "change";
  tip: ReactNode;
  label: string;
  to: number;
}

/** How a moment on the track comes to rest. */
export interface Rest {
  /** The way a key goes: over a gap, not back to where it was. */
  dir?: number;
  /** It is still being dragged. */
  live?: boolean;
  /** A key is held that turns snapping off. */
  free?: boolean;
  perPx: number;
}

const tones = { deploy: "bg-accent", change: "bg-ram" };

export function Track({
  zooms,
  fits,
  first,
  newest,
  now,
  tz,
  value,
  held,
  disabled,
  blank,
  onHold,
  onPick,
  onEnter,
  menu,
  rest,
  move,
  label,
  valueText,
  head,
  marks,
  layers,
  over,
}: {
  /** Widest first. */
  zooms: Zoom[];
  /** The zoom until one is chosen. */
  fits: string;
  /** The oldest and the newest moment that can be reached. */
  first: number | null;
  newest: number | null;
  now: number;
  tz: string;
  value: number | null;
  /** While dragging: the caller keeps `now` and what is drawn still. */
  held: boolean;
  disabled?: boolean;
  /** Nothing is known yet: the zoom and the times keep their room, and come once they are right. */
  blank?: boolean;
  onHold(v: boolean): void;
  /** dragging: it is not let go yet. */
  onPick(t: number, dragging?: boolean): void;
  onEnter(): void;
  /** The menu for a moment: the one right-clicked, else the chosen one. */
  menu(t: number | null): MenuEntry[];
  /** Where a playhead at t comes to rest; null: nowhere. */
  rest(t: number, o: Rest): number | null;
  /** The moment a key moves to, or null for other keys. */
  move(key: string, shift: boolean, t: number): number | null;
  label: string;
  valueText(): string;
  /** Left of the zoom. */
  head: ReactNode;
  marks(v: View): Mark[];
  /** Drawn on the track, cut off at its round corners. */
  layers(v: View): ReactNode;
  /** Drawn over it, not cut off. */
  over?(v: View): ReactNode;
}) {
  const snappy = useSpring("snappy");
  const spring = held ? { duration: 0 } : snappy;
  const [chosen, setZoom] = useState<string | null>(null);
  // The middle of the view; null follows the present.
  const [center, setCenter] = useState<number | null>(null);
  const [seen, setSeen] = useState<number | null>(null);
  const track = useRef<HTMLDivElement>(null);
  const px = useWidth(track);

  const level = Math.max(0, zooms.findIndex((z) => z.key === (chosen ?? fits)));
  const width = zooms[level]!.ms;
  // The present moves in steps far smaller than a pixel, not on every tick.
  const grain = Math.max(1000, Math.floor(width / 2_000_000) * 1000);
  const end = Math.ceil(now / grain) * grain;
  const view = (c: number | null): [number, number] => {
    const b = c === null ? end : Math.min(end, Math.floor((c + width / 2) / 1000) * 1000);
    return [b - width, b];
  };
  // What ended before the view is shown where it ended.
  const [a, b] = view(center ?? (newest !== null && newest < end - width ? newest : null));
  const pct = (t: number) => Math.min(100, Math.max(0, ((t - a) / width) * 100));
  const inView = (t: number) => t >= a && t <= b;
  const perPx = px ? width / px : 0;

  const at = value ?? newest ?? b;
  const pick = (t: number | null, dragging = false) => t !== null && onPick(t, dragging);
  // A key that is held down moves as a drag does: what the moment asks for is read once, when it is let go.
  const repeats = useRef(false);
  const letGo = () => {
    if (!repeats.current) return;
    repeats.current = false;
    onHold(false);
    pick(at);
  };
  // Typed or picked outside the view, or left behind by the present: show it. Not when somebody looked elsewhere since.
  if (!held && (value !== seen || (center === null && value !== null && !inView(value)))) {
    setSeen(value);
    if (value !== null && !inView(value)) setCenter(value);
  }

  const setView = (key: string) => {
    setZoom(key);
    setCenter(value);
  };
  const next = zooms[level + 1];
  const closer = next
    ? (t: number) => {
        setZoom(next.key);
        setCenter(t);
      }
    : null;
  const step = (dir: number) => {
    const c = (a + b) / 2 + dir * width * 0.75;
    setCenter(c + width / 2 >= end ? Infinity : c); // Infinity: the present, also when the moment is out of view
  };
  // A right-click chooses the moment under the pointer, then opens the menu for it.
  const onContextMenu = (e: MouseEvent) => {
    const r = track.current?.getBoundingClientRect();
    const x = r && e.button === 2 && e.clientY <= r.bottom && e.clientY >= r.top ? (e.clientX - r.left) / r.width : -1;
    const t = !disabled && x >= 0 && x <= 1 ? rest(Math.round((a + x * width) / 1000) * 1000, { perPx }) : null;
    pick(t);
    openContextMenu(e, () => menu(t ?? value));
  };
  const known = cn("transition-opacity duration-150 ease-out", blank && "invisible opacity-0");
  const v: View = { from: a, to: b, perPx, pct, inView, clip: (from, to) => `inset(0% ${100 - pct(to)}% 0% ${pct(from)}%)`, spring, closer };

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- right-click; the same menu is behind a button beside it and Shift+F10 on the slider
    <div onContextMenu={onContextMenu} className="flex flex-col gap-1">
      <div className={cn("flex h-7 items-center gap-2", known)}>
        {head}
        <Segmented size="sm" aria-label="Zoom" value={zooms[level]!.key} onChange={setView} items={zooms.map((z) => ({ value: z.key, label: z.label }))} />
      </div>
      <Slider.Root
        value={Math.min(b, Math.max(a, at))}
        min={a}
        max={b}
        step={1000}
        disabled={disabled}
        onValueChange={(x, d) => {
          if (d.reason === "drag" || d.reason === "track-press") {
            onHold(true);
            pick(rest(x, { live: true, free: freely(d.event), perPx }), true);
          } else pick(rest(x, { dir: Math.sign(x - at), perPx })); // a screen reader's own steps
        }}
        onValueCommitted={(x, d) => {
          if (d.reason !== "drag" && d.reason !== "track-press") return;
          onHold(false);
          pick(rest(x, { free: freely(d.event), perPx }));
        }}
      >
        <Slider.Control className="relative flex h-12 w-full touch-none items-end select-none">
          {/* Marks: a click goes to one second before what happened. */}
          {marks(v).map(
            (m) =>
              inView(m.at) && (
                <motion.div key={m.key} className="pointer-events-none absolute inset-0 z-20" initial={false} animate={{ x: `${pct(m.at)}%` }} transition={spring}>
                  <Tip content={m.tip}>
                    <button
                      type="button"
                      tabIndex={-1}
                      aria-label={m.label}
                      onPointerDown={(e) => e.stopPropagation()}
                      onClick={() => (m.n && closer ? closer(m.at) : onPick(m.to))}
                      className="group pointer-events-auto absolute top-0 left-0 grid h-3.5 min-w-3.5 -translate-x-1/2 place-items-center"
                    >
                      {m.n ? (
                        <span className={cn("grid h-3.5 min-w-3.5 place-items-center rounded-full px-1 text-[9px] leading-none font-semibold text-on-accent tabular transition-[scale] duration-150 ease-out group-hover:scale-115 group-active:scale-95", tones[m.tone])}>{m.n}</span>
                      ) : (
                        <span className={cn("size-1.5 rounded-full transition-[scale] duration-150 ease-out group-hover:scale-150 group-active:scale-125", tones[m.tone])} />
                      )}
                    </button>
                  </Tip>
                </motion.div>
              ),
          )}
          <Slider.Track ref={track} className="relative h-8 w-full">
            <div className="absolute inset-0 overflow-hidden rounded-md bg-surface-3 shadow-[inset_0_0_0_1px_var(--color-line)]">{layers(v)}</div>
            {over?.(v)}
            <motion.span className="pointer-events-none absolute inset-0 z-10" aria-hidden data-playhead initial={false} animate={{ x: `${pct(at)}%`, opacity: value === null || !inView(at) ? 0 : 1 }} transition={spring}>
              <span className={cn("absolute -inset-y-1 left-0 w-0.5 -translate-x-1/2 rounded-full bg-fg shadow-[0_0_0_1px_var(--color-bg)] transition-[scale] duration-150 ease-out", held && "scale-x-150")} />
            </motion.span>
            <Slider.Thumb
              aria-label={label}
              getAriaValueText={valueText}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  onEnter();
                } else if (e.key === "F10" && e.shiftKey) {
                  e.preventDefault();
                  openContextMenu({ clientX: 0, clientY: 0, currentTarget: e.currentTarget.parentElement }, () => menu(value));
                } else {
                  const t = move(e.key, e.shiftKey, at);
                  if (t === null) return;
                  e.preventDefault(); // also keeps the slider from its own step
                  if (e.repeat) onHold((repeats.current = true));
                  pick(t, e.repeat);
                }
              }}
              onKeyUp={letGo}
              onBlur={letGo}
              className={cn("z-10 h-10 w-3 cursor-ew-resize rounded-full has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-1 has-[:focus-visible]:outline-(--color-focus)", (value === null || !inView(at)) && "pointer-events-none")}
            />
          </Slider.Track>
        </Slider.Control>
      </Slider.Root>
      <div className={cn("flex h-4 items-center justify-between font-mono text-2xs text-fg-subtle tabular", known)}>
        <Edge label="Earlier" on={first !== null && first < a} onClick={() => step(-1)}>
          <ChevronLeft size={11} aria-hidden /> {shortStamp(a, tz, now)}
        </Edge>
        <Edge label="Later" on={b !== end} onClick={() => step(1)}>
          {b === end ? "now" : shortStamp(b, tz, now)} <ChevronRight size={11} aria-hidden />
        </Edge>
      </div>
    </div>
  );
}

/** The time at an end of the track; a button while there is something beyond it. */
function Edge({ label, on, onClick, children }: { label: string; on: boolean; onClick(): void; children: ReactNode }) {
  return (
    <button
      type="button"
      disabled={!on}
      aria-label={on ? label : undefined}
      onClick={onClick}
      className="k-ring -mx-1 flex h-5 items-center gap-0.5 rounded-xs px-1 transition-[color,scale] duration-150 ease-out enabled:hover:text-fg enabled:active:scale-[0.96] disabled:[&_svg]:hidden"
    >
      {children}
    </button>
  );
}

/** A key that turns snapping off, as in video editors. */
const freely = (e: Event) => "altKey" in e && !!((e as globalThis.MouseEvent).altKey || (e as globalThis.MouseEvent).ctrlKey || (e as globalThis.MouseEvent).metaKey);

/** The width of an element in whole pixels, 0 until it is measured. */
function useWidth(ref: { current: HTMLElement | null }): number {
  const [width, setWidth] = useState(0);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const read = () => setWidth(Math.round(el.clientWidth));
    read();
    const ro = new ResizeObserver(read);
    ro.observe(el);
    return () => ro.disconnect();
  }, [ref]);
  return width;
}
