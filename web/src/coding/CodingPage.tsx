// Coding tasks (docs/10, D107; the chat: docs/18, D457): the environment's
// agent tasks on the left with their state, the chosen one on the right as a
// live conversation (TaskTranscript, which the automations page shows too),
// with the message field, the changed files and their pull request at its end
// (Composer). Booting a sandbox shows loading.dev's trace spinner, agent work
// the classic one (CLAUDE.md). Every row has a context menu with the actions
// that are also in the open task's menu.
import { Code2, FolderGit2, GitBranch, MoreHorizontal, Plus, Workflow } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type MouseEvent } from "react";
import { router } from "@/app/router";
import { why } from "@/automations/logic";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { automationHref, copyQuietly, proposeTask, stopAnswer, taskMenu } from "./actions";
import type { CodingTask, CodingTaskView } from "./api";
import { Foot, useSend } from "./Composer";
import { compose, toField } from "./drafts";
import { booting, busy, can, stateLabel, stateTone, type Tone } from "./logic";
import { NewTaskDialog } from "./NewTaskDialog";
import { useCodingLive, useCodingTask, useCodingTasks } from "./queries";
import { Conversation, ConversationSkeleton, Who } from "./TaskTranscript";

const toneClass: Record<Tone, string> = { live: "text-live", building: "text-building", queued: "text-queued", crashed: "text-crashed", old: "text-old", staged: "text-staged" };

function StateMark({ t }: { t: CodingTask }) {
  if (booting(t.state)) return <SpinnerTrace size={14} className="text-building" />;
  if (busy(t.state) && t.state !== "asking") return <SpinnerClassic size={14} className={toneClass[stateTone(t.state)]} />;
  return (
    <span className="grid size-3.5 place-items-center">
      <span className={cn("size-1.5 rounded-full bg-current transition-colors duration-[calc(300ms*var(--k-dur,1))]", toneClass[stateTone(t.state)])} />
    </span>
  );
}

export function CodingPage({ envId, projectId, selected, creating, again, onSelect, onCreating }: { envId: string; projectId?: string; selected?: string; creating: boolean; again?: string; onSelect(id: string | undefined): void; onCreating(o: boolean): void }) {
  useCodingLive(envId);
  const list = useCodingTasks(envId);
  const from = useCodingTask(again); // the words of the task that starts again
  const tasks = list.data ?? [];
  const current = tasks.find((t) => t.id === selected) ?? (selected ? undefined : tasks[0]);

  return (
    <div className="flex h-full flex-col gap-5 overflow-hidden px-2 pt-5 pb-4">
      <header className="flex items-center justify-between gap-4">
        <div className="flex items-baseline gap-3">
          <h1 className="font-display text-2xl font-semibold">Coding</h1>
          <span className="text-[13px] text-fg-subtle tabular-nums">{list.data ? `${tasks.length} ${tasks.length === 1 ? "task" : "tasks"}` : " "}</span>
        </div>
        <Button variant="primary" size="sm" icon={Plus} onClick={() => onCreating(true)}>
          New task
        </Button>
      </header>

      {list.isPending ? (
        <div className="flex flex-col gap-1.5" aria-busy>
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-12 w-80 rounded-md" />
          ))}
        </div>
      ) : list.error ? (
        <EmptyState icon={Code2} title="Couldn't load coding tasks" body={why(list.error)} action={<Button size="sm" onClick={() => list.refetch()}>Try again</Button>} />
      ) : tasks.length === 0 ? (
        <EmptyState
          icon={Code2}
          title="No coding tasks yet"
          body="An agent changes a repository in a sandbox and opens a pull request; the pull request's preview environment deploys like any other. It never holds your forge's write credentials."
          action={
            <Button variant="primary" size="sm" icon={Plus} onClick={() => onCreating(true)}>
              New task
            </Button>
          }
        />
      ) : (
        <div className="flex min-h-0 flex-1 gap-4">
          <ul className="flex w-80 shrink-0 flex-col gap-1 overflow-y-auto pb-12 max-lg:w-64" aria-label="Coding tasks">
            <AnimatePresence initial={false}>
              {tasks.map((t) => (
                <Row key={t.id} t={t} active={current?.id === t.id} onOpen={() => onSelect(t.id)} onGone={() => onSelect(undefined)} />
              ))}
            </AnimatePresence>
          </ul>
          <section className="flex min-w-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
            {current ? <Detail key={current.id} id={current.id} onGone={() => onSelect(undefined)} /> : <EmptyState icon={Code2} title="This task is gone" body="It was deleted. Pick another one on the left." />}
          </section>
        </div>
      )}

      <NewTaskDialog key={from.data?.task.id ?? ""} from={from.data} envId={envId} projectId={projectId} open={creating && !(again && from.isPending)} onOpenChange={onCreating} onCreated={(t) => onSelect(t.id)} />
    </div>
  );
}

