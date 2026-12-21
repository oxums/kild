import type uPlot from "uplot";

/** The part of a position uPlot's ceil() added, as a shift back (0 to -1 CSS px). */
export const ceilNudge = (pos: number) => pos - Math.ceil(pos);

/**
 * A setCursor hook. uPlot places hover dots at ceil()ed CSS pixels, while the line is drawn on
 * device pixels; at a fractional devicePixelRatio (125% display scaling) the dot then sits up to
 * 1px below and right of its line. This shifts each dot back with the CSS translate property,
 * which composes with the transform uPlot sets.
 */
export function alignCursorPoints(u: uPlot) {
  const xs = u.data[0];
  // uPlot inserts one dot per series 1..n, in series order.
  u.root.querySelectorAll<HTMLElement>(".u-cursor-pt").forEach((pt, k) => {
    const i = k + 1;
    const idx = u.cursor.idxs?.[i] ?? u.cursor.idx;
    const v = idx == null ? null : u.data[i]?.[idx];
    const t = idx == null ? null : xs?.[idx];
    const scale = u.series[i]?.scale;
    if (v == null || t == null || !scale) {
      pt.style.translate = "";
      return;
    }
    pt.style.translate = `${ceilNudge(u.valToPos(t, "x"))}px ${ceilNudge(u.valToPos(v, scale))}px`;
  });
}
