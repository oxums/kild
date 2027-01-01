// What Bombadil does in the app. Its defaults click, type and scroll; the rest is what Kild has besides: right clicks,
// the keyboard, the palette, a connection that drops, a server that fails.
import { actions, extract, weighted, registerCustomAction } from "@antithesishq/bombadil/browser";
import { clicks, hovers, inputs, scroll, navigation } from "@antithesishq/bombadil/browser/defaults/actions";
import { act } from "./check.ts";
import { onCanvas } from "./canvas.ts";
import { checks, secret, VIEW } from "./everywhere.ts";
import { any, MENU, MODAL, rightClick, sleep, visible, type Win } from "./page.ts";

const loaded = (d: Document) => !!d.querySelector("#root")?.textContent?.trim();
const ready = extract((s) => loaded(s.document));
const arrive = registerCustomAction("arrive", async (d) => {
  for (let i = 0; i < 200 && !loaded(d); i++) await sleep(50);
  await sleep(300);
});
// "Mock data" leaves the demo for a server that is not there.
const inDemo = clicks.filter((a) => !/^(Mock data|Sign out)/.test(JSON.stringify(Object.values(a)[0]?.fingerprint?.textContent ?? "").slice(1)));
const look = registerCustomAction("look", (_d, _w, ms: number) => sleep(ms));

const right = act("rightClick", (d) => !d.querySelector(MODAL), async (d, w, pick) => {
  const all = [...d.querySelectorAll<HTMLElement>("[data-node-id], [data-select-id], main li, main tr, main button, [role=tabpanel] li, [role=application], nav button, h1")].filter(visible);
  const el = any(all, pick);
  const r = el?.getBoundingClientRect();
  if (r) await rightClick(w, r.left + Math.min(40, r.width / 2), r.top + Math.min(20, r.height / 2));
});
const pick = act("pickFromMenu", (d) => !!d.querySelector(MENU), async (d, _w, pick) => {
  const rows = [...d.querySelectorAll<HTMLElement>(`${MENU} [role^=menuitem]:not([aria-disabled=true])`)];
  any(rows, pick)?.click();
  await sleep(150);
});

const key = (code: number, mods = {}) => ({ PressKey: { code, ...mods } });
const typing = extract((s) => /^(INPUT|TEXTAREA|SELECT)$/.test(s.document.activeElement?.tagName ?? ""));
const palette = extract((s) => !!s.document.querySelector("[cmdk-root]"));
const WORDS = ["settings", "theme", "metrics", "errors", "nodes", "backups", "tokens", "cache", "template", "redis", "variables", "deploy", "duplicate", "environment", "sandbox", "coding", "dashboard", "monitor", "webhook", "audit", "team", "doctor", "update", "export", "note", "undo", "flags", "traces"];
const keys = actions(() =>
  palette.current
    ? [...WORDS.map((w) => ({ TypeText: { text: { Regexp: w } } })), ...Array.from({ length: 30 }, () => key(13)), ...Array.from({ length: 8 }, () => key(40))]
    : [key(75, { ctrl: true }), key(9), key(9), key(9, { shift: true }), key(13), key(27), ...(typing.current ? [] : [key(40), key(38), key(37), key(39), key(65), key(78), key(90, { ctrl: true }), key(46), key(191, { shift: true }), key(84, { shift: true, alt: true }), key(49, { shift: true })])],
);

const mock = (w: Win) => !!w.__kildMock;
const faults = weighted([
  [3, act("dropConnection", (_d, w) => mock(w), async (_d, w) => w.__kildMock.drop(), [0])],
  [2, act("resync", (_d, w) => mock(w), async (_d, w) => w.__kildMock.resync(), [0])],
  [1, act("crashComponent", (_d, w) => mock(w), async (_d, w) => w.__kildMock.crash(), [0])],
  [2, act("failRequests", (_d, w) => mock(w), async (_d, w) => {
    w.__kildMock.fail(0.5);
    w.setTimeout(() => w.__kildMock.fail(), 3000);
  }, [0])],
]);

const sizes = actions(() => [{ SetViewport: { width: 1440, height: 900 } }, { SetViewport: { width: 1440, height: 900 } }, { SetViewport: { width: 1024, height: 768 } }, { SetViewport: { width: 390, height: 844 } }]);

const waiting = extract((s) => !!s.window.sessionStorage.getItem(VIEW));
const arriving = actions(() => (ready.current ? [] : [arrive()]));
// Bombadil goes on when the address changes, also while an action of ours is not through.
const acting = extract((s) => !!(s.window as Win).__seen?.acting);
const wandering = weighted([
  [45, actions(() => [60, 120, 180, 300, 480].map((ms) => look(ms)))],
  [40, inDemo], [10, inputs], [4, scroll], [3, hovers], [2, navigation],
  [14, keys], [6, right], [14, pick], [3, faults], [1, sizes], [3, secret],
]);
const judging = weighted([
  [3, checks.esc], [3, checks.no], [8, checks.danger], [2, checks.fault], [1, checks.again], [1, checks.back],
  [2, onCanvas.menu], [2, onCanvas.drag], [3, onCanvas.discard],
]);

export const all = weighted([
  [1, arriving],
  [1, actions(() => (acting.current ? [look(100)] : []))],
  [1, checks.judge.when(() => ready.current && !acting.current)],
  [1, weighted([[7, wandering], [1, judging]]).when(() => ready.current && !waiting.current && !acting.current)],
]);
