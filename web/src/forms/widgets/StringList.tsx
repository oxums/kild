// A list of short strings (watch paths, patterns): one editable row each and
// an "Add" row at the end. Enter adds, pasting several lines adds them all,
// Backspace in an empty row removes it, ↑/↓ move between rows.
import { Check, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";

export function StringList({
  id,
  value,
  onChange,
  placeholder,
  item: noun,
  duplicate = true,
  disabled,
  invalid,
}: {
  id: string;
  value: unknown;
  onChange: (v: string[] | undefined) => void;
  placeholder?: string;
  /** What one is called, for screen readers. Give it where no label points to id. */
  item?: string;
  /** Whether a changed copy of one makes sense. */
  duplicate?: boolean;
  disabled?: boolean;
  invalid?: boolean;
}) {
  const list = Array.isArray(value) ? (value as unknown[]).map(String) : [];
  const [draft, setDraft] = useState("");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const box = useRef<HTMLDivElement>(null);
  const dupe = draft.trim() !== "" && list.includes(draft.trim());

  const commit = (next: string[]) => onChange(next.length ? next : undefined);
  const add = (text: string) => {
    const items = text.split(/\r?\n/).map((l) => l.trim()).filter((l) => l && !list.includes(l));
    if (!items.length) return false;
    commit([...list, ...new Set(items)]);
    return true;
  };
  const focusRow = (i: number) => box.current?.querySelectorAll("input")[i]?.focus();
  const remove = (i: number) => commit(list.filter((_, j) => j !== i));

  return (
    <div
      ref={box}
      className={cn(
        "flex flex-col overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]",
        invalid && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_70%,transparent)]",
        disabled && "opacity-50",
      )}
    >
      <AnimatePresence initial={false}>
        {list.map((item, i) => (
          <motion.div
            key={item}
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0, x: reduce ? 0 : -6 }}
            transition={spring}
            className="overflow-hidden"
            onContextMenu={(e) =>
              openContextMenu(e, [
                { kind: "item", label: "Copy", onSelect: () => void copy(item, "it") },
                ...(duplicate ? ([{ kind: "item", label: "Duplicate below", disabled: disabled ? "Read only" : false, onSelect: () => commit([...list.slice(0, i + 1), `${item}-copy`, ...list.slice(i + 1)]) }] satisfies MenuEntry[]) : []),
                { kind: "separator" },
                { kind: "item", label: "Remove", danger: true, disabled: disabled ? "Read only" : false, onSelect: () => remove(i) },
              ])
            }
          >
            <div className="group/row flex h-8 items-center border-b border-line/60 pr-1 pl-2.5">
              <input
                aria-label={`${noun ?? "Pattern"} ${i + 1}`}
                disabled={disabled}
                defaultValue={item}
                spellCheck={false}
                className="min-w-0 flex-1 bg-transparent font-mono text-xs text-fg outline-none"
                onBlur={(e) => {
                  const t = e.target.value.trim();
                  if (t === item) return;
                  if (!t) remove(i);
                  else if (!list.includes(t)) commit(list.map((x, j) => (j === i ? t : x)));
                  else e.target.value = item;
                }}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    focusRow(list.length);
                  } else if (e.key === "ArrowDown") focusRow(i + 1);
                  else if (e.key === "ArrowUp") focusRow(i - 1);
                  else if (e.key === "Backspace" && e.currentTarget.value === "") {
                    e.preventDefault();
                    remove(i);
                    requestAnimationFrame(() => focusRow(Math.max(0, i - 1)));
                  }
                }}
              />
              <button
                type="button"
                tabIndex={-1}
                aria-label={`Remove ${item}`}
                disabled={disabled}
                onClick={() => remove(i)}
                className="grid size-6 place-items-center rounded-xs text-fg-subtle opacity-0 transition-[opacity,scale,color] duration-150 ease-out group-focus-within/row:opacity-100 group-hover/row:opacity-100 hover:text-fg active:scale-90"
              >
                <X size={12} />
              </button>
            </div>
          </motion.div>
        ))}
      </AnimatePresence>
      <div className="flex h-8 items-center pr-1 pl-2.5">
        <input
          id={id}
          aria-label={noun && `Add a ${noun.toLowerCase()}`}
          disabled={disabled}
          value={draft}
          spellCheck={false}
          placeholder={placeholder ?? "Add…"}
          aria-invalid={dupe || undefined}
          className="min-w-0 flex-1 bg-transparent font-mono text-xs text-fg outline-none placeholder:font-sans placeholder:text-fg-subtle"
          onChange={(e) => setDraft(e.target.value)}
          onPaste={(e) => {
            const t = e.clipboardData.getData("text");
            if (t.includes("\n") && add(t)) {
              e.preventDefault();
              setDraft("");
            }
          }}
          onBlur={() => add(draft) && setDraft("")}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              if (add(draft)) setDraft("");
            } else if (e.key === "ArrowUp" || (e.key === "Backspace" && !draft && list.length)) {
              e.preventDefault();
              focusRow(list.length - 1);
            }
          }}
        />
        <span className="grid size-6 place-items-center">
          <AnimatePresence initial={false}>
            {draft.trim() && (
              <motion.button
                type="button"
                tabIndex={-1}
                aria-label={dupe ? "Already in the list" : "Add"}
                title={dupe ? "Already in the list" : undefined}
                disabled={dupe}
                initial={{ opacity: 0, scale: 0.5 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0, scale: 0.5 }}
                transition={spring}
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => add(draft) && setDraft("")}
                className={cn("grid size-6 place-items-center rounded-xs active:scale-90", dupe ? "text-fg-faint" : "text-live hover:bg-tint/[0.06]")}
              >
                <Check size={13} strokeWidth={2.4} />
              </motion.button>
            )}
          </AnimatePresence>
        </span>
      </div>
    </div>
  );
}
