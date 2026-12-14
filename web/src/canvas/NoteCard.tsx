// A sticky note on the canvas (P2b). Shape and behaviour follow the
// whiteboards people already know: FigJam and tldraw notes (a square of
// coloured paper with a soft shadow, Markdown text, double-click or Enter to
// write, Escape to finish: https://tldraw.dev/sdk-features/note-shape) and
// Excalidraw's resize handle in the corner. Colours are the theme's note
// palette (--color-note-*), so a note reads in dark, light and high contrast.
// The card is drawn inside the engine's NodeShell, so it is selected, dragged
// and grouped exactly like a service card.
import { motion } from "motion/react";
import { useEffect, useLayoutEffect, useRef, type ReactNode } from "react";
import { pushUndo } from "@/lib/undo";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import type { CanvasStore } from "./engine/store";
import { useStoreValue } from "./engine/store";
import { parseNote, toggleCheck, type Block, type Inline } from "./notes-md";
import { flushNoteText, moveNotes, startNoteEdit, updateNote, useEditingNote, useNote } from "./notes";

/** A stable lean in [-1, 1] per note, so each sits its own way (like paper). */
function lean(id: string) {
  let h = 0;
  for (let i = 0; i < id.length; i++) h = (h * 31 + id.charCodeAt(i)) | 0;
  return ((h % 1000) / 1000) * 2 - 1 || 0.5;
}

function Inlines({ xs }: { xs: Inline[] }) {
  return xs.map((x, i) => {
    switch (x.t) {
      case "b":
        return <strong key={i}>{x.text}</strong>;
      case "i":
        return <em key={i}>{x.text}</em>;
      case "s":
        return <s key={i}>{x.text}</s>;
      case "code":
        return <code key={i}>{x.text}</code>;
      case "a":
        return (
          <a key={i} href={x.href} target="_blank" rel="noreferrer noopener" title={x.href}>
            {x.text}
          </a>
        );
      default:
        return x.text;
    }
  });
}

function Blocks({ blocks, onToggle }: { blocks: Block[]; onToggle(line: number): void }) {
  const out: ReactNode[] = [];
  blocks.forEach((b, i) => {
    if (b.type === "h") {
      const H = (["h3", "h4", "h5"] as const)[b.level - 1]!;
      out.push(
        <H key={i}>
          <Inlines xs={b.inlines} />
        </H>,
      );
    } else if (b.type === "p")
      out.push(
        <p key={i}>
          <Inlines xs={b.inlines} />
        </p>,
      );
    else if (b.type === "code") out.push(<pre key={i}>{b.text}</pre>);
    else if (b.type === "hr") out.push(<hr key={i} />);
    else
      out.push(
        <div key={i} className="k-note-li" data-done={b.checked || undefined} style={{ paddingLeft: b.depth * 14 }}>
          {b.checked !== null ? (
            <button
              type="button"
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated check drawn in CSS
              role="checkbox"
              aria-checked={b.checked}
              aria-label={b.checked ? "Mark as not done" : "Mark as done"}
              className="k-note-check"
              data-checked={b.checked || undefined}
              onClick={() => onToggle(b.line)}
            />
          ) : (
            <span className="k-note-bullet" aria-hidden>
              {b.ordered !== null ? `${b.ordered}.` : "•"}
            </span>
          )}
          <span>
            <Inlines xs={b.inlines} />
          </span>
        </div>,
      );
  });
  return out;
}

