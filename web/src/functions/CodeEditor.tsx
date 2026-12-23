// The function code editor: CodeMirror 6 (D-entry "Function editor": about a
// quarter of Monaco's size, lazy-loaded, mobile-friendly; see docs/01-decisions.md).
// One EditorState per file is kept while the panel is open, so each file keeps
// its own undo history, selection and scroll. Colours come from theme tokens.
import { autocompletion, closeBrackets, closeBracketsKeymap, completionKeymap } from "@codemirror/autocomplete";
import { defaultKeymap, history, historyKeymap, indentWithTab } from "@codemirror/commands";
import { javascript } from "@codemirror/lang-javascript";
import { json } from "@codemirror/lang-json";
import { python } from "@codemirror/lang-python";
import { bracketMatching, foldGutter, HighlightStyle, indentOnInput, indentUnit, StreamLanguage, syntaxHighlighting } from "@codemirror/language";
import { clike, csharp, java } from "@codemirror/legacy-modes/mode/clike";
import { go } from "@codemirror/legacy-modes/mode/go";
import { ruby } from "@codemirror/legacy-modes/mode/ruby";
import { rust } from "@codemirror/legacy-modes/mode/rust";
import { nextDiagnostic, previousDiagnostic } from "@codemirror/lint";
import { highlightSelectionMatches, searchKeymap } from "@codemirror/search";
import { EditorState, type Extension, type TransactionSpec } from "@codemirror/state";
import { drawSelection, EditorView, highlightActiveLine, highlightActiveLineGutter, keymap, lineNumbers, placeholder as ph } from "@codemirror/view";
import { tags as t } from "@lezer/highlight";
import { useEffect, useRef, type CSSProperties } from "react";
import { useSetting } from "@/settings/store";
import type { Diagnostic } from "./compile-stream";
import { langOf } from "./logic";
import { changeBetween, lf, placeIn, sentField, showMarks, startSince, type CompileMarks } from "./marks";

/** An underline in the text's own size; --k-lint is lower while the code is newer than the marks. */
const squiggle = (color: string) => ({ backgroundImage: "none", paddingBottom: "0", textDecoration: `underline wavy color-mix(in oklab, ${color} var(--k-lint, 100%), transparent)`, textUnderlineOffset: "3px", textDecorationSkipInk: "none", transition: "text-decoration-color 160ms ease" });

