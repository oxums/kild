// The query editor: a transparent textarea over a highlighted copy of the
// text (the overlay technique of CodeMirror-free editors such as
// react-simple-code-editor), so typing, selection, undo and IME stay native.
// Problems are underlined where the server says; autocomplete opens at the
// caret as you type (Ctrl+Space too). Enter runs, Shift+Enter breaks the line,
// Up on an empty-caret first line walks the history.
import { AnimatePresence, motion } from "motion/react";
import { useId, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import type { Diagnostic } from "./api";
import { applyCompletion, complete, contextAt, tokenClass, tokenize, type Completion, type CompletionContext } from "./lang";
import type { QlSchema } from "./api";

const MAX_ITEMS = 12;

export function QueryBar({
  value,
  onChange,
  onRun,
  diagnostics,
  schema,
  services,
  history,
  placeholder = "http rollup count by http_status_class | rate",
  autoFocus,
}: {
  value: string;
  onChange(v: string): void;
  onRun(v?: string): void;
  diagnostics: Diagnostic[];
  schema?: QlSchema;
  services?: string[];
  history?: string[];
  placeholder?: string;
  autoFocus?: boolean;
}) {
  const ta = useRef<HTMLTextAreaElement>(null);
  const caretMark = useRef<HTMLSpanElement>(null);
  const [caret, setCaret] = useState(value.length);
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(0);
  const listId = useId();
  const [hist, setHist] = useState(-1);
  const [pos, setPos] = useState({ left: 0, top: 0 });
  const spring = useSpring("snappy");

  const ctx: CompletionContext = useMemo(() => contextAt(value, caret), [value, caret]);
  const items: Completion[] = useMemo(() => (open ? complete(ctx, schema, { services }).slice(0, MAX_ITEMS) : []), [open, ctx, schema, services]);
  const shown = open && items.length > 0;

  // the popup follows the caret: measured from a marker in the highlight layer
  useLayoutEffect(() => {
    const m = caretMark.current;
    if (m) setPos({ left: m.offsetLeft, top: m.offsetTop + m.offsetHeight });
  }, [value, caret, shown]);

  const pick = (it: Completion) => {
    const { query, caret: c } = applyCompletion(value, ctx, it);
    onChange(query);
    setCaret(c);
    setActive(0);
    // keep suggesting where the next word obviously follows
    setOpen(it.insert.endsWith(" ") || it.insert.endsWith("(") || it.insert.endsWith("@"));
    requestAnimationFrame(() => {
      ta.current?.focus();
      ta.current?.setSelectionRange(c, c);
    });
  };

  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (shown) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        setActive((a) => (a + (e.key === "ArrowDown" ? 1 : items.length - 1)) % items.length);
        return;
      }
      if (e.key === "Tab" || (e.key === "Enter" && !e.shiftKey && !e.metaKey && !e.ctrlKey)) {
        e.preventDefault();
        pick(items[Math.min(active, items.length - 1)]!);
        return;
      }
      if (e.key === "Escape") {
        e.preventDefault();
        setOpen(false);
        return;
      }
    }
    if (e.key === " " && e.ctrlKey) {
      e.preventDefault();
      setOpen(true);
      return;
    }
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      setOpen(false);
      onRun();
      return;
    }
    const el = e.currentTarget;
    if (history?.length && (e.key === "ArrowUp" || e.key === "ArrowDown") && !value.slice(0, el.selectionStart).includes("\n") && el.selectionStart === el.selectionEnd) {
      const next = e.key === "ArrowUp" ? Math.min(hist + 1, history.length - 1) : hist - 1;
      if (e.key === "ArrowUp" && el.selectionStart !== 0 && hist < 0) return;
      e.preventDefault();
      setHist(next);
      const q = next < 0 ? "" : (history[next] ?? "");
      onChange(q);
      setCaret(q.length);
    }
  };

  const errs = diagnostics.filter((d) => d.end > d.start);
  return (
    <div className="relative min-w-0 flex-1">
      <div
        className={cn(
          "relative rounded-md bg-surface-2 font-mono text-[13px] leading-5 shadow-[0_0_0_1px_var(--color-line)]",
          "transition-[box-shadow,background-color] duration-[calc(140ms*var(--k-dur,1))] ease-out focus-within:bg-surface-3",
          "focus-within:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)]",
          diagnostics.some((d) => d.severity === "error") && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_60%,transparent)]",
        )}
      >
        <pre aria-hidden className="pointer-events-none m-0 min-h-9 px-3 py-2 break-words whitespace-pre-wrap">
          <Highlighted text={value} caret={caret} caretRef={caretMark} errors={errs} />
          {value === "" && <span className="text-fg-subtle">{placeholder}</span>}
          {"\n"}
        </pre>
        <textarea
          ref={ta}
          aria-label="Query"
          spellCheck={false}
          autoCapitalize="off"
          autoComplete="off"
          autoFocus={autoFocus}
          rows={1}
          value={value}
          onChange={(e) => {
            onChange(e.target.value);
            setCaret(e.target.selectionStart);
            setHist(-1);
            setActive(0);
            const typed = (e.nativeEvent as InputEvent).data;
            setOpen(typed != null && /[\w@|{(,.\s]/.test(typed) && !/\n/.test(typed));
          }}
          onSelect={(e) => setCaret(e.currentTarget.selectionStart)}
          onKeyDown={onKey}
          onBlur={() => setOpen(false)}
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a multi-line combobox: the suggestions popup
          role="combobox"
          aria-autocomplete="list"
          aria-expanded={shown}
          aria-controls={shown ? listId : undefined}
          aria-activedescendant={shown && items.length ? `${listId}-${active}` : undefined}
          className="absolute inset-0 resize-none overflow-hidden bg-transparent px-3 py-2 text-transparent caret-fg outline-none selection:bg-[color-mix(in_oklab,var(--color-accent)_30%,transparent)]"
        />
      </div>
      <AnimatePresence>
        {shown && (
          <motion.div
            id={listId}
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a combobox popup (WAI-ARIA APG): focus stays in the textarea, a <select> can't
            role="listbox"
            aria-label="Suggestions"
            initial={{ opacity: 0, scale: 0.96, y: -4 }}
            animate={{ opacity: 1, scale: 1, y: 0 }}
            exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.08 } }}
            transition={spring}
            style={{ left: Math.min(pos.left, 600), top: pos.top + 4, transformOrigin: "top left" }}
            className="absolute z-50 max-h-72 w-80 overflow-y-auto overscroll-contain rounded-md border border-line bg-overlay p-1 shadow-pop backdrop-blur-xl"
            onMouseDown={(e) => e.preventDefault()}
          >
            {items.map((it, i) => (
              // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/interactive-supports-focus -- keys reach it through the textarea (aria-activedescendant)
              <div
                key={it.label}
                id={`${listId}-${i}`}
                // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an option of the combobox popup above
                role="option"
                aria-selected={i === active}
                onMouseEnter={() => setActive(i)}
                onClick={() => pick(it)}
                className={cn("flex h-7 cursor-default items-center gap-3 rounded-sm px-2 text-xs select-none", i === active && "bg-tint/[0.08]")}
              >
                <span className="shrink-0 font-mono text-fg">{it.label}</span>
                {it.detail && <span className="min-w-0 flex-1 truncate text-right text-2xs text-fg-subtle">{it.detail}</span>}
              </div>
            ))}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** The query with token colours, wavy underlines under problems, and a zero-width caret marker. */
function Highlighted({ text, caret, caretRef, errors }: { text: string; caret: number; caretRef: React.Ref<HTMLSpanElement>; errors: Diagnostic[] }) {
  const toks = tokenize(text);
  const out: React.ReactNode[] = [];
  const under = (i: number) => errors.find((d) => i >= d.start && i < d.end);
  // split tokens at the caret and at problem edges so each piece has one style
  const cuts = new Set<number>([caret, ...errors.flatMap((d) => [d.start, d.end])]);
  toks.forEach((t, k) => {
    let s = t.start;
    const edges = [...cuts].filter((c) => c > t.start && c < t.end).sort((a, b) => a - b);
    for (const e of [...edges, t.end]) {
      if (s === caret) out.push(<span key={`c${k}-${s}`} ref={caretRef} />);
      const d = under(s);
      out.push(
        <span
          key={`${k}-${s}`}
          className={cn(
            tokenClass[t.kind],
            d && "underline decoration-wavy decoration-1 underline-offset-[3px]",
            d && (d.severity === "error" ? "decoration-[var(--color-danger)]" : "decoration-[var(--color-warning)]"),
          )}
        >
          {text.slice(s, e)}
        </span>,
      );
      s = e;
    }
  });
  if (caret >= text.length) out.push(<span key="caret-end" ref={caretRef} />);
  return <>{out}</>;
}
