// Caret helpers for reference editing in plain <input>/<textarea> fields:
// where the open `${{` is, inserting a completion (undoable), and the caret's
// pixel position, measured with a mirror div that copies the field's text
// styles (the technique of component/textarea-caret-position,
// https://github.com/component/textarea-caret-position).

export interface Trigger {
  /** Index of "${{". */
  start: number;
  /** End of the text a completion replaces: the matching "}}" when the reference is already closed, else the caret. */
  end: number;
  /** What was typed after "${{", up to the caret, without leading spaces. */
  q: string;
}

/** The open reference the caret is in, or null. */
export function triggerAt(text: string, caret: number): Trigger | null {
  const start = text.lastIndexOf("${{", caret - 3);
  if (start < 0 || caret < start + 3) return null;
  const typed = text.slice(start + 3, caret);
  if (typed.includes("}") || typed.includes("\n") || typed.includes("${{")) return null;
  let end = caret;
  const rest = text.slice(caret);
  const close = rest.indexOf("}}");
  if (close >= 0) {
    const between = rest.slice(0, close);
    if (!between.includes("${{") && !between.includes("\n")) end = caret + close + 2;
  }
  return { start, end, q: typed.trimStart() };
}

export interface Signature {
  name: string;
  /** Index of the argument the caret is in. */
  arg: number;
}

/** Inside `${{ fn(…` before its ")": the function and the argument the caret is on. */
export function signatureAt(text: string, caret: number): Signature | null {
  const t = triggerAt(text, caret);
  if (!t) return null;
  const m = /^([A-Za-z_]\w*)\s*\(([^)]*)$/.exec(t.q);
  return m ? { name: m[1]!, arg: m[2]!.split(",").length - 1 } : null;
}

/** The text after replacing [start, end) with `insert`; the caret lands `back` characters before its end. */
export function spliceText(text: string, start: number, end: number, insert: string, back = 0): { text: string; caret: number } {
  return { text: text.slice(0, start) + insert + text.slice(end), caret: start + insert.length - back };
}

type Field = HTMLInputElement | HTMLTextAreaElement;

/**
 * Replaces [start, end) in the field like typing would: through execCommand so
 * it lands on the browser's undo stack, else setRangeText + an input event
 * (React's onChange sees both).
 */
export function insertInto(el: Field, start: number, end: number, insert: string, back = 0): void {
  el.focus({ preventScroll: true });
  el.setSelectionRange(start, end);
  // oxlint-disable-next-line typescript/no-deprecated -- the only way to keep native undo for programmatic edits
  if (!(typeof document.execCommand === "function" && document.execCommand("insertText", false, insert))) {
    el.setRangeText(insert, start, end, "end");
    el.dispatchEvent(new Event("input", { bubbles: true }));
  }
  const caret = start + insert.length - back;
  el.setSelectionRange(caret, caret);
}

const COPY = [
  "direction",
  "boxSizing",
  "width",
  "height",
  "overflowX",
  "overflowY",
  "borderTopWidth",
  "borderRightWidth",
  "borderBottomWidth",
  "borderLeftWidth",
  "borderStyle",
  "paddingTop",
  "paddingRight",
  "paddingBottom",
  "paddingLeft",
  "fontStyle",
  "fontVariant",
  "fontWeight",
  "fontStretch",
  "fontSize",
  "fontSizeAdjust",
  "lineHeight",
  "fontFamily",
  "fontFeatureSettings",
  "textAlign",
  "textTransform",
  "textIndent",
  "letterSpacing",
  "wordSpacing",
  "tabSize",
] as const;

/** Viewport rectangle of the caret at `pos` (one line high). */
export function caretRect(el: Field, pos: number): { left: number; top: number; right: number; bottom: number } {
  const cs = getComputedStyle(el);
  const div = document.createElement("div");
  const s = div.style;
  for (const p of COPY) s[p] = cs[p];
  const input = el instanceof HTMLInputElement;
  s.position = "absolute";
  s.visibility = "hidden";
  s.top = "0";
  s.left = "-9999px";
  s.whiteSpace = input ? "pre" : "pre-wrap";
  s.overflowWrap = input ? "normal" : "break-word";
  s.overflow = "hidden";
  if (input) s.height = "auto";
  div.textContent = el.value.slice(0, pos);
  const span = document.createElement("span");
  span.textContent = el.value.slice(pos) || ".";
  div.appendChild(span);
  document.body.appendChild(div);
  const lh = parseFloat(cs.lineHeight) || parseFloat(cs.fontSize) * 1.3;
  const box = el.getBoundingClientRect();
  // An input centres its single line vertically.
  const top = input ? box.top + (box.height - lh) / 2 : box.top + span.offsetTop + parseFloat(cs.borderTopWidth) - el.scrollTop;
  const left = box.left + span.offsetLeft - el.scrollLeft;
  document.body.removeChild(div);
  const x = Math.max(box.left, Math.min(left, box.right));
  return { left: x, right: x + 1, top, bottom: top + lh };
}
