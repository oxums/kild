// Rotate now (D205). First the plan: how the new value is made (a picker
// when the variable has no rotator yet), what redeploys in which order, what
// to know first, and a confirm. Then the same five rows turn into the live
// progress of the run, with what it waits on, the error's what / why / fix,
// and Cancel, which says first what cancelling does at that point.
// References: AWS Secrets Manager's rotation steps and "Rotate secret
// immediately", Doppler's Rotate now (resets the interval), Carbon's
// progress indicator (vertical, verb labels, error state on the step).
import { CalendarClock, History, RotateCw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { useEnvironmentView, useResource } from "@/api/queries";
import { ErrorNote } from "@/envs/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { putRun, rotationApi, usePlan, useRun, useSecret, type Plan, type Rotator, type RunView } from "./api";
import { cancelBlocked, cancelNote, defaultRotator, isActive, ROTATOR_HELP, STATE_LABEL, stepperOf, type VisualKey, type VisualStep } from "./logic";
import { Stepper } from "./Stepper";
import { closeRotation, openRotation, type RotationRequest } from "./store";

const PREVIEW: VisualStep[] = (["create", "switch", "redeploy", "verify", "retire"] as const).map((key) => ({
  key,
  label: { create: "Create", switch: "Switch", redeploy: "Redeploy", verify: "Verify", retire: "Retire old" }[key],
  state: "pending",
}));

const time = (iso: string) => new Date(iso).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" });

function planDetails(rotator: Rotator, name: string, plan: Plan | undefined): Partial<Record<VisualKey, ReactNode>> {
  return {
    create: rotator === "database" ? "A new password for the login, tested before anything switches" : rotator === "hook" ? "Your hook makes the new value" : "A new random value, sealed",
    switch: `Sets ${name} in a system change; the old value keeps working`,
    redeploy: !plan ? <Skeleton className="mt-0.5 h-3 w-40" /> : plan.waves.length ? plan.waves.map((w) => w.join(", ")).join("  →  ") : "Nothing reads it: no redeploy",
    verify: "Each wave must run healthy, or the old value comes back",
    retire: <SettingText text="After rotation.grace, once nothing runs with the old value" />,
  };
}

function runDetails(r: RunView, names: (id: string) => string): Partial<Record<VisualKey, ReactNode>> {
  const wave = r.waves[Math.min(r.wave, r.waves.length - 1)];
  return {
    create: r.newLogin ? `New login ${r.newLogin}${r.engine ? ` on ${r.engine}` : ""}` : r.rotator === "hook" ? "From your hook" : r.rotator === "database" ? `A new password${r.engine ? ` on ${r.engine}` : ""}` : "A new random value, sealed",
    switch: r.switchRevision ? `Switched in revision ${r.switchRevision}` : `Sets ${r.name} in a system change`,
    redeploy: r.switchedAt && !r.waves.length ? "Nothing reads it: no redeploy" : wave ? wave.map(names).join(", ") : "Every service that reads it, in order",
    verify: r.skipped?.length ? `Not restarted: ${r.skipped.map(names).join(", ")} reads the login only at its first start` : "Each wave must run healthy, or the old value comes back",
    retire: r.oldUsers?.length ? `Waiting for ${r.oldUsers.join(", ")} to stop using the old value` : r.graceUntil ? `The old value works until ${time(r.graceUntil)}` : "After rotation.grace, once nothing runs with the old value",
  };
}

/** Messages under the stepper, each sliding in with a spring (never a jump). */
function Notes({ items }: { items: { key: string; node: ReactNode }[] }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex flex-col">
      <AnimatePresence initial={false}>
        {items.map((it) => (
          <motion.div
            key={it.key}
            initial={{ height: 0, opacity: 0, y: reduce ? 0 : -4 }}
            animate={{ height: "auto", opacity: 1, y: 0 }}
            exit={{ height: 0, opacity: 0, transition: { duration: 0.12 } }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="pt-2">{it.node}</div>
          </motion.div>
        ))}
      </AnimatePresence>
    </div>
  );
}

const note = (cls: string, text: string) => (
  <p className={`rounded-md px-2.5 py-2 text-[13px] text-pretty ${cls}`}>
    <SettingText text={text} />
  </p>
);

export function RotateDialog({ req, open }: { req: RotationRequest; open: boolean }) {
  const { secret, loaded } = useSecret(req.envId, req.owner, req.name);
  const owner = useResource(req.envId, req.owner === "shared" ? undefined : req.owner);
  const env = useEnvironmentView(req.envId).data;
  const configured = secret?.rotation?.rotator;
  const [pick, setPick] = useState<Rotator>();
  const rotator = configured ?? pick ?? defaultRotator(req.name, owner?.kind);
  const [started, setStarted] = useState<RunView>();
  const plan = usePlan(req, configured ? undefined : rotator, open && !started && !isActive(secret?.active) && loaded);
  // The run shown stays once seen: when it ends, the list drops it from active but the dialog keeps its outcome.
  const found = [secret?.active, plan.data?.active].find((r) => isActive(r));
  if (!started && found) setStarted(found);
  const run = useRun(started?.id, started);
  const [error, setError] = useState<string | null>(null);
  const spring = useSpring("bouncy");

  const names = (id: string) => env?.resources.find((r) => r.id === id)?.name ?? id;
  const steps = run ? stepperOf(run) : PREVIEW;
  const details = run ? runDetails(run, names) : planDetails(rotator, req.name, plan.data);
  const live = run && isActive(run);

  const start = async () => {
    setError(null);
    try {
      const r = await rotationApi.rotate(req, configured ? undefined : rotator);
      putRun(r);
      setStarted(r);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const cancel = async () => {
    if (!run) return;
    const ok = await confirm({ title: `Cancel rotating ${req.name}?`, body: cancelNote(run), confirmLabel: "Cancel rotation", danger: true });
    if (!ok) return;
    try {
      putRun(await rotationApi.cancel(run.id));
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't cancel the rotation", description: errorText(e) });
    }
  };

  const notes: { key: string; node: ReactNode }[] = [];
  if (run) {
    if (run.waiting) notes.push({ key: `wait:${run.waiting}`, node: note("bg-warning/10 text-warning", run.waiting) });
    if (run.cancelAsked && live) notes.push({ key: "cancel", node: note("bg-tint/[0.05] text-fg-muted", "Cancel asked for: it stops at the next safe point.") });
    if (run.error) notes.push({ key: `err:${run.error}`, node: <ErrorNote text={run.state === "rolled-back" ? `${run.error} The old value is back and every service runs with it.` : run.error} /> });
    for (const w of run.warnings ?? []) notes.push({ key: `w:${w}`, node: note("bg-warning/10 text-warning", w) });
    if (run.state === "succeeded" && !run.warnings?.length) notes.push({ key: "ok", node: note("bg-live/10 text-live", `${req.name} has a new value and every service that reads it runs with it.`) });
  } else {
    if (plan.data?.busy) notes.push({ key: `busy:${plan.data.busy}`, node: note("bg-tint/[0.05] text-fg-muted", `It will wait: ${plan.data.busy}`) });
    for (const w of plan.data?.warnings ?? []) notes.push({ key: `w:${w}`, node: note("bg-warning/10 text-warning", w) });
    if (plan.error) notes.push({ key: "plan-err", node: <ErrorNote text={errorText(plan.error)} /> });
    if (error) notes.push({ key: `err:${error}`, node: <ErrorNote text={error} /> });
  }

  const go = (view: "schedule" | "history") => openRotation({ ...req, view });
  const title = !run ? `Rotate ${req.name}` : live ? `Rotating ${req.name}` : `${STATE_LABEL[run.state]}: ${req.name}`;
  const blocked = run ? cancelBlocked(run) : false;

  const footer = (
    <>
      <Button size="sm" variant="ghost" icon={CalendarClock} onClick={() => go("schedule")}>
        Schedule…
      </Button>
      <Button size="sm" variant="ghost" icon={History} onClick={() => go("history")}>
        History
      </Button>
      <span className="flex-1" />
      {run ? (
        <>
          {live && (
            <Button size="sm" variant="ghost" disabled={!!blocked} title={blocked || undefined} onClick={cancel}>
              Cancel rotation
            </Button>
          )}
          <Button size="sm" variant="primary" onClick={closeRotation} title={live ? "It keeps running; the variable's badge shows its progress" : undefined}>
            {live ? "Close" : "Done"}
          </Button>
        </>
      ) : (
        <>
          <Button size="sm" variant="ghost" onClick={closeRotation}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" icon={RotateCw} disabled={!loaded} onClick={start}>
            Rotate now
          </Button>
        </>
      )}
    </>
  );

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && closeRotation()}
      size="sm"
      title={title}
      description={run ? `${req.ownerName === "shared" ? "Shared" : req.ownerName} · started ${run.trigger === "schedule" ? "by its schedule" : "by hand"} ${time(run.createdAt)}` : "A new value replaces the old one. The old value keeps working until every service runs with the new one."}
      footer={footer}
    >
      <div className="flex flex-col">
        {/* The picker's row is kept while the run shows, so turning over never changes the height. */}
        {!configured && (
          <div className={run ? "pointer-events-none opacity-50 transition-opacity duration-200" : "transition-opacity duration-200"}>
            <Segmented<Rotator>
              size="sm"
              aria-label="How the new value is made"
              value={run?.rotator ?? rotator}
              onChange={setPick}
              items={[
                { value: "random", label: "Random" },
                { value: "database", label: "Database", disabled: owner?.kind === "database" ? undefined : "For a login of another database, set the database in Schedule… first" },
                { value: "hook", label: "Hook", disabled: "Set the hook's URL or function in Schedule… first" },
              ]}
            />
            <AnimatePresence mode="popLayout" initial={false}>
              <motion.p key={rotator} initial={{ opacity: 0, y: 3 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.08 } }} transition={spring} className="mt-1.5 mb-3 min-h-8 text-2xs leading-4 text-fg-subtle">
                {ROTATOR_HELP[rotator]}
              </motion.p>
            </AnimatePresence>
          </div>
        )}
        {configured && (
          <p className="mb-3 text-2xs leading-4 text-fg-subtle">
            {ROTATOR_HELP[configured]}
            {secret?.rotation?.everyDays ? ` Scheduled every ${secret.rotation.everyDays} days; rotating now restarts the count.` : ""}
          </p>
        )}
        <Stepper steps={steps} details={details} />
        <Notes items={notes} />
      </div>
    </Dialog>
  );
}
