// When points are taken, how many stay and whose data they have. What can't be
// in a point says why and how to change that, here, where somebody looks for it.
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { queryClient } from "@/app/queryClient";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { shortStamp } from "@/backups/pitr/time";
import { CronInput, KeepStepper } from "@/backups/PolicyEditor";
import type { Problem } from "@/backups/types";
import { localZone } from "@/gates/time";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirmDeletes } from "@/ui/confirm-deletes";
import { Dialog } from "@/ui/dialog";
import { FitSegmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { Checkbox } from "../parts";
import { travelApi, type Ability, type Schedule, type ScheduleInput, type State } from "./api";
import { donePoints, lag, type Denied } from "./logic";
import { tk, useServerTime } from "./queries";
import { Why } from "./PlanView";

const HOUR = 3_600_000;
const PLAIN = ["", "hourly", "daily", "weekly"];
const KEEP = [
  { key: "keepLast", label: "Last", hint: "the newest, however close together" },
  { key: "keepHourly", label: "Hourly", hint: "one per hour" },
  { key: "keepDaily", label: "Daily", hint: "one per day" },
  { key: "keepWeekly", label: "Weekly", hint: "one per week" },
] as const;
const OFF: Problem = { code: "time_travel_off", what: "Time travel is off", why: "An administrator turned it off for this server (timetravel.enabled).", fix: "Turn it on: kild config set timetravel.enabled true" };
const UNDO = [HOUR, 24 * HOUR, 72 * HOUR, 168 * HOUR, 336 * HOUR, 720 * HOUR];

/** Only what was changed: the rest keeps coming from the project and the server. */
const changed = (a: Schedule, b: Schedule): ScheduleInput => Object.fromEntries(Object.entries(b).filter(([k, v]) => JSON.stringify(v) !== JSON.stringify(a[k as keyof Schedule])));

export function ScheduleDialog({ envId, state, no, open, onClose }: { envId: string; state: State; no: Denied; open: boolean; onClose(): void }) {
  // As it was when this opened: what somebody else changes meanwhile is not sent back.
  const [from] = useState(state.schedule);
  const [v, setV] = useState(from);
  const [cron, setCron] = useState(!PLAIN.includes(from.schedule));
  const [problem, setProblem] = useState<Problem | null>(null);
  const max = useSetting("ui.backups.retention_max");
  const spring = useSpring("snappy");
  const now = useServerTime();
  const tz = localZone();
  const set = (p: Partial<Schedule>) => setV((x) => ({ ...x, ...p }));
  const points = donePoints(state).length;
  const patch = changed(from, v);
  const save = async () => {
    setProblem(null);
    try {
      const s = await confirmDeletes((yes) => travelApi.set(envId, { ...patch, ...(yes && { confirmDelete: true }) }));
      if (!s) return;
      queryClient.setQueryData(tk.state(envId), s);
      void queryClient.invalidateQueries({ queryKey: tk.plans(envId) }); // they say how long an undo stays possible
      onClose();
    } catch (e) {
      setProblem(problemOf(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Points in time"
      footer={
        <>
          <span className="mr-auto text-2xs text-fg-subtle tabular">{[points > 0 && `${points} point${points === 1 ? "" : "s"}`, state.usedBytes > 0 && bytes(state.usedBytes), state.nextAt && Date.parse(state.nextAt) > now && `next ${shortStamp(Date.parse(state.nextAt), tz, now)}`].filter(Boolean).join(" · ")}</span>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Why no={no.edit}>
            <Button variant="primary" disabled={!!no.edit || !Object.keys(patch).length} onClick={save}>
              Save
            </Button>
          </Why>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        {!state.enabled && <ProblemCard problem={OFF} />}
        {state.paused && <ProblemCard problem={state.paused} />}
        {state.failed && <ProblemCard problem={state.failed} />}
        <div className="flex flex-col gap-1.5">
          <span className="text-xs font-medium text-fg-muted">Take one</span>
          <FitSegmented
            aria-label="Take one"
            value={cron ? "cron" : v.schedule || "never"}
            onChange={(k) => {
              setCron(k === "cron");
              set({ schedule: k === "never" ? "" : k === "cron" ? "*/15 * * * *" : k });
            }}
            items={[
              { value: "never", label: "By hand" },
              { value: "hourly", label: "Hourly" },
              { value: "daily", label: "Daily" },
              { value: "weekly", label: "Weekly" },
              { value: "cron", label: "Custom" },
            ]}
          />
          <AnimatePresence initial={false}>
            {cron && (
              <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
                <div className="pt-2">
                  <CronInput id="travel-cron" label="Minute, hour, day, month, weekday" value={v.schedule} tz={from.timeZone || undefined} onChange={(schedule) => set({ schedule })} />
                </div>
              </motion.div>
            )}
          </AnimatePresence>
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="text-fg">Before each deployment</span>
          <Switch aria-label="Before each deployment" checked={v.beforeDeploy} onCheckedChange={(beforeDeploy) => set({ beforeDeploy })} />
        </div>
        <div className="flex flex-col gap-1.5">
          <span className="text-xs font-medium text-fg-muted">Keep</span>
          <div className="grid grid-cols-2 gap-1.5 sm:grid-cols-4">
            {KEEP.map((k) => (
              <KeepStepper key={k.key} label={k.label} hint={k.hint} of="points" value={v[k.key]} max={max} onChange={(n) => set({ [k.key]: n })} />
            ))}
          </div>
          <p className="text-2xs text-fg-subtle">{KEEP.some((k) => v[k.key]) ? "Those you keep yourself stay." : "Every point stays."}</p>
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="min-w-0 text-fg">
            An undo stays possible for
            <span className="block text-2xs text-fg-subtle">Then the data from before is deleted.</span>
          </span>
          <Select
            aria-label="An undo stays possible for"
            value={String(v.undoKeepMs)}
            onChange={(x) => set({ undoKeepMs: Number(x) })}
            items={[...new Set([...UNDO, from.undoKeepMs])].sort((a, b) => a - b).map((n) => ({ value: String(n), label: n === HOUR ? "1 hour" : n === 24 * HOUR ? "1 day" : lag(n) }))}
          />
        </div>
        {state.abilities.length > 0 && (
          <div className="flex flex-col gap-1.5">
            <span className="text-xs font-medium text-fg-muted">Data in a point</span>
            <ul className="flex flex-col gap-0.5">
              {state.abilities.map((a) => (
                <Whose key={a.resourceId} a={a} all={state.abilities} v={v.resources} onChange={(resources) => set({ resources })} />
              ))}
            </ul>
          </div>
        )}
        {problem && <ProblemCard problem={problem} />}
      </div>
    </Dialog>
  );
}

/** Written down is what is left out, each with a "-": what is added later is then in the next point. A list without them (`--of`) is all there is. */
function Whose({ a, all, v, onChange }: { a: Ability; all: Ability[]; v: string[]; onChange(v: string[]): void }) {
  const able = all.filter((x) => x.points).map((x) => x.resourceId);
  const has = (id: string) => (v.every((x) => x.startsWith("-")) ? !v.includes(`-${id}`) : v.includes(id));
  const on = a.points && has(a.resourceId);
  const last = on && able.filter(has).length === 1;
  // Of all, not only of what can be in one now: a volume whose driver doesn't answer for a moment stays left out.
  const toggle = (yes: boolean) => onChange(all.map((x) => x.resourceId).filter((id) => (id === a.resourceId ? !yes : !has(id))).map((id) => `-${id}`));
  const why = a.stays ? "Stays as it is when the environment goes back." : !a.points ? [a.why, a.fix].filter(Boolean).join(" ") : last ? "A point has at least one." : "";
  return (
    <li>
      <label className="flex min-h-8 items-start gap-2.5 py-1">
        <span className="mt-0.5 flex">
          <Checkbox checked={on} onChange={toggle} label={a.name} disabled={!a.points || last} />
        </span>
        <span className="min-w-0 flex-1">
          <span className={a.points ? "text-fg" : "text-fg-muted"}>{a.name}</span>
          {a.way === "moment" && !a.stays && <span className="ml-2 text-2xs text-live">every second</span>}
          {a.way === "backup" && !a.stays && <span className="ml-2 text-2xs text-fg-subtle">goes back to a backup</span>}
          {why && (
            <span className="block text-2xs text-pretty text-fg-subtle">
              <SettingText text={why} />
            </span>
          )}
        </span>
      </label>
    </li>
  );
}
