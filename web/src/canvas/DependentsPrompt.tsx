// The "others wait for it" prompt before a staged delete (docs/17-adopted-features.md, Service dependencies):
// lists each dependent with what it waits for, and offers to drop the
// dependency together with the delete. Built on confirm(), like every danger prompt.
import { motion } from "motion/react";
import { ArrowRight } from "lucide-react";
import { useSpring } from "@/lib/motion";
import { confirm } from "@/ui/confirm";
import type { DependentRow } from "./dependents";
import { NodeIcon } from "./NodeIcon";

function Rows({ rows }: { rows: DependentRow[] }) {
  const spring = useSpring("bouncy");
  return (
    <ul className="mt-2.5 flex flex-col gap-0.5 rounded-md bg-tint/[0.04] p-1">
      {rows.map((d) => (
        <motion.li
          key={d.resource.id}
          initial={{ opacity: 0, y: 4, scale: 0.98 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          transition={spring}
          className="flex h-8 min-w-0 items-center gap-2 rounded-sm px-2 text-fg"
        >
          <NodeIcon icon={d.resource.icon} name={d.resource.name} size={16} />
          <span className="min-w-0 truncate font-medium">{d.resource.name}</span>
          <ArrowRight aria-label="waits for" size={12} className="shrink-0 text-fg-subtle" />
          <span className="flex min-w-0 flex-1 items-center gap-1.5 truncate text-fg-muted">
            {d.waitsFor.map((w) => (
              <span key={w.resource.id} className="inline-flex min-w-0 items-center gap-1">
                <NodeIcon icon={w.resource.icon} name={w.resource.name} size={13} />
                <span className="truncate">{w.resource.name}</span>
              </span>
            ))}
          </span>
          <span className="shrink-0 text-2xs text-fg-subtle tabular-nums">{d.waitsFor[0]?.condition || "healthy"}</span>
        </motion.li>
      ))}
    </ul>
  );
}

/** Asks whether to drop the dependency and delete; resolves false on Cancel. `atOnce`: what of it no Undo brings back. */
export function confirmDependents(deleting: string[], rows: DependentRow[], atOnce = "Both are staged, so Undo or Review can bring them back."): Promise<boolean> {
  const what = deleting.length === 1 ? `“${deleting[0]}”` : `these ${deleting.length} resources`;
  const n = rows.length;
  return confirm({
    title: n === 1 ? `${rows[0]!.resource.name} waits for ${what}` : `${n} services wait for ${what}`,
    body: (
      <>
        {n === 1 ? "It starts after" : "They start after"} {what}. Delete it alone and the next deploy fails, because they would wait for something that is gone. Remove the
        dependency from {n === 1 ? "it" : "them"} too? {atOnce}
        <Rows rows={rows} />
      </>
    ),
    confirmLabel: "Remove the dependency and delete",
    danger: true,
  });
}
