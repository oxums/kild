// Moving a volume, and the service it belongs to, to another node (D356): the
// choice with what it means, the move while it runs, and how it ended. When
// the node does not answer, the ways on instead. The server says which of
// these it is (placement-logic moveView); closing never stops a move, and
// opening it again shows where it is.
//
// Research: Railway's region change (the volume moves along, a warning, and the
// downtime apart from the size: docs.railway.com/deployments/regions,
// railway.com/changelog/2024-10-25-faster-volume-migrations), NN/g on progress
// indicators (a share done over ten seconds, rounded estimates, the steps, a
// way to stop: nngroup.com/articles/progress-indicators).
import { ArchiveRestore, Check, Circle, CircleCheck, Info, Trash2, Undo2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { Checkbox } from "@/envs/parts";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Sheet } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { BringBack } from "./LostNode";
import { clock } from "./logic";
import { deleteCopy, restoreElsewhere } from "./move-ops";
import { closeMove, openMove, useMoveUi } from "./move-store";
import { sentence } from "./parts";
import { placementApi, type Move, type MoveBody, type MovePlan } from "./placement-api";
import { about, canCancel, copied, days, firstTarget, guessEnd, moveEnd, moveSteps, moveTime, moveView, moving, sent, targetRows, total, volumeNames, type MoveStep, type TargetRow } from "./placement-logic";
import { applyMove, useMovePlan, usePlacementOptions, useVolumePlace } from "./placement-queries";
import { useIsAdmin, useNodeList } from "./queries";

/** seq: which opening this is, so "Move back" starts a new choice in the same sheet. */
export function MoveSheet({ envId, volumeId, asked, seq, open, onClose }: { envId: string; volumeId: string; asked?: string; seq: number; open: boolean; onClose(): void }) {
  const q = useMovePlan(envId, volumeId, open);
  const p = q.data;
  const { ended } = useMoveUi();
  // The last a move said of itself: how it ended is told from it when its last event was missed.
  const [last, setLast] = useState<{ seq: number; move: Move }>();
  if (p?.move && p.move !== last?.move) setLast({ seq, move: p.move });
  const end = ended ?? (last?.seq === seq && p && !p.move && !q.isFetching ? guessEnd(last.move, p) : null);
  const view = p && moveView(p, end);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <Sheet open={open} onOpenChange={(o) => !o && onClose()} title={title(p, view, end)} description={p && describe(p, view)}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.div
          key={`${seq}:${view ?? "loading"}`}
          initial={{ opacity: 0, y: reduce ? 0 : 6 }}
          animate={{ opacity: 1, y: 0 }}
          exit={{ opacity: 0, transition: { duration: 0.1 } }}
          transition={spring}
          className="flex min-h-full flex-col gap-5"
        >
          {!p || !view ? (
            q.error ? (
              <Problem error={q.error} onRetry={() => q.refetch()} />
            ) : (
              <Loading />
            )
          ) : view === "progress" ? (
            <Progress envId={envId} m={p.move!} />
          ) : view === "ended" ? (
            <Ended envId={envId} volumeId={volumeId} m={end!} />
          ) : view === "lost" ? (
            <Lost envId={envId} p={p} asked={asked} />
          ) : (
            <Pick envId={envId} p={p} asked={asked} cannot={view === "cannot"} />
          )}
        </motion.div>
      </AnimatePresence>
    </Sheet>
  );
}

const title = (p: MovePlan | undefined, view: string | undefined, end: Move | null) =>
  !p ? "Move to another node" : view === "progress" ? `Moving ${moving(p.move!)} to ${p.move!.toName}` : view === "ended" ? moveEnd(end!, 0).title : view === "lost" ? `${p.fromName} does not answer` : `Move ${moving(p)} to another node`;

function describe(p: MovePlan, view: string | undefined): ReactNode {
  if (view === "progress") return "You can close this. It goes on, and a message says how it ended.";
  if (view === "ended") return undefined;
  const holds = p.service ? `${p.service} and its data (${volumeNames(p)})` : volumeNames(p);
  return view === "lost" ? `${holds} ${p.service ? "are" : "is"} on it.` : `${holds} ${p.service ? "are" : "is"} on ${p.fromName} now.`;
}

