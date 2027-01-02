// What the properties need to see and do inside the page. Everything here runs in the browser.
//
// A property that needs time looks at the page here, not in Bombadil's states: those come right after an action, and the
// next random action would get in between. So a watch says "this has been wrong for so long", and a check does one thing,
// waits until the page is calm, and compares. Both leave a sentence, which the property then says never comes.
export type Win = Window & typeof globalThis & { __kildMock?: any; __seen?: Seen };

interface Seen {
  /** What went wrong since the last state, by property. */
  found: Record<string, string>;
  /** Sentences already said on this page: a lasting fault is one violation, not one per state. */
  said: Set<string>;
  /** performance.now() of the last moment a modal was open, something was undone, and an action of ours was not a real input. */
  modal: number;
  undo: number;
  ours: number;
  /** Until then requests were made to fail: what has to reach the server is not tried. */
  failing: number;
  /** One of our actions is not through yet. */
  acting: boolean;
  /** When the browser last ran timers and drew nothing. */
  still: number;
  /** Where the keyboard was before something opened over the page. */
  focus: Element | null;
  watches: Map<string, { key: string; since: number }>;
}

export const MODAL = "[data-modal]:not([data-closed]):not([data-ending-style])";
export const MENU = "[data-k-menu]";
/** What moves within so many ms of something we did was asked for. The browser's own limit is 500, for a computer that is not busy. */
const CAUSED = 1000;
export const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));

export function say(w: Win, property: string, sentence: string | null | undefined) {
  const s = seen(w);
  if (!sentence || s.said.has(property + sentence)) return;
  s.said.add(property + sentence);
  s.found[property] = sentence;
}

/** The sentence of a property since the last state, once. */
export function take(w: Win, property: string): string | null {
  const s = seen(w);
  const sentence = s.found[property] ?? null;
  delete s.found[property];
  return sentence;
}

/** For messages: what a person would call this element. */
export function nameOf(el: Element | null | undefined): string {
  if (!el) return "nothing";
  const name = (el.getAttribute("aria-label") ?? el.getAttribute("title") ?? el.querySelector("h1, h2, h3")?.textContent ?? el.textContent ?? "").trim().replace(/\s+/g, " ").slice(0, 30);
  const where = el.closest("[role=dialog], [role=menu], [role=toolbar], [role=tabpanel], header, nav, aside, main");
  const place = where && where !== el ? ` in ${where.getAttribute("role") ?? where.tagName.toLowerCase()}${where.getAttribute("aria-label") ? ` “${where.getAttribute("aria-label")}”` : ""}` : "";
  return `${el.getAttribute("role") ?? el.tagName.toLowerCase()} “${name}”${place}`;
}

export const visible = (el: Element) => el.checkVisibility({ opacityProperty: true, visibilityProperty: true });

// ---------------------------------------------------------------- what is looked at all the time

