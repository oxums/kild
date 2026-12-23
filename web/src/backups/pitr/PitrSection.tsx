// Point-in-time recovery at the top of a Postgres database's timeline: the
// switch with what it costs, the window and the destination, and once there is
// an archive, the band to pick a moment on.
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { DocsLink } from "@/forms/widgets/common";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button, useBusy } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { problemOf, until, type Moment, type Subject } from "../logic";
import { ProblemCard, useNow } from "../parts";
import { useDestinations, useTimeline } from "../queries";
import { openRestoreAt } from "../store";
import type { Problem } from "../types";
import type { PitrInput, PitrStatus } from "./api";
import { costText } from "./logic";
import { MomentPicker } from "./MomentPicker";
import { savePitr, turnOff } from "./ops";
import { PitrChip } from "./PitrChip";
import { usePitr, usePitrTimeline } from "./queries";
import { lengthText } from "./time";

const HOUR = 3_600_000;
const DAY = 24 * HOUR;

/** Only Postgres has it: a database whose engine Kild can't name is asked, anything else is not. */
const mayHave = (s: Subject) => s.kind === "database" && (!s.engine || s.engine === "postgres");

/** Whether its backups, once loaded, show an archive: then the skeletons are as high as the card with a band. */
const useHasBase = (s: Subject) => !!useTimeline(s.envId, s.resourceId).data?.pages.some((p) => p.items.some((b) => b.method === "base"));

/** The guide's troubleshooting section, left of a problem's buttons. */
export const PitrHelp = () => (
  <span className="mr-auto self-center pl-[22px]">
    <DocsLink href="../site/src/content/docs/guides/point-in-time-recovery.mdx#troubleshooting" className="text-xs">
      Troubleshooting
    </DocsLink>
  </span>
);

export function PitrSection({ subject }: { subject: Subject }) {
  const q = usePitr(subject.envId, subject.resourceId, mayHave(subject));
  const hasBase = useHasBase(subject);
  if (!mayHave(subject)) return null;
  if (!q.data) {
    if (subject.engine !== "postgres") return null; // it may well have none: say nothing until the server does
    if (q.isError) return <ProblemCard problem={problemOf(q.error)} actions={<><PitrHelp /><Button size="sm" onClick={() => q.refetch()}>Retry</Button></>} />;
    return <Skeleton className={cn("rounded-lg", hasBase ? "h-[424px]" : "h-[150px]")} />;
  }
  return q.data.available || q.data.enabled ? <Card subject={subject} status={q.data} /> : null;
}

