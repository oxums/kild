// The restore wizard. Pick a backup → pick where (the same resource here by
// default; another environment's counterpart, or anything that fits; a
// mismatch says why) → watch the staged restore (preparing, restoring,
// verifying, ready; live events move each step) → "Swap in" after typing the
// target's name, which stages the change in the changeset bar, then Review.
// Errors read what / why / fix with Resume and Abort. Restore is staged like
// any change (docs/08 "Backups"): nothing touches the live data until deploy.
import { useQuery } from "@tanstack/react-query";
import { ArchiveRestore, ArrowLeft, Check, CircleCheck, Layers } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useReducer, useState } from "react";
import { envQuery, projectsQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { NodeIcon } from "@/canvas/NodeIcon";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { backups } from "./api";
import { backupable, counterpart, problemOf, restoreInput, restoreProgress, stepsOf, subjectOf, targetMismatch, tierChips, wizard, type Moment, type Subject, type WizardStep } from "./logic";
import * as ops from "./ops";
import { ProblemCard, RestoreTestBadge, StateDot, Stepper, TierChips } from "./parts";
import { PitrHelp, WizardMoments } from "./pitr/PitrSection";
import { isGroup } from "@/data/ha/parts";
import { Preview } from "./pitr/Preview";
import { stamp } from "./pitr/time";
import { putRestore, useRestores, useTimeline } from "./queries";
import { queryClient } from "@/app/queryClient";
import { setBackupsUi } from "./store";
import type { Backup, Problem, Restore } from "./types";

const when = new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
const STEPS: { id: WizardStep; label: string }[] = [
  { id: "backup", label: "Backup" },
  { id: "target", label: "Target" },
  { id: "progress", label: "Restore" },
];

export function RestoreWizard({ envId, subject, backupId, moment, restoreId, open, onClose }: { envId: string; subject?: Subject; backupId?: string; moment?: Moment; restoreId?: string; open: boolean; onClose(): void }) {
  const [s, dispatch] = useReducer(wizard, { step: restoreId ? "progress" : backupId || moment ? "target" : "backup", backupId, moment, restoreId, targetEnvId: envId, targetResourceId: subject?.resourceId });
  const view = useQuery(envQuery(envId)).data;
  const [picked, setPicked] = useState<Subject | undefined>(subject);
  const subj = picked;
  const restores = useRestores(s.targetEnvId ?? envId).data;
  const restore = restores?.find((r) => r.id === s.restoreId);
  const reduce = useReduce();
  const spring = useSpring("snappy");
  const dir = s.step === "backup" ? -1 : 1;

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={subj ? `Restore ${subj.name}` : "Restore from a backup"}
      description={<WizardSteps step={s.step} moment={!!s.moment || !!restore?.targetTime} />}
    >
      <div className="relative min-h-[380px]">
        <AnimatePresence mode="wait" initial={false} custom={dir}>
          <motion.div
            key={s.step}
            initial={{ opacity: 0, x: reduce ? 0 : 16 * dir }}
            animate={{ opacity: 1, x: 0 }}
            exit={{ opacity: 0, x: reduce ? 0 : -16 * dir }}
            transition={spring}
          >
            {s.step === "backup" &&
              (subj ? (
                <>
                  <WizardMoments subject={subj} initial={s.moment} onRestore={(m) => dispatch({ type: "pickMoment", moment: m })} />
                  <PickBackup subject={subj} value={s.backupId} onPick={(id) => dispatch({ type: "pickBackup", id })} />
                </>
              ) : (
                <PickSubject view={view} onPick={(x) => setPicked(x)} />
              ))}
            {s.step === "target" && subj && (s.backupId || s.moment) && (
              <PickTarget
                subject={subj}
                backupId={s.backupId}
                moment={s.moment}
                envId={s.targetEnvId ?? envId}
                resourceId={s.targetResourceId}
                onEnv={(e, rid) => dispatch({ type: "pickTarget", envId: e, resourceId: rid })}
                onResource={(id) => dispatch({ type: "pickResource", id })}
                onBack={() => dispatch({ type: "back" })}
                onStarted={(r) => {
                  putRestore(queryClient, r);
                  dispatch({ type: "started", restoreId: r.id });
                }}
              />
            )}
            {s.step === "progress" && (restore ? <Progress restore={restore} onClose={onClose} /> : <ProgressSkeleton />)}
          </motion.div>
        </AnimatePresence>
      </div>
    </Dialog>
  );
}

