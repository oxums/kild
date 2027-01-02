// What holds on every page, from docs/12-ui-ux.md and docs/18-ui-design.md.
import { check, never } from "./check.ts";
import { any, calm, changed, click, live, MENU, MODAL, nameOf, owned, press, say, seen, sleep, type, visible, watch, type Win } from "./page.ts";

/** What lies over the page, the topmost last. */
const overlays = (d: Document) => {
  const z = (e: Element) => Number(d.defaultView!.getComputedStyle(e).zIndex) || 0;
  return [...d.querySelectorAll(`${MODAL}, ${MENU}`)].sort((a, b) => z(a) - z(b));
};

// ---------------------------------------------------------------- always

/** What nobody caused moves nothing (docs/18: no layout shift). */
export const nothingJumps = never("nothingJumps");

/** A right click never opens the browser's menu (D32). */
export const ourMenuOnly = never("ourMenuOnly");

/** What is live goes away only after a question ("Dangerous actions require confirmation"). */
let had: string[] = [];
export const nothingLostUnasked = never("nothingLostUnasked", (w) => {
  const now = live(w);
  const gone = had.filter((k) => !now.includes(k));
  const s = seen(w);
  if (now.length && gone.length && w.performance.now() - Math.max(s.modal, s.undo) > 4000) say(w, "nothingLostUnasked", `${gone[0]} went away and nobody was asked`);
  had = now;
});