function Loading() {
  return (
    <div aria-busy className="flex flex-col gap-2">
      <Skeleton className="h-3.5 w-16" />
      <Skeleton className="h-11 w-full rounded-md" />
      <Skeleton className="h-11 w-full rounded-md" />
      <Skeleton className="mt-3 h-20 w-full rounded-md" />
    </div>
  );
}

const heading = "text-xs font-medium text-fg-muted";
/** The buttons stay in sight at the bottom, as a sheet's footer does. -bottom-4: over the sheet's own padding, or what scrolls shows below them. */
const Actions = ({ children }: { children: ReactNode }) => <div className="sticky -bottom-4 z-10 -mx-5 mt-auto -mb-4 flex items-center justify-end gap-2 border-t border-line bg-surface px-5 py-3">{children}</div>;

const Note = ({ children }: { children: ReactNode }) => (
  <p className="flex gap-2 text-xs text-pretty text-fg-muted">
    <Info size={13} aria-hidden className="mt-0.5 shrink-0 text-fg-subtle" />
    <span className="min-w-0">{children}</span>
  </p>
);

// ---------------------------------------------------------------- the target

/** Free disk per machine. Only admins see the machines' numbers. */
function useFree(): (node: string) => string {
  const nodes = useNodeList(useIsAdmin() === true).data?.nodes;
  return (id) => {
    const free = nodes?.find((n) => n.id === id)?.usage?.diskFree;
    return free ? `${bytes(free)} free` : "";
  };
}

function Targets({ rows, value, onChange }: { rows: TargetRow[]; value: string | undefined; onChange(node: string): void }) {
  const spring = useSpring("bouncy");
  const free = useFree();
  const now = useNow();
  return (
    <fieldset className="flex min-w-0 flex-col gap-1">
      <legend className={cn(heading, "mb-1.5")}>To</legend>
      {rows.map((r) => {
        const on = value === r.node;
        return (
          <label
            key={r.node}
            className={cn("relative flex min-h-11 items-center gap-3 rounded-md px-3 py-1.5 transition-[background-color,scale] duration-150 ease-out select-none", r.why ? "cursor-not-allowed" : "cursor-pointer active:scale-[0.99]", on ? "bg-tint/[0.06]" : !r.why && "hover:bg-tint/[0.03]")}
          >
            <input type="radio" name="move-to" value={r.node} checked={on} disabled={!!r.why} onChange={() => onChange(r.node)} className="peer sr-only" />
            <span
              aria-hidden
              className={cn(
                "grid size-4 shrink-0 place-items-center rounded-full transition-[box-shadow,opacity] duration-150 peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
                on ? "shadow-[inset_0_0_0_1.5px_var(--color-fg)]" : "shadow-[inset_0_0_0_1.5px_var(--color-line-strong)]",
                r.why && "opacity-40",
              )}
            >
              <motion.span initial={false} animate={{ scale: on ? 1 : 0, opacity: on ? 1 : 0 }} transition={spring} className="size-2 rounded-full bg-fg" />
            </span>
            <span className="min-w-0 flex-1">
              <span title={r.name} className={cn("block truncate text-[13px] leading-[18px]", r.why ? "text-fg-muted" : "text-fg")}>{r.name}</span>
              <span className="block text-2xs leading-4 text-pretty text-fg-subtle">{r.why ? sentence(r.why) : [r.detail, r.keptAt && `has its copy from ${clock(r.keptAt, now)}`].filter(Boolean).join(" · ")}</span>
            </span>
            <span className="tabular shrink-0 font-mono text-2xs text-fg-subtle">{free(r.node)}</span>
          </label>
        );
      })}
      {rows.length > 0 && rows.every((r) => r.why) && <p className="px-3 pt-1 text-xs text-pretty text-warning">No node can take it now. Each one says why: change that, or add a node.</p>}
    </fieldset>
  );
}

