// The second line of an address row (Domains.tsx, router/Tunnels.tsx): short
// parts that never break inside, the state in plain words among them, and the
// reason of a failure in full below. What doesn't fit goes to the next line as
// a whole part; nothing here is cut off except a long name.
//
// References: Vercel Geist "Entity" (at most two controls beside the content,
// the rest in a dots menu) and "Middle Truncate" (keep the end that carries
// information: here the port), Cloudflare Tunnel (a one-word status, the reason
// apart), Apple HIG "Lists and tables" (short text, readable when narrow).
import type { Popover } from "@base-ui/react/popover";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode, Ref } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Tip } from "@/ui/tooltip";

/** Row actions a narrow row leaves to its menu (More, or a right-click). */
export const whenWide = "hidden @[24rem]:inline-flex";

/** One part of the line. Its separator is drawn before it, and Meta clips the one that starts a line. */
export const metaPart = "inline-flex max-w-full items-center whitespace-nowrap before:w-[13px] before:shrink-0 before:text-center before:text-fg-subtle before:content-['·'/'']";

/**
 * The line: parts, then `aside` (one quiet action) at its end, and the reason of a failure in full below.
 * In a narrow row `aside` goes last, on its own line, whatever the state: a state that changes moves nothing.
 */
export function Meta({ children, aside, wide, reason }: { children: ReactNode; aside?: ReactNode; /** Many parts: `aside` needs more width to stay beside them. */ wide?: boolean; /** Why it isn't served and how to fix it. */ reason?: string }) {
  const spring = useSpring("snappy");
  return (
    <div className={cn("grid grid-cols-[minmax(0,1fr)] gap-x-3 pl-6 text-2xs leading-5 text-fg-subtle", aside && (wide ? "@[30rem]:grid-cols-[minmax(0,1fr)_auto]" : "@[24rem]:grid-cols-[minmax(0,1fr)_auto]"))}>
      {/* 13px: a separator. The clip leaves 4px for the first part's focus ring. */}
      <div className="-ml-[13px] flex min-h-5 min-w-0 flex-wrap [clip-path:inset(-4px_-4px_-4px_9px)]">{children}</div>
      <AnimatePresence initial={false}>
        {reason && (
          <motion.p
            key="reason"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className={cn("overflow-hidden leading-4 text-fg-muted [overflow-wrap:anywhere] select-text", aside && (wide ? "@[30rem]:order-last @[30rem]:col-span-2" : "@[24rem]:order-last @[24rem]:col-span-2"))}
          >
            {reason}
          </motion.p>
        )}
      </AnimatePresence>
      {/* --aside: which end of the row it is at, for a label narrower than its place. */}
      {aside && <div className={cn("flex min-h-5 items-start [--aside:start]", wide ? "@[30rem]:[--aside:end]" : "@[24rem]:[--aside:end]")}>{aside}</div>}
    </div>
  );
}

export type RowTone = "problem" | "wait" | "idle" | "ok";
export const toneClass: Record<RowTone, string> = { problem: "text-danger", wait: "text-warning", idle: "text-fg-muted", ok: "text-live" };

/** The state in a few words; `tip` says what, why and how to fix it. With onClick, or as a popover's `trigger`, it is a button that opens more. */
export function RowState({ word, tone, tip, open, onClick, trigger: Button = "button", className: part, ref }: { word: string; tone: RowTone; tip: string; open?: boolean; onClick?: () => void; trigger?: "button" | typeof Popover.Trigger; className?: string; ref?: Ref<HTMLSpanElement> }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const text = (
    <AnimatePresence initial={false} mode="popLayout">
      <motion.span key={word} className="inline-block" initial={{ opacity: 0, y: reduce ? 0 : 5 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: reduce ? 0 : -5, transition: { duration: 0.12 } }} transition={spring}>
        {word}
      </motion.span>
    </AnimatePresence>
  );
  const className = cn("relative inline-flex font-medium transition-colors duration-200", toneClass[tone]);
  return (
    <span ref={ref} className={cn(metaPart, part)}>
      <Tip content={tip}>
        {onClick || Button !== "button" ? (
          <Button type="button" aria-expanded={open} onClick={onClick} className={cn(className, "cursor-pointer rounded-xs underline-offset-2 hover:underline k-ring")}>
            {text}
          </Button>
        ) : (
          <span className={className}>{text}</span>
        )}
      </Tip>
    </span>
  );
}