const theme = EditorView.theme({
  "&": { height: "100%", backgroundColor: "transparent", color: "var(--color-fg)" },
  "&.cm-focused": { outline: "none" },
  ".cm-scroller": { fontFamily: "var(--font-mono)", lineHeight: "1.55" },
  ".cm-content": { caretColor: "var(--color-accent)", padding: "8px 0" },
  ".cm-cursor": { borderLeftColor: "var(--color-accent)", borderLeftWidth: "2px" },
  // Opaque (the card's surface): the gutter stays put while code scrolls sideways under it.
  ".cm-gutters": { backgroundColor: "var(--color-surface)", color: "var(--color-fg-faint)", border: "none" },
  ".cm-activeLineGutter": { backgroundColor: "transparent", color: "var(--color-fg-muted)" },
  ".cm-activeLine": { backgroundColor: "color-mix(in oklab, var(--color-tint) 4%, transparent)" },
  "&.cm-focused .cm-selectionBackground, .cm-selectionBackground, ::selection": { backgroundColor: "color-mix(in oklab, var(--color-accent) 24%, transparent) !important" },
  ".cm-selectionMatch": { backgroundColor: "color-mix(in oklab, var(--color-accent) 12%, transparent)" },
  ".cm-matchingBracket": { backgroundColor: "color-mix(in oklab, var(--color-accent) 18%, transparent)", outline: "none" },
  ".cm-tooltip": { backgroundColor: "var(--color-overlay)", border: "none", borderRadius: "8px", boxShadow: "0 0 0 1px var(--color-line), 0 8px 24px var(--color-shadow)" },
  ".cm-tooltip-autocomplete > ul > li[aria-selected]": { backgroundColor: "var(--color-surface-3)", color: "var(--color-fg)" },
  ".cm-panels": { backgroundColor: "var(--color-surface)", color: "var(--color-fg)" },
  ".cm-panels.cm-panels-bottom": { borderTop: "1px solid var(--color-line)" },
  // CodeMirror's own find and go to line panels, in the form widgets' look.
  ".cm-panel.cm-search, .cm-panel.cm-goto-line": { padding: "8px 32px 4px 10px", fontFamily: "var(--font-sans)", fontSize: "12px" },
  ".cm-panel.cm-search input, .cm-panel.cm-search button, .cm-panel.cm-search label": { margin: "0 6px 6px 0" },
  ".cm-panel.cm-search label": { display: "inline-flex", alignItems: "center", gap: "4px", fontSize: "12px", color: "var(--color-fg-muted)" },
  ".cm-panel.cm-search input[type=checkbox]": { margin: "0", accentColor: "var(--color-accent)" },
  ".cm-panel .cm-textfield": { width: "11rem", height: "28px", padding: "0 8px", border: "none", borderRadius: "8px", fontSize: "12px", backgroundColor: "var(--color-surface-2)", color: "var(--color-fg)" },
  ".cm-panel .cm-textfield::placeholder": { color: "var(--color-fg-faint)" },
  ".cm-panel .cm-button": { height: "28px", padding: "0 10px", border: "none", borderRadius: "8px", fontSize: "12px", backgroundImage: "none", backgroundColor: "var(--color-surface-2)", color: "var(--color-fg)", transition: "background-color 120ms ease, scale 120ms ease" },
  ".cm-panel .cm-button:hover": { backgroundColor: "var(--color-surface-3)" },
  ".cm-panel .cm-button:active": { backgroundImage: "none", scale: "0.97" },
  ".cm-panel :is(.cm-textfield, .cm-button, button[name=close]):focus-visible": { outline: "2px solid var(--color-accent)", outlineOffset: "-1px" },
  ".cm-panel.cm-goto-line": { paddingBottom: "8px" },
  ".cm-panel.cm-goto-line label": { fontSize: "12px", color: "var(--color-fg-muted)" },
  ".cm-panel.cm-goto-line .cm-textfield, .cm-panel.cm-goto-line .cm-button": { marginLeft: "6px" },
  ".cm-panel.cm-search [name=close], .cm-panel.cm-goto-line .cm-dialog-close": { top: "8px", right: "8px", width: "24px", height: "24px", margin: "0", borderRadius: "6px", fontSize: "16px", color: "var(--color-fg-muted)" },
  ".cm-searchMatch": { backgroundColor: "color-mix(in oklab, var(--color-warning) 26%, transparent)" },
  ".cm-searchMatch-selected": { backgroundColor: "color-mix(in oklab, var(--color-warning) 52%, transparent)" },
  ".cm-placeholder": { color: "var(--color-fg-faint)" },
  ".cm-lintRange-error": squiggle("var(--color-danger)"),
  ".cm-lintRange-warning": squiggle("var(--color-warning)"),
  ".cm-lintRange-active": { backgroundColor: "color-mix(in oklab, var(--color-tint) 8%, transparent)" },
  ".cm-lintPoint-error:after": { borderBottomColor: "var(--color-danger)" },
  ".cm-lintPoint-warning:after": { borderBottomColor: "var(--color-warning)" },
  ".cm-tooltip-lint": { maxWidth: "min(32rem, 90vw)", padding: "4px 0" },
  ".cm-diagnostic": { border: "none", padding: "4px 10px", fontFamily: "var(--font-sans)", fontSize: "12px", lineHeight: "1.45", color: "var(--color-fg)", whiteSpace: "pre-wrap", overflowWrap: "anywhere" },
  ".cm-diagnosticSource": { fontSize: "11px", opacity: "1", color: "var(--color-fg-subtle)" },
  ".k-lint-hint": { display: "block", marginTop: "2px", color: "var(--color-fg-muted)" },
});

