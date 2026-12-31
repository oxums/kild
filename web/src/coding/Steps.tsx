// What the agent did, a line for each step: its kind, what it was about, how it
// went. A click shows what a reader wants of that kind: the lines an edit
// changed, what a command printed. The answer is what counts, so once it is
// there the work folds into one line ("give answers first; provide detail on
// demand", https://www.nngroup.com/articles/less-chat-more-answer/).
import { Bot, ChevronDown, Copy, FilePen, FilePlus2, FileText, FileX2, FolderSearch, Globe, Search, SquareTerminal, Wrench, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { createContext, use, useEffect, useRef, useState, type ReactNode } from "react";
import { pretty } from "@/assistant/logic";
import { Markdown } from "@/assistant/Markdown";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { parseAnsi } from "@/logs/ansi";
import { Highlighted } from "@/logs/Highlighted";
import { CopyButton } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import { copyQuietly } from "./actions";
import { foldable, stepView, workedFor, workText, type Block, type Step, type StepKind, type StepView, type Turn } from "./turns";

/** The step that somebody asked to see from elsewhere (a changed file). It opens on its way, and what holds it does too. */
export const Asked = createContext<{ step?: string; seen(): void }>({ seen: () => {} });

const icons: Record<StepKind, LucideIcon> = { run: SquareTerminal, read: FileText, write: FilePlus2, edit: FilePen, delete: FileX2, list: FolderSearch, search: Search, web: Globe, agent: Bot, other: Wrench };

const row = "k-ring group/row -mx-1.5 flex h-7 max-w-[calc(100%+0.75rem)] min-w-0 items-center gap-2 rounded-sm px-1.5 text-left text-[13px] text-fg-muted transition-[background-color,color] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05]";

const Chevron = ({ open, always }: { open: boolean; always?: boolean }) => (
  <ChevronDown
    size={13}
    aria-hidden
    className={cn(
      "shrink-0 text-fg-subtle transition-[rotate,opacity] duration-[calc(180ms*var(--k-dur,1))] ease-out",
      open ? "rotate-0" : "-rotate-90",
      !open && !always && "opacity-0 group-hover/row:opacity-100 group-focus-visible/row:opacity-100",
    )}
  />
);

/** Opens and closes in place. now: at once, for who is on the way to something inside. */
export function Fold({ open, now, children }: { open: boolean; now?: boolean; children: ReactNode }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {open && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={now ? { duration: 0 } : spring} className="-mx-1.5 max-w-[calc(100%+0.75rem)] overflow-hidden px-1.5">
          {children}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function StepRow({ step }: { step: Step }) {
  const [open, setOpen] = useState(false);
  const [asked, setAsked] = useState(false);
  const ref = useRef<HTMLButtonElement>(null);
  const reduce = useReduce();
  const from = use(Asked);
  const v = stepView(step);
  const wanted = from.step === step.id;
  if (wanted && !asked) {
    setAsked(true);
    setOpen(true);
  } else if (!wanted && asked) setAsked(false);
  useEffect(() => {
    const el = ref.current;
    if (!wanted || !el) return;
    from.seen();
    el.focus({ preventScroll: true });
    // Two frames on, what was closed around it is open, so it is where it will be.
    requestAnimationFrame(() => requestAnimationFrame(() => el.scrollIntoView({ block: "start", behavior: reduce ? "auto" : "smooth" })));
  }, [wanted, from, reduce]);
  const what = v.kind === "run" ? "command" : v.path !== undefined || v.kind === "read" ? "path" : "words";
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Hide" : "Show", icon: ChevronDown, onSelect: () => ref.current?.click() },
    { kind: "separator" },
    { kind: "item", label: `Copy ${what}`, icon: Copy, disabled: v.arg ? false : "It names none", onSelect: () => copyQuietly(v.arg, what) },
    { kind: "item", label: "Copy result", icon: Copy, disabled: v.output ? false : step.pending ? "No result yet" : "It said nothing", onSelect: () => copyQuietly(parseAnsi(v.output).text, "result") },
  ]);
  const Icon = icons[v.kind];
  return (
    <div data-opens className="k-rise max-w-full min-w-0">
      <button ref={ref} type="button" onClick={() => setOpen(!open)} onContextMenu={menu} aria-expanded={open} className={cn(row, "scroll-mt-14")}>
        <Icon size={14} strokeWidth={1.9} aria-hidden className={cn("shrink-0 transition-colors duration-[calc(300ms*var(--k-dur,1))]", step.pending ? "text-building" : step.isError ? "text-danger" : "text-fg-subtle")} />
        <span className="flex min-w-0 items-baseline gap-1.5">
          <span className={cn("shrink-0", step.pending && "k-glimmer")}>{v.verb}</span>
          {v.arg && <span className="truncate font-mono text-[12px] text-fg">{v.arg}</span>}
        </span>
        <span className="flex shrink-0 items-center gap-2 text-2xs tabular-nums">
          {v.added > 0 && <span className="text-live">+{v.added}</span>}
          {v.removed > 0 && <span className="-ml-1 text-danger">−{v.removed}</span>}
          {!step.pending && (v.exit ? <span className="text-danger">exit {v.exit}</span> : step.isError && <span className="text-danger">failed</span>)}
          {(step.tookMs ?? 0) >= 1000 && <span className="text-fg-subtle">{duration(step.tookMs!)}</span>}
        </span>
        <Chevron open={open} />
      </button>
      <Fold open={open} now={wanted}>
        <Detail step={step} v={v} />
      </Fold>
    </div>
  );
}

const pane = "max-h-80 overflow-auto px-3 py-2 whitespace-pre-wrap [overflow-wrap:anywhere]";

function Detail({ step, v }: { step: Step; v: StepView }) {
  const { text, spans } = parseAnsi(v.output);
  // The words of a write or an edit are in the diff; what came back matters only when it went wrong.
  const says = v.diff && !step.isError ? "" : text;
  const input = v.kind === "other" ? pretty(step.input) : "";
  return (
    <div className="group/code relative mt-0.5 mb-2 ml-5 overflow-hidden rounded-md border border-line bg-canvas font-mono text-[12px] leading-[1.55] text-fg-muted">
      {v.kind === "run" && (
        <pre className={cn(pane, "max-h-40 pr-10 text-fg")}>
          <span className="text-fg-subtle select-none">$ </span>
          {v.arg}
        </pre>
      )}
      {input && <pre className={cn(pane, "pr-10")}>{input}</pre>}
      {v.diff && v.diff.length > 0 && <Diff lines={v.diff} />}
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard must reach it */}
      {says.trim() && <pre tabIndex={0} aria-label="Result" className={cn(pane, "k-ring rounded-b-md", v.kind === "run" || input || v.diff ? "border-t border-line" : "rounded-t-md pr-10")}><Highlighted text={says.trimEnd()} tints={spans} ranges={[]} current={-1} /></pre>}
      {!says.trim() && !v.diff && <p className={cn("px-3 py-2 font-sans text-2xs text-fg-subtle", (v.kind === "run" || input) && "border-t border-line")}>{step.pending ? "Nothing yet" : "It printed nothing"}</p>}
      <CopyButton
        text={v.diff ? v.diff.filter((l) => l.type !== "removed").map((l) => l.text).join("\n") : text || v.arg}
        what={v.diff ? "new text" : text ? "result" : "command"}
        className="absolute top-1 right-1 opacity-0 transition-[opacity,background-color,color,scale] group-hover/code:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100"
      />
    </div>
  );
}

