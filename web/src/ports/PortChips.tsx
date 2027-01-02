// Ports as chips: a click takes one. The sandbox's Ports tab shows what listens
// and is not exposed yet, the forms for a domain and a public port what the
// service suggests (D507). The row has its height from the start, so nothing
// moves when they arrive.
import { Plus, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errText } from "@/traces/http";
import { Tip } from "@/ui/tooltip";
import type { SuggestedPort, useSuggestedPorts } from "./api";
import { portSays, portWord } from "./logic";

export interface PortChip {
  port: number;
  /** Listens on 127.0.0.1 only. */
  warn?: boolean;
  /** Something listens there now. */
  live?: boolean;
  /** Where it comes from, when nothing listens there. */
  word?: string;
  tip: string;
  /** It is the one in the field. */
  on?: boolean;
}

/** The chips alone, for a row of h-7. add: a click adds the port, instead of filling a field. */
export function PortChips({ chips, add, onPick }: { chips: PortChip[]; add?: boolean; onPick: (port: number) => void }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false} mode="popLayout">
      {chips.map((c) => (
        <motion.span key={c.port} layout className="shrink-0" initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={spring}>
          <Tip content={c.tip}>
            <button
              type="button"
              aria-label={`${c.port}: ${c.tip}`}
              aria-pressed={add ? undefined : !!c.on}
              onClick={() => onPick(c.port)}
              className={cn(
                "inline-flex h-6 items-center gap-1 rounded-full px-2 font-mono tabular-nums shadow-[0_0_0_1px_var(--color-line)] outline-none transition-[background-color,color,box-shadow,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.96] focus-visible:ring-2 focus-visible:ring-accent",
                c.warn ? "text-warning hover:bg-warning/10" : "text-fg hover:bg-tint/[0.06]",
                c.on && (c.warn ? "bg-warning/10 shadow-[0_0_0_1px_var(--color-warning)]" : "bg-accent/10 shadow-[0_0_0_1px_var(--color-accent)]"),
              )}
            >
              {c.warn ? <TriangleAlert size={11} aria-hidden /> : add ? <Plus size={11} aria-hidden /> : c.live && <span className="size-1.5 rounded-full bg-live" aria-hidden />}
              {c.port}
              {c.word && <span className="font-sans text-fg-subtle">{c.word}</span>}
            </button>
          </Tip>
        </motion.span>
      ))}
    </AnimatePresence>
  );
}

/** What a service suggests, under the field a port is typed in. taken: it has some, and all are public already. value: what the field holds. */
export function SuggestedPorts({ query, items, taken, value, onPick }: { query: ReturnType<typeof useSuggestedPorts>; items: SuggestedPort[]; taken: boolean; value: number; onPick: (port: number) => void }) {
  return (
    <fieldset aria-label="Suggested ports" className="flex min-w-0 h-7 items-center gap-1.5 overflow-x-auto px-px text-2xs">
      {items.length > 0 ? (
        <PortChips chips={items.map((p) => ({ port: p.port, warn: p.loopback, live: p.from[0] === "listening", word: portWord(p), tip: portSays(p), on: p.port === value }))} onPick={onPick} />
      ) : query.isPending ? (
        <span className="text-fg-subtle">Looking for its ports…</span>
      ) : query.error ? (
        <Tip content={errText(query.error)}>
          <span className="text-fg-subtle">Its ports could not be read</span>
        </Tip>
      ) : taken ? (
        <span className="text-fg-subtle">All its ports are public already</span>
      ) : (
        <Tip content={query.data?.reason ?? "Nothing listens in it, and its image names no port"}>
          <span className="text-fg-subtle">No ports known yet</span>
        </Tip>
      )}
    </fieldset>
  );
}
