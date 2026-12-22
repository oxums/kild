// The languages f/source builds, as tiles with their own logos: all of them in
// sight (nine do not fit a segmented control), arrow keys move the highlight.
import { motion } from "motion/react";
import { useId } from "react";
import { NodeIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { rovingKeys } from "@/ui/roving";
import { presets } from "./logic";

/** offered: the presets the runner reports; empty shows all Kild knows. */
export function LanguagePicker({ value, onChange, offered }: { value: string; onChange: (v: string) => void; offered?: string[] | null }) {
  const id = useId();
  const spring = useSpring("snappy");
  const items = (offered?.length ? offered : Object.keys(presets)).map((p) => ({ value: p, label: presets[p] ?? p }));
  return (
    <div
      role="radiogroup"
      aria-label="Language"
      tabIndex={-1}
      onKeyDown={(e) => rovingKeys(e, items, value, onChange)}
      className="grid grid-cols-5 gap-0.5 rounded-lg bg-surface p-0.5 shadow-[0_0_0_1px_var(--color-line)]"
    >
      {items.map((it, i) => {
        const on = it.value === value;
        return (
          <button
            key={it.value}
            type="button"
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the APG radio-group pattern on buttons, like Segmented
            role="radio"
            aria-checked={on}
            tabIndex={on || (i === 0 && !items.some((x) => x.value === value)) ? 0 : -1}
            onClick={() => !on && onChange(it.value)}
            className={cn(
              "relative isolate flex h-13 flex-col items-center justify-center gap-1 rounded-md text-2xs font-medium outline-none select-none k-ring",
              "transition-[color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
              on ? "text-fg" : "text-fg-subtle hover:text-fg-muted",
            )}
          >
            {on && <motion.span layoutId={`language-${id}`} transition={spring} className="absolute inset-0 -z-10 rounded-md bg-surface-3 shadow-[0_1px_0_#ffffff0d_inset]" />}
            <NodeIcon icon={{ kind: "svgl", value: it.value }} name={it.label} size={20} />
            {it.label}
          </button>
        );
      })}
    </div>
  );
}