/** The chosen machine and the list to choose it from. A choice that stopped fitting falls back to the first that does. */
function useTarget(p: MovePlan, asked: string | undefined) {
  const rows = targetRows(p, usePlacementOptions().data);
  const [picked, setPicked] = useState(asked);
  const node = firstTarget(rows, picked);
  return { target: rows.find((r) => r.node === node), list: <Targets rows={rows} value={node} onChange={setPicked} /> };
}

/** Every message of a move, with its fix. */
const MOVE_HELP = "../site/src/content/docs/guides/nodes.mdx#moving-a-volume";

/** Starts a move; what the server says against it is shown above the buttons. */
function useStart(envId: string, p: MovePlan) {
  const [error, setError] = useState<unknown>();
  const run = async (what: () => Promise<unknown>) => {
    setError(undefined);
    try {
      await what();
    } catch (e) {
      setError(e);
    }
  };
  const start = (body: MoveBody, confirmed = "true") =>
    run(async () => {
      const { move } = await placementApi.move(envId, p.volumeId, body, confirmed);
      if (move) applyMove(move);
    });
  return {
    run,
    start,
    problem: error !== undefined && (
      <div className="flex flex-col gap-1.5">
        <Problem error={error} />
        <DocsLink href={MOVE_HELP} className="self-start text-xs">
          What it means and how to fix it
        </DocsLink>
      </div>
    ),
  };
}

/** The copy an earlier move left on the target may be older than the data now, or newer (its node was lost meanwhile): which one counts is a person's choice. */
const oldCopy = (p: MovePlan, t: TargetRow) =>
  confirm({
    title: `Start ${moving(p)} from the old copy on ${t.name}?`,
    body: `It is from ${clock(t.keptAt, Date.now())} (${ago(t.keptAt!)}). What was written on ${p.fromName} after that is not in it, and stays on ${p.fromName}.`,
    confirmLabel: "Start from the old copy",
    danger: true,
  });

// ---------------------------------------------------------------- choose, and what it means

function Pick({ envId, p, asked, cannot }: { envId: string; p: MovePlan; asked?: string; cannot: boolean }) {
  const { target, list } = useTarget(p, asked);
  const { run, start, problem } = useStart(envId, p);
  const [old, setOld] = useState(false);
  const spring = useSpring("snappy");
  const now = useNow();
  const there = old && !!target?.keptAt;
  const locked = !there && !!target?.keptForGood;
  return (
    <>
      {cannot && (
        <div role="note" className="rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-fg select-text">
          <span className="font-medium">Its files cannot be copied to another node.</span> {sentence(p.cannotCopy!)} {p.backup ? "It can be restored from its backup there instead." : "Back it up first, then it can be restored from that on another node."}
        </div>
      )}
      {list}
      {(p.volumes.length > 1 || p.service) && !cannot && (
        <section className="flex flex-col gap-1.5">
          <h3 className={heading}>Moves together</h3>
          <ul className="flex flex-col rounded-md bg-surface-2/60 px-3 text-xs shadow-[inset_0_0_0_1px_var(--color-line)]">
            {p.service && (
              <li className="flex h-8 items-center justify-between gap-3">
                <span className="truncate text-fg">{p.service}</span>
                <span className="shrink-0 text-fg-subtle">{p.running ? "runs now" : "does not run now"}</span>
              </li>
            )}
            {p.volumes.map((v) => (
              <li key={v.id} className="flex h-8 items-center justify-between gap-3 not-first:border-t not-first:border-line/60">
                <span className="truncate text-fg">{v.name}</span>
                <span className="tabular shrink-0 font-mono text-2xs text-fg-subtle">{bytes(v.bytes)}</span>
              </li>
            ))}
          </ul>
        </section>
      )}
      <AnimatePresence initial={false}>
        {!cannot && target?.keptAt && (
          <motion.section key="with" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
            <h3 className={cn(heading, "pb-1.5")}>Which data? {target.name} still has a copy from before</h3>
            {/* pb: its outline is drawn outside of it. */}
            <div className="pb-0.5">
            <Segmented<"now" | "old">
              size="sm"
              aria-label="What it starts with there"
              value={there ? "old" : "now"}
              onChange={(v) => setOld(v === "old")}
              items={[
                { value: "now", label: "The data as it is now", title: target.keptForGood ? "Once the copy there is deleted" : "The old copy there is written over" },
                { value: "old", label: `From ${clock(target.keptAt, now)}`, title: `Uses the copy that is there. What was written since then stays on ${p.fromName}` },
              ]}
            />
            </div>
          </motion.section>
        )}
      </AnimatePresence>
      {!cannot && (
        <div className="flex flex-col gap-2">
          <Note>
            {locked
              ? `The copy on ${target!.name} may hold data nothing else has. It is never written over: use it, or delete it first.`
              : there
                ? `Nothing is copied.${p.running ? ` ${moving(p)} is stopped for ${about(p.downSeconds)}.` : ""}`
                : moveTime(p)}
          </Note>
          <Note>
            If anything goes wrong it stays on {p.fromName} with its data.
            {there ? ` What is there now is kept until you delete it, so you can move back.` : !p.shared && p.keepSeconds > 0 && ` The old copy there is kept for ${days(p.keepSeconds)}, so you can move back.`}
          </Note>
        </div>
      )}
      {problem}
      <Actions>
        <Button variant="ghost" onClick={closeMove}>
          Cancel
        </Button>
        {cannot ? (
          <Button variant="primary" icon={ArchiveRestore} disabled={!target || !p.backup} onClick={() => run(() => restoreElsewhere(envId, p, target!))}>
            Restore on {target?.name ?? "another node"}…
          </Button>
        ) : locked ? (
          <Button icon={Trash2} onClick={() => run(() => deleteCopy(envId, p.volumeId, volumeNames(p), { node: target!.node, nodeName: target!.name, at: target!.keptAt! }))}>
            Delete the copy on {target!.name}…
          </Button>
        ) : (
          // The sheet has said all of it, so this is the confirmation.
          <Button variant="primary" disabled={!target} onClick={async () => (!there || (await oldCopy(p, target))) && start({ to: target!.node, data: there ? "there" : "copy" })}>
            Move to {target?.name ?? "another node"}
            {there && "…"}
          </Button>
        )}
      </Actions>
    </>
  );
}