function WizardSteps({ step, moment }: { step: WizardStep; moment: boolean }) {
  const at = STEPS.findIndex((x) => x.id === step);
  return (
    <span className="mt-1 flex items-center gap-1.5 text-2xs" aria-label={`Step ${at + 1} of 3`}>
      {STEPS.map((x, i) => (
        <span key={x.id} className="flex items-center gap-1.5">
          {i > 0 && <span className={cn("h-px w-5 transition-colors duration-300", i <= at ? "bg-fg-muted" : "bg-line")} />}
          <span className={cn("transition-colors duration-200", i === at ? "text-fg" : i < at ? "text-fg-muted" : "text-fg-faint")}>{i === 0 && moment ? "Moment" : x.label}</span>
        </span>
      ))}
    </span>
  );
}

function PickSubject({ view, onPick }: { view: EnvironmentView | undefined; onPick(s: Subject): void }) {
  const list = backupable(view);
  return (
    <div className="flex flex-col gap-1">
      <p className="mb-2 text-xs text-fg-muted">Which resource's backups?</p>
      {list.map((r) => (
        <button key={r.id} type="button" onClick={() => { const x = subjectOf(view, r.id); if (x) onPick(x); }} className="k-ring flex h-10 items-center gap-2.5 rounded-md px-2.5 text-left text-[13px] transition-[background-color,scale] duration-150 hover:bg-tint/[0.04] active:scale-[0.99]">
          <NodeIcon icon={r.icon} name={r.name} size={18} />
          <span className="flex-1 truncate">{r.name}</span>
          <span className="font-mono text-2xs text-fg-subtle">{r.kind}</span>
        </button>
      ))}
      {!list.length && <p className="text-xs text-fg-subtle">Nothing in this environment keeps data yet: add a database or a volume first.</p>}
    </div>
  );
}

function PickBackup({ subject, value, onPick }: { subject: Subject; value?: string; onPick(id: string): void }) {
  const q = useTimeline(subject.envId, subject.resourceId);
  const items = (q.data?.pages.flatMap((p) => p.items) ?? []).filter((b) => b.state === "succeeded" && b.method !== "base");
  if (q.isPending)
    return (
      <div className="flex flex-col gap-1.5">
        {Array.from({ length: 6 }, (_, i) => (
          <Skeleton key={i} className="h-11 rounded-md" />
        ))}
      </div>
    );
  if (!q.data)
    return <ProblemCard problem={{ code: "load", what: "Couldn't load the backups", why: q.error?.message, fix: "Check the connection, then press Retry." }} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />;
  if (!items.length) return <p className="py-10 text-center text-xs text-fg-subtle">{subject.name} has no finished backups to restore. Back it up first.</p>;
  return (
    <div className="flex max-h-[420px] flex-col gap-0.5 overflow-y-auto">
      <p className="mb-2 text-xs text-fg-muted">Pick the backup to restore. Only finished backups are listed; pinned and tested ones are marked.</p>
      {items.map((b, i) => (
        <BackupChoice key={b.id} b={b} selected={value ? value === b.id : i === 0} onPick={() => onPick(b.id)} />
      ))}
      {q.hasNextPage && (
        <Button size="xs" variant="ghost" className="mt-1 self-center" onClick={() => q.fetchNextPage()}>
          Older backups
        </Button>
      )}
    </div>
  );
}

function BackupChoice({ b, selected, onPick }: { b: Backup; selected: boolean; onPick(): void }) {
  return (
    <button
      type="button"
      onClick={onPick}
      className={cn(
        "k-ring flex h-11 shrink-0 items-center gap-2.5 rounded-md px-2.5 text-left transition-[background-color,box-shadow,scale] duration-150 active:scale-[0.99]",
        selected ? "bg-accent/10 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_45%,transparent)]" : "hover:bg-tint/[0.04]",
      )}
    >
      <StateDot tone="live" />
      <span className="w-36 shrink-0 font-mono text-xs text-fg tabular">{when.format(new Date(b.createdAt))}</span>
      <span className="min-w-0 flex-1 truncate text-xs text-fg-muted">{b.note || ago(b.createdAt)}</span>
      {b.pinned && <span className="text-2xs text-warning">pinned</span>}
      <span className="contents max-sm:hidden">
        <TierChips tiers={tierChips(b.tiers)} />
      </span>
      <RestoreTestBadge test={b.restoreTest} />
      <span className="w-14 text-right font-mono text-xs text-fg-muted tabular">{bytes(b.storedBytes)}</span>
      <span className="grid size-4 place-items-center">{selected && <Check size={14} className="text-accent" />}</span>
    </button>
  );
}

