// A calm pill at the bottom centre while the live connection is down. Short blips
// stay invisible (ui.live.pill_delay); a visible outage ends with a brief
// "Connected" (ui.live.pill_linger). Fixed-position, so nothing shifts;
// above the bars at the bottom, where it covers only what scrolls.
// It is also the one place that says that the page is old, because a refresh failed (app/old-data.ts).
import { Check, Copy, EyeOff, History, RotateCw, WifiOff, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { oldData } from "@/app/old-data";
import { useReduce, useSpring } from "@/lib/motion";
import { clock, sentence } from "@/nodes/logic";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerAtom } from "@/ui/spinners";
import { Say } from "@/ui/tooltip";
import { useLiveClient, useLiveStatus } from "./LiveProvider";

type Shown = "reconnecting" | "offline" | "connected" | "old" | null;

export function ReconnectPill() {
  const status = useLiveStatus();
  const client = useLiveClient();
  const delay = useSetting("ui.live.pill_delay");
  const linger = useSetting("ui.live.pill_linger");
  const [link, setShown] = useState<Shown>(null);
  const old = useSyncExternalStore(oldData.subscribe, oldData.get);
  const [hidden, setHidden] = useState(false); // until the page is fresh again
  if (hidden && !old) setHidden(false);
  const shown = link ?? (old && !hidden ? "old" : null);
  const from = old && `This is from ${clock(new Date(old.since).toISOString(), old.at)}.`;
  const every = useSetting("ui.live.refresh_retry");
  const isOld = !!old;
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

  useEffect(() => {
    if (status === "open") void oldData.retry();
  }, [status]);
  // Most pages load once and then follow live events: nothing else would ask again.
  useEffect(() => {
    if (!isOld || !every) return;
    const t = setInterval(() => !document.hidden && void oldData.retry(), every);
    return () => clearInterval(t);
  }, [isOld, every]);

  const again = () => {
    client?.retry();
    return oldData.retry();
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Try again", icon: RotateCw, onSelect: () => void again() },
    ...(old
      ? ([
          { kind: "item", label: "Copy the error", icon: Copy, onSelect: () => void copyText(errorText(old.error), "the error") },
          { kind: "item", label: "Hide until it works", icon: EyeOff, disabled: link ? "The connection is down" : undefined, onSelect: () => setHidden(true) },
        ] as const)
      : []),
  ]);

  const away = reduce ? { opacity: 0 } : { opacity: 0, y: 16, scale: 0.9, filter: "blur(4px)" };

  return (
    <div className="pointer-events-none fixed inset-x-0 bottom-20 z-50 flex justify-center" aria-live="polite">
      <AnimatePresence>
        {shown && (
          <motion.div
            key="pill"
            onContextMenu={menu}
            layout
            initial={away}
            animate={{ opacity: 1, y: 0, scale: 1, filter: "blur(0px)" }}
            exit={away}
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
                    <span>Reconnecting… {from}</span>
                  </>
                )}
                {shown === "offline" && (
                  <>
                    <WifiOff size={14} className="text-warning" aria-hidden />
                    <span>Offline. {from ?? "Live updates resume when you're back."}</span>
                  </>
                )}
                {shown === "old" && (
                  <>
                    <History size={14} className="text-warning" aria-hidden />
                    <Say more={`${sentence(errorText(old?.error))}${every ? " Kild asks again by itself." : ""}`}>Couldn't refresh. {from}</Say>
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
              <Button size="xs" variant="ghost" onClick={() => (link ? void again() : again())} className="rounded-full bg-tint/[0.06] px-2.5 text-fg">
                {shown === "old" ? "Try again" : "Retry now"}
              </Button>
            )}
            {shown === "old" && <IconButton label="Hide until it works" icon={X} size="icon-sm" className="-ml-1.5 size-6 rounded-full" onClick={() => setHidden(true)} />}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
