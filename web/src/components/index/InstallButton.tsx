// The button of a component, in a slot that never changes size (the App
// Store's: Get becomes a ring with a stop square, then Open). The pill closes
// into the ring with clip-path and the label crosses over with a little blur;
// nothing around it moves. One <button> the whole time, so focus stays on it.
import { Check } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting } from "@/settings/store";
import { Tip } from "@/ui/tooltip";
import type { IndexItem } from "./api";
import { buttonState, type ButtonState } from "./logic";
import { cancelInstall, openInstance, type PageActions } from "./ops";
import { Ring } from "./parts";

const LABEL: Record<Exclude<ButtonState["kind"], "waiting" | "downloading" | "working" | "blocked">, string> = {
  install: "Install",
  setup: "Set up",
  open: "Open",
  update: "Update",
  reinstall: "Reinstall",
  retry: "Retry",
};
/** The pill's background, and its label's colour. */
const LOOK: Partial<Record<ButtonState["kind"], [string, string]>> = {
  install: ["bg-tint/[0.09] group-hover/ib:bg-tint/[0.14]", "text-fg"],
  setup: ["bg-accent/15 group-hover/ib:bg-accent/25", "text-accent"],
  open: ["bg-tint/[0.06] group-hover/ib:bg-tint/[0.1]", "text-fg-muted"],
  update: ["bg-warning/15 group-hover/ib:bg-warning/25", "text-warning"],
  reinstall: ["bg-warning/15 group-hover/ib:bg-warning/25", "text-warning"],
  retry: ["bg-danger/12 group-hover/ib:bg-danger/20", "text-danger"],
  blocked: ["bg-tint/[0.04]", "text-fg-subtle"],
};
const PILL = "inset(0px 0px 0px 0px round 14px)";
const CIRCLE = "inset(0px 0px 0px 60px round 14px)"; // 88 wide, the ring's 28 stay at the right

export function InstallButton({ item, page }: { item: IndexItem; page: PageActions }) {
  const s = buttonState(item);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const ring = s.kind === "waiting" || s.kind === "downloading" || s.kind === "working";

  // The check pops only for an installation seen ending here, not for one that ended before.
  const [was, setWas] = useState(ring);
  const [popped, setPopped] = useState(0);
  if (ring !== was) {
    setWas(ring);
    if (!ring && item.operation?.phase === "done") setPopped((n) => n + 1);
  }
  useEffect(() => {
    if (!popped) return;
    const t = setTimeout(() => setPopped(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [popped]);
  const done = popped > 0 && !ring;
  const whyId = useId();

  const label = s.kind === "blocked" ? s.label : ring ? "" : LABEL[s.kind as keyof typeof LABEL];
  const face = done ? "done" : ring ? (s.kind === "downloading" ? "ring" : "busy") : label;
  const tip =
    s.kind === "waiting" ? "Starting…" : "tip" in s ? s.tip : s.kind === "install" ? "See what it asks for, then install" : s.kind === "setup" ? "It is installed. Add it with its settings" : "Go to its instance";
  const act = () => {
    if (s.kind === "downloading") return void cancelInstall(item);
    if (ring || s.kind === "blocked") return;
    if (s.kind === "setup") return page.setUp(item);
    if (s.kind === "open") return void openInstance(item);
    page.install(item);
  };
  const why = s.kind === "blocked" || s.kind === "retry" ? s.tip : "";
  const off = { opacity: 0, scale: reduce ? 1 : 0.8, filter: reduce ? "none" : "blur(2px)" };
  return (
    <Tip content={<span className="max-w-64 text-pretty">{tip}</span>}>
      <button
        type="button"
        data-install=""
        aria-label={s.kind === "downloading" ? `Cancel the download of ${item.name}` : ring ? `${item.name}: ${tip}` : `${label} ${item.name}`}
        aria-describedby={why ? whyId : undefined}
        aria-disabled={s.kind === "blocked" || s.kind === "waiting" || s.kind === "working" || undefined}
        aria-busy={ring || undefined}
        onClick={act}
        className={cn(
          "group/ib k-ring pointer-events-auto relative isolate h-7 w-[88px] shrink-0 cursor-default rounded-full text-[13px] font-medium outline-none select-none",
          "transition-[scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:not-aria-disabled:scale-[0.95] aria-disabled:cursor-not-allowed",
        )}
      >
        {why && (
          <span id={whyId} className="sr-only">
            {why}
          </span>
        )}
        <motion.span
          aria-hidden
          initial={false}
          animate={{ clipPath: ring && !reduce ? CIRCLE : PILL, opacity: ring ? 0 : 1 }}
          transition={spring}
          className={cn("absolute inset-0 -z-10 rounded-full transition-colors duration-[calc(160ms*var(--k-dur,1))] ease-out", done ? "bg-live/15" : LOOK[s.kind]?.[0])}
        />
        <AnimatePresence initial={false}>
          <motion.span
            key={face}
            aria-hidden
            initial={off}
            animate={{ opacity: 1, scale: 1, filter: reduce ? "none" : "blur(0px)" }}
            exit={{ ...off, transition: { duration: 0.12 } }}
            transition={spring}
            className={cn("absolute inset-0 flex items-center", ring && !done ? "origin-[calc(100%-14px)_50%] justify-end text-fg-muted" : "justify-center", done ? "text-live" : LOOK[s.kind]?.[1])}
          >
            {done ? (
              <Check size={16} strokeWidth={2.6} />
            ) : ring ? (
              <span className="relative grid size-7 place-items-center">
                <Ring size={28} progress={s.kind === "downloading" ? s.progress : undefined} />
                {s.kind === "downloading" && <span className="absolute size-2 rounded-[2px] bg-current" />}
              </span>
            ) : (
              label
            )}
          </motion.span>
        </AnimatePresence>
      </button>
    </Tip>
  );
}
