// One setting of a link: a few presets with a sliding thumb and, as the last
// segment, a field for anything else. The thumb moves under the field when what
// is typed is no preset, so what counts is always the lit part.
import { AnimatePresence, motion } from "motion/react";
import { useId } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { rovingKeys } from "@/ui/roving";
import type { Choice } from "./logic";

export function PresetField({
  label,
  hint,
  choices,
  value,
  onChange,
  text,
  onText,
  placeholder,
  error,
  numeric,
}: {
  label: string;
  hint: string;
  choices: Choice[];
  /** The value in effect. */
  value: number;
  /** A preset was picked. */
  onChange(v: number): void;
  /** What is typed in the field; "" while a preset is on. */
  text: string;
  onText(t: string): void;
  placeholder: string;
  error: string | null;
  numeric?: boolean;
}) {
  const id = useId();
  const spring = useSpring("snappy");
  const typed = text !== "";
  const on = typed ? undefined : choices.find((c) => c.value === value);
  const thumb = <motion.span layoutId={`preset-${id}`} transition={spring} className="absolute inset-0 -z-10 rounded-full bg-surface-3 shadow-[0_1px_0_#ffffff0d_inset,0_0_0_1px_var(--color-line)]" />;
  return (
    <div>
      <div className="flex min-h-10 items-center gap-3">
        <div className="min-w-0 flex-1">
          <div id={`${id}-l`} className="text-[13px] text-fg">
            {label}
          </div>
          <div className="text-2xs text-pretty text-fg-subtle">{hint}</div>
        </div>
        <div className={cn("flex shrink-0 items-center rounded-full bg-surface-2 p-0.5 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-150", error && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_65%,transparent)]")}>
          <div role="radiogroup" tabIndex={-1} aria-labelledby={`${id}-l`} className="flex" onKeyDown={(e) => rovingKeys(e, choices, value, onChange)}>
            {choices.map((c, i) => (
              <button
                key={c.value}
                type="button"
                // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a button with role=radio is the APG radio-group pattern
                role="radio"
                aria-checked={c === on}
                tabIndex={c === on || (!on && i === 0) ? 0 : -1}
                onClick={() => onChange(c.value)}
                className={cn("k-ring relative isolate h-7 min-w-9 rounded-full px-2.5 text-xs font-medium tabular-nums outline-none transition-[color,scale] duration-[calc(150ms*var(--k-dur,1))] ease-out active:scale-[0.94]", c === on ? "text-fg" : "text-fg-subtle hover:text-fg-muted")}
              >
                {c === on && thumb}
                {c.label}
              </button>
            ))}
          </div>
          <span className="relative isolate">
            {!on && thumb}
            <input
              aria-label={`${label}: another value`}
              aria-invalid={!!error || undefined}
              aria-describedby={error ? `${id}-e` : undefined}
              inputMode={numeric ? "numeric" : "text"}
              autoComplete="off"
              spellCheck={false}
              maxLength={12}
              placeholder={placeholder}
              value={text}
              onChange={(e) => onText(e.target.value)}
              className="k-ring h-7 w-[58px] rounded-full bg-transparent px-2 text-center font-mono text-xs text-fg outline-none placeholder:font-sans placeholder:text-fg-subtle"
            />
          </span>
        </div>
      </div>
      <AnimatePresence initial={false}>
        {error && (
          <motion.p key="e" id={`${id}-e`} role="alert" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden text-right text-2xs text-danger">
            {error}
          </motion.p>
        )}
      </AnimatePresence>
    </div>
  );
}
