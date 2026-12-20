// A sealed variable's age on its row (D205): "12d", "8mo" in tabular figures
// inside a fixed-width slot, so a new age or a spinner never moves the row.
// Warning tint past secrets.age.warn with no schedule, a calendar glyph when
// a schedule exists, the building spinner while a rotation runs. Click opens
// Rotate (or the running rotation's progress); the tip has the dates.
import { CalendarClock, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useAppContext } from "@/app/context";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { useSecret, type SecretView } from "./api";
import { ageLabel, daysWords, isActive, stepWords } from "./logic";
import { openRotation } from "./store";

const day = (iso?: string) => (iso ? new Date(iso).toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" }) : "");

function TipBody({ s }: { s: SecretView }) {
  const every = s.rotation?.everyDays;
  return (
    <span className="flex flex-col gap-0.5 py-0.5">
      <span>
        {s.atLeast ? "Set before " : "Set "}
        {day(s.since)} · {daysWords(s.ageDays)} old
      </span>
      {s.rotation?.rotatedAt && <span className="text-fg-muted">Last rotated {day(s.rotation.rotatedAt)}</span>}
      {every ? (
        <span className="text-fg-muted">
          Every {daysWords(every)}
          {s.nextDue ? `, next ${day(s.nextDue)}` : ""}
        </span>
      ) : (
        <span className="text-fg-muted">No schedule: rotated by hand</span>
      )}
      {s.deferred && <span className="text-warning">Waiting: {s.deferred}</span>}
      {s.warn && <span className="text-warning">Older than secrets.age.warn ({daysWords(s.warnDays)}). Rotate it or set a schedule.</span>}
      {isActive(s.active) && <span className="text-building">Rotating now: {stepWords(s.active!)}</span>}
      <span className="text-fg-subtle">{isActive(s.active) ? "Click to see its progress" : "Click to rotate"}</span>
    </span>
  );
}

export function AgeBadge({ envId: env, owner, name }: { envId?: string; owner: string; name: string }) {
  const app = useAppContext();
  const envId = env ?? app.envId;
  const { secret: s } = useSecret(envId, owner, name);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const active = isActive(s?.active);
  const glyph = active ? "spin" : s?.warn ? "warn" : s?.rotation?.everyDays ? "sched" : "none";
  // The slot is reserved before the list arrives, so the row never grows when it does.
  if (!s || !envId)
    return <span aria-hidden className="inline-block h-4 w-[54px] shrink-0" />;
  return (
    <Tip content={<TipBody s={s} />}>
      <button
        type="button"
        aria-label={`${name}: ${daysWords(s.ageDays)} old${active ? ", rotating" : ""}. Open rotation`}
        onClick={() => openRotation({ view: "rotate", envId, owner, ownerName: s.ownerName, name })}
        className={cn(
          "k-ring inline-flex h-4 w-[54px] shrink-0 items-center justify-end gap-1 rounded-full px-1.5 font-mono text-[10px] leading-4 outline-none",
          "transition-[background-color,color,scale] duration-150 ease-out active:scale-95",
          active ? "bg-building/15 text-building" : s.warn ? "bg-warning/15 text-warning hover:bg-warning/20" : "bg-tint/[0.06] text-fg-subtle hover:bg-tint/[0.1] hover:text-fg-muted",
        )}
      >
        <span className="relative grid size-2.5 place-items-center">
          <AnimatePresence initial={false}>
            {glyph !== "none" && (
              <motion.span
                key={glyph}
                initial={{ opacity: 0, scale: reduce ? 1 : 0.5, rotate: reduce ? 0 : -30 }}
                animate={{ opacity: 1, scale: 1, rotate: 0 }}
                exit={{ opacity: 0, scale: reduce ? 1 : 0.5, transition: { duration: 0.1 } }}
                transition={spring}
                className="absolute inset-0 grid place-items-center"
              >
                {glyph === "spin" ? <SpinnerClassic size={10} /> : glyph === "warn" ? <TriangleAlert size={9} strokeWidth={2.2} /> : <CalendarClock size={9} strokeWidth={2.2} />}
              </motion.span>
            )}
          </AnimatePresence>
        </span>
        <span className="tabular">{ageLabel(s.ageDays, s.atLeast)}</span>
      </button>
    </Tip>
  );
}