/** Text for people never holds what a program forgot to fill in. */
const BROKEN = /\bundefined\b|\[object \w+\]|\bNaN\b|\bInvalid Date\b/;
export const noBrokenText = never("noBrokenText", (w) => {
  const text = w.document.createTreeWalker(w.document.body, 4);
  for (let n = text.nextNode(); n; n = text.nextNode()) {
    // An error of somebody's service may say "undefined".
    if (!BROKEN.test(n.nodeValue!) || /rror\b|Cannot read|reading '|is not defined/.test(n.nodeValue!)) continue;
    const el = n.parentElement!;
    // Logs, code and what somebody typed may hold anything.
    if (el.closest("script, style, pre, code, [role=log], .cm-editor, .font-mono, [data-node-id^=note_]") || !visible(el)) continue;
    say(w, "noBrokenText", `“${n.nodeValue!.trim().slice(0, 80)}” in ${nameOf(el.parentElement)}`);
  }
});

/** "Every error message explains what happened, why, and how to fix it": an error toast is never only a title, and no error is an exception. */
const RAW = /TypeError|ReferenceError|is not a function|Cannot read prop|Failed to fetch|NetworkError|Unexpected token|JSON\.parse|status code \d/;
export const errorsExplain = never("errorsExplain", (w) => {
  for (const el of w.document.querySelectorAll<HTMLElement>("[role=alert]")) {
    const text = (el.innerText ?? "").trim();
    if (!text || !visible(el)) continue;
    if (RAW.test(text)) say(w, "errorsExplain", `an exception as an error message: “${text.slice(0, 160)}”`);
    else if (el.closest("section[aria-label=Notifications]") && !el.querySelector(".text-pretty")) say(w, "errorsExplain", `only a title, no why and no way out: “${text.slice(0, 160)}”`);
  }
});

const inSight = (w: Win, el: Element) => {
  const r = el.getBoundingClientRect();
  return r.bottom > 0 && r.top < w.innerHeight && r.right > 0 && r.left < w.innerWidth;
};

/** A spinner or a placeholder ends, also when its request failed. */
export const loadingEnds = never("loadingEnds", (w) =>
  watch(w, "loadingEnds", 12_000, () => {
    // A button behind a question waits for the answer, not for the network.
    const el = [...(overlays(w.document).filter((o) => o.matches(MODAL)).at(-1) ?? w.document).querySelectorAll<HTMLElement>("[aria-busy=true], .k-skeleton, .ld-fill, .ld-scan, [data-k-waits]")].find((x) => (visible(x) || x.matches("[data-k-waits]")) && inSight(w, x)); // what waits for its place (src/ui/in-order.ts) comes too
    if (!el) return null;
    const row = el.closest("[id], [data-setting], button, li, tr, section, [role=dialog]");
    return `on ${w.location.pathname} ${nameOf(row ?? el.parentElement)}${row?.id ? ` #${row.id}` : ""} loads for 12 s`;
  }),
);

/** What is typed into a password field, and what the server keeps secret, is never in the page again. */
const CANARY = "Canary-7f3a91";
export const noSecretShown = never("noSecretShown", (w) => {
  const d = w.document;
  const kept = Object.values<Record<string, string>>(w.__kildMock?.server.state.secrets ?? {}).flatMap((s) => Object.values(s)).filter((v) => v.length > 6);
  const html = d.body.innerHTML;
  const holds = (e: Element, secret: string) => [...e.attributes].some((a) => a.value.includes(secret)) || [...e.childNodes].some((n) => n.nodeType === 3 && n.nodeValue!.includes(secret));
  for (const secret of [CANARY, ...kept]) {
    // React copies what a field holds into its attribute, so fields are looked at below.
    const at = html.includes(secret) && [...d.body.querySelectorAll("*:not(input, textarea)")].find((e) => holds(e, secret));
    if (at) say(w, "noSecretShown", `${secret.slice(0, 6)}… is in the page at ${w.location.pathname}, in a ${at.tagName.toLowerCase()}`);
    if (decodeURIComponent(w.location.href).includes(secret)) say(w, "noSecretShown", `${secret.slice(0, 6)}… is in the address`);
    for (const f of d.querySelectorAll<HTMLInputElement>("input:not([type=password]), textarea"))
      // The eye beside a password field shows what was just typed there: asked for.
      if (f.value.includes(secret) && !f.parentElement?.querySelector("button[aria-label*=ide], button[aria-pressed]")) say(w, "noSecretShown", `${secret.slice(0, 6)}… is in ${nameOf(f)}`);
  }
});
export const secret = check(
  "typeSecret",
  (d) => !!d.querySelector("input[type=password]"),
  async (d, w, pick) => {
    const top = overlays(d).filter((o) => o.matches(MODAL)).at(-1) ?? d; // behind the palette nobody types into a field
    const f = [...top.querySelectorAll<HTMLInputElement>("input[type=password]")].find(visible);
    if (f && !f.value) type(w, f, CANARY);
    return null;
  },
).action;

/** After Tab you see where the keyboard is (WCAG 2.4.7). */
export const focusShows = never("focusShows", (w, last) => {
  const el = w.document.activeElement as HTMLElement | null;
  if (!/"code":9\b/.test(last ?? "") || !el || el === w.document.body) return;
  const r = el.getBoundingClientRect();
  if (el.closest("iframe, .cm-editor, [data-keeps-keys]")) return;
  const drawn = (x: Element | null | undefined) => {
    if (!x) return false;
    const c = w.getComputedStyle(x);
    return (c.outlineStyle !== "none" && parseFloat(c.outlineWidth) > 0) || /inset|0px 0px 0px [1-9]/.test(c.boxShadow) || x.hasAttribute("data-highlighted");
  };
  const near = [el, el.parentElement, el.parentElement?.parentElement, el.nextElementSibling, el.firstElementChild];
  // A search field over a list that is always open: the row it is on shows it. Where nothing matches, there is no row.
  const list = el.role === "combobox" && w.document.getElementById(el.getAttribute("aria-controls") ?? "");
  const row = list && list.querySelector("[aria-selected=true]");
  const colours = (x: Element) => [x, x.firstElementChild].map((y) => y && w.getComputedStyle(y).backgroundColor).join(); // some lists mark the row with a layer in it
  const marks = list && (row ? drawn(row) || colours(row) !== colours(list.querySelector("[role=option]:not([aria-selected=true])") ?? list) : !list.querySelector("[role=option]"));
  const tell = () => {
    if (!marks && !near.some(drawn)) say(w, "focusShows", `nothing shows that ${nameOf(el)} has the focus`);
    // An unseen field (a colour, a radio) is drawn by what lies around it.
    else if (r.width > 2 && el.tagName !== "INPUT" && !visible(el)) say(w, "focusShows", `the focus is on ${nameOf(el)}, which nobody sees`);
  };
  // What fades in, a ring too, gets its time: in frames, since a busy browser draws few of them.
  let frames = 30;
  const later = () => w.document.activeElement === el && (frames-- ? w.requestAnimationFrame(later) : tell());
  if (marks || near.some(drawn) || near.some((x) => x?.getAnimations().length)) later();
  else tell();
});

/** Text stands out from what is behind it, in every theme. 3:1 is the least anybody calls readable (WCAG 1.4.3 for large text). */
const LEAST = 3;
let ctx: OffscreenCanvasRenderingContext2D | undefined;
const known = new Map<string, number[]>();
const looked = new WeakMap<Element, string>();
let themeWas = "", themeSince = 0;
export const textReadable = never("textReadable", (w) => {
  const d = w.document;
  ctx ??= new w.OffscreenCanvas(1, 1).getContext("2d", { willReadFrequently: true })!;
  const rgba = (css: string) => {
    let c = known.get(css);
    if (!c && ctx) {
      ctx.clearRect(0, 0, 1, 1);
      ctx.fillStyle = css;
      ctx.fillRect(0, 0, 1, 1);
      known.set(css, (c = [...ctx.getImageData(0, 0, 1, 1).data].map((v) => v / 255)));
    }
    return c!;
  };
  const over = (top: number[], alpha: number, under: number[]) => under.map((u, i) => top[i]! * alpha + u * (1 - alpha));
  const light = (c: number[]) => [0.2126, 0.7152, 0.0722].reduce((sum, k, i) => sum + k * (c[i]! <= 0.04045 ? c[i]! / 12.92 : ((c[i]! + 0.055) / 1.055) ** 2.4), 0);
  if (!d.documentElement.dataset.theme) return; // no page of ours
  const theme = d.documentElement.dataset.theme + (d.documentElement.dataset.palette ? ` ${d.documentElement.dataset.palette}` : "");
  if (theme !== themeWas || w.performance.now() < themeSince) [themeWas, themeSince] = [theme, w.performance.now()];
  const moving = new Set(d.getAnimations().filter((a) => a.playState === "running").map((a) => (a.effect as KeyframeEffect).target));
  const text = d.createTreeWalker(d.body, 4);
  let left = 150;
  for (let n = text.nextNode(); n && left; n = text.nextNode()) {
    const el = n.parentElement!;
    if (looked.get(el) === theme || n.nodeValue!.trim().length < 2) continue;
    left--;
    if (!visible(el) || el.closest("script, style, svg, textarea, :disabled, [aria-disabled=true], [data-disabled=true], [aria-hidden=true], .cm-editor, .sr-only")) continue;
    let alpha = 1, still = true;
    const layers: number[][] = [];
    for (let x: Element | null = el; x; x = x.parentElement) {
      const c = w.getComputedStyle(x);
      if (moving.has(x) || c.backgroundImage !== "none" || c.filter !== "none" || c.mixBlendMode !== "normal") still = false;
      alpha *= Number(c.opacity);
      const bg = rgba(c.backgroundColor);
      if (!layers.length || layers.at(-1)![3]! < 1) layers.push(bg);
    }
    if (!still || alpha < 1) continue; // on its way in or out, or over a picture
    if (w.performance.now() - themeSince < 1000) return; // colours are on their way to the new theme
    looked.set(el, theme);
    const under = layers.reverse().reduce((u, c) => over(c, c[3]!, u), [0, 0, 0]);
    const color = rgba(w.getComputedStyle(el).color);
    const [a, b] = [light(over(color, color[3]!, under)), light(under)];
    const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
    const hex = (c: number[]) => `#${c.slice(0, 3).map((v) => Math.round(v * 255).toString(16).padStart(2, "0")).join("")}`;
    if (ratio < LEAST) say(w, "textReadable", `${hex(over(color, color[3]!, under))} on ${hex(under)} is ${ratio.toFixed(1)}:1 in ${theme}, at “${n.nodeValue!.trim().slice(0, 30)}” (${/text-[a-z]+(-[a-z]+)*/.exec(el.className)?.[0] ?? el.tagName})`);
  }
});

// ---------------------------------------------------------------- checks

/** Esc closes what is on top, changes nothing, and the keyboard is back where it was. */
const esc = check(
  "escOnlyCloses",
  (d) => overlays(d).length > 0,
  async (d, w, pick) => {
    await calm(w); // a page that slides in is not read half
    const top = overlays(d).at(-1);
    if (!top) return null;
    const name = nameOf(top);
    const from = seen(w).focus as HTMLElement | null;
    const last = overlays(d).length === 1;
    const before = owned(w);
    // One Esc may also go back a step, empty the search field or close a hint or a list, but each has to do something.
    // A question that opens over it ("Discard your changes?") is the answer: one more Esc would take that back.
    const buttons = () => top.querySelectorAll("button").length;
    const shaken = () => top.querySelector(".k-shake"); // a new one each time: it asks already, and says so again
    const shook = shaken();
    const offered = buttons();
    const says = () => d.querySelectorAll("[data-open], [role=listbox], [role=tooltip]").length + (top as HTMLElement).innerText + [...top.querySelectorAll("input, textarea")].map((f) => (f as HTMLInputElement).value).join("|") + (d.activeElement && nameOf(d.activeElement)); // or leads out of a search field
    for (let i = 0, was = ""; i < 4 && top.isConnected && overlays(d).at(-1) === top && was !== (was = says()); i++) {
      press(w, "Escape");
      await calm(w);
    }
    const diff = changed(before, owned(w));
    if (diff) return `Esc in ${name}: ${diff}`;
    // A dialog with something that is shown only once asks first: it offers one more answer now. "Copied" on a button is none.
    if (top.isConnected && top.matches(`${MODAL}, ${MENU}`) && overlays(d).at(-1) === top && buttons() <= offered && (!shaken() || shaken() === shook)) return `Esc does not close ${name}`;
    if (last && !overlays(d).length && d.activeElement === d.body && from?.isConnected && visible(from) && !from.matches(":disabled")) return `after Esc in ${name} the keyboard is nowhere, it was on ${nameOf(from)}`;
    return null;
  },
);
export const escOnlyCloses = esc.property;

/** Cancel and Close change nothing. */
const cancels = (d: Document) => [...(overlays(d).filter((o) => o.matches(MODAL)).at(-1)?.querySelectorAll<HTMLElement>("button") ?? [])].filter((b) => /^(cancel|close|keep .*|not now)$/i.test(b.getAttribute("aria-label") ?? b.textContent!.trim()) && visible(b));
const no = check(
  "cancelChangesNothing",
  (d) => cancels(d).length > 0,
  async (d, w, pick) => {
    const b = any(cancels(d), pick)!;
    const name = nameOf(b);
    const before = owned(w);
    click(w, b);
    await calm(w);
    const diff = changed(before, owned(w));
    return diff ? `${name}: ${diff}` : null;
  },
);
export const cancelChangesNothing = no.property;

/** What is red in a menu asks first, can be undone, or is only staged. */
const red = (d: Document) => [...d.querySelectorAll<HTMLElement>(`${MENU} [data-danger]:not([aria-disabled=true])`)];
const danger = check(
  "dangerAsks",
  (d) => red(d).length > 0,
  async (d, w, pick) => {
    const row = any(red(d), pick)!;
    const name = nameOf(row);
    const was = new Set(d.querySelectorAll("section[aria-label=Notifications] [role=status]"));
    const before = owned(w);
    const open = d.querySelectorAll(MODAL).length;
    click(w, row);
    await calm(w);
    if (d.querySelectorAll(MODAL).length > open || d.querySelector(MENU)) return null; // it asks, or a second menu does
    const said = [...d.querySelectorAll<HTMLElement>("section[aria-label=Notifications] [role=status]")].filter((t) => !was.has(t));
    if (said.some((t) => /\bUndo\b/.test(t.innerText))) return null;
    const after = owned(w);
    if (Object.keys(after).some((k) => k.startsWith("staged change") && !(k in before))) return null;
    const diff = changed(before, after) ?? said.map((t) => t.innerText.split("\n")[0]).find((t) => /deleted|removed|revoked|disconnected|signed out|cleared|stopped/i.test(t!));
    return diff ? `${name} asked nothing and has no Undo: ${diff}` : null;
  },
);
export const dangerAsks = danger.property;

/** A connection that drops or a server that fails takes nothing that was typed. */
const fault = check(
  "typedTextStays",
  (d, w) => !!w.__kildMock && !d.querySelector(MENU) && !!d.querySelector("input:not([type]), input[type=text], input[type=search], textarea"),
  async (d, w, pick) => {
    const open = overlays(d).filter((o) => o.matches(MODAL)).at(-1) ?? d; // nobody reaches a field behind a dialog
    const typed = d.activeElement?.matches("input, textarea") ? (d.activeElement as HTMLInputElement) : any([...open.querySelectorAll<HTMLInputElement>("input:not([type]), input[type=text], input[type=search], textarea")].filter((f) => visible(f) && !f.disabled && !f.readOnly), pick);
    if (!typed) return null;
    if (!typed.value) type(w, typed, "kept");
    await calm(w, 400);
    if (!typed.isConnected) return null; // typing led elsewhere
    const text = typed.value, name = nameOf(typed), how = any(["drop", "resync", "goodbye", "fail"], pick)!;
    if (how === "fail") w.__kildMock.fail(1);
    w.__kildMock[how === "fail" ? "resync" : how]();
    await sleep(1500);
    w.__kildMock.fail();
    await calm(w);
    if (!typed.isConnected) return `after ${how} the field ${name} is gone, and “${text.slice(0, 30)}” with it`;
    return typed.value === text ? null : `after ${how} ${name} says “${typed.value.slice(0, 30)}”, not “${text.slice(0, 30)}”`;
  },
);
export const typedTextStays = fault.property;

/** A refresh that fails takes nothing off the page (docs/12): one note says that it is old, until it works again. */
const refresh = check(
  "contentStays",
  (d, w) => quiet(d, w) && !d.querySelector("main [aria-busy=true], main .k-skeleton"),
  async (d, w) => {
    const errors = () => [...d.querySelectorAll<HTMLElement>("main [role=alert], main h2, main p")].filter((e) => visible(e) && /The server is busy|Simulated failure/.test(e.innerText)).length;
    const note = () => /Couldn't refresh/.test(d.body.innerText);
    const from = w.location.href, before = errors();
    w.__kildMock.fail(1);
    w.__kildMock.refresh();
    await sleep(6000); // it asks three times before it gives up
    const wrong = w.location.href === from && errors() > before ? `a failed refresh of ${w.location.pathname} shows its error in place of what was there` : null;
    w.__kildMock.fail();
    w.__kildMock.refresh();
    for (let i = 0; i < 60 && note(); i++) await sleep(100);
    return wrong ?? (note() ? `${w.location.pathname} says it is old after it was loaded again` : null);
  },
);
export const contentStays = refresh.property;

// ---------------------------------------------------------------- the same view again

const KEY = "kild.bombadil.view";

/** What makes a view this view and not another: the address has to lead to all of it ("Every view has a URL"). */
function view(w: Win): Record<string, string> {
  const d = w.document;
  const all = (sel: string) => [...d.querySelectorAll<HTMLElement>(sel)].filter((e) => e.checkVisibility({ visibilityProperty: true }) || !!e.closest("[data-k-waits]")); // what waits for its place, or only begins to fade in, is there
  const u = new URL(w.location.href);
  for (const k of ["mock", "mockSeed", "mockSetting", "mockState", "vp"]) u.searchParams.delete(k);
  return {
    address: decodeURIComponent(u.pathname + u.search + u.hash),
    theme: `${d.documentElement.dataset.theme} ${d.documentElement.dataset.palette ?? ""}`,
    heading: all("h1").map((h) => h.textContent).join(", "), // innerText has nothing while it waits
    "selected tab": all("[role=tab][aria-selected=true]").map((t) => t.textContent!.trim() || t.getAttribute("aria-label")).join(", "),
    "open panel": all("section[aria-label$=' panel']").map((p) => p.getAttribute("aria-label")).join(", "),
  };
}
const differs = (a: Record<string, string>, b: Record<string, string>) => {
  const k = Object.keys(a).find((x) => a[x] && a[x] !== b[x]); // what was empty may not have been there yet
  return k ? `${k} was “${a[k]!.slice(0, 80)}” and is “${b[k]!.slice(0, 80)}”` : null;
};
const quiet = (d: Document, w: Win) => overlays(d).length === 0 && !d.querySelector("[role=dialog][data-open]") && !!d.querySelector("main")?.textContent?.trim() && !!w.__kildMock;

/** A reload, and the address in a new tab, show the same view. */
const again = check("sameViewAgain", quiet, async (_d, w, pick) => {
  w.sessionStorage.setItem(KEY, JSON.stringify(view(w)));
  if (pick % 2) w.history.replaceState(null, "", w.location.href); // a copied link has no state
  w.setTimeout(() => w.location.reload(), 0);
  return null;
});
const judge = check("judge", (_d, w) => !!w.sessionStorage.getItem(KEY), async (d, w, pick) => {
  const from = w.performance.now();
  const was = JSON.parse(w.sessionStorage.getItem(KEY)!);
  w.sessionStorage.removeItem(KEY);
  for (let i = 0; i < 40 && differs(was, view(w)); i++) await sleep(100);
  const diff = differs(was, view(w));
  if (diff && seen(w).still < from) say(w, "sameViewAgain", `after a reload of ${was.address}: ${diff}`);
  void d;
  return null;
});
export const sameViewAgain = again.property;

/** Back and Forward end where they started. */
const back = check(
  "backAndForward",
  (d, w) => {
    const n = (w as any).navigation;
    return quiet(d, w) && !!n?.entries()[n.currentEntry.index - 1]?.sameDocument;
  },
  async (_d, w) => {
    const was = view(w);
    seen(w).ours = w.performance.now();
    w.history.back();
    await calm(w, 1200); // what the page writes into its address when it comes ends a Forward that is still under way
    seen(w).ours = w.performance.now();
    w.history.forward();
    await calm(w);
    for (let i = 0; i < 40 && differs(was, view(w)); i++) await sleep(100); // a page that is still fetched
    const diff = differs(was, view(w));
    return diff ? `Back and Forward from ${was.address}: ${diff}` : null;
  },
);
export const backAndForward = back.property;

export const checks = { esc: esc.action, no: no.action, danger: danger.action, fault: fault.action, refresh: refresh.action, again: again.action, judge: judge.action, back: back.action };
/** A view waits to be compared: nothing else may happen first. */
export { KEY as VIEW };
