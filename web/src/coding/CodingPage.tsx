// Coding tasks (docs/10, D107): the environment's agent tasks on the left
// with their state, the chosen one on the right as a live transcript (text,
// compact tool chips), its changed files, pull request and preview. A
// workspace takes messages; a headless task opens its pull request alone.
// Booting a sandbox shows loading.dev's trace spinner, agent work the
// classic one (CLAUDE.md). Every row has a context menu with the actions
// that are also header buttons.
import { ArrowUp, Ban, Code2, ExternalLink, FileCode2, GitPullRequest, MonitorPlay, MoreHorizontal, Plus, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { router } from "@/app/router";
import { Markdown } from "@/assistant/Markdown";
import { ToolChip } from "@/assistant/ToolChip";
import { ago, duration } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { codingApi, type CodingTask, type CodingTaskView } from "./api";
import { cancelTask, deleteTask, openPR, proposeTask, taskMenu } from "./actions";
import { blocksOf, booting, busy, can, stateLabel, stateTone, terminal, type Tone } from "./logic";
import { NewTaskDialog } from "./NewTaskDialog";
import { putTask, useCodingLive, useCodingTask, useCodingTasks } from "./queries";

const toneClass: Record<Tone, string> = { live: "text-live", building: "text-building", queued: "text-queued", crashed: "text-crashed", old: "text-old", staged: "text-staged" };

function StateMark({ t }: { t: CodingTask }) {
  if (booting(t.state)) return <SpinnerTrace size={14} className="text-building" />;
  if (busy(t.state)) return <SpinnerClassic size={14} className={toneClass[stateTone(t.state)]} />;
  return (
    <span className="grid size-3.5 place-items-center">
      <span className={cn("size-1.5 rounded-full bg-current transition-colors duration-[calc(300ms*var(--k-dur,1))]", toneClass[stateTone(t.state)])} />
    </span>
  );
}

export function CodingPage({ envId, selected, creating, onSelect, onCreating }: { envId: string; selected?: string; creating: boolean; onSelect(id: string | undefined): void; onCreating(o: boolean): void }) {
  useCodingLive(envId);
  const list = useCodingTasks(envId);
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
        <EmptyState icon={Code2} title="Couldn't load coding tasks" body={errText(list.error)} action={<Button size="sm" onClick={() => list.refetch()}>Try again</Button>} />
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
          <ul className="flex w-80 shrink-0 flex-col gap-1 overflow-y-auto pb-12" aria-label="Coding tasks">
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

      <NewTaskDialog envId={envId} open={creating} onOpenChange={onCreating} onCreated={(t) => onSelect(t.id)} />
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
          "flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left outline-none transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.98] focus-visible:ring-2 focus-visible:ring-accent",
          active ? "bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]" : "hover:bg-tint/[0.04]",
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
  if (q.isPending) return <Skeleton className="m-4 h-24 rounded-md" />;
  if (q.error) return <EmptyState icon={Code2} title="Couldn't load the task" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />;
  return <TaskView v={q.data} onGone={onGone} />;
}

function TaskView({ v, onGone }: { v: CodingTaskView; onGone(): void }) {
  const t = v.task;
  const c = can(t);
  const menu = taskMenu(t, onGone);
  const openPreview = () => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: t.projectId, envId: v.previewEnvironmentId! } });
  return (
    <>
      <header className="flex items-center gap-3 border-b border-line px-4 py-3">
        <StateMark t={t} />
        <div className="min-w-0 flex-1">
          <h2 className="truncate font-display text-[15px] font-semibold">{t.title}</h2>
          <p className="truncate text-2xs text-fg-subtle">
            <span className={toneClass[stateTone(t.state)]}>{stateLabel[t.state]}</span> · <span className="font-mono">{t.repository}</span> · <span className="font-mono">{t.branch}</span>
            {t.usage && ` · ${(t.usage.inputTokens + t.usage.outputTokens).toLocaleString()} tokens`}
          </p>
        </div>
        {t.pullRequest ? (
          <Button size="sm" icon={ExternalLink} onClick={() => openPR(t)}>
            #{t.pullRequest.number}
          </Button>
        ) : (
          !t.headless && (
            <Button size="sm" icon={GitPullRequest} disabled={!!c.propose} title={c.propose || "Commit the changed files to its branch and open a pull request"} onClick={() => proposeTask(t).catch(() => {})}>
              Open pull request
            </Button>
          )
        )}
        {v.previewEnvironmentId && (
          <Button size="sm" icon={MonitorPlay} title={`Preview ${v.previewState ?? ""}`.trim()} onClick={openPreview}>
            Preview
          </Button>
        )}
        {!terminal(t.state) ? (
          <IconButton label="Stop" size="icon-sm" icon={Ban} onClick={() => cancelTask(t).catch(() => {})} />
        ) : (
          <IconButton label="Delete" size="icon-sm" icon={Trash2} onClick={() => deleteTask(t).then((gone) => gone && onGone(), () => {})} />
        )}
        <DropdownMenu align="end" entries={menu} trigger={<IconButton label="More" size="icon-sm" icon={MoreHorizontal} />} />
      </header>
      <Changed files={t.changed ?? []} />
      <Transcript v={v} />
      {!t.headless && !terminal(t.state) && <Composer t={t} />}
    </>
  );
}

