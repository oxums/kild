// Pieces the Availability section, the wizard and the dialogs share.
import { Link } from "@tanstack/react-router";
import { Check, Plus } from "lucide-react";
import { motion } from "motion/react";
import type { ReactNode } from "react";
import type { Problem } from "@/backups/types";
import { ProblemCard } from "@/backups/parts";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { LEVELS, type HaLevel } from "./ha-logic";

const ROW = 32;

/** What can happen when a machine dies, with the one that applies here marked. The mark slides when a machine comes or goes. */
export function Levels({ level }: { level: HaLevel }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const at = LEVELS.findIndex((l) => l.level === level);
  return (
    <ul aria-label="What happens when a machine dies" className="relative flex flex-col">
      <motion.li aria-hidden initial={false} animate={{ y: at * ROW }} transition={reduce ? { duration: 0 } : spring} className="absolute inset-x-0 top-0 h-8 rounded-sm bg-live/10" />
      {LEVELS.map((l) => {
        const on = l.level === level;
        return (
          <li key={l.level} aria-current={on || undefined} style={{ height: ROW }} className={cn("relative flex items-center gap-2 px-2 text-xs transition-colors duration-150", on ? "text-fg" : "text-fg-subtle")}>
            <span aria-hidden className={cn("grid size-4 shrink-0 place-items-center rounded-full transition-[background-color,box-shadow] duration-150", on ? "bg-live text-on-accent" : "shadow-[inset_0_0_0_1px_var(--color-line-strong)]")}>
              <Check size={10} strokeWidth={3.2} className={cn("transition-[opacity,scale] duration-150", on ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
            </span>
            <span className={cn("min-w-0 flex-1 truncate", on && "font-medium")} title={l.label}>
              {on && <span className="sr-only">Here: </span>}
              {l.label}
            </span>
            <span className="shrink-0 text-2xs text-fg-subtle">{l.needs}</span>
          </li>
        );
      })}
    </ul>
  );
}

/** The way to the guide's list of messages, which can be searched by the words on the screen. */
export const TroubleLink = () => (
  <DocsLink href="../site/src/content/docs/guides/postgres-high-availability.mdx#troubleshooting" className="text-xs">
    Troubleshooting
  </DocsLink>
);

/** What went wrong, with where to read more next to what can be done now. */
export const HaProblem = ({ problem, actions }: { problem: Problem; actions?: ReactNode }) => (
  <ProblemCard
    problem={problem}
    actions={
      <>
        <span className="mr-auto self-center pl-[22px]">
          <TroubleLink />
        </span>
        {actions}
      </>
    }
  />
);

/** A member's name. Members differ by the number at the end, so a long name gives way before that. */
export function MemberName({ name }: { name: string }) {
  const at = /-\d+$/.exec(name)?.index ?? name.length;
  return (
    <span className="flex min-w-0" title={name}>
      <span className="sr-only">{name}</span>
      <span aria-hidden className="truncate">
        {name.slice(0, at)}
      </span>
      <span aria-hidden className="shrink-0">
        {name.slice(at)}
      </span>
    </span>
  );
}

/** The way to the third machine. Only admins can add one. */
export function AddMachine() {
  const admin = useIsAdmin();
  if (admin === undefined) return <span className="h-4" />;
  if (!admin) return <span className="text-xs text-fg-subtle">An admin can add a machine on Settings, Nodes.</span>;
  return (
    <Link to="/settings/nodes" search={{ add: true }} className="k-ring inline-flex items-center gap-1 rounded-xs text-xs text-accent underline-offset-2 outline-none hover:underline">
      <Plus size={12} aria-hidden /> Add a machine
    </Link>
  );
}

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