function Row({ t, active, onOpen, onGone }: { t: CodingTask; active: boolean; onOpen(): void; onGone(): void }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => taskMenu(t, onGone));
  return (
    <motion.li layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
      <button
        type="button"
        onClick={onOpen}
        onContextMenu={menu}
        aria-current={active || undefined}
        className={cn(
          // Edge and ring lie inside: the list cuts off what is outside.
          "flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left outline-none transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.98] focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset",
          active ? "bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]" : "hover:bg-tint/[0.04]",
        )}
      >
        <StateMark t={t} />
        <span className="min-w-0 flex-1">
          <span className="block truncate text-[13px] font-medium text-fg">{t.title}</span>
          <span className="block truncate font-mono text-2xs text-fg-subtle">{t.repository}</span>
        </span>
        <span className="flex w-24 shrink-0 flex-col items-end text-2xs leading-4">
          <span className={cn("truncate", toneClass[stateTone(t.state)])}>{t.pullRequest && t.state === "done" ? `#${t.pullRequest.number}` : stateLabel[t.state]}</span>
          <span className="text-fg-subtle tabular-nums">{ago(t.updatedAt)}</span>
        </span>
      </button>
    </motion.li>
  );
}

function Detail({ id, onGone }: { id: string; onGone(): void }) {
  const q = useCodingTask(id);
  if (q.isPending) return <ConversationSkeleton />;
  if (q.error) return <EmptyState icon={Code2} title="Couldn't load the task" body={why(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />;
  return <TaskView v={q.data} onGone={onGone} />;
}

function TaskView({ v, onGone }: { v: CodingTaskView; onGone(): void }) {
  const t = v.task;
  const s = useSend(v);
  const [asked, setAsked] = useState<string>();
  const { send } = s;
  const { id } = t; // talk is the same as long as these are, or every turn is drawn again
  const opens = !can(t).propose;
  const stops = !can(t).stop;
  const talk = can(t).message
    ? undefined
    : {
        write: (text: string) => compose(id, text),
        send: (text: string) => {
          toField();
          void send(text);
        },
        stop: stops ? () => void stopAnswer({ id }) : undefined,
        propose: opens ? () => void proposeTask({ id }).catch(() => {}) : undefined,
      };
  return (
    <>
      <Head t={t} onGone={onGone} />
      <Conversation v={v} sending={s.sending?.inLine ? undefined : s.sending?.text} talk={talk} asked={asked} onSeen={() => setAsked(undefined)} foot={t.state === "held" ? <Who v={v} /> : <Foot v={v} s={s} onAsk={setAsked} onGone={onGone} />} />
    </>
  );
}

function Head({ t, onGone }: { t: CodingTask; onGone(): void }) {
  const menu = useContextMenu(() => taskMenu(t, onGone));
  const automation = automationHref(t);
  const openAutomation = (e: MouseEvent) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return; // a new tab or window, as for any link
    e.preventDefault();
    router.history.push(automation!);
  };
  return (
    <header onContextMenu={menu} className="flex shrink-0 items-center gap-3 py-3 pr-3 pl-4">
      <StateMark t={t} />
      <div className="min-w-0 flex-1">
        <h2 title={t.title} className="truncate font-display text-[15px] font-semibold">
          {t.title}
        </h2>
        <div className="flex min-w-0 items-center gap-3 text-2xs text-fg-subtle [&_svg]:shrink-0">
          <span className={cn("shrink-0", toneClass[stateTone(t.state)])}>{stateLabel[t.state]}</span>
          <span className="flex min-w-0 items-center gap-1">
            <FolderGit2 size={12} aria-hidden />
            <span title={t.repository} className="truncate">
              {t.repository}
            </span>
          </span>
          <Tip content={`Copy ${t.branch}`} side="bottom">
            <button type="button" onClick={() => copyQuietly(t.branch, "branch")} className="k-ring flex min-w-0 items-center gap-1 rounded-xs transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:text-fg">
              <GitBranch size={12} aria-hidden />
              <span className="truncate">{t.branch}</span>
            </button>
          </Tip>
          {t.automation && (
            <Tip content={`Started by the automation ${t.automation.name}`} side="bottom">
              <a href={automation} onClick={openAutomation} className="k-ring flex min-w-0 items-center gap-1 rounded-xs transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:text-fg">
                <Workflow size={12} aria-hidden />
                <span className="truncate">{t.automation.name}</span>
              </a>
            </Tip>
          )}
        </div>
      </div>
      <DropdownMenu align="end" entries={() => taskMenu(t, onGone)} trigger={<IconButton label="More" size="icon-sm" icon={MoreHorizontal} />} />
    </header>
  );
}
