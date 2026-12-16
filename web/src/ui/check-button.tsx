// A button that runs a check and answers with its own icon: the icon morphs
// into the fill spinner once the check outlasts ui.feedback.spinner_delay,
// then into a green tick or a red cross for ui.feedback.result_duration, and
// back. The detail (latency, the error and its fix) stays in the caller's
// toast; the button only says how it went. Crossfade with scale and blur,
// on the bouncy spring, in a fixed icon slot: nothing moves.
import { CircleCheck, CircleX, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting } from "@/settings/store";
import { buttonVariants } from "./button";
import { SpinnerFill } from "./spinners";

type Phase = "idle" | "busy" | "spin" | "ok" | "fail";

export function CheckButton({ icon: Icon, children, run, size = "sm", className }: { icon: LucideIcon; children: React.ReactNode; run(): Promise<boolean>; size?: "xs" | "sm" | "md"; className?: string }) {
  const [phase, setPhase] = useState<Phase>("idle");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const timers = useRef<ReturnType<typeof setTimeout>[]>([]);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
      timers.current.forEach(clearTimeout);
    };
  }, []);

  const click = async () => {
    if (phase === "busy" || phase === "spin") return;
    timers.current.forEach(clearTimeout);
    setPhase("busy");
    timers.current = [setTimeout(() => alive.current && setPhase((p) => (p === "busy" ? "spin" : p)), getSetting("ui.feedback.spinner_delay"))];
    let ok = false;
    try {
      ok = await run();
    } catch {
      ok = false;
    }
    if (!alive.current) return;
    timers.current.forEach(clearTimeout);
    setPhase(ok ? "ok" : "fail");
    timers.current = [setTimeout(() => alive.current && setPhase("idle"), getSetting("ui.feedback.result_duration"))];
  };

  const px = size === "md" ? 16 : 14;
  const hide = { opacity: 0, scale: reduce ? 1 : 0.4, filter: reduce ? "none" : "blur(3px)" };
  const glyph =
    phase === "spin" ? (
      <SpinnerFill size={px} />
    ) : phase === "ok" ? (
      <CircleCheck size={px} strokeWidth={2.2} className="text-live" />
    ) : phase === "fail" ? (
      <CircleX size={px} strokeWidth={2.2} className="text-crashed" />
    ) : (
      <Icon size={px} strokeWidth={1.9} />
    );
  return (
    <button
      type="button"
      onClick={click}
      aria-busy={phase === "busy" || phase === "spin" || undefined}
      className={cn(buttonVariants({ variant: "secondary", size }), className)}
    >
      <span className="relative grid shrink-0 place-items-center" style={{ width: px, height: px }}>
        <AnimatePresence initial={false} mode="popLayout">
          {/* "busy" keeps the icon: a fast check never flickers a spinner. */}
          <motion.span key={phase === "busy" ? "idle" : phase} initial={hide} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={hide} transition={spring} className="grid place-items-center">
            {glyph}
          </motion.span>
        </AnimatePresence>
      </span>
      {children}
      <span className="sr-only" aria-live="polite">
        {phase === "ok" ? "Check passed" : phase === "fail" ? "Check failed" : ""}
      </span>
    </button>
  );
}
