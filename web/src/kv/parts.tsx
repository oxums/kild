// Small pieces shared by the key-value card, panel and editor.
import { motion } from "motion/react";
import { useCallback, useSyncExternalStore } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Tip } from "@/ui/tooltip";
import { countdown, msLeft, nsLabel } from "./logic";
import type { KVNamespace } from "./types";

export { Tick } from "@/queues/parts";

// One ticker for every countdown on screen (Expires cells, the editor): a
// thousand rows re-render on one interval, not a thousand timers. It runs only
// while something is subscribed.
let now = Date.now();
let timer: ReturnType<typeof setInterval> | undefined;
let every = 0;
const subs = new Set<() => void>();

function start(ms: number) {
  if (timer && every === ms) return;
  clearInterval(timer);
  every = ms;
  now = Date.now();
  timer = setInterval(() => {
    now = Date.now();
    subs.forEach((f) => f());
  }, ms);
}

/** The time now, updated every ui.kv.expiry_tick by the shared ticker; only components that call this re-render. */
export function useNow(): number {
  const tick = useSetting("ui.kv.expiry_tick");
  const subscribe = useCallback(
    (f: () => void) => {
      subs.add(f);
      start(tick);
      return () => {
        subs.delete(f);
        if (!subs.size) {
          clearInterval(timer);
          timer = undefined;
        }
      };
    },
    [tick],
  );
  return useSyncExternalStore(subscribe, () => now);
}

/** A live countdown to a key's expiry: orange under ui.kv.expiry_soon, struck through once it ran out (the next list hides it). */
export function Expiry({ at, className }: { at?: string; className?: string }) {
  const soon = useSetting("ui.kv.expiry_soon");
  if (!at) return <span className={cn("text-fg-faint", className)}>never</span>;
  return <Countdown at={at} soon={soon} className={className} />;
}

function Countdown({ at, soon, className }: { at: string; soon: number; className?: string }) {
  const left = msLeft(at, useNow());
  const gone = left !== null && left <= 0;
  return (
    <span
      title={gone ? "Expired: the next refresh drops it" : `Expires ${new Date(at).toLocaleString()}`}
      className={cn("transition-[color] duration-[calc(200ms*var(--k-dur,1))] ease-out", gone ? "text-fg-faint line-through" : soon > 0 && left !== null && left < soon ? "text-warning" : "text-fg-muted", className)}
    >
      {countdown(left)}
    </span>
  );
}

/** The store chip: builtin or the component instance that keeps the keys. */
export function StoreBadge({ store, className }: { store: string; className?: string }) {
  return (
    <span className={cn("inline-flex h-4 max-w-24 shrink-0 items-center truncate rounded-full bg-tint/[0.06] px-1.5 font-mono text-[10px] leading-none text-fg-subtle", className)} title={store === "builtin" ? "Kept by Kild's built-in store" : `Kept by the component instance ${store}`}>
      {store}
    </span>
  );
}

/** Up to `max` namespaces as bars sized by their key counts (nothing for fewer than two: there is nothing to compare); each bar's width springs (transform, never layout) when counts change. */
export function NamespaceBars({ namespaces, max = 4, className }: { namespaces: readonly KVNamespace[]; max?: number; className?: string }) {
  const spring = useSpring("gentle");
  const top = namespaces.filter((n) => n.keys > 0).toSorted((a, b) => b.keys - a.keys).slice(0, max);
  const most = Math.max(1, ...top.map((n) => n.keys));
  return (
    <div className={cn("flex flex-col justify-center gap-1", className)} aria-hidden>
      {top.length > 1 &&
        top.map((n) => (
          <Tip key={n.name} content={`${nsLabel(n.name)} · ${n.keys.toLocaleString()} keys`}>
            <div className="h-1.5 w-full overflow-hidden rounded-full bg-tint/[0.05]">
              <motion.div className="h-full w-full origin-left rounded-full bg-accent/60" initial={false} animate={{ scaleX: Math.max(0.04, n.keys / most) }} transition={spring} />
            </div>
          </Tip>
        ))}
    </div>
  );
}