function PickTarget({
  subject,
  backupId,
  moment,
  envId,
  resourceId,
  onEnv,
  onResource,
  onBack,
  onStarted,
}: {
  subject: Subject;
  backupId?: string;
  moment?: Moment;
  envId: string;
  resourceId?: string;
  onEnv(envId: string, rid?: string): void;
  onResource(id: string): void;
  onBack(): void;
  onStarted(r: Restore): void;
}) {
  const projects = useQuery(projectsQuery).data;
  const sourceView = useQuery(envQuery(subject.envId)).data;
  const view = useQuery(envQuery(envId)).data;
  const backup = useQuery({ queryKey: ["backups", "one", backupId], queryFn: () => backups.backup(backupId!), enabled: !!backupId }).data;
  const [problem, setProblem] = useState<Problem | null>(null);
  const projectId = projects?.environments.find((e) => e.id === subject.envId)?.projectId;
  const envs = projects?.environments.filter((e) => e.projectId === projectId) ?? [];
  const source = sourceView?.resources.find((r) => r.id === subject.resourceId);
  // A moment is restored from the archive's base backup; the server picks which one.
  const from = moment ? { method: "base" as const, engine: "postgres", resourceName: subject.name } : backup;
  const machine = subject.kind === "vm"; // never written over: its backup becomes a second machine
  const candidates = backupable(view).filter((r) => (from?.method === "dump" || from?.method === "base" ? r.kind === "database" : machine ? r.kind === "vm" : r.kind !== "database" && r.kind !== "vm"));
  const target = view?.resources.find((r) => r.id === resourceId);
  const mismatch = from ? targetMismatch(from, target) : null;
  const sameEnv = envId === subject.envId;

  const start = async () => {
    setProblem(null);
    try {
      onStarted(await backups.createRestore(restoreInput({ backupId, moment }, subject, envId, resourceId!)));
    } catch (err) {
      setProblem(problemOf(err));
    }
  };

  return (
    <div className="flex flex-col gap-4">
      {backup || moment ? (
        <div className="flex items-center gap-2.5 rounded-md bg-surface-2 px-3 py-2 text-xs shadow-[0_0_0_1px_var(--color-line)]">
          <ArchiveRestore size={14} className="text-fg-subtle" />
          <span className="text-fg-muted">From</span>
          <span className="shrink-0 font-mono text-fg tabular">{moment ? stamp(Date.parse(moment.targetTime), localZone()) : when.format(new Date(backup!.createdAt))}</span>
          <span className="truncate text-fg-subtle">{moment ? `${subject.name} · ${new Date(moment.targetTime).toISOString().slice(0, 19).replace("T", " ")} UTC` : `${backup!.resourceName} · ${backup!.engine || backup!.method} · ${bytes(backup!.storedBytes)}`}</span>
          <span className="flex-1" />
          <Button size="xs" variant="ghost" icon={ArrowLeft} onClick={onBack}>
            Change
          </Button>
        </div>
      ) : (
        <Skeleton className="h-10 rounded-md" />
      )}
      <div className="grid grid-cols-2 gap-3">
        <Field label="Environment" hint={sameEnv ? "This environment" : "Restoring across environments: the source stays untouched"}>
          <Select
            aria-label="Target environment"
            value={envId}
            onChange={(e) => {
              const v = queryClient.getQueryData<EnvironmentView>(envQuery(e).queryKey);
              onEnv(e, e === subject.envId ? subject.resourceId : source && counterpart(source, v)?.id);
              // Fetch the other environment's resources, then pick its counterpart.
              if (!v) void queryClient.fetchQuery(envQuery(e)).then((nv) => source && onEnv(e, counterpart(source, nv)?.id));
            }}
            items={envs.map((e) => ({ value: e.id, label: e.name, badge: e.id === subject.envId ? "current" : e.protected ? "protected" : undefined, badgeTone: e.protected ? ("warn" as const) : ("neutral" as const) }))}
          />
        </Field>
        <Field label={machine ? "Beside" : "Restore into"} error={resourceId && mismatch ? "Doesn't fit this backup" : undefined} hint={target ? (machine ? "It is not touched: the new machine takes its network and settings" : target.id === subject.resourceId ? "The same resource" : target.name === subject.name ? "Its counterpart here" : "Another resource") : "Pick a resource"}>
          <Select
            aria-label="Target resource"
            value={resourceId ?? null}
            onChange={onResource}
            placeholder={view ? (candidates.length ? "Pick a resource…" : "Nothing here fits") : "Loading…"}
            items={candidates.map((r) => ({ value: r.id, label: r.name, icon: <NodeIcon icon={r.icon} name={r.name} size={16} />, description: r.kind, badge: r.id === subject.resourceId ? "same" : undefined, badgeTone: "accent" as const }))}
          />
        </Field>
      </div>
      <AnimatePresence initial={false} mode="popLayout">
        {resourceId && mismatch ? (
          <motion.p key="mm" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} className="rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-warning">
            {mismatch}
          </motion.p>
        ) : (
          <motion.div key="how" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="flex gap-2.5 rounded-md bg-surface-2 px-3 py-2.5 text-xs text-pretty text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
            <Layers size={14} className="mt-0.5 shrink-0 text-fg-subtle" />
            {moment ? (
              <span>
                Kild rebuilds {subject.name} as it was at that moment, in a <b className="font-medium text-fg">separate copy</b> you can look into. {target?.name ?? "The target"} keeps running on its current data until you swap the copy in{isGroup(target) ? "" : " and deploy the change"}.
              </span>
            ) : machine ? (
              <span>
                Kild makes a <b className="font-medium text-fg">second machine</b> from the backup, without the domains of the first. {target?.name ?? "The machine"} is not touched. The new one stays off until you deploy the change, which starts it. From then on its jobs and timers run too, beside those of the first: look at it, then delete the one you do not need.
              </span>
            ) : (
              <span>
                Kild first backs up {target?.name ?? "the target"}'s current data, then restores into a <b className="font-medium text-fg">staged copy</b> and checks it. {target?.name ?? "The target"} keeps running on its current data until you swap the copy in{isGroup(target) ? "" : " and deploy the change"}.
              </span>
            )}
          </motion.div>
        )}
      </AnimatePresence>
      {problem && <ProblemCard problem={problem} actions={moment && <PitrHelp />} />}
      <div className="flex justify-end gap-2 border-t border-line pt-3">
        <Button variant="primary" icon={ArchiveRestore} disabled={!resourceId || !!mismatch || !from} onClick={start}>
          {moment ? "Restore a copy to look at" : machine ? "Restore as a new machine" : "Start restore"}
        </Button>
      </div>
    </div>
  );
}

