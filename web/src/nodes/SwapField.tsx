// How much of its memory a service may move to swap (memorySwap, D409):
// Automatic with what that comes to where it runs now, Off, or at most a size.
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { UnitText, type Common } from "@/forms/widgets/units";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { FitSegmented } from "@/ui/segmented";
import { placementApi } from "./placement-api";
import { pk } from "./placement-queries";
import { shownSwap, swapMode, swapNote, toSwap, type SwapMode } from "./swap-logic";

const MODES: { value: SwapMode; label: string; title: string }[] = [
  { value: "auto", label: "Automatic", title: "By memory priority. Critical services, databases and queues get none" },
  { value: "off", label: "Off", title: "All of its memory stays in memory" },
  { value: "upto", label: "Up to", title: "At most this much for each replica" },
];

export function SwapField({ title, value, resourceId, readOnly, onChange, ...common }: Common & { title: string; value: unknown; resourceId?: string; readOnly?: boolean; onChange(v: string | undefined): void }) {
  const spring = useSpring("snappy");
  const on = useQuery({ queryKey: pk.swap(resourceId ?? ""), queryFn: () => placementApi.swap(resourceId!), enabled: !!resourceId, retry: false }).data;
  // An amount that is being typed again is still one: only leaving the empty field ends that.
  const [typing, setTyping] = useState(false);
  const mode = typing ? "upto" : swapMode(value);
  const auto = on?.find((m) => (m.autoBytes ?? 0) > 0)?.autoBytes;
  const pick = (m: SwapMode) => {
    setTyping(false);
    if (m !== mode) onChange(m === "auto" ? undefined : m === "off" ? "off" : auto ? `${Math.max(1, Math.round(auto / 2 ** 20))}mib` : "512mib");
  };
  const note = swapNote(on, mode, shownSwap(value));
  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex h-8 items-center gap-2">
        <FitSegmented aria-label={title} value={mode} onChange={pick} disabled={readOnly} items={MODES} />
        <AnimatePresence initial={false}>
          {mode === "upto" && (
            <motion.div key="amount" initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.96 }} transition={spring} className="w-32 origin-left">
              <UnitText
                {...common}
                kind="bytes"
                numeric={false}
                value={shownSwap(value)}
                onBlur={() => (setTyping(false), common.onBlur())}
                onChange={(v) => (setTyping(true), onChange(typeof v === "string" ? toSwap(v) : undefined))}
              />
            </motion.div>
          )}
        </AnimatePresence>
      </div>
      {/* The line is there from the start, so what the server says moves nothing. */}
      <p aria-live="polite" className={cn("min-h-4 text-2xs leading-4 text-pretty text-fg-muted transition-opacity duration-[calc(160ms*var(--k-dur,1))]", !note && "opacity-0")}>
        {note ?? "\u00a0"}
      </p>
    </div>
  );
}
