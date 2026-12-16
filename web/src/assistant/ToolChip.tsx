// One tool call as a compact chip (assistant panel and coding transcripts):
// a status mark and a few words; click to expand its input and result,
// right-click to copy them.
import { Check, Copy, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerFill } from "@/ui/spinners";
import { preview, pretty, toolLabel, type ToolUI } from "./logic";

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
    <motion.div layout="position" initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="min-w-0">
      <button
        type="button"
        onClick={() => setOpen((o) => !o)}
        onContextMenu={menu}
        aria-expanded={open}
        title={t.name}
        className={cn(
          "k-ring inline-flex max-w-full items-center gap-1.5 rounded-full border border-line bg-surface-2 py-0.5 pr-2.5 pl-1.5 text-[12px] text-fg-muted",
          "transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-surface-3 active:scale-[0.97]",
          t.isError && "text-crashed",
        )}
      >
        <span className="grid size-4 shrink-0 place-items-center">
          {t.pending ? <SpinnerFill size={11} /> : t.isError ? <X size={12} strokeWidth={2.2} /> : <Check size={12} strokeWidth={2.2} className="text-live" />}
        </span>
        <span className="truncate">{toolLabel(t.name, t.input)}</span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="mt-1.5 space-y-1.5 rounded-md border border-line bg-canvas p-2 font-mono text-[11px] leading-[1.45]">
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
