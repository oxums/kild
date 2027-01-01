// One coding task's conversation, live: what was asked, the work (Steps), the
// answer, what the agent does now, and a change that waits for a person
// (HeldChange). The Coding page puts its message field at the end of it; the
// automations page only says who did the work.
//
// It follows the end only while the reader is there: scrolling up stops it,
// and a button leads back (Smashing Magazine, "Designing stable interfaces for
// streaming content"; github.com/stackblitz-labs/use-stick-to-bottom).
import { ArrowDown, Code2, Copy, GitPullRequest, PencilLine, Play, Reply, RotateCcw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { memo, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { Thinking } from "@/assistant/Thinking";
import { why } from "@/automations/logic";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { useSetting } from "@/settings/store";
import { useNow } from "@/traces/parts";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { Say } from "@/ui/tooltip";
import { copyQuietly } from "./actions";
import type { CodingTask, CodingTaskView } from "./api";
import { HeldChange } from "./HeldChange";
import { agentLabel, booting, busy, stateLabel } from "./logic";
import { Question, Reaching } from "./Question";
import { useCodingLive, useCodingTask } from "./queries";
import { Asked, Said, Word, Work } from "./Steps";
import { answerFrom, answerOf, isLong, NOT_OPENED, quote, turnsOf, waited, type Turn } from "./turns";

export function TaskTranscript({ taskId, environmentId }: { taskId: string; environmentId: string }) {
  useCodingLive(environmentId);
  const q = useCodingTask(taskId);
  if (q.isPending) return <ConversationSkeleton />;
  if (!q.data) return <EmptyState icon={Code2} title="Couldn't load the task" body={why(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />;
  return <Conversation v={q.data} foot={q.data.task.agent && <Who v={q.data} />} />;
}

/** Who does the work, and with which model. */
export function Who({ v }: { v: CodingTaskView }) {
  const { agent, usage } = v.task;
  if (!agent) return null;
  const model = v.events?.findLast((e) => e.type === "turn" && e.model)?.model;
  const tokens = (usage?.inputTokens ?? 0) + (usage?.outputTokens ?? 0);
  return (
    <Say className="text-2xs text-fg-subtle" more={[`${agentLabel(agent)} does the work${model ? ` with the model ${model}` : ""} (coding.agent, ai.coding.model)`, tokens > 0 && `${tokens.toLocaleString("en-US")} tokens so far`].filter(Boolean).join(". ")}>
      {agentLabel(agent)}
      {model && <span className="pl-2">{model}</span>}
    </Say>
  );
}

export const ConversationSkeleton = () => (
  <div aria-busy className="mx-auto flex w-full max-w-[45rem] flex-1 flex-col gap-3 px-5 pt-5">
    <Skeleton className="h-9 w-3/5 self-end rounded-[16px]" />
    <Skeleton className="mt-3 h-4 w-2/5" />
    <Skeleton className="h-4 w-4/5" />
    <Skeleton className="h-4 w-3/5" />
  </div>
);

/** What a reader can say from inside the conversation. */
export interface Talk {
  /** Puts text into the message field. */
  write(text: string): void;
  /** Says it at once. */
  send(text: string): void;
  /** Ends what the agent does now. */
  stop?(): void;
  /** Opens the pull request. */
  propose?(): void;
}

/** Nearer to the end than this is at the end. */
const NEAR = 60;
/** So much of what was opened is seen, if it has so much. */
const SEEN = 240;

const near = (el: HTMLElement) => el.scrollHeight - el.scrollTop - el.clientHeight < NEAR;

/** Keeps a scroller at its end while the reader is there. What the reader opens (in a [data-opens]) stays under their eyes instead. */
function useFollow() {
  const scroller = useRef<HTMLDivElement>(null);
  const column = useRef<HTMLDivElement>(null);
  const footer = useRef<HTMLDivElement>(null);
  const following = useRef(true);
  const opened = useRef<Element | null>(null); // the button of it
  const goes = useRef(0); // the height of what is about to go
  const top = useRef(0); // where this hook left it: a scroll from there is the reader's
  const [away, setAway] = useState(false);
  const reduce = useReduce();
  useLayoutEffect(() => {
    const el = scroller.current!;
    const inside = column.current!;
    let later: ReturnType<typeof setTimeout> | undefined;
    const keep = () => {
      clearTimeout(later);
      if (inside.matches(":active") || document.querySelector("[role=menu]")) {
        later = setTimeout(keep, 200); // a scroll closes a menu, and takes away what the mouse is held down on
        return;
      }
      if (opened.current?.ariaExpanded === "false" && near(el)) {
        opened.current = null; // closed again, and the end is here
        following.current = true;
      }
      if (following.current) el.scrollTop = el.scrollHeight;
      else if (opened.current) {
        const box = opened.current.closest("[data-opens]")!.getBoundingClientRect();
        const edge = footer.current ? footer.current.getBoundingClientRect().top : el.getBoundingClientRect().bottom;
        el.scrollTop += Math.max(0, box.top + Math.min(box.height, SEEN) - edge);
      }
      top.current = el.scrollTop;
      setAway(!following.current && !near(el));
    };
    const onClick = (e: MouseEvent) => {
      const by = e.target instanceof Element && e.target.closest("[data-opens] [aria-expanded]");
      if (!by || by.ariaHasPopup) return; // a menu opens above it all
      following.current = false;
      opened.current = by;
    };
    const grows = new ResizeObserver(keep);
    grows.observe(el);
    grows.observe(inside);
    inside.addEventListener("click", onClick, true); // before what it opens is drawn
    keep();
    return () => {
      clearTimeout(later);
      grows.disconnect();
      inside.removeEventListener("click", onClick, true);
    };
  }, []);
  return {
    scroller,
    column,
    footer,
    away,
    /** Whether el can go, with others that go too, without moving what is below it: the view stays full, and at its end. */
    still: (el: HTMLElement) => {
      const all = goes.current + el.offsetHeight;
      if (!following.current || !scroller.current || scroller.current.scrollTop < all) return false;
      goes.current = all;
      requestAnimationFrame(() => (goes.current = 0));
      return true;
    },
    onScroll: () => {
      const el = scroller.current!;
      const by = el.scrollTop - top.current;
      if (!by) return;
      top.current = el.scrollTop;
      opened.current = null;
      // Up, and still at the very end: something got shorter (the field, when its words went), and nobody scrolled.
      following.current = by > 0 ? following.current || near(el) : following.current && el.scrollHeight - el.scrollTop - el.clientHeight <= 1;
      setAway(!following.current && !near(el));
    },
    /** Leaves the end. el: to read from there on. */
    leave: (el?: HTMLElement | null) => {
      following.current = false;
      opened.current = null;
      if (el && scroller.current) scroller.current.scrollTop = el.offsetTop - 12;
    },
    toEnd: () => {
      const el = scroller.current;
      following.current = true;
      opened.current = null;
      setAway(false);
      el?.scrollTo({ top: el.scrollHeight, behavior: reduce ? "auto" : "smooth" });
    },
  };
}

const nobody = () => {};

export function Conversation({ v, sending, talk, foot, asked, onSeen = nobody }: { v: CodingTaskView; sending?: string; talk?: Talk; foot?: ReactNode; asked?: string; onSeen?(): void }) {
  const t = v.task;
  const events = v.events ?? [];
  const width = useSetting("ui.coding.width");
  const { scroller, column, footer, away, still, onScroll, leave, toEnd } = useFollow();
  const turns = turnsOf(t.prompt, events, sending);
  const from = answerFrom(turns); // what was said since then is read on the way, and belongs to the same answer
  const working = t.state === "working" || t.state === "asking";
  // A question whose place in the conversation is not known stands at its end.
  const placed = new Set(events.map((e) => e.access));
  const loose = new Set(v.access.items.filter((a) => a.state === "waiting" && !placed.has(a.group)).map((a) => a.group));
  const reaching = useMemo(() => ({ task: t, access: v.access }), [t, v.access]);
  // Old tasks keep why they failed only beside the transcript.
  const last = events[events.length - 1];
  const failed = t.state === "failed" && last?.type !== "error" ? t.message || "It failed." : undefined;

  useEffect(() => {
    if (sending !== undefined) toEnd(); // whoever says something wants to see what comes of it
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once for each message
  }, [sending]);

  // A waiting change is read from its top: the end of the conversation is its buttons.
  const change = useRef<HTMLDivElement>(null);
  const digest = t.state === "held" ? t.hold?.digest : undefined;
  useLayoutEffect(() => {
    if (digest) leave(change.current);
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once for each change that waits
  }, [digest]);

  // Kept while away: how much there was when the reader left, so the button can say that more came.
  const [left, setLeft] = useState<number>();
  if (away && left === undefined) setLeft(events.length);
  if (!away && left !== undefined) setLeft(undefined);
  const news = away && left !== undefined && events.length > left;

  const seen = () => {
    leave();
    onSeen();
  };
  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented || e.target instanceof HTMLTextAreaElement || !talk?.stop) return; // the field has an Esc of its own
    e.preventDefault();
    talk.stop();
  };

  return (
    <Reaching value={reaching}>
    <Asked value={{ step: asked, seen }}>
      {/* A click on its words gives it the focus: the arrow keys scroll it then, and Esc stops the agent as it does in the field. */}
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the same is a button beside the field */}
      <div ref={scroller} tabIndex={-1} onScroll={onScroll} onKeyDown={onKeyDown} className="relative min-h-0 flex-1 overflow-y-auto overscroll-contain outline-none">
        <div aria-hidden className="pointer-events-none sticky top-0 z-10 -mb-4 h-4 bg-[linear-gradient(to_bottom,var(--color-surface),transparent)]" />
        <div ref={column} className="@container mx-auto flex min-h-full w-full flex-col px-5" style={{ maxWidth: width + 40 }}>
          {/* Off: words arrive in pieces, and a reader would hear each. Spoken says what matters. */}
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a log: a list that grows at its end */}
          <div role="log" aria-label="Conversation" aria-live="off" className="flex min-w-0 flex-col gap-5 pt-5 pb-4">
            {turns.map((turn, i) => (
              // The number of a turn is its name: what is being sent becomes the one that the server keeps, in place.
              <TurnView key={i} turn={turn} live={working && i >= from && !turn.sending} latest={i >= from} last={i === turns.length - 1} still={still} talk={talk} />
            ))}
            {[...loose].map((group) => (
              <Question key={group} group={group} />
            ))}
            {failed && <Word b={{ kind: "error", text: failed }} />}
            <Now key={from} t={t} asks={v.access.items.some((a) => a.state === "waiting")} turn={turns[turns.length - 1]!} from={turns[from]!.from + waited(turns.slice(from).flatMap((x) => x.work), v.access.items)} />
            <div ref={change} className="shrink-0 empty:hidden">
              <HeldChange task={t} />
            </div>
          </div>
          {foot && (
            <div ref={footer} className="pointer-events-none sticky bottom-0 z-10 mt-auto bg-[linear-gradient(to_top,var(--color-surface)_calc(100%-1.5rem),transparent)] pt-6 pb-4 [&>*]:pointer-events-auto">
              <ToEnd show={away} news={news} onClick={toEnd} />
              {foot}
            </div>
          )}
        </div>
      </div>
      <Spoken t={t} turn={turns[turns.length - 1]!} waits={!!v.queue?.length} />
    </Asked>
    </Reaching>
  );
}

