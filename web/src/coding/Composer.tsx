// The end of a coding task's conversation: where somebody says what comes
// next. Behind the field's upper edge lies what the next click may be about:
// messages that the agent has not read, the files that changed and their pull
// request. A task that works alone, or is over, has a card in its place.
//
// What is said while the agent works steers it: it reads that at its next step
// and goes on ("a plain prompt you send while Copilot is thinking is treated
// as steering", docs.github.com/en/copilot/how-tos/copilot-cli; until then it
// stands above the field: docs.replit.com/features/agent/steer-and-queue-messages.md).
// Ctrl or Cmd with Enter stops the agent and has it read all that waits now,
// Esc only stops it.
import { ArrowUp, Ban, ChevronDown, CircleAlert, Copy, CornerDownRight, ExternalLink, Eye, FileDiff, GitPullRequest, MonitorPlay, PencilLine, RotateCcw, Square, Trash2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { why as reason } from "@/automations/logic";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton, useBusy } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Kbd } from "@/ui/kbd";
import { Tip } from "@/ui/tooltip";
import { cancelTask, copyQuietly, deleteTask, dropWaiting, editWaiting, openPR, proposeTask, sendWaiting, startAgain, stopAnswer } from "./actions";
import { codingApi, type CodingTask, type CodingTaskView, type QueuedMessage } from "./api";
import { compose, FIELD, setDraft, toField, useDraft } from "./drafts";
import { Fold } from "./Fold";
import { busy, can, terminal, tooLong } from "./logic";
import { putTask, qks } from "./queries";
import { justAnswered, toQuestion } from "./Question";
import { Who } from "./TaskTranscript";
import { lastEdits, turnsOf } from "./turns";

/** How often text was said, or waits to be read. */
const times = (v: CodingTaskView | undefined, text: string) => (v?.events ?? []).filter((e) => e.type === "user" && e.text === text).length + (v?.queue ?? []).filter((m) => m.text === text).length;

/** Says something to a workspace. It shows at once, and as sending until what the server keeps has it. */
export function useSend(v: CodingTaskView) {
  const id = v.task.id;
  const [out, setOut] = useState<{ text: string; had: number; inLine: boolean; row: string }>();
  const [rows, setRows] = useState<Record<string, string>>({}); // a message keeps the row that it came in
  const [error, setError] = useState<string>();
  const { busy: asking, spinning, track } = useBusy();
  /** Whether text may be sent. When not, it says why. */
  const fits = (text: string) => {
    const long = tooLong(text, "message");
    setError(long);
    return !long;
  };
  const send = async (text: string, now = false) => {
    const is = queryClient.getQueryData<CodingTaskView>(qks.task(id));
    setError(undefined);
    setOut({ text, had: times(is, text), inLine: !!is && (busy(is.task.state) || !!is.queue?.length), row: crypto.randomUUID() });
    try {
      const p = codingApi.message(id, text, now);
      void track(p);
      putTask(await p);
    } catch (e) {
      setOut(undefined);
      setError(reason(e));
      compose(id, text); // the words are not lost
    }
  };
  if (out && times(v, out.text) > out.had) {
    const m = v.queue?.findLast((x) => x.text === out.text);
    if (m) setRows({ ...rows, [m.id]: out.row });
    setOut(undefined);
  } // for good: when it leaves the line later, it was not lost
  return { send, fits, rows, sending: out, asking, spinning, error, forget: () => setError(undefined) };
}

export type Sending = ReturnType<typeof useSend>;

export function Foot({ v, s, onAsk, onGone }: { v: CodingTaskView; s: Sending; onAsk(step: string): void; onGone(): void }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const t = v.task;
  const kind = terminal(t.state) ? "over" : t.headless ? "alone" : "talk";
  return (
    <>
      <Tray v={v} s={s} onAsk={onAsk} />
      <AnimatePresence initial={false} mode="popLayout">
        <motion.div key={kind} initial={{ opacity: 0, y: reduce ? 0 : 10 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.12 } }} transition={spring} className="relative">
          {kind === "talk" ? <Field v={v} s={s} /> : kind === "alone" ? <Alone v={v} /> : <Over v={v} onGone={onGone} />}
        </motion.div>
      </AnimatePresence>
    </>
  );
}

