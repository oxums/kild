// A stack trace to read: the app's own lines strong, each run of library lines
// folded into one row that opens, chained errors in the order they were
// printed with the cause marked, and all of it as it was printed. Every
// character was printed by the app, so it is text and never a link.
//
// The app's own frames first and the rest a click away: Sentry's "Most
// relevant" and "Full stack trace" (https://docs.sentry.io/product/issues/issue-details/).
import { ChevronRight } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { Chip } from "@/team/parts";
import { Segmented } from "@/ui/segmented";
import { exceptionTitle, foldFrames } from "./logic";
import type { IssueException, IssueFrame, IssueTrace } from "./types";

export function Trace({ trace, text }: { trace: IssueTrace | undefined; text: string }) {
  const [raw, setRaw] = useState(false);
  const chain = trace?.exceptions ?? [];
  const parsed = chain.some((e) => e.frames.length);
  return (
    <section aria-label="Stack trace" className="flex flex-col gap-2">
      <div className="flex h-7 items-center gap-2">
        <h3 className="flex-1 text-xs font-medium text-fg-muted">{parsed ? "Stack trace" : "As printed"}</h3>
        {parsed && (
          <Segmented
            size="sm"
            aria-label="Show the stack trace"
            value={raw ? "raw" : "read"}
            onChange={(v) => setRaw(v === "raw")}
            items={[
              { value: "read", label: "Your code first" },
              { value: "raw", label: "As printed" },
            ]}
          />
        )}
        <CopyButton text={text} what="the stack trace" />
      </div>
      {parsed && !raw ? (
        <ol className="flex flex-col gap-2">
          {chain.map((e, i) => (
            // oxlint-disable-next-line react/no-array-index-key -- the printed order is the identity
            <li key={i}>
              <Exception e={e} cause={chain.length > 1 && i === trace!.cause} />
            </li>
          ))}
        </ol>
      ) : (
        <Printed text={text} />
      )}
    </section>
  );
}

export const Printed = ({ text, className }: { text: string; className?: string }) => (
  // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scroll area must be reachable by keyboard (WCAG 2.1.1)
  <pre tabIndex={0} className={cn("max-h-96 overflow-y-auto rounded-md bg-surface-2 px-3 py-2 font-mono text-2xs leading-[18px] whitespace-pre-wrap text-fg-muted outline-none select-text wrap-anywhere k-ring", className)}>
    {text}
  </pre>
);

function Exception({ e, cause }: { e: IssueException; cause: boolean }) {
  const own = e.frames.some((f) => f.app);
  return (
    <div className="overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-start gap-2 bg-surface-2 px-3 py-2">
        <p className="max-h-28 min-w-0 flex-1 overflow-y-auto text-xs leading-[18px] whitespace-pre-wrap text-fg select-text wrap-anywhere">{exceptionTitle(e) || "Error"}</p>
        {cause && <Chip tone="accent" className="mt-px">Cause</Chip>}
      </div>
      <ol className="py-1 font-mono text-2xs leading-[18px]">
        {foldFrames(e.frames).map((r) => (r.kind === "frame" ? <Frame key={r.at} f={r.frame} /> : <Libraries key={r.at} label={r.label} frames={r.frames} start={!own} />))}
        {!e.frames.length && <li className="px-3 text-fg-subtle">It was printed without a stack trace.</li>}
      </ol>
    </div>
  );
}

function Frame({ f }: { f: IssueFrame }) {
  const at = f.file ? `${f.file}${f.line ? `:${f.line}` : ""}` : "";
  return (
    <li className={cn("flex min-w-0 flex-wrap items-baseline gap-x-2 px-3 py-0.5 select-text", f.app && "bg-accent/[0.07] shadow-[inset_2px_0_0_var(--color-accent)]")}>
      {f.function || at ? (
        <>
          {f.function && <span className={cn("min-w-0 wrap-anywhere", f.app ? "font-medium text-fg" : "text-fg-subtle")}>{f.function}</span>}
          {at && <span className={cn("min-w-0 wrap-anywhere", f.app ? "text-fg-muted" : "text-fg-subtle")}>{at}</span>}
        </>
      ) : (
        <span className="min-w-0 text-fg-subtle wrap-anywhere">{f.text}</span>
      )}
    </li>
  );
}

/** start: open, when the app's own code is nowhere in it. */
function Libraries({ label, frames, start }: { label: string; frames: IssueFrame[]; start: boolean }) {
  const [open, setOpen] = useState(start);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <li>
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        className="flex w-full items-center gap-1 px-2 py-0.5 text-left text-fg-subtle outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.04] hover:text-fg-muted k-ring"
      >
        <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="inline-flex">
          <ChevronRight size={12} aria-hidden />
        </motion.span>
        {label}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.ol initial={{ height: reduce ? "auto" : 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: reduce ? "auto" : 0, opacity: 0 }} transition={spring} className="overflow-hidden pl-2">
            {frames.map((f, i) => (
              // oxlint-disable-next-line react/no-array-index-key -- the printed order is the identity
              <Frame key={i} f={f} />
            ))}
          </motion.ol>
        )}
      </AnimatePresence>
    </li>
  );
}
