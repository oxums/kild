// What holds on the canvas (docs/18-ui-design.md, "Canvas").
import { check, never } from "./check.ts";
import { any, calm, canvasEnv, click, MENU, MODAL, nameOf, pointer, press, rightClick, seen, sleep, visible, watch, type Win } from "./page.ts";

const cards = (d: Document) => [...d.querySelectorAll<HTMLElement>("[data-node-id]:not([data-node-id^=note_])")];
const title = (card: Element) => card.querySelector("[id^=k-title-]")?.textContent?.trim();
const staged = (d: Document) => Number(/(\d+)\s*changes?/.exec(d.querySelector("[role=toolbar][aria-label=Canvas]")?.textContent ?? "")?.[1] ?? 0);
const free = (d: Document, w: Win) => !!w.__kildMock && w.performance.now() > seen(w).failing && !!canvasEnv(w) && !d.querySelector(`${MODAL}, ${MENU}`) && cards(d).length > 0;

/** What is on the screen and the server has otherwise. Cards out of view are not drawn, so a missing one is no fault here. */
function disagrees(w: Win): string | null {
  const env = canvasEnv(w);
  const server = w.__kildMock?.server;
  if (!env || !server || !cards(w.document).length) return null;
  let v;
  try {
    v = server.view(env);
  } catch {
    return null; // an environment that is gone has a page of its own
  }
  const names = new Map<string, string>(v.resources.map((r: any) => [r.id, r.name]));
  for (const c of cards(w.document)) {
    const id = c.dataset.nodeId!;
    if (!names.has(id)) return `a card is on the canvas and not on the server (${title(c) ?? id})`;
    if (title(c) && title(c) !== names.get(id)) return `a card has another name than on the server (${title(c)}, ${names.get(id)})`;
  }
  const n = v.changeset?.changes.length ?? 0;
  return staged(w.document) === n ? null : `the bar says ${staged(w.document)} changes, the server ${n}`;
}

/** Whatever happened to the connection, the canvas shows what the server has, at most 6 seconds late. */
export const canvasAgrees = never("canvasAgrees", (w) => watch(w, "canvasAgrees", 6000, disagrees));

/** A right click on a card, a tab under it or the empty canvas opens a menu, inside the window. */
const menu = check("menuOpens", free, async (d, w, pick) => {
  const el = any([...cards(d), ...d.querySelectorAll<HTMLElement>("[data-select-id], [role=application]")].filter(visible), pick)!;
  const r = el.getBoundingClientRect();
  const [x, y] = [r.left + Math.min(30, r.width / 2), r.top + Math.min(12, r.height / 2)];
  if (d.elementFromPoint(x, y)?.closest("[data-node-id], [data-select-id], [role=application]") !== el) return null; // something lies over it
  await rightClick(w, x, y, true);
  await sleep(300);
  const m = d.querySelector(MENU)?.getBoundingClientRect();
  if (!m) return `a right click on the canvas opens nothing (${nameOf(el)})`;
  return m.left < 0 || m.top < 0 || m.right > w.innerWidth + 1 || m.bottom > w.innerHeight + 1 ? `a menu reaches out of the window (${nameOf(el)})` : null;
});
export const menuOpens = menu.property;

const places = (d: Document) => Object.fromEntries([...d.querySelectorAll<HTMLElement>("[data-node-id]")].map((c) => [c.dataset.nodeId!, c.style.transform]));

/** A dragged card moves, and Undo puts every card back where it was. */
const drag = check("undoPutsBack", free, async (d, w, pick) => {
  const c = any(cards(d).filter(visible), pick);
  const r = c?.getBoundingClientRect();
  if (!c || !r) return null;
  const [x, y] = [r.left + r.width / 2, r.top + 8];
  const el = d.elementFromPoint(x, y);
  if (el?.closest("[data-node-id]") !== c || el.closest("a, button, input")) return null;
  const before = places(d);
  pointer(w, el, "pointerdown", x, y);
  for (let i = 1; i <= 8; i++) {
    pointer(w, el, "pointermove", x + i * 17, y + i * 13);
    await sleep(16);
  }
  pointer(w, el, "pointerup", x + 136, y + 104);
  await calm(w, 900);
  if (d.querySelector(`${MODAL}, ${MENU}`)) return null; // dropped on a service: that asks
  const id = c.dataset.nodeId!;
  const moved = places(d);
  if (moved[id] === before[id]) return `a dragged card does not move (${id})`;
  (d.activeElement as HTMLElement | null)?.blur();
  press(w, "z", { ctrl: true });
  await calm(w, 1200);
  const after = places(d);
  const wrong = Object.keys(before).find((k) => after[k] && after[k] !== before[k]);
  return wrong ? `after Undo ${wrong} is at ${after[wrong]}, it was at ${before[wrong]}` : null;
});
export const undoPutsBack = drag.property;

