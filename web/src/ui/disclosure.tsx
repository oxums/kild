// A small "more" line: a chevron that turns and a body that opens with a spring.
import { ChevronDown } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { useSpring } from "@/lib/motion";

export function Disclosure({ label, children }: { label: string; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  return (
    <div className="text-xs">
      <button type="button" onClick={() => setOpen(!open)} aria-expanded={open} className="flex items-center gap-1 text-fg-muted hover:text-fg">
        <motion.span animate={{ rotate: open ? 0 : -90 }} transition={spring} className="inline-flex">
          <ChevronDown size={13} />
        </motion.span>
        {label}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div key="body" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mr-1 overflow-hidden">
            {/* Room for the outline and focus ring of what is inside, which are drawn around it. */}
            <div className="flex flex-col gap-1 pt-1.5 pr-1 pb-0.5 pl-4">{children}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