export function seen(w: Win): Seen {
  if (w.__seen) return w.__seen;
  const s: Seen = (w.__seen = { found: {}, said: new Set(), modal: -1e9, undo: -1e9, ours: -1e9, failing: 0, acting: false, still: -1e9, focus: null, watches: new Map() });
  const d = w.document;

  // What was there unseen and is shown where it belongs has jumped for the browser, and for nobody else.
  const shown = new WeakMap<Element, number>();
  new w.MutationObserver((list) => {
    // Unseen by its class, or because it waits for what comes before it (src/ui/in-order.ts).
    for (const m of list) if (m.attributeName === "class" ? /\binvisible\b/.test(m.oldValue ?? "") && !(m.target as Element).classList.contains("invisible") : m.oldValue !== null && !(m.target as Element).hasAttribute("data-k-waits")) {
      shown.set(m.target as Element, w.performance.now());
      w.requestAnimationFrame((at) => shown.set(m.target as Element, at)); // the jump has the time of the frame, and a busy computer paints late
    }
  }).observe(d, { subtree: true, attributeFilter: ["class", "data-k-waits"], attributeOldValue: true });
  const wasUnseen = (el: Element | null, at: number): boolean => !!el && (Math.abs((shown.get(el) ?? -1e9) - at) < 200 || wasUnseen(el.parentElement, at));

  // A page that holds its place while things load above it scrolls in the same frame. Chrome counts the layout before that,
  // which was never painted: then the element is not where the entry says it went. Nor is one that a spring still moves.
  const isAt = (n: Node, y: number) => {
    const text = d.createRange(); // it has a place of its own in its element
    text.selectNode(n);
    let top = (n.nodeType === 1 ? (n as Element) : text).getBoundingClientRect().top;
    for (let p = n.parentElement; p; p = p.parentElement) if (/auto|scroll|hidden|clip/.test(w.getComputedStyle(p).overflowY)) top = Math.max(top, p.getBoundingClientRect().top);
    return Math.abs(Math.max(top, 0) - y) <= 4;
  };

  // Or Chrome says it was elsewhere: it takes what the page scrolled in that frame off the old place. Grown by 516 above and
  // scrolled by 516, a row reads 188 > 704 and was at 704 all the time. Its scroll event comes with the next frame.
  const tops = new WeakMap<Node, number>();
  let scrolls: { by: number; in: Node; at: number }[] = [];
  d.addEventListener("scroll", (e) => {
    const box = e.target as Node, at = w.performance.now(), top = (box === d ? d.scrollingElement! : (box as Element)).scrollTop;
    scrolls = [...scrolls.filter((x) => at - x.at < 5000), { by: top - (tops.get(box) ?? 0), in: box, at }];
    tops.set(box, top);
  }, true);
  const began = w.performance.now();
  const scrolled = (el: Element | null): number => (el ? el.scrollTop + scrolled(el.parentElement) : 0);
  const tookBack = (el: Element, by: number, from: number) => {
    if (from < began) return by > 0 && scrolled(el) >= by - 4; // before anybody listened: it began at the top
    const then = scrolls.find((x) => x.at > from && x.at < from + 1000 && x.in.contains(el));
    return !!then && then.by * by > 0 && Math.abs(then.by) >= Math.abs(by) - 4; // what was above the view is cut off: it came less far
  };

  // The browser's own judgement (https://web.dev/articles/cls); what follows an input within 500 ms is left out by it.
  // A starved browser draws a new size seconds after the page heard of it: what moves first at a new size moved because of that.
  // Not for ever: where nothing moved with the size, the first real jump would pass as that.
  let size = "", sized = -1e9;
  w.addEventListener("resize", () => (sized = w.performance.now()), true);
  new w.PerformanceObserver((list) => {
    const was = size;
    size = `${w.innerWidth} ${w.innerHeight}`;
    if (was && was !== size && w.performance.now() - sized < 30_000) return;
    for (const e of list.getEntries() as any[]) {
      if (e.hadRecentInput || e.value < 0.01 || e.startTime - s.ours < CAUSED) continue;
      // A section around the view that grew above it stays where it is for everybody: what is seen of it begins at the same place.
      const stays = (x: any) => x.currentRect.x === x.previousRect.x && x.currentRect.y === x.previousRect.y;
      const of = (x: any): Element => (x.node.nodeType === 1 ? x.node : x.node.parentElement);
      const moved = e.sources.filter((x: any) => x.node?.isConnected && x.currentRect.width && x.previousRect.width && !stays(x) && isAt(x.node, x.currentRect.y) && !tookBack(of(x), x.currentRect.y - x.previousRect.y, e.startTime) && !wasUnseen(of(x), e.startTime)).map((x: any) => {
        const el = of(x);
        return `${nameOf(el)} jumps by ${Math.round(x.currentRect.x - x.previousRect.x)}, ${Math.round(x.currentRect.y - x.previousRect.y)}`;
      });
      if (moved.length) say(w, "nothingJumps", `on ${w.location.pathname} ${moved[0]} (shift ${e.value.toFixed(3)}, ${Math.round(e.startTime)} ms after loading)`);
    }
  }).observe({ type: "layout-shift", buffered: true });

  // These two leave the demo, for a server that is not there. By mouse or keyboard, a press is a click.
  w.addEventListener("click", (e) => /^(Mock data|Sign out)/.test((e.target as Element).closest("button, a, [role=menuitem], [role=option]")?.textContent?.trim() ?? "") && (e.preventDefault(), e.stopImmediatePropagation()), true);

  w.addEventListener("contextmenu", (e) => w.setTimeout(() => !e.defaultPrevented && !e.shiftKey && say(w, "ourMenuOnly", `the browser's menu opens on ${nameOf(e.target as Element)}`)), true);
  const undone = (e: Event) => {
    const k = e as KeyboardEvent;
    if (e.type === "keydown" ? /^[zy]$/i.test(k.key) && (k.ctrlKey || k.metaKey) : /undo|redo|discard/i.test((e.target as Element | null)?.closest("button, [role=menuitem], [role=option]")?.textContent ?? "")) s.undo = w.performance.now();
  };
  w.addEventListener("keydown", undone, true);
  w.addEventListener("click", undone, true);
  for (const e of ["input", "pointerdown", "keydown", "wheel", "resize", "popstate"]) w.addEventListener(e, () => (s.ours = w.performance.now()), true);
  // What an input causes comes late on a busy computer: the time in which nothing could run is not counted.
  let ran = w.performance.now();
  w.setInterval(() => {
    const now = w.performance.now(), gap = now - ran;
    if (gap > 200 && ran - s.ours < CAUSED) s.ours = Math.min(now, s.ours + gap - 50); // never later than now, and a computer that is always busy gets to the end too
    ran = now;
    // A list that says it still answers to what was typed (Settings, useDeferredValue): its sections move because of that.
    if (now - s.ours < CAUSED && d.querySelector("main [aria-busy=true]:has([data-group])")) s.ours = now;
  }, 50);
  d.addEventListener("focusin", (e) => !(e.target as Element).closest(`[data-modal], ${MENU}`) && (s.focus = e.target as Element));
  d.addEventListener("focusout", (e) => !e.relatedTarget && !d.querySelector(`[data-modal], ${MENU}`) && (s.focus = null));
  w.setInterval(() => d.querySelector(MODAL) && (s.modal = w.performance.now()), 50);

  // A starved browser can run timers for seconds and draw nothing: what leaves with a spring then stays, and that is no fault of the app.
  let undrawn = 0;
  w.setInterval(() => {
    if (!undrawn++) w.requestAnimationFrame(() => (undrawn = 0));
    if (undrawn > 4) s.still = w.performance.now();
  }, 250);

  // Chrome drops the popstate of a Back or Forward that comes while a debugger has the page paused, and Bombadil pauses it
  // to read it: the address changes and the app never hears of it. An entry that was there before is such a step.
  const entries = (w as any).navigation;
  let at: string, known: Set<string>;
  const arrived = () => ((at = entries.currentEntry?.key), (known = new Set(entries.entries().map((e: any) => e.key))));
  arrived();
  w.addEventListener("popstate", arrived, true);
  w.setInterval(() => {
    const key = entries.currentEntry?.key;
    if (key === at) return;
    const lost = known.has(key);
    arrived();
    if (lost) w.dispatchEvent(new w.PopStateEvent("popstate", { state: w.history.state }));
  }, 50);
  return s;
}

