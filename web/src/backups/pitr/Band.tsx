// The recovery band: solid where every second can be restored, hatched where
// the archive has a gap, its right end the present. A slider picks the moment.
// Built on proven parts: Apple's Time Machine (scrub to a time, look, then
// restore), the Supabase, Railway and AWS RDS (UseLatestRestorableTime) point
// in time pickers (earliest and newest moment always in view), Neon's restore
// and time travel assist (look at a copy before switching), the W3C APG slider
// pattern (keys, aria-valuetext) and NN/g on sliders: they are too coarse for
// an exact value, so there is always a typed field beside one (MomentPicker).
import { motion } from "motion/react";
import { cn } from "@/lib/cn";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import type { PitrStatus, PitrTimeline } from "./api";
import { beforeMark, firstOf, gapText, keyMove, lastOf, settle, thin, type Span } from "./logic";
import { lengthText, offsetText, shortStamp, since, stamp } from "./time";
import { Track } from "./Track";

const HOUR = 3_600_000;
const DAY = 24 * HOUR;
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
  const first = firstOf(spans);
  const newest = lastOf(spans);
  const all = Math.max(DAY, status.windowMs);
  // Until one is chosen: the closest that shows the whole archive, so one of a few minutes isn't a sliver.
  const age = first === null ? Infinity : now - first;
  const fits = age <= HOUR ? "hour" : age <= DAY && status.windowMs > DAY ? "day" : "all";
  const say = (t: number) => `${stamp(t, tz)} ${offsetText(t, tz)}`;
  return (
    <Track
      zooms={[{ key: "all", label: lengthText(all).replace(/ days?$/, "d").replace(/ hours$/, "h"), ms: all }, ...(status.windowMs > DAY ? [{ key: "day", label: "24h", ms: DAY }] : []), { key: "hour", label: "1h", ms: HOUR }]}
      fits={fits}
      first={first}
      newest={newest}
      now={now}
      tz={tz}
      value={value}
      held={held}
      disabled={!spans.length}
      onHold={onHold}
      onPick={onPick}
      onEnter={onEnter}
      menu={menu}
      rest={(t, o) => (o.live ? t : settle(t, spans, o.dir))}
      move={(key, shift, t) => keyMove(key, shift, t, spans)}
      label="Moment to restore to"
      valueText={() => (value === null ? `No moment chosen. ${newest === null ? "Nothing can be restored yet" : `The newest is ${say(newest)}`}` : say(value))}
      head={<LiveEdge status={status} newest={timeline ? newest : undefined} now={now} tz={tz} />}
      marks={() => (timeline?.marks ?? []).map((m) => {
        const t = Date.parse(m.at);
        return { key: `${m.kind}${m.at}`, at: t, tone: m.kind === "deployment" ? "deploy" : "change", tip: `${shortStamp(t, tz, now)}: ${m.text}${m.detail ? ` · ${m.detail}` : ""}`, label: `Just before: ${m.text}, ${stamp(t, tz)}`, to: beforeMark(m.at) };
      })}
      layers={(v) => (
        <>
          {spans.map((s, i) => (
            <motion.div key={i} data-span className="absolute inset-0 bg-live/45" initial={false} animate={{ clipPath: v.clip(s.from, s.quiet?.from ?? s.to) }} transition={v.spring} />
          ))}
          {spans.map((s, i) => s.quiet && <motion.div key={i} className="absolute inset-0 bg-live/18" initial={false} animate={{ clipPath: v.clip(s.quiet.from, s.to) }} transition={v.spring} />)}
          {timeline?.gaps.map((g) => (
            <Tip key={g.from} content={gapText(g, tz, now)}>
              {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a hatched stretch of the band, clipped by a spring; not an image file */}
              <motion.div data-gap role="img" aria-label={gapText(g, tz, now)} className="absolute inset-0" style={{ backgroundImage: hatch }} initial={false} animate={{ clipPath: v.clip(Date.parse(g.from), Date.parse(g.to)) }} transition={v.spring} />
            </Tip>
          ))}
          {thin(timeline?.bases.filter((x) => v.inView(Date.parse(x.at))) ?? [], MAX_TICKS).map((x) => (
            <motion.div key={x.backupId} className="pointer-events-none absolute inset-0" initial={false} animate={{ x: `${v.pct(Date.parse(x.at))}%` }} transition={v.spring}>
              <Tip content={`Base backup, ${shortStamp(Date.parse(x.at), tz, now)}${x.pinned ? ", pinned" : ""}`}>
                <span className={cn("pointer-events-auto absolute bottom-0 left-0 h-2.5 w-1 rounded-t-[1px]", x.pinned ? "bg-warning" : "bg-fg/60")} />
              </Tip>
            </motion.div>
          ))}
        </>
      )}
      over={(v) =>
        newest !== null &&
        status.state === "protected" &&
        v.inView(newest) && (
          <motion.span className="pointer-events-none absolute inset-0" aria-hidden initial={false} animate={{ x: `${v.pct(newest)}%` }} transition={v.spring}>
            <span className="absolute top-1/2 left-0 size-2 -translate-1/2 rounded-full bg-live">
              <span className="absolute inset-0 rounded-full bg-live opacity-50 motion-safe:animate-ping" />
            </span>
          </motion.span>
        )
      }
    />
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