function Changed({ files }: { files: string[] }) {
  const spring = useSpring("bouncy");
  if (!files.length) return null;
  return (
    <div className="flex items-center gap-1.5 overflow-x-auto border-b border-line px-4 py-2 text-2xs" aria-label="Changed files">
      <FileCode2 size={13} className="shrink-0 text-fg-subtle" />
      <AnimatePresence initial={false}>
        {files.map((f) => (
          <motion.span key={f} layout="position" initial={{ opacity: 0, scale: 0.8 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="shrink-0 rounded-full bg-surface-2 px-2 py-0.5 font-mono text-fg-muted">
            {f}
          </motion.span>
        ))}
      </AnimatePresence>
    </div>
  );
}

function Transcript({ v }: { v: CodingTaskView }) {
  const t = v.task;
  const blocks = blocksOf(v.events ?? []);
  const slowAfter = useSetting("ui.coding.slow_after");
  const scroller = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!busy(t.state)) return;
    const i = setInterval(() => setNow(Date.now()), 5000);
    return () => clearInterval(i);
  }, [t.state]);
  useEffect(() => {
    const el = scroller.current;
    if (el && stick.current) el.scrollTo({ top: el.scrollHeight });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- follow the transcript as it grows
  }, [v.events]);
  const lastAt = Math.max(Date.parse(t.updatedAt) || 0, Date.parse(v.events?.[v.events.length - 1]?.at ?? "") || 0);
  const quiet = t.state === "working" && now - lastAt > slowAfter;
  return (
    <div
      ref={scroller}
      onScroll={(e) => {
        const el = e.currentTarget;
        stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
      }}
      className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto px-4 py-4 text-[13px]"
    >
      <Bubble text={t.prompt} />
      {blocks.map((b, i) =>
        b.kind === "tools" ? (
          <div key={i} className="-mx-1.5 flex min-w-0 flex-col">
            {b.tools.map((x) => (
              <ToolChip key={x.id} t={x} />
            ))}
          </div>
        ) : b.kind === "user" ? (
          <Bubble key={i} text={b.text} />
        ) : b.kind === "error" ? (
          <p key={i} role="alert" className="rounded-md bg-danger/10 px-3 py-2 text-danger">
            {b.text}
          </p>
        ) : (
          <div key={i} className="k-rise text-fg">
            <Markdown text={b.text} />
          </div>
        ),
      )}
      <Status t={t} quiet={quiet} lastAt={lastAt} now={now} />
    </div>
  );
}

function Bubble({ text }: { text: string }) {
  return <p className="max-w-[85%] self-end rounded-[14px] bg-surface-2 px-3 py-2 whitespace-pre-wrap text-fg">{text}</p>;
}

/** The state line under the transcript: what it does now, what went wrong, or that it may be stuck. */
function Status({ t, quiet, lastAt, now }: { t: CodingTask; quiet: boolean; lastAt: number; now: number }) {
  if (t.state === "failed") return <p role="alert" className="rounded-md bg-danger/10 px-3 py-2 text-pretty text-danger">{t.message || "It failed."}</p>;
  if (!busy(t.state)) return t.message ? <p className="text-2xs text-fg-subtle">{t.message}</p> : null;
  return (
    <div className="flex items-center gap-2 text-2xs text-fg-subtle" aria-live="polite">
      {booting(t.state) ? <SpinnerTrace size={14} className="text-building" /> : <SpinnerClassic size={14} className="text-building" />}
      <span>{t.message || stateLabel[t.state]}</span>
      {quiet && (
        <span className="text-warning">
          · Quiet for {duration(now - lastAt)}. A long command may still be running; Stop it if it looks stuck (ui.coding.slow_after).
        </span>
      )}
    </div>
  );
}

function Composer({ t }: { t: CodingTask }) {
  const [draft, setDraft] = useState("");
  const [error, setError] = useState<string | null>(null);
  const enterSends = useSetting("ui.assistant.enter_sends");
  const ref = useRef<HTMLTextAreaElement>(null);
  const why = can(t).message;
  const submit = async () => {
    const text = draft.trim();
    if (!text || why) return;
    setError(null);
    setDraft("");
    try {
      putTask(await codingApi.message(t.id, text));
    } catch (e) {
      setDraft(text);
      setError(errText(e));
    }
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key !== "Enter" || e.nativeEvent.isComposing) return;
    if (enterSends ? !e.shiftKey : e.metaKey || e.ctrlKey) {
      e.preventDefault();
      void submit();
    }
  };
  return (
    <div className="border-t border-line p-3">
      <div className="flex items-end gap-2 rounded-[14px] border border-line bg-surface-2 py-1.5 pr-1.5 pl-3 transition-[border-color] duration-[calc(160ms*var(--k-dur,1))] focus-within:border-line-strong">
        <textarea
          ref={ref}
          rows={1}
          value={draft}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={onKey}
          placeholder={why || "Tell the agent what to change next…"}
          aria-label="Message the agent"
          className="field-sizing-content max-h-[180px] min-h-[24px] flex-1 resize-none bg-transparent py-1 text-[13px] text-fg outline-none placeholder:text-fg-subtle"
        />
        <IconButton label="Send" icon={ArrowUp} variant="primary" size="icon-sm" disabled={!draft.trim() || !!why} onClick={() => void submit()} className="rounded-full" />
      </div>
      <div role="alert" className="min-h-4 pt-1 text-2xs leading-4 text-danger">
        {error}
      </div>
    </div>
  );
}