/** One element for each run of lines of a kind, however long: a new file may have thousands. */
function Diff({ lines }: { lines: NonNullable<StepView["diff"]> }) {
  const runs: { type: "context" | "removed" | "added"; text: string }[] = [];
  const sign = { context: "  ", removed: "- ", added: "+ " };
  for (const l of lines) {
    const last = runs[runs.length - 1];
    if (last?.type === l.type) last.text += `\n${sign[l.type]}${l.text}`;
    else runs.push({ type: l.type, text: sign[l.type] + l.text });
  }
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard must reach it
    <pre tabIndex={0} aria-label="Changed lines" className="k-ring max-h-80 overflow-auto rounded-md py-1.5 whitespace-pre-wrap [overflow-wrap:anywhere]">
      {runs.map((r, i) => {
        const Tag = r.type === "added" ? "ins" : r.type === "removed" ? "del" : "span";
        return (
          <Tag key={i} className={cn("block px-3 no-underline", r.type === "added" && "bg-live/10 text-fg", r.type === "removed" && "bg-danger/10")}>
            {r.text}
          </Tag>
        );
      })}
    </pre>
  );
}

function Steps({ steps, all }: { steps: Step[]; all: boolean }) {
  const n = useSetting("ui.coding.steps_shown");
  const [more, setMore] = useState(all);
  const asked = use(Asked).step;
  const hidden = steps.length > n + 1 ? steps.length - n : 0; // one alone would only be swapped for a line
  if (!more && asked && steps.slice(0, hidden).some((s) => s.id === asked)) setMore(true);
  return (
    <div data-opens className="flex min-w-0 flex-col items-start">
      {hidden > 0 && !all && (
        <button type="button" onClick={() => setMore(!more)} aria-expanded={more} className={cn(row, "text-fg-subtle hover:text-fg-muted")}>
          <span className="grid size-3.5 place-items-center">
            <Chevron open={more} always />
          </span>
          <span className="tabular-nums">{hidden} earlier steps</span>
        </button>
      )}
      {(more ? steps : steps.slice(hidden)).map((s) => (
        <StepRow key={s.id} step={s} />
      ))}
    </div>
  );
}