// ---------------------------------------------------------------- its node does not answer

function Lost({ envId, p, asked }: { envId: string; p: MovePlan; asked?: string }) {
  const now = useNow();
  const { target, list } = useTarget(p, asked);
  const { run, start, problem } = useStart(envId, p);
  const [off, setOff] = useState(false);
  const [typed, setTyped] = useState("");
  const what = moving(p);
  const volume = p.volumes.find((v) => v.id === p.volumeId)?.name ?? volumeNames(p);
  // `target &&`, not `target!`, in the handlers: the React Compiler takes the latter as proof that there is one and reads it while rendering.
  const there = (variant: "primary" | "danger") => (
    <Button variant={variant} size={variant === "danger" ? "sm" : undefined} className="self-start" disabled={!off || !target} onClick={() => target && start({ to: target.node, data: "there", sourceIsOff: true })}>
      Start on {target?.name ?? "another node"}
    </Button>
  );
  const switchedOff = (
    <label className="flex cursor-pointer gap-2.5 text-xs text-pretty text-fg-muted select-none">
      <Checkbox checked={off} onChange={setOff} />
      <span>
        <span className="text-fg">I switched {p.fromName} off.</span> Its data is on storage every node reaches. {p.fromName} may still be running and writing to it, and two writers would damage it.
      </span>
    </label>
  );
  return (
    <>
      <p className="text-xs text-pretty text-fg-muted">
        Since {clock(p.since, now)}
        {p.since && ` (${ago(p.since, now)})`}. {what} is not started elsewhere by itself, because it would start without its data.
      </p>
      <section className="flex flex-col gap-2.5">
        <h3 className="text-[13px] font-medium text-fg">Bring it back: nothing is lost</h3>
        <BringBack node={p.fromName} data />
      </section>
      <section className="flex flex-col gap-3 border-t border-line pt-4">
        <h3 className="text-[13px] font-medium text-fg">Or start it on another node</h3>
        {list}
        {p.shared ? (
          switchedOff
        ) : p.backup ? (
          <Note>
            The newest backup is from <b className="font-medium text-fg">{clock(p.backup.at, now)}</b> ({ago(p.backup.at, now)}). What was written after that is only on {p.fromName}.
          </Note>
        ) : (
          <Note>
            There is no backup of it, so it cannot be restored: its data is only on {p.fromName}. Bring that node back, or {target?.keptAt && !p.cannotCopy ? "start from the old copy below" : "start over with an empty volume below"}.
          </Note>
        )}
        {!p.shared && (
          <div className="flex flex-col gap-3">
            {p.cannotCopy && (
              <Disclosure label="Its storage is one that every node reaches">
                <div className="flex flex-col gap-2 pt-1">
                  {switchedOff}
                  {there("danger")}
                </div>
              </Disclosure>
            )}
            {target?.keptAt && !p.cannotCopy && (
              <Button size="sm" className="self-start" onClick={async () => (await oldCopy(p, target)) && start({ to: target.node, data: "there" })}>
                Start from the old copy of {clock(target.keptAt, now)}…
              </Button>
            )}
            {!target?.keptAt && (
              <Disclosure label="Start over with an empty volume">
                <form
                  className="flex flex-col gap-2 pt-1"
                  onSubmit={(e) => {
                    e.preventDefault();
                    if (typed === volume && target) void start({ to: target.node, data: "empty" }, typed);
                  }}
                >
                  <p className="text-pretty text-fg-muted">
                    {what} starts on {target?.name ?? "another node"} with nothing in {volumeNames(p)}. The data on {p.fromName} is kept until you delete it: when that node is back, you can move back to it.
                  </p>
                  <Field label={`Type ${volume} to confirm`} htmlFor="k-move-empty">
                    <Input id="k-move-empty" mono value={typed} placeholder={volume} spellCheck={false} autoComplete="off" onChange={(e) => setTyped(e.target.value.trim())} />
                  </Field>
                  <Button size="sm" variant="danger" className="self-start" disabled={typed !== volume || !target} onClick={() => target && start({ to: target.node, data: "empty" }, typed)}>
                    Start empty on {target?.name ?? "another node"}
                  </Button>
                </form>
              </Disclosure>
            )}
          </div>
        )}
      </section>
      {problem}
      <Actions>
        <Button variant="ghost" onClick={closeMove}>
          Close
        </Button>
        {p.shared ? (
          there("primary")
        ) : (
          <Button variant="primary" icon={ArchiveRestore} disabled={!p.backup || !target} title={p.backup ? undefined : "There is no backup of it"} onClick={() => run(() => restoreElsewhere(envId, p, target!))}>
            Restore from backup on {target?.name ?? "another node"}…
          </Button>
        )}
      </Actions>
    </>
  );
}

