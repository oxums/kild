// A small "more" line: a chevron that turns and a body that opens with a spring.
import { ChevronDown } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";

export function Disclosure({ label, summary, open: held, onOpenChange, children }: { label: string; /** What is inside, in a few words, while it is closed. */ summary?: string; /** Held by the caller, to open it when something inside matters. */ open?: boolean; onOpenChange?(o: boolean): void; children: ReactNode }) {
  const [own, setOwn] = useState(false);
  const open = held ?? own;
  const spring = useSpring("snappy");
  return (
    <div className="text-xs">
      <button
        type="button"
        onClick={() => {
          setOwn(!open);
          onOpenChange?.(!open);
        }}
        aria-expanded={open}
        className={cn("flex items-center gap-1 text-fg-muted hover:text-fg", summary && "w-full min-w-0")}
      >
        <motion.span animate={{ rotate: open ? 0 : -90 }} transition={spring} className="inline-flex">
          <ChevronDown size={13} />
        </motion.span>
        <span className="shrink-0">{label}</span>
        {summary && <span className={cn("min-w-0 truncate pl-1.5 text-fg-subtle transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out", open && "opacity-0")}>{summary}</span>}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div key="body" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className={cn("-mr-1 overflow-hidden", summary && "-ml-1")}>
            {/* Room for the outline and focus ring of what is inside, which are drawn around it. */}
            <div className={cn("flex flex-col gap-1 pt-1.5 pr-1 pb-0.5", summary ? "pl-1" : "pl-4")}>{children}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
