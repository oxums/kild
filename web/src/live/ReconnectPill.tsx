// A calm pill at the top centre while the live connection is down. Short blips
// stay invisible (ui.live.pill_delay); a visible outage ends with a brief
// "Connected" (ui.live.pill_linger). Fixed-position, so nothing shifts.
import { Check, WifiOff } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { SpinnerAtom } from "@/ui/spinners";
import { useLiveClient, useLiveStatus } from "./LiveProvider";

type Shown = "reconnecting" | "offline" | "connected" | null;

export function ReconnectPill() {
  const status = useLiveStatus();
  const client = useLiveClient();
  const delay = useSetting("ui.live.pill_delay");
  const linger = useSetting("ui.live.pill_linger");
  const [shown, setShown] = useState<Shown>(null);
  const wasShown = useRef(false);
  const spring = useSpring("bouncy");
  const reduce = useReduce();

  useEffect(() => {
    const down = status === "reconnecting" || status === "offline" ? status : null;
    if (down) {
      // Offline is certain, show it at once; a reconnect may be a blip.
      const t = setTimeout(
        () => {
          wasShown.current = true;
          setShown(down);
        },
        down === "offline" ? 0 : delay,
      );
      return () => clearTimeout(t);
    }
    if (status === "open" && wasShown.current && linger > 0) {
      wasShown.current = false;
      setShown("connected");
      const t = setTimeout(() => setShown(null), linger);
      return () => clearTimeout(t);
    }
    wasShown.current = false;
    setShown(null);
  }, [status, delay, linger]);

  const hidden = reduce ? { opacity: 0 } : { opacity: 0, y: -16, scale: 0.9, filter: "blur(4px)" };

  return (
    <div className="pointer-events-none fixed inset-x-0 top-3 z-50 flex justify-center" aria-live="polite">
      <AnimatePresence>
        {shown && (
          <motion.div
            key="pill"
            layout
            initial={hidden}
            animate={{ opacity: 1, y: 0, scale: 1, filter: "blur(0px)" }}
            exit={hidden}
            transition={spring}
            className="pointer-events-auto flex h-8 items-center gap-2 overflow-hidden rounded-full bg-overlay pr-1.5 pl-3 text-[13px] text-fg-muted shadow-float backdrop-blur-xl"
          >
            <AnimatePresence mode="popLayout" initial={false}>
              <motion.span
                key={shown}
                className="flex items-center gap-2 whitespace-nowrap"
                initial={{ opacity: 0, y: reduce ? 0 : 6 }}
                animate={{ opacity: 1, y: 0 }}
                exit={{ opacity: 0, y: reduce ? 0 : -6 }}
                transition={spring}
              >
                {shown === "reconnecting" && (
                  <>
                    <SpinnerAtom size={14} className="text-building" />
                    <span>Reconnecting…</span>
                  </>
                )}
                {shown === "offline" && (
                  <>
                    <WifiOff size={14} className="text-warning" aria-hidden />
                    <span>Offline. Live updates resume when you're back.</span>
                  </>
                )}
                {shown === "connected" && (
                  <>
                    <Check size={14} className="text-live" aria-hidden />
                    <span className="pr-1.5 text-fg">Connected</span>
                  </>
                )}
              </motion.span>
            </AnimatePresence>
            {shown !== "connected" && (
              <button
                type="button"
                onClick={() => client?.retry()}
                className="h-6 rounded-full bg-white/[0.06] px-2.5 text-xs text-fg transition-[background-color,scale] duration-150 ease-[var(--ease-out)] hover:bg-white/[0.1] active:scale-[0.96]"
              >
                Retry now
              </button>
            )}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