/** The keys that have it read now. */
const keysForNow = (enterSends: boolean) => (enterSends ? ["mod", "enter"] : ["mod", "shift", "enter"]);

function Field({ v, s }: { v: CodingTaskView; s: Sending }) {
  const t = v.task;
  const draft = useDraft(t.id);
  const enterSends = useSetting("ui.assistant.enter_sends");
  const speed = useSetting("ui.motion.speed");
  const delay = useSetting("ui.coding.answer_delay");
  const ref = useRef<HTMLTextAreaElement>(null);
  const why = can(t).message;
  const working = t.state === "working";
  const stops = !can(t).stop;
  const asking = t.state === "asking";
  const asks = asking && v.access.mayAnswer;
  const words = draft.trim();
  const events = v.events ?? [];
  const queue = v.queue ?? [];
  const act = stops && !words ? "stop" : "send"; // with the first letter it is there to send
  const sendKeys = enterSends ? ["enter"] : ["mod", "enter"];

  useEffect(() => ref.current?.focus({ preventScroll: true }), []); // it was opened to be talked to; Esc gives the keys back

  const submit = (now: boolean) => {
    if (why || s.asking) return;
    if (words) {
      if (!s.fits(words)) return;
      setDraft(t.id, "");
      void s.send(words, now);
    } else if (now && queue.length) void sendWaiting(t);
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.nativeEvent.isComposing) return;
    const mod = e.metaKey || e.ctrlKey;
    if (e.key === "Enter" && (enterSends ? !e.shiftKey : mod)) {
      e.preventDefault();
      submit(enterSends ? mod : e.shiftKey);
    } else if (e.key === "Escape" && !draft) {
      e.preventDefault();
      if (e.repeat || justAnswered(delay)) return;
      if (stops) void stopAnswer(t);
      else ref.current?.blur();
    } else if (e.key === "ArrowUp" && !draft) {
      const last = queue[queue.length - 1];
      e.preventDefault();
      if (asks && toQuestion()) return;
      if (last) void editWaiting(t, last);
      else compose(t.id, events.findLast((x) => x.type === "user")?.text ?? t.prompt);
    }
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the empty parts of the box lead into its field, for the mouse only
    <div
      onMouseDown={(e) => {
        if (e.target instanceof Element && e.target.closest("textarea,button")) return;
        e.preventDefault();
        ref.current?.focus();
      }}
      className="k-spark relative cursor-text rounded-[18px] bg-surface-2"
    >
      <AnimatePresence initial={false}>
        {working && (
          <motion.span key="run" aria-hidden className="k-spark-run" style={{ borderRadius: "inherit" }} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={{ duration: 0.5 / speed, ease: "easeOut" }}>
            <i />
            <i />
          </motion.span>
        )}
      </AnimatePresence>
      <textarea
        ref={ref}
        id={FIELD}
        rows={1}
        value={draft}
        readOnly={!!why}
        onChange={(e) => setDraft(t.id, e.target.value)}
        onKeyDown={onKey}
        placeholder={why ? `${why}…` : working ? "Add something while it works…" : asking && stops ? (asks ? "Answer above, or tell it something else…" : "Tell it something else…") : busy(t.state) ? "Add something while it starts…" : "Tell the agent what to change next…"}
        aria-label="Message the agent"
        className="mt-3 field-sizing-content block max-h-[40vh] min-h-[34px] w-full resize-none bg-transparent px-4 pb-1 text-[14px] leading-[1.55] text-fg outline-none placeholder:text-fg-subtle"
      />
      <div className="flex h-11 items-center gap-2 pr-2 pb-1.5 pl-4 text-2xs text-fg-subtle">
        <Who v={v} />
        <span className="flex-1" />
        <Hint kind={asks && !words ? "answer" : !working ? "" : words ? "steer" : "stop"} sendKeys={sendKeys} nowKeys={keysForNow(enterSends)} />
        <Act act={act} ready={act === "stop" || (!!words && !why)} pending={s.spinning} keys={act === "stop" ? ["esc"] : sendKeys} onClick={() => (toField(), act === "stop" ? stopAnswer(t) : submit(false))} />
      </div>
    </div>
  );
}

