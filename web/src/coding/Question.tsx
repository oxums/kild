// A host that the agent's sandbox may not reach, as a question in the
// conversation (D386): a line for each host of the command that failed, with
// the answers beside it. Answered, it folds into one line, as the work does.
//
// Codex and Claude Code ask host by host with "and don't ask again" as a
// choice of its own (code.claude.com/docs/en/sandboxing.md, codex-rs/tui
// approval_overlay.rs). The keys answer only when the question has the focus:
// it comes while somebody types. For the same reason it takes no click at
// first, like a browser's permission prompt (ui.coding.answer_delay).
// The command and the reason may be a stranger's words: plain text, no links.
import { Ban, Check, ChevronDown, Copy, Globe, ListPlus, ShieldCheck, ShieldX, SlidersHorizontal, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { createContext, use, useEffect, useRef, useState, type KeyboardEvent } from "react";
import { router } from "@/app/router";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton, useBusy } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { answerHost, copyQuietly } from "./actions";
import type { AccessAsk, Answer, CodingAccess, CodingTask } from "./api";
import { toField } from "./drafts";
import { Chevron, Fold, row } from "./Fold";

/** The task whose conversation it is, and all that it asked for. */
export const Reaching = createContext<{ task: Pick<CodingTask, "id" | "projectId">; access: CodingAccess } | null>(null);

const LIST = "coding.egress.allow";
const READER = "You may only look";

/** When an answer passed the focus on. A key that comes right after was still for the host before: it neither answers the next one nor stops the agent. */
let passed = -Infinity;
export const justAnswered = (delay: number) => performance.now() - passed < delay;

/** Gives the focus to a host that waits for an answer, if there is one. */
export function toQuestion(not?: Element | null): boolean {
  const next = [...document.querySelectorAll<HTMLElement>("[data-asks]")].find((el) => el !== not);
  next?.focus();
  next?.scrollIntoView({ block: "nearest" });
  return !!next;
}

/** told: the command stands right above it. */
export function Question({ group, told }: { group: string; told?: string }) {
  const { task, access } = use(Reaching)!;
  const asks = access.items.filter((a) => a.group === group);
  const open = asks.some((a) => a.state === "waiting");
  if (!asks.length) return null; // its event came first
  return (
    <div className="k-rise flex w-full min-w-0 flex-col">
      <Fold open={open}>
        <section aria-label="The sandbox asks for a host" className="my-0.5 max-w-[30rem] rounded-lg bg-surface-2 py-2 text-[13px] shadow-[inset_0_0_0_1px_var(--color-line)]">
          <h3 className="flex h-7 items-center gap-2 px-3 text-fg-muted">
            <Globe size={14} strokeWidth={1.9} aria-hidden className="shrink-0 text-staged" />
            <span className="shrink-0">{asks.length === 1 ? "Let this task reach a host?" : `Let this task reach ${asks.length} hosts?`}</span>
            {!access.mayAnswer && <span className="ml-auto truncate text-fg-subtle">{READER}</span>}
          </h3>
          {asks.map((a) => (
            <Host key={a.id} a={a} task={task} access={access} />
          ))}
          {(!told || asks[0]!.command !== told) && <Wanted a={asks[0]!} />}
        </section>
      </Fold>
      <Fold open={!open}>
        <Answered asks={asks} />
      </Fold>
    </div>
  );
}

