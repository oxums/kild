// A volume's size controls, shared by the Add picker's Volume step and the
// volume panel: the offered sizes plus "Custom…" (typed like the memory limit:
// "20" is GiB, "500mb", "1.5tib"), and the size-group picker (D48). Both keep
// a fixed 32px control so switching modes never moves what's below.
import { List } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import type { SizeGroup } from "@/api/types";
import { parseBytes } from "@/forms/validate";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Tip } from "@/ui/tooltip";
import { sizeChoices } from "./volume-sizes";

const G = 2 ** 30;

/** 5 GiB, 1.5 GiB, 512 MiB. */
export const gib = (n: number) => (n >= G ? `${+(n / G).toFixed(2)} GiB` : `${+(n / 2 ** 20).toFixed(0)} MiB`);

/** A typed size: a bare number is GiB. Null when it doesn't parse. */
export const parseSize = (text: string) => (/^\s*\d+(\.\d+)?\s*$/.test(text) ? Math.round(Number(text) * G) : parseBytes(text));

/** Why a typed size can't be used (`above`: it must be bigger, grow-only), or undefined. */
export function sizeProblem(n: number | null, min: number, max: number, above = 0): string | undefined {
  if (n === null) return "Type a size like 20 (GiB), 500mb or 1.5tib";
  if (above && n <= above) return `Bigger than ${gib(above)}: volumes grow, never shrink`;
  if (n < min) return `At least ${gib(min)} (ui.add.volume_size_min)`;
  if (n > max) return `At most ${gib(max)} (ui.add.volume_size_max)`;
}

/** The size range custom sizes and group maxes may use, from settings. */
export function useSizeRange() {
  return { min: useSetting("ui.add.volume_size_min") * G, max: useSetting("ui.add.volume_size_max") * G };
}

/**
 * The offered sizes, then "Custom…", which swaps the select in place for a text
 * field (Escape or the list button goes back). Calls onChange only with a valid
 * size; onProblem with why a typed one isn't (or "" once it is).
 */
export function SizeField({
  id,
  label,
  hint,
  value,
  onChange,
  onProblem,
  above = 0,
  placeholder,
}: {
  id: string;
  label?: ReactNode;
  hint: ReactNode;
  value: number | null;
  onChange(bytes: number): void;
  onProblem?(why: string): void;
  /** Grow-only: offer only sizes above this. */
  above?: number;
  placeholder?: string;
}) {
  const sizes = useSetting("ui.add.volume_sizes");
  const { min, max } = useSizeRange();
  const spring = useSpring("snappy");
  const [custom, setCustom] = useState(false);
  const [text, setText] = useState("");
  const offered = sizeChoices(sizes, above, value ?? undefined);
  const items = [...offered.map((b) => ({ value: String(b), label: gib(b) })), { value: "custom", label: "Custom…" }];
  const parsed = parseSize(text);
  const problem = custom && text.trim() ? sizeProblem(parsed, min, max, above) : undefined;

  const type = (t: string) => {
    setText(t);
    const n = parseSize(t);
    const why = t.trim() ? sizeProblem(n, min, max, above) : "Type a size, or pick one from the list";
    onProblem?.(why ?? "");
    if (!why && n !== null) onChange(n);
  };
  const back = () => {
    setCustom(false);
    setText("");
    onProblem?.("");
  };

  return (
    <Field label={label} htmlFor={custom ? id : undefined} error={problem} hint={problem ? undefined : custom && parsed !== null && text.trim() ? `= ${gib(parsed)}` : hint}>
      <div className="relative h-8">
        <AnimatePresence initial={false} mode="popLayout">
          {custom ? (
            <motion.div key="custom" className="absolute inset-0" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
              <Input
                id={id}
                // oxlint-disable-next-line jsx-a11y/no-autofocus -- the user just picked "Custom…": typing is the next step
                autoFocus
                mono
                spellCheck={false}
                autoComplete="off"
                inputMode="decimal"
                className="w-full pr-9"
                placeholder="20 or 500mb"
                value={text}
                aria-invalid={!!problem}
                onChange={(e) => type(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    e.preventDefault();
                    e.stopPropagation();
                    back();
                  }
                }}
              />
              <Tip content="Back to the sizes">
                <button
                  type="button"
                  aria-label="Back to the sizes"
                  onClick={back}
                  className="absolute top-1/2 right-1 grid size-6 -translate-y-1/2 place-items-center rounded-[5px] text-fg-subtle outline-none transition-[background-color,scale,color] duration-150 ease-out hover:bg-surface-3 hover:text-fg focus-visible:ring-2 focus-visible:ring-accent/60 active:scale-90"
                >
                  <List size={13} />
                </button>
              </Tip>
            </motion.div>
          ) : (
            <motion.div key="list" className="absolute inset-0" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
              <Select
                aria-label={typeof label === "string" ? label : "Size"}
                placeholder={placeholder}
                value={value ? String(value) : null}
                items={items}
                className="w-full"
                onChange={(v) => {
                  if (v === "custom") {
                    setCustom(true);
                    setText(value ? `${+(value / G).toFixed(2)}` : "");
                  } else onChange(Number(v));
                }}
              />
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </Field>
  );
}

/** "media · 12/50 GiB · 3 volumes". */
export function groupLabel(g: SizeGroup) {
  const n = g.volumes.length;
  return `${g.name} · ${+(g.usedBytes / G).toFixed(g.usedBytes < 10 * G ? 1 : 0)}/${+(g.maxBytes / G).toFixed(2)} GiB · ${n} volume${n === 1 ? "" : "s"}`;
}

/** Pick an existing size group, or "New group…". */
export function GroupSelect({ groups, value, onChange, exclude }: { groups: SizeGroup[]; value: string; onChange(id: string): void; exclude?: string }) {
  const items = [...groups.filter((g) => g.id !== exclude).map((g) => ({ value: g.id, label: groupLabel(g) })), { value: "new", label: "New group…" }];
  return <Select aria-label="Size group" placeholder={groups.length ? "Pick a group…" : "No groups yet"} value={value || null} items={items} onChange={onChange} className="w-full" />;
}

/** The calm note for drivers that can't block writes at a group's max (D48). */
/** What a group's max means on this host: null when it is enforced (sharedQuota true). */
export function quotaNote(sharedQuota: boolean | undefined): string | null {
  if (sharedQuota) return null;
  if (sharedQuota === false) return "Usage is tracked; writes aren't blocked at the limit on this host";
  return "Usage is measured; writes stop at the max only where the host's filesystem has project quotas (XFS, or ext4 with prjquota)";
}
