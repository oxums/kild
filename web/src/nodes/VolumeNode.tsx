// The node a volume's data is on, in the volume's panel (D356): where it is,
// Move to another node, the move while it runs, and the copies earlier moves
// left behind. Nothing with one machine, or before the volume was made.
import { Copy, Server, Trash2, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useNow } from "@/backups/parts";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { Hold } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { clock } from "./logic";
import { deleteCopy } from "./move-ops";
import { openMove } from "./move-store";
import { copied, nodeName } from "./placement-logic";
import { usePlacementOptions, usePlacesPending, useVolumePlace } from "./placement-queries";

const row = "flex h-11 items-center gap-2.5";

export function VolumeNode({ envId, volumeId }: { envId: string; volumeId: string }) {
  const v = useVolumePlace(envId, volumeId);
  const region = usePlacementOptions().data?.nodes.find((n) => n.id === v?.node)?.region;
  const spring = useSpring("snappy");
  const now = useNow();
  const pending = usePlacesPending(envId);
  if (!v) return pending ? <Hold /> : null;
  const lost = v.state === "unreachable";
  return (
    <div className="flex flex-col gap-2">
      <span className="text-xs font-medium text-fg-muted">Node</span>
      <div className="rounded-lg bg-surface px-3.5 text-[13px] shadow-[0_0_0_1px_var(--color-line)]">
        <div className={row}>
          {v.move ? <SpinnerClassic size={14} /> : <Server size={14} strokeWidth={1.8} aria-hidden className={lost ? "text-warning" : "text-fg-subtle"} />}
          <span className="flex min-w-0 flex-1 items-baseline gap-2">
            <span className="truncate text-fg">{v.move ? `${v.move.fromName} to ${v.move.toName}` : nodeName({ node: v.node, name: v.nodeName })}</span>
            <span className={lost ? "truncate text-2xs text-warning" : "tabular truncate text-2xs text-fg-subtle"}>{v.move ? (v.move.state === "copying" ? `${Math.round(copied(v.move) * 100)}% copied` : v.move.message) : lost ? `does not answer since ${clock(v.since, now)}` : region}</span>
          </span>
          <Button size="sm" onClick={() => openMove(envId, volumeId)}>
            {v.move ? "Show" : lost ? "What now…" : "Move…"}
          </Button>
        </div>
        <AnimatePresence initial={false}>
          {v.kept.map((k) => (
            <motion.div key={k.node} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
              <div className={`${row} border-t border-line/60`}>
                <Copy size={13} strokeWidth={1.8} aria-hidden className="mx-px text-fg-subtle" />
                <span className="min-w-0 flex-1 truncate text-xs text-fg-muted" title={`As it was at ${clock(k.at, now)}. It is not used.`}>
                  Old copy on {k.nodeName}, kept until {k.until ? clock(k.until, now) : "you delete it"}
                </span>
                {!v.move && k.node !== v.node && <IconButton label={`Move back to ${k.nodeName}…`} icon={Undo2} size="icon-sm" onClick={() => openMove(envId, volumeId, k.node)} />}
                <IconButton label="Delete the old copy…" icon={Trash2} size="icon-sm" disabled={!!v.move} onClick={() => deleteCopy(envId, volumeId, v.name, k)} />
              </div>
            </motion.div>
          ))}
        </AnimatePresence>
      </div>
    </div>
  );
}