// Text colours of every theme and palette (theme/contrast.test.ts); the note colours are backgrounds, too close to the editor's own.
export const highlight = HighlightStyle.define([
  { tag: [t.keyword, t.controlKeyword, t.moduleKeyword, t.operatorKeyword], color: "var(--color-term-pink)" },
  { tag: [t.string, t.special(t.string), t.regexp], color: "var(--color-live)" },
  { tag: [t.number, t.bool, t.null, t.atom], color: "var(--color-warning)" },
  { tag: [t.comment, t.lineComment, t.blockComment], color: "var(--color-fg-subtle)", fontStyle: "italic" },
  { tag: [t.function(t.variableName), t.function(t.propertyName)], color: "var(--color-accent)" },
  { tag: [t.typeName, t.className, t.namespace], color: "var(--color-term-cyan)" },
  { tag: [t.propertyName, t.attributeName], color: "var(--color-fg)" },
  { tag: [t.definition(t.variableName)], color: "var(--color-fg)" },
  { tag: [t.punctuation, t.bracket, t.operator], color: "var(--color-fg-muted)" },
  { tag: t.invalid, color: "var(--color-danger)" },
]);

/** CodeMirror's own words, written like the rest of the app's. */
const phrases = EditorState.phrases.of({ next: "Next", previous: "Previous", all: "Select all", replace: "Replace", "replace all": "Replace all", "match case": "Match case", regexp: "Regular expression", "by word": "Whole words", go: "Go" });

const words = (s: string) => Object.fromEntries(s.split(" ").map((w) => [w, true]));
// The full PHP mode brings HTML and CSS with it; a function is code only.
const php = clike({
  name: "php",
  keywords: words(
    "abstract and as break case catch class clone const continue declare default do echo else elseif enum extends final finally fn for foreach function global if implements include include_once instanceof insteadof interface isset match namespace new or print private protected public readonly require require_once return static switch throw trait try unset use while xor yield",
  ),
  blockKeywords: words("catch class do else elseif enum finally for foreach function if interface match switch trait try while"),
  types: words("array bool callable float int iterable mixed never object self string void"),
  atoms: words("true false null TRUE FALSE NULL"),
  hooks: {
    "#": (stream: { peek(): string | null; skipToEnd(): void }) => {
      if (stream.peek() === "[") return "meta"; // an attribute
      stream.skipToEnd();
      return "comment";
    },
  },
});

export function langExt(path: string): Extension {
  switch (langOf(path)) {
    case "ts":
      return javascript({ typescript: true });
    case "js":
      return javascript();
    case "py":
      return python();
    case "json":
      return json();
    case "go":
      return StreamLanguage.define(go);
    case "rs":
      return StreamLanguage.define(rust);
    case "php":
      return StreamLanguage.define(php);
    case "rb":
      return StreamLanguage.define(ruby);
    case "java":
      return StreamLanguage.define(java);
    case "cs":
      return StreamLanguage.define(csharp);
    default:
      return [];
  }
}

export interface CodeEditorProps {
  /** The file being edited: switching it swaps in that file's own state. */
  path: string;
  value: string;
  onChange(value: string): void;
  onSave(): void;
  readOnly?: boolean;
  className?: string;
  /** Compiled code (D363): the problems to underline. */
  compile?: CompileMarks;
  /** The code is newer than those problems, or is being compiled: they step back. */
  dimmed?: boolean;
  /** Goes to a problem in this file; a new n goes there again. */
  jump?: { to: Diagnostic; n: number };
}

