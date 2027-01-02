// A node's labels (D514): words of your own, such as ssd, that services, steps
// and crons can ask for. Each counts at once. Chips in one box with the field,
// as in Apple's token fields (HIG, "Token fields"): Backspace in the empty field
// takes the last one, and labels of other nodes are suggested.
import { X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { passFocus } from "@/lib/focus";
import { useReduce, useSpring } from "@/lib/motion";
import { errText } from "@/traces/http";
import { AutocompleteInput } from "@/ui/autocomplete";
import { useContextMenu } from "@/ui/context-menu";
import { Field } from "@/ui/input";
import { AutoHeight } from "@/ui/swap";
import type { Node } from "./api";
import { labelProblem, labelsOf } from "./logic";
import * as ops from "./ops";

export function Labels({ n, all }: { n: Node; all: readonly Node[] }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const [text, setText] = useState("");
  const [error, setError] = useState("");
  // Those on their way out are gone at once, so that the next Backspace takes the next one.
  const [going, setGoing] = useState<readonly string[]>([]);
  const box = useRef<HTMLDivElement>(null);
  const labels = (n.labels ?? []).filter((l) => !going.includes(l));
  const run = (p: Promise<unknown>) => void p.then(() => setError(""), (e: unknown) => setError(errText(e)));
  const remove = (l: string) => {
    setGoing((g) => [...g, l]);
    run(ops.removeLabel(n, l).finally(() => setGoing((g) => g.filter((x) => x !== l)))); // it comes back when the server refuses
  };
  const removeChip = (l: string) => {
    passFocus(l, labels.filter((x) => x !== l), box.current, () => box.current?.querySelector("input"));
    remove(l);
  };
  const add = (typed: string) => {
    const l = typed.trim().toLowerCase();
    if (!l) return;
    const wrong = labels.includes(l) ? "It has this label already." : labelProblem(l);
    setError(wrong);
    if (wrong) return;
    setText("");
    run(ops.addLabel(n, l));
  };
  return (
    <Field label="Labels" htmlFor="k-node-labels" hint="Words of your own, such as ssd. What needs one runs only where it is." error={error}>
      <AutoHeight>
        <div ref={box} className="flex min-h-8 flex-wrap items-center gap-1.5">
          <AnimatePresence initial={false} mode="popLayout">
            {labels.map((l) => (
              <motion.span key={l} layout={reduce ? false : "position"} initial={{ opacity: 0, scale: reduce ? 1 : 0.8 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.8 }} transition={spring} className="max-w-full">
                <Chip l={l} onRemove={() => removeChip(l)} />
              </motion.span>
            ))}
          </AnimatePresence>
          <div className="min-w-32 flex-1">
            <AutocompleteInput
              id="k-node-labels"
              mono
              value={text}
              items={labelsOf(all).filter((l) => !labels.includes(l))}
              maxLength={40}
              placeholder="Add a label"
              aria-invalid={!!error || undefined}
              onPick={add}
              onChange={(v) => (setText(v), setError(""))}
              onKeyDown={(e) => {
                // A highlighted suggestion is picked by the list itself.
                if (e.key === "Enter" && !e.currentTarget.getAttribute("aria-activedescendant")) {
                  e.preventDefault();
                  add(text);
                }
                if (e.key === "Backspace" && !text && !e.repeat && labels.length) remove(labels.at(-1)!);
              }}
            />
          </div>
        </div>
      </AutoHeight>
    </Field>
  );
}

function Chip({ l, onRemove }: { l: string; onRemove(): void }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy", onSelect: () => void ops.copy(l, "the label") },
    { kind: "separator" },
    { kind: "item", label: "Remove", danger: true, onSelect: onRemove },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut for the button in it
    <span onContextMenu={menu} className="inline-flex h-7 max-w-full items-center rounded-full bg-tint/[0.07] pl-2.5 font-mono text-xs text-fg">
      <span className="min-w-0 truncate" title={l}>{l}</span>
      <button type="button" data-chip={l} aria-label={`Remove the label ${l}`} onClick={onRemove} className="grid size-7 shrink-0 place-items-center rounded-full text-fg-subtle outline-none transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-90 k-ring">
        <X size={12} />
      </button>
    </span>
  );
}
