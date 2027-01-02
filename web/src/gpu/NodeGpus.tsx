// GPUs on Settings, Nodes: a chip on a machine's card, which opens the list of
// them, and the same list in the machine's own sheet. A machine without any
// says nothing about GPUs, unless an admin turned them on there and it has none
// to give: then why, and what helps.
import { Popover } from "@base-ui/react/popover";
import { Gpu, TriangleAlert } from "lucide-react";
import { motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Section } from "@/nodes/NodeSheet";
import { sentence } from "@/nodes/logic";
import { popupClass } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { count, freeText } from "./logic";
import { Columns, GpuList } from "./parts";
import { useGpus } from "./queries";

/** "1 of 2 free" with a column for each card. Nothing while it has none. */
export function GpuChip({ node, tight }: { node: string; /** Only the columns and the numbers. */ tight?: boolean }) {
  const m = useGpus(true).data?.find((x) => x.node === node);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const [open, setOpen] = useState(false);
  if (!m?.gpus.length) return null;
  const n = count(m.gpus);
  const label = `GPUs: ${freeText(n)}${n.broken ? `, ${n.broken} not working` : ""}${n.idle ? `, ${n.idle} not used` : ""}`;
  return (
    <motion.span initial={{ opacity: 0, scale: reduce ? 1 : 0.8 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="inline-flex shrink-0">
      <Popover.Root open={open} onOpenChange={setOpen}>
        <Popover.Trigger aria-label={label} title={label} className="tabular flex h-6 shrink-0 cursor-pointer items-center gap-1.5 rounded-full bg-tint/[0.05] px-2 text-2xs text-fg-muted outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.09] hover:text-fg active:scale-[0.96] data-popup-open:bg-tint/[0.09] k-ring">
          <Columns gpus={m.gpus} />
          {tight ? `${n.free}/${n.total}` : freeText(n)}
        </Popover.Trigger>
        <Popover.Portal>
          <Popover.Positioner side="top" align="end" sideOffset={6} collisionPadding={12} className="z-50">
            <Popover.Popup className={cn(popupClass, "flex max-h-[min(420px,var(--available-height))] w-[min(400px,calc(100vw-24px))] flex-col gap-1 overflow-y-auto p-1.5")}>
              <Popover.Title className="flex items-center gap-2 px-2.5 pt-1.5 text-xs font-medium text-fg">
                <Gpu size={13} aria-hidden className="text-fg-muted" />
                GPUs <span className="tabular font-normal text-fg-subtle">{freeText(n)}</span>
              </Popover.Title>
              <Open node={node} first={m} />
            </Popover.Popup>
          </Popover.Positioner>
        </Popover.Portal>
      </Popover.Root>
    </motion.span>
  );
}

/** The list with the last hour of each, asked for only while it is on screen. */
function Open({ node, first }: { node: string; first: Parameters<typeof GpuList>[0]["m"] }) {
  return <GpuList m={useGpus(true, true).data?.find((x) => x.node === node) ?? first} admin />;
}

export function NodeGpus({ node, stale }: { node: string; stale?: boolean }) {
  const m = useGpus(true, true).data?.find((x) => x.node === node);
  if (!m || (!m.gpus.length && !(m.on && m.reason))) return null;
  const n = count(m.gpus);
  return (
    <Section title="GPUs" note={m.gpus.length ? freeText(n) : ""}>
      <div className={cn("flex flex-col rounded-lg bg-surface-2 p-1 transition-opacity duration-200", stale && "opacity-60")}>
        {m.reason && (
          <p className="flex gap-2 px-2.5 py-2 text-xs text-pretty text-fg-muted select-text">
            <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0 text-warning" />
            <span className="min-w-0">
              <SettingText text={`${sentence(m.reason)}`} />
            </span>
          </p>
        )}
        <GpuList m={m} admin />
      </div>
    </Section>
  );
}