export default function CodeEditor({ path, value, onChange, onSave, readOnly, className, compile, dimmed, jump }: CodeEditorProps) {
  const host = useRef<HTMLDivElement>(null);
  const view = useRef<EditorView | null>(null);
  const states = useRef(new Map<string, EditorState>());
  const cb = useRef({ onChange, onSave });
  useEffect(() => {
    cb.current = { onChange, onSave };
  });
  const fontSize = useSetting("ui.functions.editor.font_size");
  const tabSize = useSetting("ui.functions.editor.tab_size");
  const wrap = useSetting("ui.functions.editor.wrap");

  const make = (p: string, doc: string) => {
    const lang = langOf(p);
    const indent = lang === "py" || lang === "rs" || lang === "go" ? 4 : tabSize; // what PEP 8, rustfmt and gofmt write
    const state = EditorState.create({
      doc,
      extensions: [
        // A file of Windows line breaks keeps them.
        doc.includes("\r\n") && !/(^|[^\r])\n/.test(doc) ? EditorState.lineSeparator.of("\r\n") : [],
        sentField,
        lineNumbers(),
        highlightActiveLineGutter(),
        foldGutter(),
        history(),
        drawSelection(),
        indentOnInput(),
        bracketMatching(),
        closeBrackets(),
        autocompletion(),
        highlightActiveLine(),
        highlightSelectionMatches(),
        phrases,
        EditorState.tabSize.of(indent),
        indentUnit.of(lang === "go" ? "\t" : " ".repeat(indent)),
        EditorState.readOnly.of(!!readOnly),
        wrap ? EditorView.lineWrapping : [],
        ph("Write your function here…"),
        keymap.of([
          { key: "Mod-s", preventDefault: true, run: () => (cb.current.onSave(), true) },
          ...closeBracketsKeymap,
          ...defaultKeymap,
          ...searchKeymap,
          ...historyKeymap,
          ...completionKeymap,
          { key: "F8", run: nextDiagnostic, shift: previousDiagnostic },
          indentWithTab,
        ]),
        langExt(p),
        theme,
        syntaxHighlighting(highlight),
        EditorView.updateListener.of((u) => {
          if (u.docChanged) cb.current.onChange(u.state.sliceDoc());
        }),
      ],
    });
    if (!compile) return state;
    const since = state.update(startSince(state, p, compile)).state;
    return since.update(showMarks(since, p, compile)).state;
  };

  // Settings change the extensions: start over (the text is kept, the undo history is not).
  useEffect(() => {
    if (!host.current) return;
    states.current.clear();
    // oxlint-disable-next-line react/exhaustive-effect-dependencies -- path and value are synced by the effect below
    const v = new EditorView({ state: make(path, value), parent: host.current });
    view.current = v;
    return () => {
      v.destroy();
      view.current = null;
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- path and value are synced by the effect below
  }, [tabSize, wrap, readOnly]);

  // Another file: park the current state, bring back (or make) that file's own.
  const shown = useRef(path);
  useEffect(() => {
    const v = view.current;
    if (!v) return;
    if (shown.current !== path) {
      states.current.set(shown.current, v.state);
      const kept = states.current.get(path);
      v.setState(kept && kept.doc.toString() === lf(value) ? kept : make(path, value));
      shown.current = path;
      return;
    }
    // The text changed from outside (a reload, a discard): replace it, keeping the cursor in range.
    const cur = v.state.doc.toString();
    if (cur === lf(value)) return;
    const changes = changeBetween(cur, value); // only what differs, so marks and folds elsewhere stay
    v.dispatch({ changes, selection: { anchor: Math.min(v.state.selection.main.head, changes.newLength) } });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- make reads settings that the effect above handles
  }, [path, value]);

  // A compile starts, or its result is here: every file's own state takes part, also the ones not shown.
  const everyState = (f: (s: EditorState, p: string) => TransactionSpec) => {
    const v = view.current;
    if (!v) return;
    for (const [p, s] of states.current) if (p !== shown.current) states.current.set(p, s.update(f(s, p)).state);
    v.dispatch(f(v.state, shown.current));
  };
  useEffect(() => {
    if (compile) everyState((s, p) => startSince(s, p, compile));
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per compile
  }, [compile?.seq]);
  useEffect(() => {
    if (compile) everyState((s, p) => showMarks(s, p, compile));
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per result
  }, [compile?.shown]);

  useEffect(() => {
    const v = view.current;
    if (!v || !jump) return;
    const at = placeIn(v.state, jump.to);
    v.dispatch({ selection: { anchor: at }, effects: EditorView.scrollIntoView(at, { y: "center" }) });
    v.focus();
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per jump, also when the editor opens for it
  }, [jump?.n]);

  return <div ref={host} className={className} style={{ fontSize, "--k-lint": dimmed ? "35%" : "100%" } as CSSProperties} />;
}