/** Says `look`'s sentence once it was the same for `ms`. */
export function watch(w: Win, property: string, ms: number, look: (w: Win) => string | null) {
  const s = seen(w);
  if (s.watches.has(property)) return;
  const state = { key: "", since: 0 };
  s.watches.set(property, state);
  w.setInterval(() => {
    const key = look(w) ?? "";
    if (key !== state.key || s.still > state.since) Object.assign(state, { key, since: w.performance.now() });
    else if (key && w.performance.now() - state.since >= ms) say(w, property, key);
  }, 250);
}

// ---------------------------------------------------------------- what the demo server holds

/** What people made and set, by name, drafts too: no status, no metrics, nothing that changes by itself. */
export function owned(w: Win): Record<string, string> {
  const server = w.__kildMock?.server;
  const out: Record<string, string> = {};
  if (!server) return out;
  const put = (key: string, v: unknown) => (out[key] = JSON.stringify(v) ?? "");
  const t = server.state;
  for (const p of t.projects) put(`project ${p.name}`, [p.id, p.icon, p.description]);
  for (const e of t.environments) {
    put(`environment ${e.name} (${e.id})`, [e.protected, e.headRevision]);
    for (const c of t.changesets[e.id]?.changes ?? []) put(`staged change “${c.summary}” in ${e.name}`, [c.op, c.path, c.after]);
    for (const r of server.draftResources(e.id)) {
      put(`${r.kind} ${r.id} in ${e.name}`, [r.name, r.icon, r.config, r.position, r.volumes.map((v: any) => [v.id, v.mountPath])]);
      for (const v of server.draftVariables(r.id)) if (!v.platform) put(`variable ${v.name} of ${r.id}`, [v.value, v.sealed]);
    }
    for (const v of t.shared?.[e.id] ?? []) put(`shared variable ${v.name} in ${e.name}`, [v.value, v.sealed]);
  }
  for (const c of t.components) put(`component ${c.name} (${c.id})`, [c.config, c.enabled]);
  put("settings", t.settings);
  return out;
}

