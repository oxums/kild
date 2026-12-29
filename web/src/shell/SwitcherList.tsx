// What Alt+W, S, D and A move through: the projects or environments under their
// half of the selector, with the highlight sliding to the one that opens next.
// It shows where you are and never takes the focus or the pointer.
import { Lock } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import type { Environment, Project } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSwitch, type Switch } from "./switcher";

export function SwitcherList({ projects, environments }: { projects: readonly Project[]; environments: readonly Environment[] }) {
  const s = useSwitch();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const items = !s ? [] : s.kind === "project" ? projects : environments.filter((e) => e.projectId === s.to.projectId);
  const at = items.findIndex((x) => x.id === s?.id);
  return (
    <>
      <output className="sr-only">
        {s && at >= 0 ? `${items[at]!.name}, ${items.length === 1 ? `the only ${s.kind}` : `${at + 1} of ${items.length}`}` : ""}
      </output>
      <AnimatePresence>
        {s && at >= 0 && (
          <motion.div
            key={s.kind}
            aria-hidden
            initial={{ opacity: 0, y: reduce ? 0 : -6, scale: reduce ? 1 : 0.97 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
            transition={spring}
            className={cn("pointer-events-none absolute top-[calc(100%+8px)] z-50 w-[calc(50%-4px)] origin-top overflow-hidden rounded-lg bg-overlay p-1 shadow-float backdrop-blur-xl", s.kind === "project" ? "left-0" : "right-0")}
          >
            <Rows s={s} items={items} />
          </motion.div>
        )}
      </AnimatePresence>
    </>
  );
}

function Rows({ s, items }: { s: Switch; items: readonly (Project | Environment)[] }) {
  const spring = useSpring("snappy");
  const on = useRef<HTMLLIElement>(null);
  useEffect(() => {
    on.current?.scrollIntoView({ block: "nearest" }); // in braces: Chrome returns a promise, which is no cleanup
  }, [s.id]);
  return (
    <ul className="max-h-56 overflow-hidden">
      {items.map((x) => (
        <li key={x.id} ref={x.id === s.id ? on : undefined} className={cn("relative isolate flex h-8 items-center gap-2 px-2.5 text-[13px] transition-colors duration-150", x.id === s.id ? "text-fg" : "text-fg-subtle")}>
          {x.id === s.id && <motion.span layoutId="switcher-on" transition={spring} className="absolute inset-0 -z-10 rounded-md bg-surface-3" />}
          {"icon" in x ? <ResourceIcon icon={x.icon} name={x.name} /> : items.some((e) => "protected" in e && e.protected) ? <Lock size={12} className={cn("shrink-0", !(x as Environment).protected && "invisible")} /> : null}
          <span className="min-w-0 flex-1 truncate">{x.name}</span>
        </li>
      ))}
      {items.length === 1 && <li className="px-2.5 pt-0.5 pb-1 text-2xs text-fg-subtle">The only {s.kind}</li>}
    </ul>
  );
}