// ---------------------------------------------------------------- while it runs

function Progress({ envId, m }: { envId: string; m: Move }) {
  const now = useNow(1000);
  const spring = useSpring("gentle");
  const { run, problem } = useStart(envId, { volumeId: m.volumeId } as MovePlan);
  const copies = m.data === "copy" && !m.shared;
  const share = copied(m);
  return (
    <>
      {copies && (
        <div>
          <div className="tabular flex items-baseline justify-between font-mono text-xs">
            <span>
              <span className="text-fg">{bytes(sent(m))}</span>
              {total(m) > 0 && <span className="text-fg-subtle"> of about {bytes(Math.max(total(m), sent(m)))}</span>}
            </span>
            <span className="text-fg-subtle">{Math.round(share * 100)}%</span>
          </div>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated bar; <progress> can't be animated this way */}
          <div role="progressbar" aria-label="Copied" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(share * 100)} className="mt-2 h-1.5 overflow-hidden rounded-full bg-surface-3">
            <motion.div className="h-full origin-left rounded-full bg-accent" initial={false} animate={{ scaleX: share }} transition={spring} />
          </div>
        </div>
      )}
      <ol aria-label="Steps" className="flex flex-col">
        {moveSteps(m, now).map((s) => (
          <Step key={s.id} s={s} />
        ))}
      </ol>
      {/* Two lines are kept free, so a retry's reason moves nothing. */}
      <p aria-live="polite" className="min-h-8 text-xs leading-4 text-pretty text-fg-muted select-text">
        {sentence(m.message)}
        {m.error && <span className="text-warning"> {sentence(m.error)}</span>}
      </p>
      {problem}
      <Actions>
        <span className="mr-auto text-2xs text-pretty text-fg-subtle">{m.state === "opening" ? `It runs on ${m.toName} already. You can move it back afterwards.` : m.state === "undoing" || m.cancelled ? `It goes back to ${m.fromName}.` : ""}</span>
        <Button disabled={!canCancel(m)} onClick={() => run(async () => applyMove(await placementApi.cancel(envId, m.volumeId)))}>
          Cancel the move
        </Button>
      </Actions>
    </>
  );
}