/** Discarding the staged changes gives back exactly what was there (docs/12: "Nothing is destructive without a preview"). */
const shown = (d: Document, which = cards(d)) => Object.fromEntries(which.map((c) => [title(c) ?? c.dataset.nodeId!, [...c.querySelectorAll("[data-select-id]")].map((t) => t.firstElementChild?.textContent).join("+")]));
/** One with the focus is drawn out of view too, and no longer once another has it. */
const inView = (c: HTMLElement) => {
  const [r, v] = [c, c.closest(".k-canvas") ?? c].map((e) => e.getBoundingClientRect()) as [DOMRect, DOMRect];
  return r.right > v.left && r.left < v.right && r.bottom > v.top && r.top < v.bottom;
};
const button = (d: Document, name: RegExp) => [...d.querySelectorAll<HTMLElement>("button")].filter((b) => name.test(b.textContent!.trim()) && visible(b)).at(-1);
const until = async (f: () => unknown) => {
  for (let i = 0; i < 60 && !f(); i++) await sleep(50);
  return !!f();
};
const discard = check("discardRestores", (d, w) => free(d, w) && staged(d) === 0, async (d, w, pick) => {
  const names = new Set<string | undefined>(w.__kildMock.server.view(canvasEnv(w)!).resources.map((r: any) => r.name));
  const c = any(cards(d), pick)!;
  const name = title(c);
  (d.activeElement as HTMLElement | null)?.blur();
  const r = c.getBoundingClientRect();
  await rightClick(w, r.left + 20, r.top + 10, true);
  const row = [...d.querySelectorAll<HTMLElement>(`${MENU} [data-danger]:not([aria-disabled=true])`)].find((m) => /^Delete/.test(m.textContent!));
  if (!row) return null;
  await calm(w); // the right click selected the card: its panel opens, and what is behind that is not drawn
  const before = shown(d, cards(d).filter(inView));
  click(w, row);
  await until(() => staged(d) || button(d, /^(Delete|Remove)/));
  if (!staged(d)) return null; // it asks something first: dangerAsks looks at that
  const review = button(d, /^Review$/);
  if (!review) return null;
  click(w, review);
  if (!(await until(() => button(d, /^Discard all$/)))) return "Review has no Discard all";
  click(w, button(d, /^Discard all$/)!);
  await until(() => /^Discard all \d+ changes/.test(d.querySelector("[data-modal]:last-of-type h2")?.textContent ?? "") || d.querySelectorAll(MODAL).length > 1);
  await sleep(300);
  const sure = button(d, /^Discard all$/);
  if (sure) click(w, sure); // no question is for dangerAsks to say
  if (!(await until(() => staged(d) === 0))) return "after Discard all there are still staged changes";
  await calm(w);
  const after = shown(d);
  const wrong = Object.keys(before).find((k) => before[k] !== after[k]) ?? Object.keys(after).find((k) => !(k in before) && !names.has(k));
  return wrong ? `after Delete and Discard all a card is ${after[wrong] === undefined ? "gone" : "not as before"} (${wrong}, after deleting ${name})` : null;
});
export const discardRestores = discard.property;

/** Every format of the export holds the services: a picture that the browser can draw, JSON that parses, Mermaid with their names. */
export const exportDraws = never("exportDraws", (w) =>
  watch(w, "exportDraws", 5000, () => {
    const e = [...w.document.querySelectorAll<HTMLElement>("[data-modal]")].find((m) => m.textContent!.startsWith("Export architecture"));
    const env = canvasEnv(w);
    if (!e || !env || /Nothing to export|There are only notes/.test(e.textContent!)) return null;
    const img = e.querySelector<HTMLImageElement>("img[alt^=Preview]");
    const text = e.querySelector("pre")?.textContent;
    if (!img && !text) return "the export shows neither a picture nor text";
    if (img) return img.complete && !img.naturalWidth ? "the browser cannot draw the exported SVG" : null;
    if (text!.startsWith("{")) {
      try {
        JSON.parse(text!);
      } catch (err) {
        return `the exported JSON does not parse: ${err}`;
      }
    }
    return w.__kildMock.server.view(env).resources.some((r: any) => text!.includes(r.name.slice(0, 8))) ? null : "no service is in the exported text";
  }),
);

export const onCanvas = { menu: menu.action, drag: drag.action, discard: discard.action };
