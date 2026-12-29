import { motion } from "motion/react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";

/** A choice as a row: the round mark, a name, one line about it, and something at the end. A native radio button, so the arrow keys and screen readers work. */
export function Choice({ group, on, title, text, end, disabled, onPick }: { group: string; on: boolean; title: ReactNode; text?: ReactNode; end?: ReactNode; /** Why it can't be chosen, shown in place of the text. */ disabled?: string | false; onPick(): void }) {
  const spring = useSpring("bouncy");
  return (
    <label
      className={cn(
        "relative flex min-h-12 items-start gap-3 rounded-md px-3 py-2 transition-[background-color,box-shadow,scale] duration-150 ease-out select-none",
        disabled ? "cursor-not-allowed" : "cursor-pointer active:scale-[0.99]",
        on ? "bg-tint/[0.06] shadow-[0_0_0_1px_var(--color-line-strong)]" : cn("shadow-[0_0_0_1px_var(--color-line)]", !disabled && "hover:bg-tint/[0.03]"),
      )}
    >
      <input type="radio" name={group} checked={on} disabled={!!disabled} onChange={onPick} className="peer sr-only" />
      <span
        aria-hidden
        className={cn(
          "mt-0.5 grid size-4 shrink-0 place-items-center rounded-full transition-[box-shadow,opacity] duration-150 peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
          on ? "shadow-[inset_0_0_0_1.5px_var(--color-fg)]" : "shadow-[inset_0_0_0_1.5px_var(--color-line-strong)]",
          disabled && "opacity-40",
        )}
      >
        <motion.span initial={false} animate={{ scale: on ? 1 : 0, opacity: on ? 1 : 0 }} transition={spring} className="size-2 rounded-full bg-fg" />
      </span>
      <span className="min-w-0 flex-1">
        <span className={cn("block text-[13px] leading-5", disabled ? "text-fg-muted" : "text-fg")}>{title}</span>
        {(disabled || text) && <span className="block text-xs text-pretty text-fg-muted">{disabled || text}</span>}
      </span>
      {end && <span className="tabular shrink-0 text-2xs leading-5 text-fg-subtle">{end}</span>}
    </label>
  );
}
