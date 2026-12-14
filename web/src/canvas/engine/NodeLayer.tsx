// Cards in world coordinates. The layer renders only the cards near the
// view (culling, recomputed at most once a frame); each card's shell writes
// its own transform from the store and subscribes to its own selection,
// drag and drop-target flags, so nothing re-renders the whole list.
// shortcut: culling is a linear scan (≈µs for hundreds of cards); add a
// uniform-grid index if canvases grow past a few thousand services.
import { useLayoutEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { getSetting } from "@/settings/store";
import { intersects, visibleRect } from "./math";
import { useStoreValue, type CanvasStore } from "./store";

const observers = new WeakMap<CanvasStore, ResizeObserver>();
function observerFor(store: CanvasStore) {
  let ro = observers.get(store);
  if (!ro) {
    ro = new ResizeObserver((entries) => {
      for (const e of entries) {
        const el = e.target as HTMLElement;
        const id = el.dataset.nodeId;
        if (id) store.setDims(id, { w: el.offsetWidth, h: el.offsetHeight });
      }
    });
    observers.set(store, ro);
  }
  return ro;
}

function NodeShell({ store, id, onKey, children }: { store: CanvasStore; id: string; onKey(e: KeyboardEvent, id: string): void; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  const selected = useStoreValue(store, `sel:${id}`, () => store.selected.has(id));
  const dragging = useStoreValue(store, `drag:${id}`, () => store.dragging.has(id));
  const target = useStoreValue(store, `target:${id}`, () => store.dropTarget === id);

  useLayoutEffect(() => {
    const el = ref.current!;
    const apply = () => {
      const p = store.pos.get(id);
      if (p) el.style.transform = `translate(${p.x}px, ${p.y}px)`;
    };
    apply();
    const ro = observerFor(store);
    ro.observe(el);
    const off = store.on(`pos:${id}`, apply);
    return () => {
      off();
      ro.unobserve(el);
    };
  }, [store, id]);

  return (
    <div
      ref={ref}
      className="k-node-shell"
      data-node-id={id}
      data-selected={selected || undefined}
      data-dragging={dragging || undefined}
      data-target={target || undefined}
      tabIndex={0}
      // A card is a toggle-like button: Enter opens it, aria-pressed carries selection. Not a <button>:
      // it holds block content and the inline rename input.
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
      role="button"
      // Canvas notes (canvas/notes.ts) share the engine with service cards.
      aria-roledescription={id.startsWith("note_") ? "note" : "service"}
      aria-pressed={selected}
      aria-labelledby={`k-title-${id}`}
      aria-describedby={`k-status-${id}`}
      onFocus={(e) => e.target === e.currentTarget && store.setFocused(id)}
      onBlur={(e) => e.target === e.currentTarget && store.focused === id && store.setFocused(null)}
      onKeyDown={(e) => e.target === e.currentTarget && onKey(e, id)}
    >
      {children}
    </div>
  );
}

export function NodeLayer({ store, render, onKey }: { store: CanvasStore; render(id: string): ReactNode; onKey(e: KeyboardEvent, id: string): void }) {
  const [visible, setVisible] = useState<string[]>(() => store.ids);

  useLayoutEffect(() => {
    let raf = 0;
    const compute = () => {
      raf = 0;
      let next = store.ids;
      if (store.size.w) {
        const m = getSetting("ui.canvas.cull_margin") / store.vp.zoom;
        const v = visibleRect(store.vp, store.size);
        const view = { x: v.x - m, y: v.y - m, w: v.w + 2 * m, h: v.h + 2 * m };
        next = store.ids.filter((id) => {
          if (store.dragging.has(id) || store.selected.has(id) || store.focused === id) return true;
          const r = store.rect(id);
          return !r || intersects(r, view);
        });
      }
      setVisible((prev) => (prev.length === next.length && prev.every((id, i) => id === next[i]) ? prev : next));
    };
    const req = () => {
      if (!raf) raf = requestAnimationFrame(compute);
    };
    compute();
    const offs = ["vp", "ids", "size", "sel", "focus", "pos"].map((c) => store.on(c, c === "ids" ? compute : req));
    return () => {
      cancelAnimationFrame(raf);
      offs.forEach((f) => f());
    };
  }, [store]);

  return (
    <div className="k-nodes">
      {visible.map((id) => (
        <NodeShell key={id} store={store} id={id} onKey={onKey}>
          {render(id)}
        </NodeShell>
      ))}
    </div>
  );
}
