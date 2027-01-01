// One automation in full, at ?automation=<id>: its sentence, switch, budget and
// addresses, then its runs. A run (&run=<id>) takes the sheet's place with its
// transcript, live, and the change that waits for a person when there is one.
import { ArrowLeft, ArrowUpRight, GitPullRequest, KeyRound, Link2, Pencil, Play, RefreshCw, Square, Workflow } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useEffectEvent, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { sessionQuery } from "@/api/queries";
import { until } from "@/backups/logic";
import { TaskTranscript } from "@/coding/TaskTranscript";
import { Problem } from "@/data/parts";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago, duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { formatUsd } from "@/settings/ai/spend";
import { SettingText } from "@/settings/SettingLink";
import { useMembers } from "@/team/queries";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Truncated } from "@/ui/tooltip";
import type { Automation, AutomationProblem, AutomationRun } from "./api";
import { causeWords, draftOf, linkKind, over, patchOf, RUN_LABEL, runMs, shown, statusLine } from "./logic";
import { automationMenu, runMenu, type PageActions } from "./menus";
import * as ops from "./ops";
import { BudgetMeter, HELP, MoreButton, Problems, RunGlyph } from "./parts";
import { IncomingAddress } from "./pickers";
import { useRun, useRuns } from "./queries";
import { Sentence, unsavedPart, type PickCtx } from "./Sentence";

interface Props {
  id: string | undefined;
  run: string | undefined;
  list: Automation[];
  problems: AutomationProblem[];
  ctx: PickCtx;
  now: number;
  page: PageActions;
  onRun(id: string | undefined): void;
  onClose(): void;
}

export function AutomationSheet({ id, run, list, problems, ctx, now, page, onRun, onClose }: Props) {
  const found = id ? list.find((a) => a.id === id) : undefined;
  // What was shown stays while the sheet slides out, which it also does when the automation is deleted.
  const [last, setLast] = useState({ a: found, run });
  if (found && (found !== last.a || run !== last.run)) setLast({ a: found, run });
  const removed = !!id && !found && last.a?.id === id;
  const leave = useEffectEvent(onClose);
  useEffect(() => {
    if (removed) leave();
  }, [removed]);
  const a = found ?? (!id || removed ? last.a : undefined);
  const [starting, setStarting] = useState(false);
  const shownRun = id && !removed ? run : last.run;
  const close = (o: boolean) => !o && !unsavedPart() && onClose();
  if (!a)
    return (
      <Sheet open={!!id} onOpenChange={close} title="Automation">
        <EmptyState icon={Workflow} title="This automation is gone" body="It was deleted, or the link belongs to another project." action={<Button size="sm" onClick={onClose}>Show all automations</Button>} />
      </Sheet>
    );
  return (
    <Sheet
      open={!!id && !removed}
      onOpenChange={close}
      className="w-[min(720px,calc(100vw-16px))]"
      title={a.name}
      description={<SettingText text={statusLine(a).text} scope={`project:${a.projectId}`} />}
      footer={
        <>
          <MoreButton name={a.name} entries={automationMenu(a, page)} />
          <span className="flex-1" />
          <Button size="sm" icon={Pencil} onClick={() => page.edit(a)}>
            Edit
          </Button>
          <Button
            size="sm"
            variant="primary"
            icon={Play}
            pending={starting}
            disabled={starting || !!a.waitingRun}
            title={a.waitingRun ? "One runs and one waits already" : "Runs it once, on the newest event that matches. The pull request is a real one."}
            onClick={async () => {
              setStarting(true);
              const r = await ops.runNow(a, false);
              setStarting(false);
              if (r) onRun(r.id);
            }}
          >
            {a.enabled ? "Run now" : "Try it"}
          </Button>
        </>
      }
    >
      {/* Keyed, so the list and a run slide past each other and each starts at its top. */}
      {shownRun ? <RunView key={shownRun} id={shownRun} now={now} onRun={onRun} /> : <Overview key="list" a={a} problems={problems} ctx={ctx} list={list} now={now} onRun={onRun} />}
    </Sheet>
  );
}

function Appear({ from, className, children }: { from: number; className?: string; children: ReactNode }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <motion.div initial={{ opacity: 0, x: reduce ? 0 : from }} animate={{ opacity: 1, x: 0 }} transition={spring} className={className}>
      {children}
    </motion.div>
  );
}

