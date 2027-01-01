// The query editor: a transparent textarea over a highlighted copy of the
// text (the overlay technique of CodeMirror-free editors such as
// react-simple-code-editor), so typing, selection, undo and IME stay native.
// Problems are underlined where the server says.
//
// Autocomplete (D166) opens at the caret as you type (Ctrl+Space too): fuzzy
// matches with the matched letters marked, what fits the place first (the
// source's fields in a filter, values of the field after an operator, the
// stages that fit what flows into a pipe), the rest of the first suggestion
// in grey after the caret, and the selected item's signature, description and
// example beside the list. Tab takes a suggestion; Enter takes one only after
// the arrows moved to it, else it runs the query (VS Code's "smart" accept),
// so a finished query never turns into a suggestion. In a form field, where
// nothing runs, Enter always takes it. A call lands with the
// caret between its parentheses; ( and { close themselves and ) } type through.
//
// The bar grows with the query up to ui.query.max_lines, then scrolls; the
// height springs. Enter runs, Shift+Enter breaks the line, Up on the first
// line walks the history. The spark button beside it (Ctrl/Cmd+I, and the
// context menu) asks the model for a query: QuerySpark.tsx.
import { useQuery } from "@tanstack/react-query";
import { Activity, Braces, ClipboardPaste, Clock, Copy, Database, Equal, Eraser, History, Lightbulb, ListTree, Play, Ruler, Sigma, Sparkles, Tag, Type, Undo2, Workflow, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { Fragment, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Kbd } from "@/ui/kbd";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { queryApi, type Diagnostic, type QlSchema, type QueryAnswer } from "./api";
import { addedRanges, applyCompletion, complete, contextAt, ghostOf, openQuote, READY, tokenClass, tokenize, type Completion, type CompletionContext, type CompletionKind } from "./lang";
import { qk } from "./queries";
import { SparkPrompt } from "./QuerySpark";

// The text's line height and vertical padding in px (leading-5, py-2): the height cap is counted in lines.
const LINE = 20;
const PAD = 16;
// The suggestion list and the details beside it, in px (w-72, w-56).
const LIST_W = 288;
const DOCS_W = 224;
// The gap between the caret's line box (padding included) and the popup, in px: clear of the focus ring.
const GAP = 6;

const KIND_ICON: Record<CompletionKind, LucideIcon> = {
  source: Database,
  field: Tag,
  op: Equal,
  value: Type,
  fn: Sigma,
  stage: Workflow,
  keyword: Braces,
  metric: Activity,
  unit: Ruler,
  duration: Clock,
  recent: History,
  example: Lightbulb,
};

const CLOSER: Record<string, string> = { "(": ")", "{": "}" };

export function QueryBar({
  value,
  onChange,
  onRun,
  canRun = true,
  diagnostics,
  schema,
  services,
  history,
  projectId,
  envId,
  viz,
  onWritten,
  describedBy,
  placeholder = "http rollup count by http_status_class | rate",
  autoFocus,
}: {
  value: string;
  onChange(v: string): void;
  onRun(v?: string): void;
  /** False in form fields: there is nothing to run, so Run leaves the menu. */
  canRun?: boolean;
  diagnostics: Diagnostic[];
  schema?: QlSchema;
  services?: string[];
  history?: string[];
  /** With a project the spark button shows, and values seen in its data are suggested. */
  projectId?: string;
  envId?: string;
  /** The view the query is drawn in: context for the spark button ("make it a heatmap"). */
  viz?: string;
  /** The spark button put a query into the bar: run it, switch the view. */
  onWritten?(a: QueryAnswer): void;
  /** The id of the text that says what is wrong. */
  describedBy?: string;
  placeholder?: string;
  autoFocus?: boolean;
}) {
  const root = useRef<HTMLDivElement>(null);
  const ta = useRef<HTMLTextAreaElement>(null);
  const pre = useRef<HTMLPreElement>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const caretMark = useRef<HTMLSpanElement>(null);
  const editing = useRef(false); // an edit of ours is going through the textarea
  const caretAfter = useRef<number | null>(null); // where an edit of ours leaves the caret, applied after the render
  const [caret, setCaret] = useState(value.length);
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(0);
  const [moved, setMoved] = useState(false); // the arrows chose the active item
  const listId = useId();
  const [hist, setHist] = useState(-1);
  const typed = useRef(""); // what was in the bar before Up: Down past the newest brings it back
  const [pos, setPos] = useState({ left: 0, bottom: LINE + PAD });
  const [box, setBox] = useState<{ h: number; w: number }>();
  const [spark, setSpark] = useState(false);
  // what the spark button last wrote: the query before it (Undo), the parts it added (tinted), and why
  const [written, setWritten] = useState<{ prev: string; query: string; added: [number, number][]; explanation: string; n: number }>();
  const [held, setHeld] = useState(false); // the pointer is on the note: it stays
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const maxLines = useSetting("ui.query.max_lines");
  const maxItems = useSetting("ui.query.suggestions_max");
  const ghostOn = useSetting("ui.query.ghost_text");
  const docsOn = useSetting("ui.query.suggestion_docs");
  const valuesMax = useSetting("ui.query.value_suggestions");
  const recentMax = useSetting("ui.query.recent_suggestions");
  const noteMs = useSetting("ui.query.ai_note_duration");

  const mounted = useRef(false); // autofocus on mount does not open the suggestions; a click or Tab into the bar does
  useEffect(() => {
    mounted.current = true;
  }, []);
  const suggest = () => {
    setActive(0);
    setMoved(false);
    setOpen(true);
  };

  const ctx: CompletionContext = useMemo(() => contextAt(value, caret), [value, caret]);

  // values of the field at the caret, seen in the last hour (labels without a fixed list: path, host…)
  const field = ctx.kind === "value" ? [...(schema?.sources ?? []), ...(schema?.ready ?? [])].find((s) => s.name === ctx.source)?.fields?.find((f) => f.name === ctx.field) : undefined;
  const seen = useQuery({
    queryKey: [...qk.values, projectId ?? "", envId ?? "", ctx.source ?? "", ctx.field ?? "", valuesMax],
    queryFn: async () => {
      const end = Date.now();
      const r = await queryApi.run(projectId!, { query: `${ctx.source}${READY[ctx.source ?? ""] === "updown" ? "" : " rollup count"} by ${ctx.field} | top ${valuesMax}`, environment: envId, start: end - 3_600_000, end, whole: true });
      return r.series
        .map((s) => ({ v: s.labels[ctx.field!] ?? "", n: s.points.at(-1)?.[1] ?? 0 }))
        .filter((x) => x.v !== "")
        .sort((a, b) => b.n - a.n)
        .map((x) => x.v);
    },
    enabled: open && !!projectId && valuesMax > 0 && !!field?.label && !field.values?.length && ctx.field !== "service",
    staleTime: 60_000,
    retry: false,
  });

  const items: Completion[] = useMemo(
    () => {
      if (!open) return [];
      const all = complete(ctx, schema, { services, history, recentMax, values: seen.data && ctx.field ? { [ctx.field]: seen.data } : undefined });
      // under headings each has its own limit, so that no group pushes the next one out
      const n: Record<string, number> = {};
      return ctx.prefix ? all.slice(0, maxItems) : all.filter((it) => (n[it.group ?? ""] = (n[it.group ?? ""] ?? 0) + 1) <= maxItems);
    },
    [open, ctx, schema, services, history, recentMax, seen.data, maxItems],
  );
  const shown = open && items.length > 0;
  const current = shown ? items[Math.min(active, items.length - 1)] : undefined;
  const ghost = ghostOn ? ghostOf(value, ctx, current) : "";
  const showDocs = docsOn && shown && (box?.w ?? 0) >= LIST_W + DOCS_W && items.some((it) => it.doc || it.signature);

  // the box is as tall as the text up to the cap; the popups follow the caret, measured from a marker in the highlight layer
  const measure = useCallback(() => {
    const p = pre.current;
    const sc = scroller.current;
    const m = caretMark.current;
    if (!p || !sc) return;
    const h = Math.min(p.offsetHeight, maxLines * LINE + PAD);
    const w = root.current?.clientWidth ?? 0;
    setBox((b) => (b && b.h === h && b.w === w ? b : { h, w }));
    if (!m) return;
    // the caret's whole line, from the marker's line (an inline box's own top sits inside the line)
    const top = PAD / 2 + Math.max(0, Math.round((m.offsetTop - PAD / 2) / LINE)) * LINE;
    const bottom = top + LINE;
    // keep the caret's line in view once the text is taller than the cap
    if (top - PAD / 2 < sc.scrollTop) sc.scrollTop = Math.max(0, top - PAD / 2);
    else if (bottom + PAD / 2 > sc.scrollTop + h) sc.scrollTop = bottom + PAD / 2 - h;
    // below the line and its padding, so the popup never covers the text or the box's edge
    const next = { left: m.offsetLeft, bottom: Math.min(bottom + PAD / 2 - sc.scrollTop, h) };
    setPos((q) => (q.left === next.left && q.bottom === next.bottom ? q : next));
  }, [maxLines]);
  useLayoutEffect(() => {
    const at = caretAfter.current;
    if (at == null) return;
    caretAfter.current = null;
    ta.current?.focus();
    ta.current?.setSelectionRange(at, at);
  });
  useLayoutEffect(measure); // after every render: the text, the caret or the popup changed (the setters skip equal values)
  useEffect(() => {
    if (typeof ResizeObserver === "undefined" || !pre.current) return;
    const ro = new ResizeObserver(measure); // the bar got wider or narrower: lines wrap differently
    ro.observe(pre.current);
    return () => ro.disconnect();
  }, [measure]);
  useEffect(() => {
    if (shown) document.getElementById(`${listId}-${active}`)?.scrollIntoView?.({ block: "nearest" });
  }, [shown, active, listId]);

  // the spark button's note leaves by itself, or as soon as the text is edited
  const noteOn = !!written && written.query === value;
  const noteN = written?.n;
  useEffect(() => {
    if (!noteOn || held) return;
    // a newer answer has its own timer: this one only takes its own note down
    const t = setTimeout(() => setWritten((w) => (w?.n === noteN ? undefined : w)), noteMs);
    return () => clearTimeout(t);
  }, [noteOn, held, noteMs, noteN]);

  /**
   * Replaces [from, to) with text through the browser's own editing command,
   * so Ctrl+Z walks back through suggestions and rewrites like through typing;
   * where the command is missing it sets the value.
   */
  const edit = (from: number, to: number, text: string, caretAt: number) => {
    const el = ta.current;
    let done = false;
    if (el && typeof document.execCommand === "function") {
      editing.current = true;
      el.focus();
      el.setSelectionRange(from, to);
      try {
        done = text === "" ? document.execCommand("delete") : document.execCommand("insertText", false, text);
      } catch {
        done = false;
      }
      editing.current = false;
    }
    if (!done) onChange(value.slice(0, from) + text + value.slice(to));
    setCaret(caretAt);
    setHist(-1);
    // now, and again once React has written the value (which moves the caret to the end): the next key must find it here
    el?.setSelectionRange(caretAt, caretAt);
    caretAfter.current = caretAt;
  };
  const replaceAll = (q: string) => edit(0, value.length, q, q.length);

  const pick = (it: Completion) => {
    const { query, caret: c } = applyCompletion(value, ctx, it);
    if (it.whole) replaceAll(query);
    else edit(ctx.from, ctx.to, query.slice(ctx.from, query.length - (value.length - ctx.to)), c);
    setActive(0);
    setMoved(false);
    // keep suggesting where the next word obviously follows
    setOpen(!it.whole && (/[ (@]$/.test(it.insert) || it.caret != null || (it.kind === "op" && !it.insert.endsWith("*"))));
  };

  const openSpark = () => {
    setOpen(false);
    setSpark(true);
  };
  const onAnswer = (a: QueryAnswer) => {
    setSpark(false);
    setOpen(false);
    setHeld(false);
    setWritten({ prev: value, query: a.query, added: addedRanges(value, a.query), explanation: a.explanation, n: (written?.n ?? 0) + 1 });
    replaceAll(a.query);
    onWritten?.(a);
  };
  const undoWritten = () => {
    if (!written) return;
    const prev = written.prev;
    setWritten(undefined);
    replaceAll(prev);
    onWritten?.({ query: prev, explanation: "" });
  };

  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.nativeEvent.isComposing) return;
    const el = e.currentTarget;
    const mod = e.metaKey || e.ctrlKey;
    const at = el.selectionStart;
    const collapsed = at === el.selectionEnd;
    if (mod && !e.shiftKey && e.key.toLowerCase() === "i" && projectId) {
      e.preventDefault();
      openSpark();
      return;
    }
    if (mod && !e.shiftKey && e.key.toLowerCase() === "z" && noteOn) {
      e.preventDefault();
      undoWritten();
      return;
    }
    if (shown) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        setActive((a) => (a + (e.key === "ArrowDown" ? 1 : items.length - 1)) % items.length);
        setMoved(true);
        return;
      }
      // Enter takes a suggestion only after the arrows chose it; where nothing can run (a form field) it always does
      if ((e.key === "Tab" && !e.shiftKey) || (e.key === "Enter" && (moved || !canRun) && !e.shiftKey && !mod)) {
        e.preventDefault();
        pick(current!);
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
      setActive(0);
      setMoved(false);
      setOpen(true);
      return;
    }
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      setOpen(false);
      setWritten(undefined); // the change is accepted: the note and its Undo go
      onRun();
      return;
    }
    if (collapsed && !mod && !e.altKey) {
      // brackets and quotes: ) } and " type through the one already there, ( and { bring their closer, Backspace takes an empty pair
      if ((e.key === ")" || e.key === "}" || (e.key === '"' && openQuote(value.slice(0, at)))) && value[at] === e.key) {
        e.preventDefault();
        el.setSelectionRange(at + 1, at + 1);
        setCaret(at + 1);
        return;
      }
      if (CLOSER[e.key] && /^(?:[\s)}|,]|$)/.test(value.slice(at, at + 1))) {
        e.preventDefault();
        edit(at, at, e.key + CLOSER[e.key], at + 1);
        setActive(0);
        setMoved(false);
        setOpen(true);
        return;
      }
      if (e.key === "Backspace" && at > 0 && CLOSER[value[at - 1]!] === value[at]) {
        e.preventDefault();
        edit(at - 1, at + 1, "", at - 1);
        setOpen(false);
        return;
      }
    }
    if (history?.length && (e.key === "ArrowUp" || e.key === "ArrowDown") && !value.slice(0, at).includes("\n") && collapsed) {
      const next = e.key === "ArrowUp" ? Math.min(hist + 1, history.length - 1) : hist - 1;
      if (e.key === "ArrowUp" && at !== 0 && hist < 0) return;
      if (e.key === "ArrowDown" && hist < 0) return;
      e.preventDefault();
      if (hist < 0) typed.current = value;
      setHist(next);
      const q = next < 0 ? typed.current : (history[next] ?? "");
      onChange(q);
      setCaret(q.length);
    }
  };

  const load = (q: string) => {
    replaceAll(q);
    setOpen(false);
    if (canRun) onRun(q);
  };
  const menu = (): MenuEntry[] => [
    ...(canRun ? [{ kind: "item" as const, label: "Run", icon: Play, shortcut: ["enter"], disabled: value.trim() ? (false as const) : "Type a query first", onSelect: () => onRun() }] : []),
    ...(projectId ? [{ kind: "item" as const, label: "Write with AI…", icon: Sparkles, shortcut: ["mod", "i"], onSelect: openSpark }] : []),
    {
      kind: "item",
      label: "Suggest",
      icon: ListTree,
      shortcut: ["ctrl", "space"],
      onSelect: () => {
        ta.current?.focus();
        setActive(0);
        setMoved(false);
        setOpen(true);
      },
    },
    ...(noteOn ? [{ kind: "item" as const, label: "Undo the AI change", icon: Undo2, shortcut: ["mod", "z"], onSelect: undoWritten }] : []),
    { kind: "separator" },
    { kind: "item", label: "Copy query", icon: Copy, disabled: value ? false : "The bar is empty", onSelect: () => void copy(value, "the query") },
    {
      kind: "item",
      label: "Paste",
      icon: ClipboardPaste,
      disabled: "readText" in navigator.clipboard ? false : "On a page without https the browser does not let Kild read the clipboard: press Ctrl+V or ⌘V in the bar",
      onSelect: () =>
        void navigator.clipboard.readText().then(
          (t) => {
            const el = ta.current;
            const [from, to] = el && document.activeElement === el ? [el.selectionStart, el.selectionEnd] : [value.length, value.length];
            edit(from, to, t, from + t.length);
          },
          () => toast({ tone: "danger", title: "The clipboard could not be read", description: "The browser did not let Kild read the clipboard (it asks for permission, and this page was not given it). Click into the query bar and press Ctrl+V or ⌘V instead." }),
        ),
    },
    { kind: "item", label: "Clear", icon: Eraser, disabled: value ? false : "The bar is empty", onSelect: () => replaceAll("") },
    { kind: "separator" },
    { kind: "submenu", label: "Recent queries", icon: History, disabled: history?.length ? false : "No query has run from this browser yet", items: (history ?? []).slice(0, 12).map((q) => ({ kind: "item" as const, label: q.length > 64 ? `${q.slice(0, 62)}…` : q, onSelect: () => load(q) })) },
    { kind: "submenu", label: "Examples", icon: Lightbulb, disabled: schema?.examples?.length ? false : "The language's examples have not loaded yet", items: (schema?.examples ?? []).map((x) => ({ kind: "item" as const, label: x.title, onSelect: () => load(x.query) })) },
  ];

  const errs = diagnostics.filter((d) => d.end > d.start);
  const wrong = diagnostics.some((d) => d.severity === "error");
  const popW = LIST_W + (showDocs ? DOCS_W : 0);
  const boxH = box?.h ?? LINE + PAD;
  return (
    <div ref={root} className="relative flex min-w-0 flex-1 items-start gap-1.5">
      <motion.div
        initial={false}
        animate={box ? { height: box.h } : undefined}
        transition={spring}
        onContextMenu={(e) => openContextMenu(e, menu)}
        className={cn(
          "relative min-w-0 flex-1 overflow-hidden rounded-md bg-surface-2 font-mono text-[13px] leading-5 shadow-[0_0_0_1px_var(--color-line)]",
          "transition-[box-shadow,background-color] duration-[calc(140ms*var(--k-dur,1))] ease-out focus-within:bg-surface-3",
          "focus-within:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)]",
          wrong && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_60%,transparent)]",
        )}
      >
        <div ref={scroller} className="h-full overflow-x-hidden overflow-y-auto overscroll-contain [scrollbar-width:thin]">
          <div className="relative">
            <pre ref={pre} aria-hidden className="pointer-events-none m-0 min-h-9 px-3 py-2 break-words whitespace-pre-wrap">
              {/* a rewrite by the spark button fades in as a whole; typing never remounts it */}
              <motion.span key={written?.n ?? 0} initial={written && !reduce ? { opacity: 0, filter: "blur(3px)" } : false} animate={{ opacity: 1, filter: "blur(0px)" }} transition={spring}>
                <Highlighted text={value} caret={caret} caretRef={caretMark} errors={errs} added={noteOn ? written.added : NONE} ghost={ghost} />
              </motion.span>
              {value === "" && <span className="text-fg-subtle">{placeholder}</span>}
              {"\n"}
            </pre>
            <textarea
              ref={ta}
              aria-label="Query"
              aria-invalid={wrong || undefined}
              aria-describedby={describedBy}
              spellCheck={false}
              autoCapitalize="off"
              autoComplete="off"
              autoFocus={autoFocus}
              rows={1}
              value={value}
              onChange={(e) => {
                onChange(e.target.value);
                if (editing.current) return;
                const at = e.target.selectionStart;
                setCaret(at);
                setHist(-1);
                setActive(0);
                setMoved(false);
                const ev = e.nativeEvent as InputEvent;
                // typing opens it; deleting keeps it open while the caret is still in a word, and an emptied bar shows the starters
                if (ev.inputType?.startsWith("delete")) setOpen((o) => e.target.value === "" || (o && /[\w@.]$/.test(e.target.value.slice(0, at))));
                else setOpen(ev.data != null && /[\w@|{(,.\s=:<>!~]/.test(ev.data) && !/\n/.test(ev.data));
              }}
              onSelect={(e) => setCaret(e.currentTarget.selectionStart)}
              onKeyDown={onKey}
              onBlur={() => setOpen(false)}
              // an empty bar suggests at once: recent queries, sources and examples, narrowed as letters are typed
              onFocus={(e) => mounted.current && e.currentTarget.value === "" && suggest()}
              onClick={(e) => e.currentTarget.value === "" && !open && suggest()}
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a multi-line combobox: the suggestions popup
              role="combobox"
              aria-autocomplete="both"
              aria-expanded={shown}
              aria-controls={shown ? listId : undefined}
              aria-activedescendant={shown && items.length ? `${listId}-${active}` : undefined}
              className="absolute inset-0 resize-none overflow-hidden bg-transparent px-3 py-2 text-transparent caret-fg outline-none selection:bg-[color-mix(in_oklab,var(--color-accent)_30%,transparent)]"
            />
          </div>
        </div>
      </motion.div>
      {projectId && (
        <IconButton
          data-spark-button
          label="Write with AI"
          shortcut={["mod", "i"]}
          size="icon-sm"
          icon={Sparkles}
          aria-expanded={spark}
          aria-haspopup="dialog"
          onClick={() => (spark ? setSpark(false) : openSpark())}
          className="mt-1 [&_svg]:transition-transform [&_svg]:duration-[calc(220ms*var(--k-dur,1))] [&_svg]:ease-out hover:[&_svg]:scale-110 hover:[&_svg]:rotate-12 aria-expanded:text-[var(--color-accent)]"
        />
      )}
      <AnimatePresence>
        {spark && projectId && (
          <SparkPrompt
            key="spark"
            projectId={projectId}
            envId={envId}
            query={value}
            viz={viz}
            onDone={onAnswer}
            onClose={() => {
              setSpark(false);
              ta.current?.focus();
            }}
          />
        )}
        {noteOn && !spark && !shown && (
          <motion.output
            key={`note-${written.n}`}
            initial={{ opacity: 0, scale: 0.96, y: -4 }}
            animate={{ opacity: 1, scale: 1, y: 0 }}
            exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
            transition={spring}
            style={{ transformOrigin: "top left", top: boxH + 4 }}
            onPointerEnter={() => setHeld(true)}
            onPointerLeave={() => setHeld(false)}
            className="absolute left-0 z-40 flex max-w-full items-center gap-1.5 rounded-md border border-line bg-overlay py-1 pr-1 pl-2 text-xs shadow-pop backdrop-blur-xl"
          >
            <Sparkles size={13} className="shrink-0 text-[var(--color-accent)]" aria-hidden />
            <span className="min-w-0 truncate text-fg" title={written.explanation}>
              {written.explanation || "Query written"}
            </span>
            <button
              type="button"
              onClick={undoWritten}
              className="flex h-6 shrink-0 cursor-pointer items-center gap-1 rounded-xs px-1.5 text-fg-muted transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.96]"
            >
              Undo <Kbd keys={["mod", "z"]} />
            </button>
            <IconButton label="Dismiss" size="icon-sm" icon={X} onClick={() => setWritten(undefined)} className="size-6" />
          </motion.output>
        )}
        {shown && (
          <motion.div
            key="suggest"
            initial={{ opacity: 0, scale: 0.96, y: -4 }}
            animate={{ opacity: 1, scale: 1, y: 0 }}
            exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.08 } }}
            transition={spring}
            style={{ left: Math.max(0, Math.min(pos.left, (box?.w ?? popW) - popW)), top: pos.bottom + GAP, transformOrigin: "top left", width: popW }}
            className="absolute z-50 flex overflow-hidden rounded-md border border-line bg-overlay shadow-pop backdrop-blur-xl"
            onMouseDown={(e) => e.preventDefault()}
          >
            <div className="flex min-w-0 flex-col" style={{ width: LIST_W }}>
              <div
                id={listId}
                // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a combobox popup (WAI-ARIA APG): focus stays in the textarea, a <select> can't
                role="listbox"
                aria-label="Suggestions"
                className="max-h-56 overflow-y-auto overscroll-contain p-1"
              >
                {items.map((it, i) => {
                  const Icon = KIND_ICON[it.kind];
                  const head = !ctx.prefix && it.group && it.group !== items[i - 1]?.group;
                  return (
                    <Fragment key={`${it.kind}:${it.label}`}>
                    {head && (
                      <div role="presentation" className="px-1.5 pt-1.5 pb-0.5 text-2xs font-medium text-fg-subtle first:pt-0.5">
                        {it.group}
                      </div>
                    )}
                    {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/interactive-supports-focus -- keys reach it through the textarea (aria-activedescendant) */}
                    <div
                      id={`${listId}-${i}`}
                      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an option of the combobox popup above
                      role="option"
                      aria-selected={i === active}
                      onMouseEnter={() => setActive(i)}
                      onClick={() => pick(it)}
                      className={cn("flex h-6 cursor-default items-center gap-1.5 rounded-sm px-1.5 text-xs select-none", i === active && "bg-tint/[0.08]")}
                    >
                      <Icon size={12} className={cn("shrink-0", i === active ? "text-fg-muted" : "text-fg-subtle")} aria-hidden />
                      <span className={cn("truncate font-mono text-fg", it.whole ? "min-w-0 flex-1" : "shrink-0")}>
                        <Marked text={it.label} match={it.match} />
                      </span>
                      {it.detail && <span className={cn("truncate text-right text-2xs text-fg-subtle", it.whole ? "max-w-[40%] shrink-0" : "min-w-0 flex-1")}>{it.detail}</span>}
                    </div>
                    </Fragment>
                  );
                })}
              </div>
              <p aria-hidden className="flex h-5.5 shrink-0 items-center gap-1 border-t border-line px-1.5 text-2xs text-fg-subtle">
                <Kbd keys={["tab"]} /> take
                <Kbd keys={["enter"]} className="ml-1" /> {moved || !canRun ? "take" : "run"}
                <span className="flex-1" />
                <Kbd keys={["esc"]} /> close
              </p>
            </div>
            {showDocs && (
              <div className="flex max-h-[15.5rem] flex-col gap-1 overflow-y-auto border-l border-line p-2 text-xs" style={{ width: DOCS_W }}>
                {current?.signature && <p className="font-mono text-[11.5px] break-words text-fg">{current.signature}</p>}
                {current?.doc && <p className="text-pretty text-fg-muted">{current.doc}</p>}
                {current?.example && (
                  <pre className="m-0 rounded-sm bg-bg/40 px-1.5 py-1 font-mono text-2xs break-words whitespace-pre-wrap">
                    <Colored text={current.example} />
                  </pre>
                )}
              </div>
            )}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

const NONE: [number, number][] = [];

/** A label with the letters that matched what was typed marked. */
function Marked({ text, match }: { text: string; match?: number[] }) {
  if (!match?.length) return <>{text}</>;
  const on = new Set(match);
  const out: React.ReactNode[] = [];
  for (let i = 0; i < text.length; ) {
    const hit = on.has(i);
    let j = i + 1;
    while (j < text.length && on.has(j) === hit) j++;
    out.push(
      hit ? (
        <span key={i} className="font-semibold text-[var(--color-accent)]">
          {text.slice(i, j)}
        </span>
      ) : (
        text.slice(i, j)
      ),
    );
    i = j;
  }
  return <>{out}</>;
}

/** A query in its token colours. */
function Colored({ text }: { text: string }) {
  return (
    <>
      {tokenize(text).map((t) => (
        <span key={t.start} className={tokenClass[t.kind]}>
          {t.text}
        </span>
      ))}
    </>
  );
}

/**
 * The query with token colours, wavy underlines under problems, a tint on what
 * the spark button added, and a zero-width caret marker with the rest of the
 * first suggestion hanging off it (out of the flow, so nothing wraps or moves).
 */
function Highlighted({ text, caret, caretRef, errors, added, ghost }: { text: string; caret: number; caretRef: React.Ref<HTMLSpanElement>; errors: Diagnostic[]; added: [number, number][]; ghost: string }) {
  const toks = tokenize(text);
  const out: React.ReactNode[] = [];
  const under = (i: number) => errors.find((d) => i >= d.start && i < d.end);
  const isAdded = (i: number) => added.some(([s, e]) => i >= s && i < e);
  const mark = (key: string) => (
    <span key={key} ref={caretRef}>
      {ghost && (
        <span className="absolute whitespace-pre text-fg-subtle opacity-70">
          {ghost}
          <span className="ml-1.5 rounded-[4px] bg-tint/[0.06] px-1 font-sans text-[10px]">Tab</span>
        </span>
      )}
    </span>
  );
  // split tokens at the caret and at problem and tint edges so each piece has one style
  const cuts = new Set<number>([caret, ...errors.flatMap((d) => [d.start, d.end]), ...added.flat()]);
  toks.forEach((t, k) => {
    let s = t.start;
    const edges = [...cuts].filter((c) => c > t.start && c < t.end).sort((a, b) => a - b);
    for (const e of [...edges, t.end]) {
      if (s === caret) out.push(mark(`c${k}-${s}`));
      const d = under(s);
      out.push(
        <span
          key={`${k}-${s}`}
          className={cn(
            tokenClass[t.kind],
            d && "underline decoration-wavy decoration-1 underline-offset-[3px]",
            d && (d.severity === "error" ? "decoration-[var(--color-danger)]" : "decoration-[var(--color-warning)]"),
            isAdded(s) && "rounded-[3px] bg-[color-mix(in_oklab,var(--color-live)_20%,transparent)]",
          )}
        >
          {text.slice(s, e)}
        </span>,
      );
      s = e;
    }
  });
  if (caret >= text.length) out.push(mark("caret-end"));
  return <>{out}</>;
}