function Blocks({ blocks, all }: { blocks: Block[]; all: boolean }) {
  return blocks.map((b, i) =>
    b.kind === "steps" ? (
      <Steps key={i} steps={b.steps} all={all} />
    ) : b.kind === "text" ? (
      <Said key={i} text={b.text} />
    ) : (
      <Word key={i} b={b} />
    ),
  );
}

export const Said = ({ text, streaming }: { text: string; streaming?: boolean }) => (
  <div className="min-w-0 text-[14px] leading-[1.65] text-fg">
    <Markdown text={text} streaming={streaming} />
  </div>
);

/** Kild's own word in the conversation: what went wrong, or what somebody should know. children: what can be done about it. */
export const Word = ({ b, children }: { b: { kind: "note" | "error"; text: string }; children?: ReactNode }) => (
  <div className={cn("k-rise flex min-h-7 flex-wrap items-center gap-x-2 gap-y-1 text-[13px]", b.kind === "error" ? "rounded-md bg-danger/10 py-2 pr-2 pl-3 text-danger" : "text-fg-subtle")}>
    <p className={cn("min-w-0 text-pretty break-words", b.kind === "error" && "flex-1 basis-64")}>
      <SettingText text={b.text} />
    </p>
    {children}
  </div>
);

/**
 * What a turn did before its answer. Once that is over it folds into a line, but never by pulling the answer away
 * under the reader's eyes: at once where still says that nothing in view moves, else when the next answer begins.
 */
export function Work({ turn, live, latest, still }: { turn: Turn; live: boolean; latest: boolean; still(el: HTMLElement): boolean }) {
  const folds = useSetting("ui.coding.fold_work") && foldable(turn.work);
  const [as, setAs] = useState<"made" | "folded" | "opened">(live ? "made" : "folded"); // made: as it came, step by step
  const asked = use(Asked).step;
  const box = useRef<HTMLDivElement>(null);
  const was = useRef({ live, latest });
  useEffect(() => {
    const { live: worked, latest: ended } = was.current;
    was.current = { live, latest };
    if ((worked && !live && box.current && still(box.current)) || (ended && !latest)) setAs("folded");
  }, [live, latest, still]);
  const wanted = asked !== undefined && turn.work.some((b) => b.kind === "steps" && b.steps.some((s) => s.id === asked));
  if (folds && as === "folded" && wanted) setAs("opened");
  if (!turn.work.length) return null;
  const line = folds && !live && as !== "made";
  const shown = !line || as === "opened";
  return (
    <div ref={box} data-opens className="flex min-w-0 flex-col items-start">
      <AnimatePresence initial={false}>
        {line && (
          <motion.div key="line" initial={{ height: 0, opacity: 0 }} animate={{ height: 28, opacity: 1 }} transition={{ duration: 0.2 }} className="max-w-full min-w-0">
            <button type="button" onClick={() => setAs(shown ? "folded" : "opened")} aria-expanded={shown} className={row}>
              <span className="shrink-0 tabular-nums">{workedFor(turn)}</span>
              <span className="truncate text-fg-subtle">{workText(turn.work)}</span>
              <Chevron open={shown} always />
            </button>
          </motion.div>
        )}
      </AnimatePresence>
      <Fold open={shown} now={wanted}>
        <div className={cn("flex min-w-0 flex-col gap-2.5", line && "pt-1")}>
          <Blocks blocks={turn.work} all={as === "opened"} />
        </div>
      </Fold>
      {!shown && <div className="flex flex-col gap-2 pt-1 empty:hidden">{turn.work.map((b, i) => (b.kind === "note" || b.kind === "error") && <Word key={i} b={b} />)}</div>}
    </div>
  );
}
