// A publisher's glyph: globe = the router, cloud = Cloudflare Tunnel, network =
// Tailscale. The slot keeps its size while the publisher is unknown (the query
// still loading), so the glyph springs in without moving anything.
import { Cloud, Globe, Network, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Tip } from "@/ui/tooltip";
import type { PublisherView } from "./api";
import { KIND_LABEL, KIND_TIP, type PublisherKind } from "./logic";

export const KIND_ICON: Record<PublisherKind, LucideIcon> = { router: Globe, cf: Cloud, ts: Network };

export function PublisherChip({ p, label, className }: { p?: Pick<PublisherView, "kind" | "name">; /** Show the publisher's name after the glyph (fixed-width callers only). */ label?: boolean; className?: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const Icon = p ? KIND_ICON[p.kind] : undefined;
  return (
    <Tip content={p ? `Published through ${p.name}${p.name === KIND_LABEL[p.kind] ? "" : ` (${KIND_LABEL[p.kind]})`}. ${KIND_TIP[p.kind]}` : undefined}>
      <span className={cn("inline-flex h-4 shrink-0 items-center gap-1 text-2xs text-fg-subtle", !label && "w-3.5", className)} data-publisher={p?.kind}>
        <AnimatePresence initial={false} mode="popLayout">
          {Icon && (
            <motion.span key={p!.kind} className="inline-flex items-center gap-1" initial={{ opacity: 0, scale: reduce ? 1 : 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.6 }} transition={spring}>
              <Icon size={12} strokeWidth={1.9} aria-label={label ? undefined : `Through ${p!.name}`} aria-hidden={label || undefined} />
              {label && <span className="truncate">{p!.name}</span>}
            </motion.span>
          )}
        </AnimatePresence>
      </span>
    </Tip>
  );
}