function ToEnd({ show, news, onClick }: { show: boolean; news: boolean; onClick(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence>
      {show && (
        <motion.div
          initial={{ opacity: 0, scale: reduce ? 1 : 0.8, y: reduce ? 0 : 6 }}
          animate={{ opacity: 1, scale: 1, y: 0 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.9, transition: { duration: 0.12 } }}
          transition={spring}
          className="absolute -top-5 left-1/2 -ml-4"
        >
          <IconButton label={news ? "New below" : "To the end"} icon={ArrowDown} variant="secondary" onClick={onClick} className="rounded-full shadow-pop" />
          {news && <span aria-hidden className="pointer-events-none absolute top-0 right-0 size-2 rounded-full bg-accent ring-2 ring-surface" />}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** live: it is worked on. latest: it is of the last answer, or of the one being given. */
const TurnView = memo(function TurnView({ turn, live, latest, last, still, talk }: { turn: Turn; live: boolean; latest: boolean; last: boolean; still(el: HTMLElement): boolean; talk?: Talk }) {
  const answer = answerOf(turn);
  const over = !live && !turn.sending;
  const end = turn.rest[turn.rest.length - 1];
  const notOpened = end?.kind === "error" && end.code === NOT_OPENED;
  const again = notOpened ? talk?.propose : talk && turn.end !== "answered" ? () => talk.send(turn.end === "failed" ? "Try again." : "Go on.") : undefined;
  const picked = () => {
    const s = window.getSelection()?.toString().trim();
    return s || answer;
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy answer", icon: Copy, disabled: answer ? false : "No answer yet", onSelect: () => copyQuietly(answer, "answer") },
    ...(talk ? [{ kind: "item" as const, label: "Reply", icon: Reply, disabled: answer ? (false as const) : "No answer yet", onSelect: () => talk.write(quote(picked())) }] : []),
  ]);
  return (
    <div className="group/turn flex min-w-0 flex-col gap-3">
      <Ask turn={turn} talk={talk} />
      {(turn.work.length > 0 || turn.rest.length > 0) && (
        // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- right-click shortcut only: its entries are the buttons below
        <div onContextMenu={menu} className="flex min-w-0 flex-col gap-2.5">
          <Work turn={turn} live={live} latest={latest} still={still} />
          {turn.rest.map((b, i) =>
            b.kind === "text" ? (
              <Said key={i} text={b.text} streaming={live && i === turn.rest.length - 1} />
            ) : (
              b.kind !== "steps" && b.kind !== "access" && (
                <Word key={i} b={b}>
                  {over && last && b === end && again && (
                    <Button size="xs" variant="ghost" icon={notOpened ? GitPullRequest : turn.end === "failed" ? RotateCcw : Play} title={notOpened ? "Opens the pull request again" : undefined} onClick={again}>
                      {notOpened || turn.end === "failed" ? "Try again" : "Go on"}
                    </Button>
                  )}
                </Word>
              )
            ),
          )}
          {over && answer && (
            // As tall as the line that said what the agent does, which it replaces. Of an older turn it lies in the space before the next one.
            <div className={cn("-ml-1.5 flex h-7 items-center gap-0.5 transition-opacity duration-[calc(160ms*var(--k-dur,1))]", !last && "-mb-6 opacity-0 group-hover/turn:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100")}>
              <CopyButton text={answer} what="answer" className="size-7" />
              {talk && <IconButton label="Reply" icon={Reply} size="icon-sm" className="text-fg-subtle" onMouseDown={(e) => e.preventDefault()} onClick={() => talk.write(quote(picked()))} />}
            </div>
          )}
        </div>
      )}
    </div>
  );
});

/** What the user said. */
function Ask({ turn, talk }: { turn: Turn; talk?: Talk }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const lines = useSetting("ui.coding.message_lines");
  const [whole, setWhole] = useState(false);
  const long = isLong(turn.ask, lines);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy message", icon: Copy, onSelect: () => copyQuietly(turn.ask, "message") },
    ...(talk ? [{ kind: "item" as const, label: "Edit and send again", icon: PencilLine, onSelect: () => talk.write(turn.ask) }] : []),
  ]);
  return (
    <motion.div initial={{ opacity: 0, y: reduce ? 0 : 10, scale: reduce ? 1 : 0.98 }} animate={{ opacity: turn.sending ? 0.6 : 1, y: 0, scale: 1 }} transition={spring} style={{ originX: 1 }} className="group/ask flex min-w-0 items-end justify-end gap-1">
      <div className="flex shrink-0 text-fg-subtle opacity-0 transition-opacity duration-[calc(160ms*var(--k-dur,1))] group-hover/ask:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100">
        {talk && <IconButton label="Edit and send again" icon={PencilLine} size="icon-sm" className="text-fg-subtle" onClick={() => talk.write(turn.ask)} />}
        <CopyButton text={turn.ask} what="message" className="size-7" />
      </div>
      <div data-opens onContextMenu={menu} className="max-w-[min(85%,36rem)] min-w-0 rounded-[16px] rounded-br-[6px] bg-surface-3 px-3.5 py-2 text-[14px] leading-[1.55] text-fg">
        <p className="break-words whitespace-pre-wrap" style={long && !whole ? { display: "-webkit-box", WebkitBoxOrient: "vertical", WebkitLineClamp: lines, overflow: "hidden" } : undefined}>
          {turn.ask}
        </p>
        {long && (
          <button type="button" onClick={() => setWhole(!whole)} aria-expanded={whole} className="k-ring mt-1 rounded-xs text-[13px] text-fg-muted hover:text-fg">
            {whole ? "Show less" : "Show more"}
          </button>
        )}
      </div>
    </motion.div>
  );
}

/** The line under the conversation while somebody is at work: what happens now, for how long, and whether it may be stuck. */
function Now({ t, asks, turn, from }: { t: CodingTask; asks: boolean; turn: Turn; from: number }) {
  if (!busy(t.state) || t.state === "asking" || asks) return null; // its question says it
  const steps = turn.work.flatMap((b) => (b.kind === "steps" ? b.steps : []));
  return (
    <div className="-mt-2.5 flex h-7 items-center gap-2 text-[13px] text-fg-subtle">
      {t.state === "working" && (!t.message || t.message === "The agent is working.") ? (
        <>
          <Thinking tools={steps} word={steps[steps.length - 1]?.pending ? "Working" : undefined} />
          <Clock t={t} turn={turn} began={from} />
        </>
      ) : (
        <>
          <span className="grid size-4 shrink-0 place-items-center">{booting(t.state) || t.message === "Waking the sandbox." ? <SpinnerTrace size={16} className="text-building" /> : <SpinnerClassic size={14} className="text-building" />}</span>
          <span className="truncate">{(t.message || stateLabel[t.state]).replace(/\.$/, "")}</span>
        </>
      )}
    </div>
  );
}

function Clock({ t, turn, began }: { t: CodingTask; turn: Turn; began: number }) {
  const now = useNow(1000);
  const [from] = useState(began || now); // its first event comes later than its start
  const slowAfter = useSetting("ui.coding.slow_after");
  const quiet = now - Math.max(Date.parse(t.updatedAt) || 0, turn.from + turn.tookMs);
  return (
    <>
      <span className="text-[12.5px] tabular-nums">{duration(Math.max(0, now - from))}</span>
      {quiet > slowAfter && <span className="truncate text-warning">Quiet for {duration(quiet)}. A long command may still run; stop it if it looks stuck.</span>}
    </>
  );
}

/** For screen readers: what the agent does, that it has a message to read, and its answer once it is whole. */
function Spoken({ t, turn, waits }: { t: CodingTask; turn: Turn; waits: boolean }) {
  const end = turn.rest[turn.rest.length - 1];
  const how = turn.end !== "answered" || end?.kind === "error" ? turn.rest.findLast((b) => b.kind === "error" || b.kind === "note") : undefined;
  const said = t.state === "idle" && !turn.sending ? (how && "text" in how ? how.text : `The agent answered. ${answerOf(turn).replace(/\*\*|~~|`|^#+ /gm, "").slice(0, 500)}`) : busy(t.state) && t.state !== "asking" ? (waits ? "The agent reads your message at its next step." : "") : `${stateLabel[t.state]}. ${t.message}`;
  return <output className="sr-only">{said.trim()}</output>;
}
