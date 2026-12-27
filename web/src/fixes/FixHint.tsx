// "How to fix" under an error Kild recognises (D146): what it is, why it
// happens, the steps with their commands ready to copy (and, where the machine
// is known, to run or to paste the output of: ./Command, D399), and the raw
// error one click away. The hint comes from the bundled catalog in the same frame as the
// error, so nothing jumps in later; it springs in once, and the raw error
// unfolds with a spring on demand (user-triggered, so not a layout shift).
//
// Patterns: `flutter doctor` and `rustc --explain` (the fix printed under the
// failure, commands on their own line), Apple's HIG on alerts (say what
// happened and what to do, in plain words), Nielsen's error-message
// guidelines (precise, constructive, no blame), and copy buttons that copy the
// command alone (screens/doctor-parts CommandLine).
import { ArrowUpRight, ChevronRight, Copy, Wrench } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { useFixHint, type FixPlace } from "./api";
import { Command } from "./Command";
import { allCommands, isLabel, stepGroups, type FixHint as Hint, type FixStep } from "./logic";
import { useStopWithCard } from "./runs";

/** `at`: the machine the failure happened on, for the commands' Run and Paste; without it they can only be copied. `name`: what it is called. */
interface Where {
  at?: FixPlace;
  name?: string;
}

/** The hint for `message`, or nothing when it is not a known failure (or explains itself). */
export function FixHint({ message, raw = true, ...rest }: Where & { message: string | null | undefined; raw?: boolean; className?: string }) {
  const hint = useFixHint(message);
  if (!hint) return null;
  return <FixCard hint={hint} raw={raw ? (message ?? "") : ""} {...rest} />;
}

/** The card's look, also for one that only has suggestions. */
export const fixCardClass = "flex flex-col gap-2 rounded-lg bg-surface-2/70 p-3 text-left shadow-[inset_0_0_0_1px_var(--color-line)]";

/** `more`: actions of what `children` add below the steps. */
export function FixCard({ hint, raw, className, at, name, children, more }: Where & { hint: Hint; raw?: string; className?: string; children?: ReactNode; more?: () => MenuEntry[] }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const commands = allCommands(hint);
  useStopWithCard(at);
  const menu = useContextMenu(() => [
    ...(more ? [...more(), { kind: "separator" } as const] : []),
    { kind: "item", label: "Copy all commands", icon: Copy, disabled: !commands && "This fix has no commands", onSelect: () => void copy(commands, "the commands") },
    { kind: "item", label: "Copy the error", disabled: !raw && "No error text here", onSelect: () => void copy(raw ?? "", "the error") },
    { kind: "item", label: "Copy fix id", onSelect: () => void copy(hint.code, "the fix id") },
    { kind: "separator" },
    { kind: "item", label: "Learn more", icon: ArrowUpRight, disabled: !hint.docs && "No page for this one", onSelect: () => window.open(hint.docs, "_blank", "noopener") },
  ]);
  return (
    <motion.section
      aria-label={`How to fix: ${hint.title}`}
      initial={{ opacity: 0, y: reduce ? 0 : 4, scale: reduce ? 1 : 0.985 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      transition={spring}
      onContextMenu={menu}
      className={cn(fixCardClass, className)}
    >
      <div className="flex items-center gap-2">
        <span aria-hidden className="grid size-5 shrink-0 place-items-center rounded-full bg-accent/12 text-accent">
          <Wrench size={11} strokeWidth={2.2} />
        </span>
        <span className="text-2xs font-medium tracking-wide text-fg-subtle uppercase">How to fix</span>
        {hint.docs && (
          <a
            href={hint.docs}
            target="_blank"
            rel="noopener noreferrer"
            className="k-ring ml-auto inline-flex items-center gap-0.5 rounded-xs text-2xs text-fg-subtle transition-colors duration-150 hover:text-fg"
          >
            Learn more
            <ArrowUpRight size={11} />
          </a>
        )}
      </div>
      <div className="text-[13px] leading-[18px] font-medium [overflow-wrap:anywhere] text-fg">{hint.title}</div>
      <p className="text-xs [overflow-wrap:anywhere] text-pretty text-fg-muted select-text">
        <SettingText text={hint.why} />
      </p>
      <Steps steps={hint.steps} at={at} name={name} />
      {raw && <RawError text={raw} />}
      {children}
    </motion.section>
  );
}

/** What to do, in order, each with its commands. */
export function Steps({ steps, at, name }: Where & { steps: readonly FixStep[] }) {
  return (
    <ul className="flex flex-col gap-2">
      {stepGroups(steps).map((g, i) => (
        <li key={i} className="flex flex-col gap-1">
          {g.text &&
            (isLabel(g.text) && g.commands.length ? (
              <span className="text-2xs text-fg-subtle">{g.text}</span>
            ) : (
              <p className="text-xs [overflow-wrap:anywhere] text-pretty text-fg select-text">
                <SettingText text={g.text} />
              </p>
            ))}
          {g.commands.map((c) => (
            <Command key={c.command} c={c} at={at} name={name} />
          ))}
        </li>
      ))}
    </ul>
  );
}

/** The error exactly as it came, folded away by default (ui.fixes.raw_open). */
function RawError({ text }: { text: string }) {
  const [open, setOpen] = useState(useSetting("ui.fixes.raw_open"));
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const id = useId();
  return (
    <div className="-mx-1">
      <button
        type="button"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen((o) => !o)}
        className="k-ring inline-flex cursor-default items-center gap-1 rounded-xs px-1 text-2xs text-fg-subtle transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.97]"
      >
        <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="grid place-items-center">
          <ChevronRight size={11} strokeWidth={2.2} />
        </motion.span>
        {open ? "Hide the error" : "Show the error"}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            id={id}
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={reduce ? { duration: 0 } : spring}
            className="overflow-hidden"
          >
            <pre className="mx-1 mt-1.5 max-h-48 overflow-auto rounded-md bg-canvas/70 p-2 font-mono text-2xs leading-4 break-words whitespace-pre-wrap text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] select-text">
              {text}
            </pre>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
