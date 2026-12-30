// Pieces shared by the setup wizard and the doctor page: the status glyph,
// a host chip with its detail popover, the detail itself (what, why, what it
// turns off, the fix as prose and its command with a copy button) and the row
// context menu. Copy actions copy only `command`, never the prose around it, so
// what lands in the terminal runs as is.
//
// Patterns: `flutter doctor` / `patrol doctor` (one line per check, a glyph per
// status, the fix printed right under a failing check, every check runs even
// when one fails); status as glyph + colour + word, never colour alone (WCAG
// 2.2 SC 1.4.1). Chip popovers open on hover after the tooltip delay and on
// click, stay open while the pointer is inside so the copy button is
// reachable (Base UI Popover openOnHover), and grow from the chip
// (transform-origin at the trigger: Emil Kowalski, "origin-aware popovers").
import { Popover } from "@base-ui/react/popover";
import { Check as CheckIcon, CircleCheck, CircleDashed, CircleX, ClipboardList, Copy, Hash, RotateCw, TriangleAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { getSetting, useSetting } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";
import { useContextMenu } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { chipLabel, impactOf, statusWord, type Check, type CheckStatus, type Part } from "./doctor-logic";

export const toneText: Record<CheckStatus, string> = { ok: "text-live", warn: "text-warning", fail: "text-danger", skip: "text-fg-subtle" };
const toneChip: Record<CheckStatus, string> = {
  ok: "bg-live/[0.07] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-live)_22%,transparent)]",
  warn: "bg-warning/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_28%,transparent)]",
  fail: "bg-danger/[0.09] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_32%,transparent)]",
  skip: "bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]",
};
const glyph: Record<CheckStatus, LucideIcon> = { ok: CircleCheck, warn: TriangleAlert, fail: CircleX, skip: CircleDashed };

/** The status icon in a fixed slot; a change of status crossfades with a little spring (no shift). */
export function StatusGlyph({ status, size = 14, className }: { status: CheckStatus; size?: number; className?: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const Icon = glyph[status];
  const hide = { opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" };
  return (
    <span className={cn("relative grid shrink-0 place-items-center", className)} style={{ width: size, height: size }}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={status}
          initial={hide}
          animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
          exit={hide}
          transition={spring}
          className={cn("grid place-items-center", toneText[status])}
        >
          <Icon size={size} strokeWidth={2.1} aria-label={statusWord[status]} />
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** Copy, with the icon morphing to a check for ui.feedback.copied_duration. Fixed size, so nothing moves. */
export function CopyButton({ text, label = "Copy", className }: { text: string; label?: string; className?: string }) {
  const [ok, setOk] = useState(0);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => {
    if (!ok) return;
    const t = setTimeout(() => setOk(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [ok]);
  const hide = { opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" };
  return (
    <button
      type="button"
      aria-label={ok ? "Copied" : label}
      title={label}
      onClick={async (e) => {
        e.stopPropagation();
        try {
          await navigator.clipboard.writeText(text);
          setOk((n) => n + 1);
        } catch {
          toast({ title: "Couldn't copy", description: "The browser blocked clipboard access. Select the text and press Ctrl+C (⌘C) instead.", tone: "danger" });
        }
      }}
      className={cn(
        "k-ring grid size-6 shrink-0 cursor-default place-items-center rounded-xs text-fg-subtle transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-90",
        ok > 0 && "text-live hover:text-live",
        className,
      )}
    >
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span key={ok ? "ok" : "idle"} initial={hide} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={hide} transition={spring} className="grid place-items-center">
          {ok ? <CheckIcon size={13} strokeWidth={2.6} /> : <Copy size={13} strokeWidth={1.9} />}
        </motion.span>
      </AnimatePresence>
    </button>
  );
}

/** The command alone, in mono, with a copy button that copies exactly it. what: when it is no command. */
export function CommandLine({ command, what = "command", className }: { command: string; what?: string; className?: string }) {
  return (
    <div className={cn("flex items-start gap-1.5 rounded-md bg-canvas/70 py-1 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]", className)}>
      <code className="min-w-0 flex-1 py-0.5 font-mono text-[11.5px] leading-[18px] break-words text-fg select-text">{command}</code>
      <CopyButton text={command} label={`Copy the ${what}`} />
    </div>
  );
}

/** A fix: the prose, then its command (when there is one) ready to copy. */
export function FixLine({ fix, command, className }: { fix?: string; command?: string; className?: string }) {
  if (!fix && !command) return null;
  return (
    <div className={cn("flex flex-col gap-1.5", className)}>
      {fix && (
        <p className="text-xs text-pretty text-fg select-text">
          <SettingText text={fix} />
        </p>
      )}
      {command && <CommandLine command={command} />}
    </div>
  );
}

/** "What works on this machine": every part with a tick, or why not and what to use instead. What is missing comes first. */
export function PartList({ parts, className }: { parts: readonly Part[]; className?: string }) {
  return (
    <ul aria-label="What works on this machine" className={cn("flex flex-col gap-1.5", className)}>
      {parts.toSorted((a, b) => Number(a.works) - Number(b.works)).map((p) => (
        <li key={p.title} className="flex items-start gap-2 text-xs">
          {p.works ? <CircleCheck size={13} className="mt-px shrink-0 text-live" aria-label="Works" /> : <CircleX size={13} className="mt-px shrink-0 text-fg-subtle" aria-label="Not on this machine" />}
          <span className="min-w-0 text-pretty">
            <span className="text-fg">{p.title}</span>
            {p.detail && (
              <span className="block text-fg-muted">
                <SettingText text={p.detail} />
              </span>
            )}
          </span>
        </li>
      ))}
    </ul>
  );
}

/** Everything known about a check: what was found, why it matters, what it turns off, how to fix it. */
export function CheckDetail({ check }: { check: Check }) {
  const impact = impactOf(check);
  return (
    <div className="flex flex-col gap-2 text-[13px]">
      <div className="flex items-center gap-2">
        <StatusGlyph status={check.status} />
        <span className="font-medium text-fg">{check.title}</span>
        <span className={cn("ml-auto text-2xs", toneText[check.status])}>{statusWord[check.status]}</span>
      </div>
      {check.value && <div className="font-mono text-xs text-fg-muted">{check.value}</div>}
      {check.detail && (
        <p className="text-xs text-pretty text-fg-muted">
          <SettingText text={check.detail} />
        </p>
      )}
      {impact && (
        <dl className="grid grid-cols-[auto_1fr] gap-x-2 gap-y-0.5 text-xs">
          <dt className="text-fg-subtle">Turns off</dt>
          <dd className="text-fg">{impact.disables}</dd>
          <dt className="text-fg-subtle">Instead</dt>
          <dd className="text-fg">{impact.instead}</dd>
        </dl>
      )}
      {/* Fades out at the bottom, over the padding once it is scrolled to its end. */}
      {check.parts && <PartList parts={check.parts} className="max-h-72 overflow-y-auto overscroll-contain pb-6 [mask-image:linear-gradient(to_bottom,#000_calc(100%-24px),transparent)]" />}
      <FixLine fix={check.fix} command={check.command} />
    </div>
  );
}

/** The row/chip context menu: copy the fix's command, the value or the id, run the checks again. */
export function checkMenu(c: Check, rerun?: () => void): MenuEntry[] {
  return [
    { kind: "item", label: "Copy command", icon: Copy, disabled: !c.command && (c.fix ? "This fix isn't a command" : "Nothing to fix"), onSelect: () => void copy(c.command ?? "", "the command") },
    { kind: "item", label: "Copy value", disabled: !c.value && "No value", onSelect: () => void copy(c.value ?? "", "the value") },
    ...(c.parts ? [{ kind: "item" as const, label: "Copy the list", icon: ClipboardList, onSelect: () => void copy(c.parts!.map((p) => `${p.works ? "[x]" : "[ ]"} ${p.title}${p.detail ? `: ${p.detail}` : ""}`).join("\n"), "the list") }] : []),
    { kind: "item", label: "Copy check id", icon: Hash, onSelect: () => void copy(c.id, "the check id") },
    { kind: "separator" },
    { kind: "item", label: "Run again", icon: RotateCw, disabled: !rerun && "Not available here", onSelect: () => rerun?.() },
  ];
}

export const popupClass = cn(
  "origin-(--transform-origin) rounded-lg bg-overlay p-3 shadow-float outline-none backdrop-blur-xl",
  "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-out",
  "data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(120ms*var(--k-dur,1))]",
);

/** A host/network chip: glyph, title, value. Hover or click shows the detail popover. */
/** `bare` drops the label, for a row that already names the check. */
export function CheckChip({ check, index = 0, rerun, celebrate, bare }: { check: Check; index?: number; rerun?: () => void; celebrate?: number; bare?: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const delay = useSetting("ui.feedback.tooltip_delay");
  const stagger = useSetting("ui.setup.chip_stagger");
  const menu = useContextMenu(() => checkMenu(check, rerun));
  const popup = useRef<HTMLDivElement>(null);
  return (
    <motion.div
      initial={{ opacity: 0, y: reduce ? 0 : 6, scale: reduce ? 1 : 0.96 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      transition={{ ...spring, delay: (index * stagger) / 1000 }}
      className="min-w-0"
    >
      <Popover.Root>
        <Popover.Trigger
          openOnHover
          delay={delay}
          closeDelay={120}
          onContextMenu={menu}
          render={
            <button
              type="button"
              aria-label={`${check.title}: ${check.value ?? ""} (${statusWord[check.status]})`}
              className={cn(
                "k-ring group/chip relative flex h-8 w-full min-w-0 cursor-default items-center gap-2 rounded-full pr-3 pl-2 text-left text-xs",
                "transition-[background-color,box-shadow,scale] duration-[calc(240ms*var(--k-dur,1))] ease-out active:scale-[0.97] data-popup-open:bg-tint/[0.06]",
                toneChip[check.status],
              )}
            />
          }
        >
          {celebrate ? <Shine key={celebrate} delay={index * stagger} /> : null}
          <StatusGlyph status={check.status} size={13} />
          {!bare && <span className="shrink-0 text-fg">{chipLabel(check)}</span>}
          <span className="ml-auto min-w-0 truncate font-mono text-[11px] text-fg-muted">{check.value ?? statusWord[check.status]}</span>
        </Popover.Trigger>
        <Popover.Portal>
          <Popover.Positioner side="bottom" align="start" sideOffset={6} collisionPadding={12} className="z-50">
            {/* Focus on the first link inside a long list would open it scrolled past its first rows (WAI-ARIA APG, dialog: where focus starts). */}
            <Popover.Popup ref={popup} initialFocus={check.parts ? popup : undefined} className={cn(popupClass, check.parts ? "w-96" : "w-80")}>
              <CheckDetail check={check} />
            </Popover.Popup>
          </Popover.Positioner>
        </Popover.Portal>
      </Popover.Root>
    </motion.div>
  );
}

/** The one-time "all green" sweep: a soft highlight that travels across the chip. */
function Shine({ delay }: { delay: number }) {
  const reduce = useReduce();
  if (reduce) return null;
  return (
    <span aria-hidden className="pointer-events-none absolute inset-0 overflow-hidden rounded-full">
      <motion.span
        className="absolute inset-y-0 w-1/2 bg-[linear-gradient(90deg,transparent,color-mix(in_oklab,var(--color-live)_28%,transparent),transparent)]"
        initial={{ x: "-110%" }}
        animate={{ x: "230%" }}
        transition={{ duration: 0.9, ease: [0.23, 1, 0.32, 1], delay: 0.1 + delay / 1000 }}
      />
    </span>
  );
}

/** `value`, once it has stopped changing for `ms`. */
export function useDebounced<T>(value: T, ms: number): T {
  const [settled, setSettled] = useState(value);
  useEffect(() => {
    const t = setTimeout(() => setSettled(value), ms);
    return () => clearTimeout(t);
  }, [value, ms]);
  return settled;
}

/** Skeleton chips in the chips' exact footprint, so nothing moves when they arrive. */
export function ChipSkeletons({ count, className }: { count: number; className?: string }) {
  return (
    <>
      {Array.from({ length: count }, (_, i) => (
        <span key={i} aria-hidden className={cn("k-skeleton block h-8 rounded-full", className)} />
      ))}
    </>
  );
}

/** "Everything looks good" with a ring that pulses once. Rendered in a reserved slot. */
export function AllGood({ children, pulse }: { children: ReactNode; pulse: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <span className="relative inline-flex items-center gap-1.5 text-live">
      <span className="relative grid size-4 place-items-center">
        {pulse && !reduce && (
          <motion.span
            aria-hidden
            className="absolute inset-0 rounded-full shadow-[0_0_0_2px_var(--color-live)]"
            initial={{ opacity: 0.8, scale: 0.6 }}
            animate={{ opacity: 0, scale: 2.4 }}
            transition={{ duration: 0.9, ease: [0.23, 1, 0.32, 1] }}
          />
        )}
        <motion.span initial={{ scale: reduce ? 1 : 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} transition={spring} className="grid place-items-center">
          <CircleCheck size={15} strokeWidth={2.2} aria-hidden />
        </motion.span>
      </span>
      {children}
    </span>
  );
}
