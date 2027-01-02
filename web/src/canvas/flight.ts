// Cards fly into a folder that closes and out of one that opens (folding.ts). What flies in is a copy:
// the cards themselves are gone at once, so nothing waits for the animation.
import { getSetting } from "@/settings/store";
import type { Pt, Rect } from "./engine/math";
import { FOLDER } from "./groups-geom";

const shell = (id: string) => document.querySelector<HTMLElement>(`.k-nodes > [data-node-id="${CSS.escape(id)}"]`);

/** Where the tile of the i-th card is in a closed folder. */
function tileAt(folder: Rect, i: number): Pt {
  const [pad, tile, n] = [getSetting("ui.canvas.group.padding"), getSetting("ui.canvas.group.tile_size"), getSetting("ui.canvas.group.tile_columns")];
  const k = Math.min(i, getSetting("ui.canvas.group.max_tiles") - 1);
  const along = (c: number) => pad + tile / 2 + c * (tile + FOLDER.tileGap);
  return { x: folder.x + along(k % n), y: folder.y + getSetting("ui.canvas.group.header_height") + along(Math.floor(k / n)) };
}

/** Flies the cards that are on screen: `ids` in the order of their tiles. */
export function fly(ids: readonly string[], folder: Rect, way: "in" | "out") {
  const ms = getSetting("ui.canvas.group.fold_time") / getSetting("ui.motion.speed");
  if (!ms) return;
  // All sizes before the first copy is put in: each one read after that would lay out the page again.
  const cards = ids.flatMap((id, i) => {
    const el = shell(id);
    const at = el && /translate\((-?[\d.e-]+)px, (-?[\d.e-]+)px\)/.exec(el.style.transform);
    return el && at ? [{ el, at, i, w: el.offsetWidth, h: el.offsetHeight }] : [];
  });
  for (const { el, at, i, w, h } of cards) {
    const t = tileAt(folder, i);
    const small = { transform: `translate(${t.x - w / 2}px, ${t.y - h / 2}px) scale(${getSetting("ui.canvas.group.tile_size") / w})`, opacity: 0 };
    const full = { transform: `translate(${at[1]}px, ${at[2]}px) scale(1)`, opacity: 1 };
    if (way === "out") {
      el.animate([small, { opacity: 1, offset: 0.4 }, full], { duration: ms * 1.3, easing: "cubic-bezier(0.34, 1.3, 0.64, 1)" });
      continue;
    }
    const ghost = el.cloneNode(true) as HTMLElement;
    ghost.removeAttribute("data-node-id");
    ghost.removeAttribute("tabindex");
    ghost.inert = true;
    ghost.style.pointerEvents = "none";
    for (const x of ghost.querySelectorAll("[id], [data-select-id]")) {
      x.removeAttribute("id");
      x.removeAttribute("data-select-id");
    }
    el.parentElement!.append(ghost);
    const a = ghost.animate([full, { opacity: 0.9, offset: 0.5 }, small], { duration: ms, easing: "cubic-bezier(0.3, 0, 0.2, 1)", fill: "forwards" });
    a.onfinish = a.oncancel = () => ghost.remove();
  }
}
