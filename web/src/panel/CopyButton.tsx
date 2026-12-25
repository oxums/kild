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
import { errText } from "@/traces/http";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";

/**
 * Copies text, or the result of a fetch (a secret read only when copied):
 * ClipboardItem takes the promise so Safari keeps the click's permission.
 * Toasts what went wrong; resolves true once copied.
 */
export async function copyText(text: string | (() => Promise<string>), what: string): Promise<boolean> {
  let failed: unknown = null;
  const value = typeof text === "string" ? Promise.resolve(text) : text().catch((e: unknown) => Promise.reject((failed = e)));
  try {
    if (typeof text !== "string" && typeof ClipboardItem !== "undefined")
      await navigator.clipboard.write([new ClipboardItem({ "text/plain": value.then((t) => new Blob([t], { type: "text/plain" })) })]);
    else await navigator.clipboard.writeText(await value);
    return true;
  } catch {
    if (failed) toast({ title: `Couldn't copy ${what}`, description: errText(failed), tone: "danger" });
    else toast({ title: `Couldn't copy ${what}`, description: "The browser blocked clipboard access. Allow clipboard access for this site, or select the text and copy it.", tone: "danger" });
    return false;
  }
}

/** label: words beside the icon, for a copy that its place alone does not explain. */
export function CopyButton({ text, what, label, className }: { text: string | (() => Promise<string>); what: string; label?: string; className?: string }) {
  const [copied, setCopied] = useState(0); // a counter, so a second click restarts the timer
  const spring = useSpring("bouncy");
  const reduce = useReduce();

  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [copied]);

  const onClick = async () => {
    if (await copyText(text, what)) setCopied((n) => n + 1);
  };

  const Icon = copied ? Check : Copy;
  return (
    <Tip content={copied ? "Copied" : `Copy ${what}`}>
      <button
        type="button"
        aria-label={label ? `${label}: copy ${what}` : `Copy ${what}`}
        onClick={() => void onClick()}
        className={cn(
          "k-ring relative grid h-6 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.9]",
          label ? "grid-flow-col gap-1 px-1.5 text-2xs" : "w-6",
          copied && "text-live hover:text-live",
          className,
        )}
      >
        {label}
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
