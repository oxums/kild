// Compile errors as underlines in CodeMirror (D363). A compile takes a while,
// and typing goes on: the editor keeps what changed since the text was sent, so
// each place the compiler names is moved to where that code is now. After that
// @codemirror/lint moves the marks itself (its set maps through every change).
// https://codemirror.net/docs/ref/#state.ChangeDesc.mapPos
// https://codemirror.net/docs/ref/#lint.setDiagnostics
import { forEachDiagnostic, setDiagnostics, type Diagnostic as LintDiagnostic } from "@codemirror/lint";
import { ChangeSet, StateEffect, StateField, Text, type EditorState, type TransactionSpec } from "@codemirror/state";
import { hasPlace } from "./compile-logic";
import type { Diagnostic } from "./compile-stream";

/** Files as they were sent, by path. */
export type Sent = ReadonlyMap<string, string>;

export interface CompileMarks {
  /** The newest compile, and what it was given. */
  seq: number;
  sent: Sent;
  /** The result whose problems show, and what that one was given. */
  shown?: { seq: number; sent: Sent; diagnostics: readonly Diagnostic[] };
}

/** An editor counts every line break as one. */
export const lf = (s: string) => s.replace(/\r\n?/g, "\n");

/** The one change that makes b out of a: all between what they share at both ends. */
export function changeBetween(a: string, b: string): ChangeSet {
  const x = lf(a);
  const y = lf(b);
  let from = 0;
  while (from < x.length && from < y.length && x[from] === y[from]) from++;
  let toX = x.length;
  let toY = y.length;
  while (toX > from && toY > from && x[toX - 1] === y[toY - 1]) {
    toX--;
    toY--;
  }
  return ChangeSet.of(from === toX && from === toY ? [] : { from, to: toX, insert: Text.of(y.slice(from, toY).split("\n")) }, x.length);
}

/** Starts counting changes from a sent text (its value: what changed since already), or stops (null). */
export const sinceSent = StateEffect.define<ChangeSet | null>();
export const sentField = StateField.define<ChangeSet | null>({
  create: () => null,
  update(v, tr) {
    let next = v && tr.docChanged ? v.compose(tr.changes) : v;
    for (const e of tr.effects) if (e.is(sinceSent)) next = e.value;
    return next;
  },
});

/** The code a problem is about, in the text that was compiled. A column without an end takes the word there; no column takes the line. */
export function rangeOf(doc: Text, d: Diagnostic): { from: number; to: number } | undefined {
  if (!d.line) return undefined;
  const lineAt = (n: number) => doc.line(Math.min(Math.max(1, n), doc.lines));
  const line = lineAt(d.line);
  const at = (l: typeof line, column: number) => Math.min(l.from + column - 1, l.to);
  let from = d.column ? at(line, d.column) : line.from + (line.length - line.text.trimStart().length);
  let to = line.to;
  if (d.endColumn) to = at(lineAt(d.endLine || d.line), d.endColumn);
  else if (d.endLine) to = lineAt(d.endLine).to;
  else if (d.column) to = Math.min(from + (/^[\p{L}\p{N}_$]+/u.exec(line.text.slice(from - line.from))?.[0].length ?? 1), line.to);
  if (to <= from) to = Math.min(from + 1, doc.length); // something to see
  if (to === from || doc.sliceString(from, to) === "\n") from = Math.max(line.from, from - 1); // it is about the end of the line
  return { from, to: Math.max(from, Math.min(to, doc.length)) };
}

type Mark = LintDiagnostic & { of: Diagnostic };

/** The marks of one file's problems, moved through what changed since. One whose code is gone is left out: the list still has it. */
export function marksOf(sent: string, ds: readonly Diagnostic[], since: ChangeSet): Mark[] {
  const doc = Text.of(lf(sent).split("\n"));
  const out: Mark[] = [];
  for (const d of ds) {
    const r = rangeOf(doc, d);
    if (!r) continue;
    const from = since.mapPos(r.from, 1);
    const to = since.mapPos(r.to, -1);
    if (to < from || (to === from && r.to > r.from)) continue;
    out.push({ from, to, severity: d.severity, message: d.message, source: d.code, of: d, renderMessage: () => render(d) });
  }
  return out;
}

function render(d: Diagnostic): Node {
  const el = document.createElement("span");
  el.textContent = d.message;
  if (d.hint) {
    const hint = document.createElement("span");
    hint.className = "k-lint-hint";
    hint.textContent = d.hint;
    el.append(hint);
  }
  return el;
}

/** Starts counting for a file's editor: from the sent text to what it holds now. */
export const startSince = (state: EditorState, path: string, c: CompileMarks): TransactionSpec => {
  const sent = c.sent.get(path);
  return { effects: sinceSent.of(sent === undefined ? null : changeBetween(sent, state.doc.toString())) };
};

/** Puts the shown result's problems of a file into its editor, in place of the ones before. */
export function showMarks(state: EditorState, path: string, c: CompileMarks): TransactionSpec {
  const s = c.shown;
  const sent = s?.sent.get(path);
  if (!s || sent === undefined) return setDiagnostics(state, []);
  const since = (s.seq === c.seq ? state.field(sentField, false) : null) ?? changeBetween(sent, state.doc.toString());
  return setDiagnostics(state, marksOf(sent, s.diagnostics.filter((d) => hasPlace(d) && d.file === path), since));
}

/** Where a problem is in the editor now: its mark, else the place the compiler named. */
export function placeIn(state: EditorState, d: Diagnostic): number {
  let at: number | undefined;
  forEachDiagnostic(state, (m, from) => {
    if ((m as Mark).of === d) at = from;
  });
  return at ?? rangeOf(state.doc, d)?.from ?? 0;
}
