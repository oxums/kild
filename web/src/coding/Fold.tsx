// A line of the conversation that opens and closes what is under it.
import { ChevronDown } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";

/** A line that opens what is under it. */
export const row = "k-ring group/row -mx-1.5 flex h-7 max-w-[calc(100%+0.75rem)] min-w-0 items-center gap-2 rounded-sm px-1.5 text-left text-[13px] text-fg-muted transition-[background-color,color] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05]";

export const Chevron = ({ open, always }: { open: boolean; always?: boolean }) => (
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
