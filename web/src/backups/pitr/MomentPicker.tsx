// Picking a moment: the band, a typed field for precision (NN/g: a slider
// alone can't be exact), quick picks for what usually broke things, and the
// bar that says what the moment means and restores it. The rows are reserved,
// so choosing, explaining and correcting never move anything.
import { MoreHorizontal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { Fragment, useId, useState } from "react";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { Tip } from "@/ui/tooltip";
import type { Moment, Subject } from "../logic";
import { useNow } from "../parts";
import type { PitrStatus, PitrTimeline } from "./api";
import { Band } from "./Band";
import { judge, quickPicks, settle, spansOf } from "./logic";
import { bandMenu } from "./ops";
import { instantsOf, offsetText, shortStamp, skippedEdges, stamp, toWall } from "./time";

export function MomentPicker({ subject, status, timeline, initial, onRestore, tz = localZone() }: { subject: Subject; status: PitrStatus; timeline: PitrTimeline | undefined; initial?: Moment; onRestore(m: Moment): void; tz?: string }) {
  const ids = useId();
  const tick = useNow(1000);
  const sec = Math.floor(tick / 1000) * 1000;
  const fresh = { now: sec, spans: spansOf(timeline, status, sec) };
  // While dragging, the present and the archive's end stand still under the pointer.
  const [frozen, setFrozen] = useState<typeof fresh | null>(null);
  const { now, spans } = frozen ?? fresh;
  const [at, setAt] = useState(initial ? Date.parse(initial.targetTime) : null);
  // What was typed, while it is what counts: it may be a time that exists twice, or never.
  const [wall, setWall] = useState<string | null>(null);
  const spring = useSpring("snappy");
  const gaps = timeline?.gaps ?? [];

  const pick = (t: number) => {
    setAt(t);
    setWall(null);
  };
  const type = (v: string) => {
    const all = instantsOf(v, tz);
    setWall(v);
    setAt(all?.length === 1 ? all[0]! : null);
  };

  const typed = wall ? instantsOf(wall, tz) : null;
  const twice = typed?.length === 2 ? typed : null;
  const skipped = wall && typed?.length === 0 ? skippedEdges(wall, tz) : null;
  const verdict = at === null ? null : judge(at, spans, gaps, tz, now);
  const moment = verdict?.ok ? verdict.moment : null;
  const restore = () => {
    if (moment) onRestore(moment);
  };
  const menu = (t: number | null) => {
    const v = t === null ? null : judge(t, spans, gaps, tz, now);
    return bandMenu(subject, v?.ok ? v.moment : null, onRestore, status.enabled);
  };

  // Under the moment: what is wrong with it, or what to know about it, and what to press.
  let note = "";
  let offer: { t: number; label: string }[] = [];
  if (twice) {
    note = `Clocks went back, so ${wall!.slice(11)} happened twice. Which one?${verdict && !verdict.ok ? ` ${verdict.why}` : ""}`;
    offer = twice.map((t) => ({ t, label: `${offsetText(t, tz)} · ${toWall(t, "UTC").slice(11)} UTC` }));
  } else if (skipped) {
    note = "Clocks went forward and skipped that time. Pick the last second before or the first one after.";
    offer = skipped.map((t) => ({ t, label: shortStamp(t, tz, now) }));
  } else if (verdict && !frozen) {
    note = verdict.ok ? (verdict.note ?? "") : verdict.why;
    if (!verdict.ok) offer = verdict.offer.map((t) => ({ t, label: shortStamp(t, tz, now) }));
  }

  return (
    <div className="flex flex-col gap-2.5">
      <Band
        spans={spans}
        timeline={timeline}
        status={status}
        now={now}
        tz={tz}
        value={at === null || frozen ? at : settle(at, spans)}
        held={!!frozen}
        onHold={(v) => setFrozen((f) => (v ? (f ?? fresh) : null))}
        onPick={pick}
        onEnter={restore}
        menu={menu}
      />
      <div className="flex items-center gap-1.5">
        <Input
          type="datetime-local"
          step={1}
          aria-label={`Moment to restore to, in ${tz}`}
          title={`Date and time in ${tz}, to the second`}
          value={wall ?? (at === null ? "" : toWall(at, tz))}
          onChange={(e) => type(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && restore()}
          aria-invalid={!!skipped || (verdict !== null && !verdict.ok && !frozen) || undefined}
          mono
          className="h-7 w-52 shrink-0"
        />
        <span className="min-w-0 flex-1 truncate text-2xs text-fg-subtle">{tz}</span>
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, () => menu(at))} />
      </div>
      <fieldset className="flex min-w-0 flex-wrap gap-1.5" aria-label="Quick picks">
        {quickPicks(timeline, spans, tz, now).map((p, i) => (
          <Fragment key={p.label}>
            <Tip content={p.why ?? (p.detail ? `${stamp(p.t!, tz)}: one second before ${p.detail}` : stamp(p.t!, tz))}>
              <button
                type="button"
                aria-disabled={!!p.why || undefined}
                aria-describedby={p.why && `${ids}-${i}`}
                onClick={() => !p.why && p.t !== null && pick(p.t)}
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
          </Fragment>
        ))}
      </fieldset>
      <div className="flex min-h-29 flex-col gap-2 border-t max-sm:min-h-40 border-line pt-2.5">
        <div className="flex min-h-8 flex-wrap items-center gap-2">
          <div className="min-w-52 flex-1 tabular" aria-live="polite">
            {at === null ? (
              <p className="truncate text-xs text-fg-subtle">Click the band, pick a moment or type one.</p>
            ) : (
              <>
                <p className={cn("truncate text-[13px] leading-4", verdict?.ok ? "text-fg" : "text-fg-muted")}>
                  {stamp(at, tz)} <span className="text-fg-subtle">{offsetText(at, tz)}</span>
                </p>
                <p className="truncate font-mono text-2xs leading-4 text-fg-subtle">{toWall(at, "UTC").replace("T", " ")} UTC</p>
              </>
            )}
          </div>
          <Button variant="primary" size="sm" disabled={!moment || !!frozen} onClick={restore}>
            Restore to this moment
          </Button>
        </div>
        <AnimatePresence mode="popLayout" initial={false}>
          {note && (
            <motion.output key={twice ? "twice" : skipped ? "skipped" : "verdict"} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring} className="flex flex-col gap-2">
              <span className="text-xs text-pretty text-fg-muted">{note}</span>
              <span className="flex flex-wrap gap-1.5 empty:hidden">
                {offer.map((x) => (
                  <Button
                    key={x.t}
                    size="xs"
                    aria-pressed={twice ? x.t === at : undefined}
                    className="font-mono aria-pressed:bg-accent/15 aria-pressed:text-accent"
                    onClick={() => (twice ? setAt(x.t) : pick(x.t))}
                  >
                    {x.label}
                  </Button>
                ))}
              </span>
            </motion.output>
          )}
        </AnimatePresence>
      </div>
    </div>
  );
}
