// Copy with in-place confirmation: the icon morphs Copy → Check (scale + blur
// crossfade, Emil Kowalski's "use blur to mask imperfect transitions") for
// ui.feedback.copied_duration. Fixed size, so nothing shifts; the state is
// announced through aria-live.
import { Check, Copy } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";

export function CopyButton({ text, what, className }: { text: string; what: string; className?: string }) {
  const [copied, setCopied] = useState(0); // a counter, so a second click restarts the timer
  const spring = useSpring("bouncy");
  const reduce = useReduce();

  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [copied]);

  const onClick = async () => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied((n) => n + 1);
    } catch {
      toast({ title: `Couldn't copy ${what}`, description: "The browser blocked clipboard access.", tone: "danger" });
    }
  };

  const Icon = copied ? Check : Copy;
  return (
    <Tip content={copied ? "Copied" : `Copy ${what}`}>
      <button
        type="button"
        aria-label={`Copy ${what}`}
        onClick={() => void onClick()}
        className={cn(
          "k-ring relative grid size-6 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-white/[0.06] hover:text-fg active:scale-[0.9]",
          copied && "text-live hover:text-live",
          className,
        )}
      >
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span
            key={copied ? "check" : "copy"}
            initial={{ opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" }}
            animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
            exit={{ opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" }}
            transition={spring}
            className="grid place-items-center"
          >
            <Icon size={13} strokeWidth={copied ? 2.5 : 2} />
          </motion.span>
        </AnimatePresence>
        <span aria-live="polite" className="sr-only">
          {copied ? `Copied ${what}` : ""}
        </span>
      </button>
    </Tip>
  );
}