/** What the keys do now. It stands beside the button and moves nothing. */
function Hint({ kind, sendKeys, nowKeys }: { kind: "" | "answer" | "steer" | "stop"; sendKeys: string[]; nowKeys: string[] }) {
  return (
    <AnimatePresence initial={false} mode="popLayout">
      {kind && (
        <motion.span key={kind} aria-hidden initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} className="hidden shrink-0 items-center gap-1.5 whitespace-nowrap @md:flex">
          {kind === "answer" ? (
            <>
              <Kbd keys={["up"]} /> to the question
            </>
          ) : kind === "stop" ? (
            <>
              <Kbd keys={["esc"]} /> stops
            </>
          ) : (
            <>
              <Kbd keys={sendKeys} /> at its next step <Kbd keys={nowKeys} className="pl-1.5" /> now
            </>
          )}
        </motion.span>
      )}
    </AnimatePresence>
  );
}

/** One button in one place: it sends, or stops when there is nothing to send. */
function Act({ act, ready, pending, keys, onClick }: { act: "send" | "stop"; ready: boolean; pending: boolean; keys: string[]; onClick(): void | Promise<unknown> }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const label = act === "stop" ? "Stop" : "Send";
  const Icon = act === "stop" ? Square : ArrowUp;
  return (
    <Tip content={label} shortcut={keys}>
      <Button
        aria-label={label}
        size="icon-sm"
        variant="ghost"
        pending={pending}
        disabled={!ready && !pending}
        onClick={onClick}
        className={cn(
          "size-8 rounded-full active:not-disabled:scale-90 [&_svg]:size-4",
          !ready ? "bg-surface-3 text-fg-subtle disabled:opacity-100" : act === "stop" ? "bg-fg text-bg hover:not-disabled:bg-tint hover:not-disabled:text-bg [&_svg]:size-3" : "bg-accent text-on-accent hover:not-disabled:bg-accent hover:not-disabled:text-on-accent",
        )}
      >
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={act} initial={{ opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" }} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={{ opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" }} transition={spring} className="grid place-items-center">
            <Icon strokeWidth={2.2} fill={act === "stop" ? "currentColor" : "none"} />
          </motion.span>
        </AnimatePresence>
      </Button>
    </Tip>
  );
}

// ---- behind the field ----

function Tray({ v, s, onAsk }: { v: CodingTaskView; s: Sending; onAsk(step: string): void }) {
  const t = v.task;
  const queue = v.queue ?? [];
  const files = t.changed ?? [];
  const coming: QueuedMessage | undefined = s.sending?.inLine ? { id: s.sending.row, text: s.sending.text, at: "" } : undefined;
  const said = (v.events ?? []).filter((e) => e.type === "user").map((e) => e.text);
  return (
    <Fold open={queue.length > 0 || files.length > 0 || !!s.error || !!coming}>
      <div className="mx-3 -mb-4 rounded-t-[14px] border border-b-0 border-line bg-surface pt-0.5 pb-4">
        <Fold open={!!s.error}>
          <div role="alert" className="flex items-start gap-2 py-1 pr-1 pl-3 text-[13px] text-danger">
            <CircleAlert size={14} aria-hidden className="mt-1.5 shrink-0" />
            <p className="min-w-0 flex-1 py-1 text-pretty break-words">
              <SettingText text={s.error} />
            </p>
            <IconButton
              label="Close"
              icon={X}
              size="icon-sm"
              onClick={() => {
                toField();
                s.forget();
              }}
            />
          </div>
        </Fold>
        {/* From its end: a long line shows what was said last. */}
        <div className="flex max-h-44 flex-col-reverse overflow-y-auto">
          <ul aria-label={terminal(t.state) ? "Messages that were not sent" : "Not read yet"}>
            <AnimatePresence initial={false} custom={said}>
              {(coming ? [...queue, coming] : queue).map((m, i) => (
                <Rowing key={s.rows[m.id] ?? m.id} text={m.text}>
                  <Waiting t={t} m={m} first={i === 0} more={queue.length > 1} sending={m === coming} />
                </Rowing>
              ))}
            </AnimatePresence>
          </ul>
        </div>
        {files.length > 0 && <Changed v={v} files={files} onAsk={onAsk} />}
      </div>
    </Fold>
  );
}

