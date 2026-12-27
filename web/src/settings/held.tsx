import { startTransition, useEffect, useRef, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { subscribeSetting, useValuePending, valuePending } from "./store";

/** What a control wears while its value isn't known: its own size, drawn as a placeholder. Still: hundreds of shimmers would cost every frame. */
export const held = "rounded-md bg-tint/[0.06] *:invisible";

/** Around a control of setting k: a placeholder that takes no input until the server has said the value. */
export function Held({ k, className, children }: { k: string; className?: string; children: ReactNode }) {
  const pending = useValuePending(k);
  return (
    <div inert={pending} aria-busy={pending || undefined} className={cn(className, pending && held)}>
      {children}
    </div>
  );
}

/**
 * For the row of setting k: whether it still waits for its value. When the values come, the rows in
 * sight get their controls at once and the hundreds of others in the background, not all in one long
 * task. A row that got the focus while it waited (a #key link) gives it to its control.
 */
export function useWaitingRow(k: string) {
  const row = useRef<HTMLDivElement>(null);
  const [waiting, setWaiting] = useState(() => valuePending(k));
  useEffect(() => {
    if (!waiting) {
      if (row.current && document.activeElement === row.current) document.getElementById(`setting-${k}`)?.focus({ preventScroll: true });
      return;
    }
    const look = () => {
      if (valuePending(k)) return;
      const r = row.current?.getBoundingClientRect();
      if (r && r.bottom > 0 && r.top < innerHeight) setWaiting(false);
      else startTransition(() => setWaiting(false));
    };
    look(); // it may have come since the render
    return subscribeSetting(k, look);
  }, [k, waiting]);
  return [row, waiting] as const;
}