function Host({ a, task, access }: { a: AccessAsk; task: Pick<CodingTask, "id" | "projectId">; access: CodingAccess }) {
  const ref = useRef<HTMLDivElement>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const { busy, spinning, track } = useBusy();
  const [said, setSaid] = useState<Answer>();
  const delay = useSetting("ui.coding.answer_delay");
  const [fresh, setFresh] = useState(true);
  useEffect(() => {
    const i = setTimeout(() => setFresh(false), delay);
    return () => clearTimeout(i);
  }, [delay]);
  const asks = a.state === "waiting" && access.mayAnswer;
  const answer = (how: Answer) => {
    if (busy || fresh || !asks) return;
    setSaid(how);
    // Its buttons go, and the focus with them: on to the next one, or back to the field.
    const mine = ref.current?.contains(document.activeElement);
    void track(answerHost(task.id, a, how)).then(() => {
      if (!mine || (document.activeElement && document.activeElement !== document.body && !ref.current?.contains(document.activeElement))) return;
      passed = performance.now();
      if (!toQuestion(ref.current)) toField();
    });
  };
  const no = !access.mayAnswer ? READER : a.state !== "waiting" ? "It is answered" : false;
  const always: MenuEntry = { kind: "item", label: "Always for this project", icon: ListPlus, disabled: no || (access.mayAlways ? false : `It takes the right to change ${LIST}`), onSelect: () => answer("always") };
  const settings: MenuEntry = { kind: "item", label: "Hosts every task reaches", icon: SlidersHorizontal, onSelect: () => router.history.push(`/settings?scope=${encodeURIComponent(`project:${task.projectId}`)}#${LIST}`) };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Allow for this task", icon: Check, shortcut: ["enter"], disabled: no, onSelect: () => answer("allow") },
    always,
    { kind: "item", label: "Don't allow", icon: Ban, shortcut: ["esc"], disabled: no, onSelect: () => answer("deny") },
    { kind: "separator" },
    { kind: "item", label: "Copy host", icon: Copy, onSelect: () => copyQuietly(a.host, "host") },
    { kind: "item", label: "Copy command", icon: Copy, disabled: a.command ? false : "The agent asked for it without one", onSelect: () => copyQuietly(a.command!, "command") },
    { kind: "separator" },
    settings,
  ]);
  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    // Not what a menu above it was told, and not what one of its buttons was.
    if (e.defaultPrevented || e.repeat || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || !e.currentTarget.contains(e.target as Node)) return;
    const how = e.key === "Escape" ? "deny" : e.key === "Enter" ? "allow" : undefined;
    const here = e.target === e.currentTarget;
    if (!how || !asks || (!here && how === "allow")) return;
    e.preventDefault();
    if (justAnswered(delay)) return;
    if (here) answer(how);
    else e.currentTarget.focus(); // it was for a menu that a scroll had closed already
  };
  const held = cn("transition-opacity duration-[calc(160ms*var(--k-dur,1))]", (fresh || (busy && !spinning)) && "opacity-60");
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the keys and the menu are shortcuts: its buttons do the same
    <div
      ref={ref}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a fieldset lays out its content by rules of its own
      role="group"
      aria-label={`${a.host}. ${asks ? "Enter allows it for this task, Escape does not" : ""}`}
      data-asks={asks || undefined}
      // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it takes Enter and Escape
      tabIndex={asks ? 0 : -1}
      onKeyDown={onKeyDown}
      onContextMenu={menu}
      className="k-ring mx-1 flex min-h-9 -outline-offset-2! flex-wrap items-center gap-x-3 rounded-md py-1 pr-1 pl-8"
    >
      <span dir="ltr" className="min-w-0 flex-1 basis-40 font-mono text-[13px] font-medium break-all text-fg">
        {a.host}
      </span>
      <AnimatePresence initial={false} mode="popLayout">
        {asks ? (
          <motion.span key="asks" exit={{ opacity: 0, scale: reduce ? 1 : 0.96, transition: { duration: 0.1 } }} className="ml-auto flex shrink-0 items-center gap-1">
            <Button size="sm" variant="ghost" aria-disabled={fresh || undefined} pending={spinning && said === "deny"} className={held} onClick={() => answer("deny")}>
              Don't allow
            </Button>
            <span className={cn("inline-flex", held)}>
              <Button size="sm" variant="primary" aria-disabled={fresh || undefined} pending={spinning && said !== "deny"} title="Any page on it, for this task only" className={cn(access.mayAlways && "rounded-r-none")} onClick={() => answer("allow")}>
                Allow
              </Button>
              {access.mayAlways && <DropdownMenu align="end" side="top" trigger={<IconButton label="For longer" variant="primary" size="icon-sm" icon={ChevronDown} className="ml-px rounded-l-none rounded-r-sm" />} entries={() => [always, { kind: "separator" }, settings]} />}
            </span>
          </motion.span>
        ) : (
          <motion.span key="said" initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="ml-auto flex h-7 shrink-0 items-center gap-1.5 pr-2 text-fg-muted">
            {a.state !== "waiting" && (
              <>
                {a.state === "allowed" ? <Check size={14} aria-hidden className="text-live" /> : <X size={14} aria-hidden className="text-fg-subtle" />}
                {verb(a)}
              </>
            )}
          </motion.span>
        )}
      </AnimatePresence>
    </div>
  );
}

