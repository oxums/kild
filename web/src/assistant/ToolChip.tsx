// Tool calls (assistant panel and coding transcripts) as a stack of rows:
// [status] [what it did], one per line. A click expands a row to its input
// and result (the chevron turns down); right-click copies them. Once the
// model has answered, ToolStack folds the rows into one line,
// "12s · 5 tool calls", that expands back to the stack.
import { Check, ChevronDown, ChevronRight, Copy, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerFill } from "@/ui/spinners";
import { preview, pretty, toolLabel, type ToolUI } from "./logic";

const rowClass =
  "k-ring group/tool flex w-full min-w-0 items-center gap-2 rounded-sm px-1.5 py-1 text-left text-[12.5px] text-fg-muted " +
  "transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] hover:text-fg active:scale-[0.99]";

/** One tool call: a row that expands to its input and result. */
export function ToolChip({ t }: { t: ToolUI }) {
  const [open, setOpen] = useState(false);
  const n = useSetting("ui.assistant.tool_preview_chars");
  const spring = useSpring("bouncy");
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Collapse" : "Show input and result", onSelect: () => setOpen((o) => !o) },
    { kind: "separator" },
    { kind: "item", label: "Copy input", icon: Copy, onSelect: () => copy(pretty(t.input), "Input") },
    { kind: "item", label: "Copy result", icon: Copy, disabled: t.result ? false : "No result yet", onSelect: () => copy(t.result ?? "", "Result") },
  ]);
  return (
    <motion.div layout="position" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="min-w-0">
      <button type="button" onClick={() => setOpen((o) => !o)} onContextMenu={menu} aria-expanded={open} title={t.name} className={cn(rowClass, t.isError && "text-crashed hover:text-crashed")}>
        <span className="grid size-4 shrink-0 place-items-center">
          {t.pending ? <SpinnerFill size={11} /> : t.isError ? <X size={12} strokeWidth={2.2} /> : <Check size={12} strokeWidth={2.2} className="text-live" />}
        </span>
        <span className="min-w-0 truncate">{toolLabel(t.name, t.input)}</span>
        <ChevronDown
          size={13}
          aria-hidden
          className={cn(
            "shrink-0 text-fg-subtle transition-[rotate,opacity] duration-[calc(180ms*var(--k-dur,1))] ease-out",
            open ? "rotate-0 opacity-100" : "-rotate-90 opacity-0 group-hover/tool:opacity-100",
          )}
        />
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="mt-0.5 mb-1 ml-7 space-y-1.5 rounded-md border border-line bg-canvas p-2 font-mono text-[11px] leading-[1.45]">
              <div className="text-fg-subtle">{t.name}</div>
              <pre className="max-h-40 overflow-auto whitespace-pre-wrap text-fg-muted">{pretty(t.input)}</pre>
              {t.result !== undefined && (
                <pre className={cn("max-h-56 overflow-auto whitespace-pre-wrap", t.isError ? "text-crashed" : "text-fg")} title={t.result.length > n ? "Right-click to copy all of it" : undefined}>
                  {t.result.length > n * 8 ? preview(t.result, n * 8) : pretty(t.result)}
                </pre>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.div>
  );
}

/** "12s · 5 tool calls · 1 failed" (time only when known). */
export function stackSummary(tools: readonly ToolUI[], tookMs?: number): string {
  const failed = tools.filter((t) => t.isError).length;
  return [tookMs ? duration(tookMs) : "", `${tools.length} tool ${tools.length === 1 ? "call" : "calls"}`, failed ? `${failed} failed` : ""].filter(Boolean).join(" · ");
}

/** The tool calls of one answer: live rows while it runs, one folded line once it's done. */
export function ToolStack({ tools, done, tookMs }: { tools: readonly ToolUI[]; done: boolean; tookMs?: number }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("bouncy");
  const rows = (
    <div className="flex min-w-0 flex-col">
      {tools.map((t) => (
        <ToolChip key={t.id} t={t} />
      ))}
    </div>
  );
  if (!done) return <div className="-mx-1.5">{rows}</div>;
  return (
    <div className="-mx-1.5 min-w-0">
      <button type="button" onClick={() => setOpen((o) => !o)} aria-expanded={open} className={rowClass}>
        <ChevronRight
          size={13}
          aria-hidden
          className={cn("shrink-0 text-fg-subtle transition-[rotate] duration-[calc(180ms*var(--k-dur,1))] ease-out", open && "rotate-90")}
        />
        <span className="min-w-0 truncate tabular-nums">{stackSummary(tools, tookMs)}</span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            {rows}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