/** One that was read leaves at once: its place is in the conversation from this frame on. */
function Rowing({ text, children }: { text: string; children: ReactNode }) {
  const spring = useSpring("snappy");
  const out = (said: (string | undefined)[]) => ({ height: 0, opacity: 0, transition: said.includes(text) ? { duration: 0 } : spring });
  return (
    <motion.li variants={{ out }} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit="out" transition={spring} className="overflow-hidden">
      {children}
    </motion.li>
  );
}

/**
 * A message that the agent has not read, or that is on its way to the server (sending). It reads them all at once,
 * so the first says when, and sends them all. When its task is over nothing takes it any more, and Start again has its words.
 */
function Waiting({ t, m, first, more, sending }: { t: CodingTask; m: QueuedMessage; first: boolean; more: boolean; sending: boolean }) {
  const over = terminal(t.state);
  const no = over && "This task is over";
  const working = t.state === "working";
  const now = more ? "Send all now" : "Send now";
  const notNow = no || (working || t.state === "idle" ? false : "It has not begun yet");
  const keys = keysForNow(useSetting("ui.assistant.enter_sends"));
  const menu = useContextMenu(() => [
    { kind: "item", label: now, icon: ArrowUp, shortcut: keys, disabled: notNow, onSelect: () => void sendWaiting(t) },
    { kind: "item", label: "Edit", icon: PencilLine, disabled: no, onSelect: () => void editWaiting(t, m) },
    { kind: "item", label: "Copy message", icon: Copy, onSelect: () => copyQuietly(m.text, "message") },
    { kind: "separator" },
    { kind: "item", label: "Remove", icon: X, danger: true, disabled: no, onSelect: () => void dropWaiting(t, m) },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- right-click shortcut only: its entries are the buttons beside it
    <div onContextMenu={sending ? undefined : menu} className={cn("flex h-8 items-center gap-2 pr-1 pl-3 text-[13px] transition-opacity duration-[calc(140ms*var(--k-dur,1))]", sending && "opacity-60")}>
      <CornerDownRight size={13} aria-hidden className="shrink-0 text-fg-subtle" />
      <span title={m.text} className="min-w-0 flex-1 truncate text-fg-muted">
        {m.text}
      </span>
      {sending ? null : over ? (
        <span className="flex shrink-0 items-center gap-1 text-2xs text-fg-subtle">
          not sent
          <CopyButton text={m.text} what="message" className="size-7" />
        </span>
      ) : (
        <span className="flex shrink-0 items-center text-fg-subtle">
          {first && <span className="hidden pr-1.5 text-2xs @md:inline">{working ? "at its next step" : busy(t.state) ? "when it starts" : "not read yet"}</span>}
          {first && !notNow && <IconButton label={now} shortcut={keys} icon={ArrowUp} size="icon-sm" className="text-fg-subtle" onClick={() => sendWaiting(t)} />}
          <IconButton label="Edit" icon={PencilLine} size="icon-sm" className="text-fg-subtle" onClick={() => editWaiting(t, m)} />
          <IconButton label="Remove" icon={X} size="icon-sm" className="text-fg-subtle" onClick={() => dropWaiting(t, m)} />
        </span>
      )}
    </div>
  );
}

function Changed({ v, files, onAsk }: { v: CodingTaskView; files: string[]; onAsk(step: string): void }) {
  const [open, setOpen] = useState(false);
  const t = v.task;
  const why = can(t).propose;
  const edits = open ? lastEdits(turnsOf(t.prompt, v.events ?? [])) : undefined;
  return (
    <>
      <div className="flex h-10 items-center gap-2 pr-1.5 pl-1.5 text-[13px]">
        <button type="button" onClick={() => setOpen(!open)} aria-expanded={open} className="k-ring flex h-7 min-w-0 flex-1 items-center gap-2 rounded-xs px-1.5 text-left text-fg-muted transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:text-fg">
          <FileDiff size={14} aria-hidden className="shrink-0 text-fg-subtle" />
          <span className="shrink-0 tabular-nums">
            {files.length} {files.length === 1 ? "file" : "files"} changed
          </span>
          <ChevronDown size={13} aria-hidden className={cn("shrink-0 text-fg-subtle transition-[rotate] duration-[calc(180ms*var(--k-dur,1))] ease-out", !open && "-rotate-90")} />
          <span aria-hidden className={cn("min-w-0 truncate font-mono text-2xs text-fg-subtle transition-opacity duration-[calc(140ms*var(--k-dur,1))]", open && "opacity-0")}>{files.join("  ")}</span>
        </button>
        {!t.headless && !terminal(t.state) && (
          <Button size="sm" variant={why ? "secondary" : "primary"} icon={GitPullRequest} disabled={!!why} title={why || `Commits them to ${t.branch} and opens a pull request`} onClick={() => proposeTask(t).catch(() => {})}>
            Open pull request
          </Button>
        )}
      </div>
      <Fold open={open}>
        <ul aria-label="Changed files" className="max-h-48 overflow-y-auto px-1.5 pb-1.5">
          {files.map((f) => (
            <FileLine key={f} path={f} step={edits?.get(f)} onAsk={onAsk} />
          ))}
        </ul>
      </Fold>
    </>
  );
}

function FileLine({ path, step, onAsk }: { path: string; step?: string; onAsk(step: string): void }) {
  const byCommand = "A command changed it, so no step shows how";
  const menu = useContextMenu(() => [
    { kind: "item", label: "Show the change", icon: Eye, disabled: step ? false : byCommand, onSelect: () => onAsk(step!) },
    { kind: "item", label: "Copy path", icon: Copy, onSelect: () => copyQuietly(path, "path") },
  ]);
  return (
    <li>
      <button
        type="button"
        onClick={() => (step ? onAsk(step) : copyQuietly(path, "path"))}
        onContextMenu={menu}
        title={step ? "Show the change" : `${byCommand}. Click to copy its path`}
        className="k-ring flex h-7 w-full items-center rounded-xs px-1.5 text-left font-mono text-[12px] text-fg-muted transition-[background-color,color] duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.05] hover:text-fg"
      >
        <span className="truncate">{path}</span>
      </button>
    </li>
  );
}

// ---- in the field's place ----

const card = "k-spark relative flex min-h-[60px] flex-wrap items-center gap-x-3 gap-y-2 rounded-[18px] bg-surface-2 py-2.5 pr-3 pl-4";

function Alone({ v }: { v: CodingTaskView }) {
  return (
    <div className={card}>
      <div className="flex min-w-0 flex-1 flex-col">
        <p className="text-[13px] text-pretty text-fg-muted">It works alone, and opens its pull request itself.</p>
        <Who v={v} />
      </div>
      <Button size="sm" icon={Ban} onClick={() => cancelTask(v.task).catch(() => {})}>
        Stop
      </Button>
    </div>
  );
}

function Over({ v, onGone }: { v: CodingTaskView; onGone(): void }) {
  const t = v.task;
  const done = t.state === "done";
  const Icon = done ? GitPullRequest : t.state === "failed" ? CircleAlert : Ban;
  const openPreview = () => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: t.projectId, envId: v.previewEnvironmentId! } });
  return (
    <div className={card}>
      <Icon size={16} aria-hidden className={cn("shrink-0", done ? "text-live" : t.state === "failed" ? "text-danger" : "text-old")} />
      <div className="flex min-w-40 flex-1 flex-col">
        <p className="text-[14px] text-fg">{done ? `Pull request ${t.pullRequest ? `#${t.pullRequest.number} ` : ""}is open` : t.state === "failed" ? "This task failed" : "This task was ended"}</p>
        <Who v={v} />
      </div>
      <div className="flex items-center gap-2">
        {v.previewEnvironmentId && (
          <Button size="sm" icon={MonitorPlay} title={`Preview ${v.previewState ?? ""}`.trim()} onClick={openPreview}>
            Preview
          </Button>
        )}
        {!done && (
          <Button size="sm" variant="ghost" icon={Trash2} onClick={() => deleteTask(t).then((gone) => gone && onGone(), () => {})}>
            Delete
          </Button>
        )}
        <Button size="sm" variant={done ? "ghost" : "primary"} icon={RotateCcw} onClick={() => startAgain(t)}>
          Start again
        </Button>
        {t.pullRequest && (
          <Button size="sm" variant="primary" icon={ExternalLink} onClick={() => openPR(t)}>
            Open
          </Button>
        )}
      </div>
    </div>
  );
}