/** What is live and would be missed: deleting a service only stages that, so the head counts, not the draft. */
export function live(w: Win): string[] {
  const t = w.__kildMock?.server.state;
  if (!t) return [];
  return [
    ...t.projects.map((p: any) => `project ${p.id}`),
    ...t.environments.map((e: any) => `environment ${e.id}`),
    ...Object.entries<any[]>(t.resources).flatMap(([env, list]) => list.map((r) => `${r.kind} ${r.id} of ${env}`)),
    ...t.components.map((c: any) => `component ${c.id}`),
  ];
}

export function changed(before: Record<string, string>, after: Record<string, string>): string | null {
  const keys = [...new Set([...Object.keys(before), ...Object.keys(after)])].filter((k) => before[k] !== after[k]);
  return keys.length ? keys.slice(0, 3).map((k) => `${k} ${!(k in after) ? "went away" : !(k in before) ? "appeared" : "changed"}`).join(", ") : null;
}

// ---------------------------------------------------------------- hands

/** Until nothing loads, nothing is busy and nothing that people own changes, or 4 seconds. */
export async function calm(w: Win, ms = 600) {
  let last = "", since = w.performance.now();
  const end = since + 4000;
  while (w.performance.now() < end) {
    const now = JSON.stringify(owned(w)) + w.location.href + w.document.querySelectorAll("[aria-busy=true], .k-skeleton").length;
    if (now !== last) [last, since] = [now, w.performance.now()];
    else if (w.performance.now() - since >= ms) return;
    await sleep(50);
  }
}

export function press(w: Win, key: string, mods: { ctrl?: boolean; shift?: boolean; alt?: boolean } = {}) {
  seen(w).ours = w.performance.now();
  const init = { key, code: key.length === 1 ? `Key${key.toUpperCase()}` : key, ctrlKey: mods.ctrl, shiftKey: mods.shift, altKey: mods.alt, bubbles: true, cancelable: true };
  const el = w.document.activeElement ?? w.document.body;
  el.dispatchEvent(new w.KeyboardEvent("keydown", init));
  el.dispatchEvent(new w.KeyboardEvent("keyup", init));
}

export function pointer(w: Win, el: Element, type: string, x: number, y: number, button = 0) {
  seen(w).ours = w.performance.now();
  const held = /down|move/.test(type) ? (button === 2 ? 2 : 1) : 0;
  const init = { clientX: x, clientY: y, button: type.endsWith("move") ? -1 : button, buttons: held, bubbles: true, cancelable: true, composed: true, view: w };
  el.dispatchEvent(type.startsWith("pointer") ? new w.PointerEvent(type, { ...init, pointerId: 1, pointerType: "mouse", isPrimary: true }) : new w.MouseEvent(type, { ...init, button }));
}

export function click(w: Win, el: HTMLElement) {
  seen(w).ours = w.performance.now();
  el.click();
}

/** opens: a menu is expected. A busy computer draws it late, and what is looked at then is whether it stays. */
export async function rightClick(w: Win, x: number, y: number, opens = false) {
  const el = w.document.elementFromPoint(x, y);
  if (!el) return null;
  for (const t of ["pointerdown", "mousedown"]) pointer(w, el, t, x, y, 2);
  for (const t of ["pointerup", "mouseup", "contextmenu"]) pointer(w, el, t, x, y, 2);
  for (let i = 0; opens && i < 60 && !w.document.querySelector(MENU); i++) await sleep(50);
  await sleep(60);
  return el;
}

/** Types into a field the way a person does, so that the app hears it. */
export function type(w: Win, el: HTMLElement, text: string) {
  seen(w).ours = w.performance.now();
  el.focus();
  w.document.execCommand("insertText", false, text);
}

/** One of them: the same for the same number, spread over long lists. */
export const any = <T>(list: ArrayLike<T>, pick: number): T | undefined => list[Math.floor((((pick + 1) * 0.618034) % 1) * list.length)];

/** The environment whose canvas this is. */
export const canvasEnv = (w: Win) => /^\/p\/[^/]+\/e\/([^/]+)\/?$/.exec(w.location.pathname)?.[1];