/** What it is for: the command that failed, or the agent's reason. One line, and all of it on a click. */
function Wanted({ a }: { a: AccessAsk }) {
  const [open, setOpen] = useState(false);
  const text = a.command ? `$ ${a.command}` : a.reason ? `Agent: ${a.reason}` : "";
  if (!text) return null;
  return (
    <div data-opens className="px-1">
      <button type="button" onClick={() => setOpen(!open)} aria-expanded={open} className={cn(row, "mx-0 max-w-full pl-8 text-fg-subtle")}>
        <span dir="ltr" className={cn("truncate transition-opacity duration-[calc(140ms*var(--k-dur,1))]", a.command && "font-mono text-[12px]")}>
          {text}
        </span>
        <Chevron open={open} />
      </button>
      <Fold open={open}>
        <Whole text={text} mono={!!a.command} className="mr-2 mb-1.5 ml-8" />
      </Fold>
    </div>
  );
}

const Whole = ({ text, mono, className }: { text: string; mono: boolean; className?: string }) => (
  // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard must reach it
  <pre dir="ltr" tabIndex={0} aria-label={mono ? "The command" : "The reason"} className={cn("k-ring max-h-40 overflow-auto rounded-md border border-line bg-canvas px-3 py-2 text-[12px] leading-[1.55] whitespace-pre-wrap text-fg-muted [overflow-wrap:anywhere]", mono ? "font-mono" : "font-sans", className)}>
    {text}
  </pre>
);

const verb = (a: AccessAsk) => (a.state === "allowed" ? (a.always ? "Always allowed" : "Allowed") : a.state === "denied" ? "Not allowed" : a.state === "refused" ? "Can't be allowed" : "No answer");

/** One line for the hosts that had the same answer from the same person. */
function Answered({ asks }: { asks: AccessAsk[] }) {
  const lines = new Map<string, AccessAsk[]>();
  for (const a of asks) {
    const same = JSON.stringify([a.state, a.always, a.by, a.why]);
    lines.set(same, [...(lines.get(same) ?? []), a]);
  }
  return (
    <div data-opens className="flex min-w-0 flex-col items-start">
      {[...lines.values()].map((of) => (
        <Line key={of[0]!.id} of={of} />
      ))}
    </div>
  );
}

function Line({ of }: { of: AccessAsk[] }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLButtonElement>(null);
  const a = of[0]!;
  const hosts = of.map((x) => x.host).join(", ");
  const who = a.byName || a.by;
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Hide" : "Show", icon: ChevronDown, onSelect: () => ref.current?.click() },
    { kind: "separator" },
    { kind: "item", label: of.length === 1 ? "Copy host" : "Copy hosts", icon: Copy, onSelect: () => copyQuietly(hosts.replaceAll(", ", "\n"), of.length === 1 ? "host" : "hosts") },
    { kind: "item", label: "Copy command", icon: Copy, disabled: a.command ? false : "The agent asked for it without one", onSelect: () => copyQuietly(a.command!, "command") },
  ]);
  const Icon = a.state === "allowed" ? ShieldCheck : ShieldX;
  return (
    <>
      <button ref={ref} type="button" onClick={() => setOpen(!open)} onContextMenu={menu} aria-expanded={open} className={row}>
        <Icon size={14} strokeWidth={1.9} aria-hidden className={cn("shrink-0", a.state === "allowed" ? "text-live" : "text-fg-subtle")} />
        <span className="shrink-0">{verb(a)}</span>
        <span dir="ltr" className="truncate font-mono text-[12px] text-fg">
          {hosts}
        </span>
        {who && <span className="max-w-40 shrink-0 truncate">by {who}</span>}
        <Chevron open={open} />
      </button>
      <Fold open={open}>
        <div className="mt-0.5 mb-2 ml-5 flex flex-col gap-1.5">
          {a.why && (
            <p className="text-pretty text-fg-muted text-[13px] first-letter:uppercase">
              <SettingText text={a.why} />
            </p>
          )}
          {(a.command || a.reason) && <Whole text={a.command ? `$ ${a.command}` : `Agent: ${a.reason}`} mono={!!a.command} />}
        </div>
      </Fold>
    </>
  );
}