function Overview({ a, problems, ctx, list, now, onRun }: { a: Automation; problems: AutomationProblem[]; ctx: PickCtx; list: Automation[]; now: number; onRun(id: string): void }) {
  const incoming = a.triggers.filter((t) => t.type === "incoming");
  return (
    <Appear from={-16} className="flex flex-col gap-5">
      <div className="flex flex-col gap-2 empty:hidden">
        <Problems problems={problems} projectId={a.projectId} />
      </div>
      <div className="flex flex-col gap-3 rounded-lg bg-surface-2 px-4 py-3">
        <p className="text-[15px] leading-7">
          <Sentence d={draftOf(a)} ctx={ctx} taken={list.filter((x) => x.id !== a.id).map((x) => x.name)} version={a.version} onSave={(d, seen) => void ops.edit(a, patchOf(a, d), seen)} />.
        </p>
        <div className="flex h-6 items-center gap-3 text-2xs text-fg-subtle">
          <Switch checked={a.enabled} onCheckedChange={(on) => void ops.setEnabled(a, on)} aria-label={`${a.name} is on`} />
          <span className="tabular shrink-0">{a.nextRun ? `Next ${until(Date.parse(a.nextRun) - now)}` : a.enabled ? "On" : "Off"}</span>
          <RunsAs a={a} />
          <span className="flex-1" />
          <BudgetMeter a={a} now={now} />
        </div>
      </div>
      {incoming.map((t) => (
        <section key={t.id} className="flex flex-col gap-2" aria-label="Incoming address">
          <IncomingAddress t={t} />
          <div className="flex gap-2">
            <Button size="xs" icon={KeyRound} onClick={() => ops.secret(a, t, false)}>
              Show secret…
            </Button>
            <Button size="xs" variant="ghost" icon={RefreshCw} onClick={() => ops.secret(a, t, true)}>
              Replace secret…
            </Button>
          </div>
        </section>
      ))}
      <Runs a={a} now={now} onRun={onRun} />
    </Appear>
  );
}

/** Whose permissions it has: whoever last decided what it does. */
function RunsAs({ a }: { a: Automation }) {
  const me = useQuery(sessionQuery).data?.user.id;
  const members = useMembers("project", a.projectId).data;
  const who = a.runAs === me ? "you" : members?.find((m) => m.userId === a.runAs)?.name;
  return <Truncated className="min-w-0">{who ? `Runs as ${who}` : "Runs as whoever last changed it"}</Truncated>;
}

function Runs({ a, now, onRun }: { a: Automation; now: number; onRun(id: string): void }) {
  const q = useRuns(a.id);
  const runs = q.data?.pages.flatMap((p) => p.items);
  return (
    <section aria-label="Runs" className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">Runs</h3>
      {q.isError && !runs ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : !runs ? (
        <div className="flex flex-col gap-1" aria-busy>
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-11 rounded-md" />
          ))}
        </div>
      ) : runs.length ? (
        <ul className="@container overflow-hidden rounded-lg shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {runs.map((r) => (
              <RunRow key={r.id} r={r} now={now} onRun={onRun} />
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        <p className="rounded-lg px-4 py-6 text-center text-xs text-pretty text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]">It has not run yet. Try it: it works on the newest event that matches, also while it is off.</p>
      )}
      {q.isFetchNextPageError ? (
        <Problem error={q.error} onRetry={() => q.fetchNextPage()} />
      ) : (
        q.hasNextPage && (
          <Button size="xs" variant="ghost" className="self-center" pending={q.isFetchingNextPage} onClick={() => q.fetchNextPage()}>
            Show older runs
          </Button>
        )
      )}
    </section>
  );
}

const cost = (r: AutomationRun) => (r.costMicros ? formatUsd(r.costMicros) : "");
const took = (r: AutomationRun, now: number) => {
  const ms = runMs(r, now);
  return ms === undefined ? "" : duration(ms);
};

function RunRow({ r, now, onRun }: { r: AutomationRun; now: number; onRun(id: string): void }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => runMenu(r, onRun));
  return (
    <motion.li initial={{ height: 0, opacity: 0 }} animate={{ height: 44, opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} onContextMenu={menu} className="overflow-hidden not-first:border-t not-first:border-line">
      <div className="flex h-11 items-center gap-2.5 pr-2 pl-3 transition-colors duration-150 hover:bg-tint/[0.03]">
        <button type="button" onClick={() => onRun(r.id)} className="flex min-w-0 flex-1 items-center gap-2.5 rounded-xs text-left outline-none k-ring">
          <RunGlyph state={shown(r)} />
          <span className="min-w-0 flex-1">
            <span className="flex items-center gap-1.5 text-xs text-fg">
              <span className="truncate">{RUN_LABEL[shown(r)]}</span>
              {r.depth > 0 && <Chain r={r} />}
            </span>
            <span className="block truncate text-2xs leading-4 text-fg-subtle">{causeWords(r)}</span>
          </span>
          {/* On a phone the run itself says these. */}
          <span className="tabular hidden w-14 shrink-0 text-right text-2xs text-fg-subtle @md:block">{took(r, now)}</span>
          <span className="tabular hidden w-14 shrink-0 text-right text-2xs text-fg-subtle @md:block">{cost(r)}</span>
          <span className="tabular w-16 shrink-0 text-right text-2xs text-fg-subtle">{ago(r.createdAt, now)}</span>
        </button>
        {/* Room for the longest number: opening one moves nothing. */}
        <span className="flex w-20 shrink-0 justify-end">{r.pullRequest && <PullRequest r={r} />}</span>
      </div>
    </motion.li>
  );
}