function Step({ s }: { s: MoveStep }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const hide = { opacity: 0, scale: reduce ? 1 : 0.4 };
  return (
    <li aria-current={s.state === "running" ? "step" : undefined} className="flex h-9 items-center gap-2.5">
      <span className="relative grid size-4 shrink-0 place-items-center">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={s.state} initial={hide} animate={{ opacity: 1, scale: 1 }} exit={hide} transition={spring} className="grid place-items-center">
            {s.state === "running" ? (
              <SpinnerClassic size={14} />
            ) : s.state === "done" ? (
              <Check size={14} strokeWidth={2.6} aria-label="done" className="text-live" />
            ) : s.state === "failed" ? (
              <X size={14} strokeWidth={2.6} aria-label="stopped" className="text-danger" />
            ) : (
              <Circle size={8} strokeWidth={2.4} aria-label="waits" className="text-fg-subtle" />
            )}
          </motion.span>
        </AnimatePresence>
      </span>
      <span className={cn("min-w-0 flex-1 truncate text-[13px] transition-colors duration-150", s.state === "waiting" ? "text-fg-subtle" : "text-fg")}>{s.title}</span>
      <span className="tabular shrink-0 font-mono text-2xs text-fg-subtle">{s.detail}</span>
    </li>
  );
}

// ---------------------------------------------------------------- how it ended

function Ended({ envId, volumeId, m }: { envId: string; volumeId: string; m: Move }) {
  const now = useNow();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const place = useVolumePlace(envId, volumeId);
  const end = moveEnd(m, now);
  const kept = end.ok ? place?.kept.find((k) => k.node === m.from) : undefined;
  const Icon = end.ok ? CircleCheck : Info;
  return (
    <>
      <div className="flex gap-3">
        <motion.span initial={{ scale: reduce ? 1 : 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} transition={spring} className={cn("grid size-9 shrink-0 place-items-center rounded-full", end.ok ? "bg-live/12 text-live" : m.cancelled ? "bg-tint/[0.06] text-fg-muted" : "bg-warning/12 text-warning")}>
          <Icon size={18} strokeWidth={2} aria-hidden />
        </motion.span>
        <div className="flex min-w-0 flex-col gap-1 self-center">
          <output className="text-pretty text-fg-muted select-text">{end.text || end.title}</output>
          {!end.ok && !m.cancelled && (
            <DocsLink href={MOVE_HELP} className="self-start text-xs">
              What it means and how to fix it
            </DocsLink>
          )}
        </div>
      </div>
      {kept && (
        <div className="flex items-center gap-3 rounded-md bg-surface-2/60 px-3 py-2 text-xs shadow-[inset_0_0_0_1px_var(--color-line)]">
          <span className="min-w-0 flex-1 text-pretty text-fg-muted">
            The old copy on {kept.nodeName} is kept until {kept.until ? clock(kept.until, now) : "you delete it"}. It is not used.
          </span>
          <Button size="sm" variant="ghost" icon={Trash2} onClick={() => deleteCopy(envId, volumeId, volumeNames(m), kept)}>
            Delete it…
          </Button>
        </div>
      )}
      <Actions>
        {end.ok ? (
          <Button icon={Undo2} onClick={() => openMove(envId, volumeId, m.from)}>
            Move back…
          </Button>
        ) : (
          <Button onClick={() => openMove(envId, volumeId, m.to)}>Try again…</Button>
        )}
        <Button variant="primary" onClick={closeMove}>
          Done
        </Button>
      </Actions>
    </>
  );
}
