// Which Kild this is, beside the logo, once there is more than one: two tabs
// that look the same are how the wrong server gets changed.
import { Link } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { useReduce, useSpring } from "@/lib/motion";
import { Truncated } from "@/ui/tooltip";
import { useIsAdmin, usePeerList } from "./queries";

export function InstanceName() {
  const list = usePeerList(useIsAdmin() === true).data;
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {!!list?.items.length && (
        <motion.span initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.9 }} transition={spring} className="hidden min-w-0 origin-left md:flex">
          <Link
            to="/settings/instances"
            aria-label={`This is ${list.self.name}. Open instances`}
            className="flex max-w-48 min-w-0 rounded-full bg-tint/[0.06] px-2.5 text-xs leading-6 text-fg-muted outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.1] hover:text-fg active:scale-[0.97] k-ring"
          >
            <Truncated>{list.self.name}</Truncated>
          </Link>
        </motion.span>
      )}
    </AnimatePresence>
  );
}