const Chain = ({ r }: { r: AutomationRun }) => (
  <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 text-fg-muted" title="Another automation's pull request set this one off">
    <Link2 size={9} aria-hidden /> Step {r.depth + 1}{" "}
    <span className="hidden @md:inline">of a chain</span>
  </span>
);

const PullRequest = ({ r }: { r: AutomationRun }) => (
  <Button size="xs" variant="ghost" icon={GitPullRequest} aria-label={`Open pull request ${r.pullRequest!.number}`} onClick={() => ops.openLink(r.pullRequest!.url)}>
    #{r.pullRequest!.number}
  </Button>
);

function RunView({ id, now, onRun }: { id: string; now: number; onRun(id: string | undefined): void }) {
  const q = useRun(id);
  const r = q.data;
  const facts = r && [`Started by: ${causeWords(r)}`, ago(r.createdAt, now), took(r, now), cost(r), r.attempt > 1 ? `attempt ${r.attempt}, after a restart` : ""].filter(Boolean).join(" · ");
  return (
    <Appear from={16} className="@container flex h-full min-h-0 flex-col gap-3">
      <div className="flex shrink-0 items-start gap-2">
        <IconButton label="All runs" size="icon-sm" icon={ArrowLeft} onClick={() => onRun(undefined)} />
        {r ? (
          <div className="min-w-0 flex-1">
            <div className="flex min-h-7 flex-wrap items-center gap-2 text-[13px] font-medium text-fg">
              <RunGlyph state={shown(r)} />
              <span className="truncate">{RUN_LABEL[shown(r)]}</span>
              {r.depth > 0 && <Chain r={r} />}
              <span className="flex-1" />
              {r.parent && (
                <Button size="xs" variant="ghost" icon={Link2} onClick={() => ops.openRun(r.parent!)}>
                  Run before it
                </Button>
              )}
              {linkKind(r.cause.link) && (
                <Button size="xs" variant="ghost" icon={ArrowUpRight} onClick={() => ops.openLink(r.cause.link!)}>
                  What started it
                </Button>
              )}
              {r.pullRequest && <PullRequest r={r} />}
              {!over(r.state) && r.state !== "held" && (
                <Button size="xs" icon={Square} onClick={() => ops.cancelRun(r)}>
                  {r.state === "waiting" ? "Take off the queue" : "Stop"}
                </Button>
              )}
            </div>
            <div className="flex items-baseline gap-2 text-2xs leading-4 text-fg-subtle">
              <Truncated as="p" className="tabular min-w-0">
                {facts}
              </Truncated>
              {r.state === "failed" && <DocsLink href={HELP}>Troubleshooting</DocsLink>}
            </div>
            {/* The transcript says it itself, except what only the run knows: it never got one, or a restart cut it off. */}
            {r.message && (!r.taskId || (r.state === "failed" && r.attempt > 1)) && (
              <p role={r.state === "failed" ? "alert" : undefined} className={cn("mt-2 rounded-md px-3 py-2 text-xs text-pretty select-text", r.state === "failed" ? "bg-danger/10 text-danger" : "bg-tint/[0.04] text-fg-muted")}>
                <SettingText text={r.message} scope={`project:${r.projectId}`} />
              </p>
            )}
          </div>
        ) : (
          <div className="flex flex-1 flex-col gap-1.5 pt-1">{q.isError ? <Problem error={q.error} onRetry={() => q.refetch()} /> : <Skeleton className="h-10 w-72" />}</div>
        )}
      </div>
      {r?.taskId ? (
        <div className="-mx-5 -mb-4 flex min-h-0 flex-1 flex-col border-t border-line">
          <TaskTranscript taskId={r.taskId} environmentId={r.environmentId} />
        </div>
      ) : (
        r && !over(r.state) && <p className="text-xs text-fg-subtle">Its transcript appears here once the agent starts.</p>
      )}
    </Appear>
  );
}