export function NoteCard({ envId, id, store }: { envId: string; id: string; store: CanvasStore }) {
  const note = useNote(envId, id).data;
  const edit = useEditingNote() === id;
  const selected = useStoreValue(store, `sel:${id}`, () => store.selected.has(id));
  const tilt = useSetting("ui.canvas.note.tilt");
  const fontSize = useSetting("ui.canvas.note.font_size");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const card = useRef<HTMLDivElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const area = useRef<HTMLTextAreaElement>(null);

  // Long text fades out at the bottom instead of being cut (only when it overflows).
  useLayoutEffect(() => {
    const el = body.current;
    if (el) el.toggleAttribute("data-overflow", el.scrollHeight > el.clientHeight + 1);
  });

  useEffect(() => {
    if (!edit) return;
    const t = area.current;
    if (!t) return;
    t.focus({ preventScroll: true });
    t.setSelectionRange(t.value.length, t.value.length);
  }, [edit]);

  if (!note) return null;

  const finish = () => {
    flushNoteText(envId, id);
    startNoteEdit(null);
    // Keep the keyboard on the note, so Enter edits again and arrows move between cards.
    requestAnimationFrame(() => document.querySelector<HTMLElement>(`[data-node-id="${CSS.escape(id)}"]`)?.focus({ preventScroll: true }));
  };

  /** The corner handle: resize in canvas units (Shift keeps the shape), committed once with undo. */
  const onResizeDown = (e: React.PointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.stopPropagation();
    e.preventDefault();
    const el = card.current!;
    const handle = e.currentTarget;
    handle.setPointerCapture(e.pointerId);
    const start = { x: e.clientX, y: e.clientY, w: note.w, h: note.h };
    const minW = getSetting("ui.canvas.note.min_width");
    const minH = getSetting("ui.canvas.note.min_height");
    const snap = getSetting("ui.canvas.snap") ? getSetting("ui.canvas.grid_gap") : 0;
    let w = note.w;
    let h = note.h;
    const move = (ev: PointerEvent) => {
      const z = store.vp.zoom;
      w = Math.max(minW, start.w + (ev.clientX - start.x) / z);
      h = Math.max(minH, start.h + (ev.clientY - start.y) / z);
      if (ev.shiftKey) h = Math.max(minH, (w * start.h) / start.w);
      if (snap) {
        w = Math.max(minW, Math.round(w / snap) * snap);
        h = Math.max(minH, Math.round(h / snap) * snap);
      }
      el.style.width = `${w}px`;
      el.style.height = `${h}px`;
    };
    const up = () => {
      handle.removeEventListener("pointermove", move);
      handle.removeEventListener("pointerup", up);
      handle.removeEventListener("pointercancel", up);
      el.style.width = "";
      el.style.height = "";
      w = Math.round(w);
      h = Math.round(h);
      if (w === start.w && h === start.h) return;
      const at = { x: note.x, y: note.y };
      moveNotes(envId, { [id]: { ...at, w, h } });
      pushUndo({
        label: "Resized a note",
        undo: () => moveNotes(envId, { [id]: { ...at, w: start.w, h: start.h } }),
        redo: () => moveNotes(envId, { [id]: { ...at, w, h } }),
      });
    };
    handle.addEventListener("pointermove", move);
    handle.addEventListener("pointerup", up);
    handle.addEventListener("pointercancel", up);
  };

  const rot = edit || selected || reduce ? 0 : lean(id) * tilt;

  return (
    <motion.div
      ref={card}
      className="k-note"
      data-color={note.color}
      data-editing={edit || undefined}
      style={{ width: note.w, height: note.h, ["--k-paper" as string]: `var(--color-note-${note.color})`, background: "var(--k-paper)", fontSize, rotate: rot }}
      initial={reduce ? false : { scale: 0.85, opacity: 0 }}
      animate={{ scale: 1, opacity: 1, rotate: rot }}
      transition={spring}
    >
      {edit ? (
        <textarea
          ref={area}
          className="k-note-text"
          aria-label="Note text (Markdown). Escape or Command+Enter to finish."
          value={note.text}
          placeholder="Write in Markdown: # heading, - list, - [ ] task, **bold**, `code`"
          onChange={(e) => updateNote(envId, id, { text: e.target.value }, { debounce: true })}
          onBlur={finish}
          onKeyDown={(e) => {
            e.stopPropagation(); // the canvas and global shortcuts leave typing alone
            if (e.key === "Escape" || (e.key === "Enter" && (e.metaKey || e.ctrlKey))) {
              e.preventDefault();
              area.current?.blur();
            }
          }}
          onContextMenu={(e) => e.stopPropagation()}
          data-nodrag
        />
      ) : (
        <div ref={body} id={`k-title-${id}`} className="k-note-body">
          {note.text.trim() ? (
            <Blocks blocks={parseNote(note.text)} onToggle={(line) => updateNote(envId, id, { text: toggleCheck(note.text, line) })} />
          ) : (
            <span className="k-note-empty">Double-click to write</span>
          )}
        </div>
      )}
      <span id={`k-status-${id}`} hidden>
        Note. Enter to edit, Backspace to delete.
      </span>
      <div className="k-note-resize" data-nodrag aria-hidden onPointerDown={onResizeDown} />
    </motion.div>
  );
}