function Card({ subject, status: s }: { subject: Subject; status: PitrStatus }) {
  const tz = localZone();
  const spring = useSpring("snappy");
  const now = useNow();
  const busy = useBusy();
  const timeline = usePitrTimeline(subject.envId, subject.resourceId, s.enabled || !!s.earliest);
  const [problem, setProblem] = useState<Problem | null>(null);
  // What was chosen before it is on; afterwards every change is saved at once.
  const [draft, setDraft] = useState<Pick<PitrInput, "windowMs" | "destinationId">>({});
  const windowMs = draft.windowMs ?? s.windowMs;
  const destinationId = draft.destinationId ?? s.destinationId;
  const archive = s.enabled || !!timeline.data?.windows.length;
  const shown = problem ?? s.problem;

  const run = (p: Promise<boolean>) => {
    setProblem(null);
    p.then((done) => done && setDraft({}), (err) => setProblem(problemOf(err)));
  };
  const change = async (next: typeof draft) => {
    if (!s.enabled) return setDraft({ ...draft, ...next });
    if (next.windowMs && next.windowMs < s.windowMs) {
      const ok = await confirm({ title: `Keep only ${lengthText(next.windowMs)}?`, body: `Moments older than that can't be restored any more, and their part of the archive is deleted. It is kept for ${lengthText(s.windowMs)} now.`, confirmLabel: "Keep less", danger: true });
      if (!ok) return;
    }
    if (next.destinationId) {
      const ok = await confirm({ title: "Start a new archive there?", body: `The archive on ${s.destination} ends. Its moments can still be restored until they are older than ${lengthText(s.windowMs)}. New ones can be once the first base backup at the new place is done, so there is a short gap in between.`, confirmLabel: "Start a new archive" });
      if (!ok) return;
    }
    run(savePitr(subject, { enabled: true, ...next }, busy.track));
  };

  return (
    <section aria-label="Point-in-time recovery" className="flex flex-col gap-2.5 rounded-lg bg-surface-2 p-3 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-6 items-center gap-2">
        <h3 className="truncate text-[13px] font-medium text-fg">Point-in-time recovery</h3>
        <PitrChip status={s} />
        <span className="flex-1" />
        <span className="grid size-3.5 place-items-center text-fg-subtle">{busy.spinning && <SpinnerFill size={14} />}</span>
        <Switch
          aria-label="Point-in-time recovery"
          checked={s.enabled}
          disabled={busy.busy}
          onCheckedChange={(on) => run(on ? savePitr(subject, { enabled: true, ...draft }, busy.track) : turnOff(subject, tz, busy.track))}
        />
      </div>
      <div className="flex flex-col gap-0.5 text-xs text-pretty text-fg-muted">
        <p>{s.enabled ? <Kept s={s} now={now} /> : costText(s.estimate, windowMs)}</p>
        {!s.enabled && <p>Restores {subject.name} to any second. {archive ? "Turning it on starts a new archive; the moments on the band can still be restored." : "Protection starts now; earlier moments can't be restored."}</p>}
      </div>
      <Where windowMs={windowMs} destinationId={destinationId} disabled={busy.busy} onChange={(x) => void change(x)} />
      {s.warnings.map((w) => (
        <p key={w} className="rounded-md bg-warning/10 px-2.5 py-1.5 text-xs text-pretty wrap-anywhere text-warning">
          {w}
        </p>
      ))}
      <AnimatePresence initial={false}>
        {shown && (
          <motion.div key="problem" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <ProblemCard problem={shown} actions={<PitrHelp />} className="m-px" />
          </motion.div>
        )}
        {archive && (
          <motion.div key="band" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-3 overflow-hidden px-3">
            {timeline.isError && !timeline.data ? (
              <ProblemCard className="my-px" problem={problemOf(timeline.error)} actions={<><PitrHelp /><Button size="sm" onClick={() => timeline.refetch()}>Retry</Button></>} />
            ) : (
              <MomentPicker subject={subject} status={s} timeline={timeline.data} onRestore={(m) => openRestoreAt(subject.envId, subject, m)} />
            )}
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

/** What the archive takes and does while it is on. */
function Kept({ s, now }: { s: PitrStatus; now: number }) {
  const parts = [`${bytes(s.storedBytes)} kept now`, s.estimate && `about ${bytes(s.estimate.perDay)} a day before compression`, s.nextBaseAt && `next base backup ${until(Date.parse(s.nextBaseAt) - now)}`].filter(Boolean);
  if (!s.keep) return parts.join(" · ");
  const limit = s.keep.bytes ? `at most ${bytes(s.keep.bytes)} of its log, so an outage can't fill the disk` : "all of its log, without a limit (max_slot_wal_keep_size)";
  return (
    <Tip content={`While the archive is behind, Postgres keeps ${limit}. ${s.keep.source === "kild" ? "Kild set this." : "It was set in the database, and Kild leaves it alone."}`}>
      <span>{parts.join(" · ")}</span>
    </Tip>
  );
}

const PRESETS = [1, 7, 14, 30].map((d) => d * DAY);

function Where({ windowMs, destinationId, disabled, onChange }: { windowMs: number; destinationId: string; disabled: boolean; onChange(v: Pick<PitrInput, "windowMs" | "destinationId">): void }) {
  const dests = useDestinations().data ?? [];
  const [custom, setCustom] = useState<string | null>(null);
  const box = useRef<HTMLDivElement>(null);
  const days = Number(custom);
  const bad = custom !== null && custom !== "" && !(days * DAY >= HOUR && days <= 366);
  const apply = () => {
    if (custom && !bad && Math.round(days * DAY) !== windowMs) onChange({ windowMs: Math.round(days * DAY) });
    setCustom(null);
  };
  const windows = [...new Set([...PRESETS, windowMs])].sort((a, b) => a - b);
  return (
    <div ref={box} className="flex h-8 items-center gap-2 text-xs text-fg-subtle">
      <span>Keep</span>
      <span className="relative">
        {/* Stays under the field: a select that unmounts while its menu closes hands the focus to something else, which would blur and close the field at once. */}
        <Select
          aria-label="How far back it can be restored"
          className={cn("w-28", custom !== null && "invisible")}
          disabled={disabled}
          value={String(windowMs)}
          onChange={(v) => (v === "custom" ? void requestAnimationFrame(() => requestAnimationFrame(() => setCustom(String(+(windowMs / DAY).toFixed(2))))) : Number(v) !== windowMs && onChange({ windowMs: Number(v) }))}
          items={[...windows.map((w) => ({ value: String(w), label: lengthText(w) })), { value: "custom", label: "Custom…" }]}
        />
        {custom !== null && (
          <span className="absolute inset-0">
            <Input
              // oxlint-disable-next-line jsx-a11y/no-autofocus -- it replaces the select that was just used
              autoFocus
              inputMode="decimal"
              aria-label="Days to keep"
              aria-invalid={bad || undefined}
              title="Days, from 0.05 (about an hour) to 366. Enter saves, Escape cancels."
              value={custom}
              onFocus={(e) => e.target.select()}
              onChange={(e) => setCustom(e.target.value)}
              onBlur={apply}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !bad) apply();
                if (e.key === "Escape") {
                  e.preventDefault();
                  e.stopPropagation();
                  setCustom(null);
                }
                if (e.key === "Enter" || e.key === "Escape") requestAnimationFrame(() => box.current?.querySelector("button")?.focus());
              }}
              className="pr-10"
            />
            <span className="pointer-events-none absolute top-1/2 right-2.5 -translate-y-1/2">days</span>
          </span>
        )}
      </span>
      <span>on</span>
      <Select
        aria-label="Where the archive is kept"
        className="min-w-0 flex-1"
        disabled={disabled}
        value={destinationId || null}
        placeholder="Default destination"
        onChange={(v) => v !== destinationId && onChange({ destinationId: v })}
        items={dests.map((d) => ({ value: d.id, label: d.name, badge: d.isDefault ? "default" : undefined }))}
      />
    </div>
  );
}

/** The band inside the restore wizard, for a database that has an archive. */
export function WizardMoments({ subject, initial, onRestore }: { subject: Subject; initial?: Moment; onRestore(m: Moment): void }) {
  const s = usePitr(subject.envId, subject.resourceId, mayHave(subject)).data;
  const t = usePitrTimeline(subject.envId, subject.resourceId, !!s?.earliest).data;
  const hasBase = useHasBase(subject);
  // Known to have an archive: its place is kept, so the backups under it don't jump.
  if (!t && hasBase && (!s || s.earliest)) return <Skeleton className="mb-4 h-[290px] rounded-lg" />;
  if (!s?.earliest || !t?.windows.length) return null;
  return (
    // Clipped: marks and the playhead are moved by translated full-width layers.
    <div className="-mx-3 mb-4 overflow-hidden border-b border-line px-3 pb-3">
      <MomentPicker subject={subject} status={s} timeline={t} initial={initial} onRestore={onRestore} />
    </div>
  );
}
