// The empty Sandboxes page's snapshots (owner request): when no sandbox is
// left but snapshots are, they sit under "New sandbox" so a saved state is one
// click from running again (NN/g, empty states in complex applications: give
// direct pathways to the key task). Each row has the same context menu as the
// list's snapshot rows; every entry is also a button.
import { Camera, MoreHorizontal, Play, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import type { SandboxSnapshot } from "./api";
import { deleteSnapshot, snapshotMenu } from "./actions";

export function EmptySnapshots({ snaps, onStart }: { snaps: SandboxSnapshot[]; onStart(id: string): void }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {snaps.length > 0 && (
        <motion.section
          key="snapshots"
          aria-labelledby="empty-snapshots"
          initial={{ opacity: 0, y: 8, scale: 0.98 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          exit={{ opacity: 0, scale: 0.98 }}
          transition={spring}
          className="mx-auto mb-6 w-full max-w-xl rounded-lg bg-surface p-1.5 text-left shadow-[0_0_0_1px_var(--color-line)]"
        >
          <header className="flex items-baseline justify-between gap-3 px-2.5 pt-1.5 pb-1">
            <h2 id="empty-snapshots" className="text-xs font-medium text-fg-muted">
              Or start again from a snapshot
            </h2>
            <span className="text-2xs text-fg-subtle tabular-nums">{snaps.length}</span>
          </header>
          <ul className="flex flex-col gap-0.5">
            <AnimatePresence initial={false}>
              {snaps.map((x) => (
                <Item key={x.id} x={x} onStart={() => onStart(x.id)} />
              ))}
            </AnimatePresence>
          </ul>
        </motion.section>
      )}
    </AnimatePresence>
  );
}

function Item({ x, onStart }: { x: SandboxSnapshot; onStart(): void }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => snapshotMenu(x, onStart));
  const detail = `${x.image} · ${bytes(x.sizeBytes)} · ${ago(x.createdAt)} · from ${x.sandboxId}`;
  return (
    <motion.li layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div onContextMenu={menu} className="flex items-center gap-2.5 rounded-md px-2.5 py-2 transition-colors duration-150 hover:bg-tint/[0.04]">
        <span className="grid size-7 shrink-0 place-items-center rounded-sm bg-surface-2 text-fg-muted">
          <Camera size={14} />
        </span>
        <span className="min-w-0 flex-1">
          <span className="block truncate text-[13px] font-medium text-fg">{x.name}</span>
          <span className="block truncate text-2xs text-fg-subtle" title={detail}>
            <span className="font-mono">{x.image}</span> · {bytes(x.sizeBytes)} · {ago(x.createdAt)} · from <span className="font-mono">{x.sandboxId}</span>
          </span>
        </span>
        <Button size="xs" icon={Play} onClick={onStart}>
          Create sandbox
        </Button>
        <IconButton label="Delete snapshot" size="icon-sm" icon={Trash2} onClick={() => void deleteSnapshot(x).catch(() => {})} />
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, snapshotMenu(x, onStart))} />
      </div>
    </motion.li>
  );
}