function ProgressSkeleton() {
  return (
    <div className="flex flex-col gap-3">
      <Skeleton className="h-1.5 rounded-full" />
      {Array.from({ length: 5 }, (_, i) => (
        <Skeleton key={i} className="h-10 rounded-md" />
      ))}
    </div>
  );
}

export function Progress({ restore: r, onClose }: { restore: Restore; onClose(): void }) {
  const [typed, setTyped] = useState("");
  const [staged, setStaged] = useState(r.state === "swapped");
  const spring = useSpring("snappy");
  const bouncy = useSpring("bouncy");
  const pct = restoreProgress(r);
  const ready = r.state === "ready";
  const ok = typed === r.targetResourceName;
  // Restored to a moment: the copy runs, so look before you swap.
  const look = ready && !staged && !!r.targetTime;
  // A high-availability group has nothing to stage: it restarts from the copy at once.
  const target = useQuery(envQuery(r.targetEnvironmentId)).data?.resources.find((x) => x.id === r.targetResourceId);
  const group = isGroup(target);
  const machine = target?.kind === "vm";

  const swap = async () => {
    if (await ops.swapRestore(r, typed)) setStaged(true);
  };

  return (
    <div className={cn("grid", look ? "grid-cols-[minmax(0,1fr)] gap-4" : "grid-cols-[minmax(0,1fr)] gap-6 sm:grid-cols-[minmax(0,1fr)_240px]")}>
      {look && <Preview restore={r} />}
      <div className={look ? "hidden" : "flex flex-col gap-4"}>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated bar */}
        <div className="h-1.5 overflow-hidden rounded-full bg-surface-3" role="progressbar" aria-label="Restore progress" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(pct * 100)}>
          <motion.div className={cn("h-full w-full origin-left rounded-full", r.state === "failed" ? "bg-crashed" : r.state === "aborted" ? "bg-old" : "bg-live")} initial={false} animate={{ scaleX: pct }} transition={spring} />
        </div>
        <Stepper steps={stepsOf(r)} />
        {r.error && (
          <ProblemCard
            problem={r.error}
            actions={
              <>
                {r.targetTime && <PitrHelp />}
                <Button size="sm" variant="ghost" onClick={async () => (await ops.abortRestore(r)) && onClose()}>
                  Abort…
                </Button>
                {r.resumable && (
                  <Button size="sm" variant="primary" onClick={() => ops.resumeRestore(r)}>
                    Resume
                  </Button>
                )}
              </>
            }
          />
        )}
      </div>
      <div className={cn("flex flex-col gap-3 border-line", look ? "border-t pt-4" : "max-sm:border-t max-sm:pt-4 sm:border-l sm:pl-5")}>
        <AnimatePresence mode="wait" initial={false}>
          {staged || r.state === "swapped" ? (
            <motion.div key="staged" initial={{ opacity: 0, scale: 0.94 }} animate={{ opacity: 1, scale: 1 }} transition={bouncy} className="flex flex-col items-start gap-2">
              <CircleCheck size={22} className="text-live" />
              <p className="text-[13px] text-fg">{group ? "Swapped in" : "Staged in the changeset bar"}</p>
              <p className="text-xs text-pretty text-fg-muted">{group ? `The high-availability group of ${r.targetResourceName} restarts from the restored copy now, and its other members copy it again.` : machine ? `Deploying the change starts the restored machine beside ${r.targetResourceName}. Until then it stays off. Discard it there to drop it.` : `${r.targetResourceName} switches to the restored data when you deploy the change. Discard it there to keep the current data.`}</p>
              <Button
                variant="primary"
                className="mt-1"
                onClick={() => {
                  onClose();
                  if (!group) setBackupsUi({ review: r.targetEnvironmentId, sheet: null });
                }}
              >
                {group ? "Done" : "Review changes"}
              </Button>
            </motion.div>
          ) : ready ? (
            <motion.div key="swap" initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="flex flex-col gap-2">
              <p className="text-[13px] text-fg">{machine ? "Ready to add" : "Ready to swap in"}</p>
              <p className="text-xs text-pretty text-fg-muted">{machine ? <>This stages a second machine made from the backup. It stays off until you deploy the change, which starts it. {r.targetResourceName} is not touched.</> : <>{group ? <><b className="font-medium text-warning">This is live at once.</b> {r.targetResourceName} is a high-availability group: it restarts from the restored copy, and there is no change to review first.</> : <>This stages a change that points {r.targetResourceName} at the restored copy.</>} {r.preRestoreBackupId ? "Its current data is kept as the backup taken before the restore." : "Its current data stays in the continuous archive, and its old volume is kept."}</>}</p>
              <Field label={<>Type <span className="font-mono text-fg">{r.targetResourceName}</span> to confirm</>} htmlFor="bk-swap">
                <Input id="bk-swap" mono autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} onKeyDown={(e) => e.key === "Enter" && ok && void swap()} aria-invalid={typed !== "" && !ok ? true : undefined} />
              </Field>
              <Button variant={machine ? "primary" : "danger"} disabled={!ok} onClick={swap}>
                {machine ? "Add the machine" : "Swap in"}
              </Button>
              <Button variant="ghost" size="sm" onClick={async () => (await ops.abortRestore(r)) && onClose()}>
                {look ? "Discard…" : "Abort…"}
              </Button>
            </motion.div>
          ) : r.state === "aborted" ? (
            <motion.p key="ab" initial={{ opacity: 0 }} animate={{ opacity: 1 }} className="text-xs text-fg-muted">
              Aborted. {r.targetResourceName} keeps its current data.
            </motion.p>
          ) : r.state === "failed" ? (
            <motion.p key="fail" initial={{ opacity: 0 }} animate={{ opacity: 1 }} className="text-xs text-fg-muted">
              Stopped. {r.targetResourceName} keeps its current data. {r.resumable ? "Fix the cause, then Resume from the failed step." : "Abort and start a new restore."}
            </motion.p>
          ) : (
            <motion.div key="run" initial={{ opacity: 0 }} animate={{ opacity: 1 }} className="flex flex-col gap-2 text-xs text-fg-muted">
              <p className="text-pretty">{machine ? "Making a second machine from the backup." : "Restoring into a staged copy."} You can close this: the restore keeps going, and its badge on {r.targetResourceName} brings you back.</p>
              <Button size="sm" variant="ghost" className="self-start" onClick={async () => (await ops.abortRestore(r)) && onClose()}>
                Abort…
              </Button>
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </div>
  );
}
