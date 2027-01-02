// Architecture export (P2b, D452): the canvas as SVG, PNG, Mermaid or JSON.
// Pure builders from an ExportModel (gathered by ExportDialog.tsx), so they are
// unit-tested and the same model feeds every format.
//
// A picture for a README: everything drawn is measured first and the picture is
// its bounding box plus a margin, as Excalidraw and tldraw export
// (https://docs.excalidraw.com/docs/@excalidraw/excalidraw/api/utils/export,
// https://tldraw.dev/sdk-features/image-export). Cards say what a service is
// (icon, name, addresses, volumes) and never how it does. The canvas is only
// stretched, evenly on each axis, until the longest name fits: what did not
// overlap still does not, and what was left of something still is. Wires go
// around the cards (export-route.ts). Mermaid follows the flowchart syntax
// (https://mermaid.js.org/syntax/flowchart.html).
import { union, type Pt, type Rect } from "./engine/math";
import { route } from "./export-route";
import { centre, corners, FOLDER, folderPath, groupAt } from "./groups-geom";
import { parseNote, plainInline, type Block } from "./notes-md";

export type ExportFormat = "png" | "svg" | "mermaid" | "json";

export interface ExportNode extends Rect {
  id: string;
  name: string;
  kind: string;
  /** Colour of the wires that lead here (#rrggbb). */
  color: string;
  url?: string;
  /** Further public addresses behind `url`. */
  more?: number;
  /** Public TCP and UDP addresses, "host:port". */
  tcp?: string[];
  /** Private address, e.g. "api.internal:8080". */
  internal?: string;
  volumes?: { name: string; size?: string }[];
  /** A closed group: the names of what is in it. Drawn as a folder in its `color`. */
  contains?: string[];
}
export interface ExportWire {
  a: string;
  b: string;
  /** Variable references (solid) or traffic only (dashed). */
  refs: boolean;
  traffic: boolean;
  label?: string;
}
export interface ExportNote extends Rect {
  id: string;
  color: string;
  text: string;
}
export interface ExportGroup extends Rect {
  id: string;
  title: string;
  color: string;
}
export interface ExportModel {
  title: string;
  nodes: ExportNode[];
  wires: ExportWire[];
  notes: ExportNote[];
  groups: ExportGroup[];
}

/** Width of a text in px. */
export type Measure = (text: string, size: number, bold: boolean) => number;

export interface ExportOptions {
  notes: boolean;
  ports: boolean;
  volumes: boolean;
  privateWires: boolean;
  publicEntry: boolean;
  background: boolean;
  grid: boolean;
  padding: number;
  font: string;
}

/** What moves something in the picture; the rest is paint. */
export type LayoutOptions = Omit<ExportOptions, "background" | "grid" | "font">;

/** What the browser adds (export-assets.ts): real icons, the fonts, real text widths. */
export interface ExportAssets {
  /** Card or group id → markup in a 24-unit box. */
  icons: Map<string, string>;
  /** @font-face rules with the fonts inside. */
  fontCss: string;
  measure: Measure;
}

/** Theme colours the SVG is painted with (resolved from tokens by the caller). */
export interface ExportPalette {
  canvas: string;
  surface: string;
  line: string;
  fg: string;
  muted: string;
  gridDot: string;
  noteFg: string;
  /** Note colour name → paper colour. */
  notes: Record<string, string>;
  /** How opaque a group of this colour is. */
  tint?(color: string): number;
}

// oxlint-disable-next-line no-control-regex -- not allowed in XML, and a name may hold anything
export const esc = (s: string) => s.replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ufffe\uffff]/g, "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
const r1 = (n: number) => Math.round(n * 10) / 10;

/** The model cut down to what the options show (selection already applied by the gatherer). */
export function visible(m: ExportModel, o: Pick<ExportOptions, "notes" | "privateWires">): ExportModel {
  const ids = new Set(m.nodes.map((n) => n.id));
  return { ...m, notes: o.notes ? m.notes : [], wires: o.privateWires ? m.wires.filter((w) => ids.has(w.a) && ids.has(w.b)) : [] };
}

// ---- text ----

/** Average glyph widths, for tests and until the font is there. */
export const roughly: Measure = (t, size, bold) => [...t].reduce((n, c) => n + (c.charCodeAt(0) > 0x2e7f ? 1 : 0.56), 0) * size * (bold ? 1.06 : 1);

const graphemes = (t: string) => Array.from(new Intl.Segmenter().segment(t), (x) => x.segment);

/** How many of `g` from `at` on fit. Few measurements however long the text is: a note may be one word of 20,000 letters. */
function take(g: readonly string[], at: number, fits: (t: string) => boolean): number {
  const ok = (n: number) => fits(g.slice(at, at + n).join(""));
  let lo = 0;
  let hi = 1;
  while (at + hi <= g.length && ok(hi)) hi = (lo = hi) * 2;
  hi = Math.min(hi, g.length - at + 1);
  while (hi - lo > 1) {
    const mid = (lo + hi) >> 1;
    if (ok(mid)) lo = mid;
    else hi = mid;
  }
  return lo;
}

/** `text` cut to `width` with … at the end; whole graphemes only, so an emoji is never halved. */
function cut(text: string, width: number, size: number, bold: boolean, measure: Measure): string {
  if (measure(text, size, bold) <= width) return text;
  const g = graphemes(text);
  return g.slice(0, take(g, 0, (t) => measure(t + "…", size, bold) <= width)).join("").trimEnd() + "…";
}

/** Lines no wider than `width`: broken at spaces, else after - . _ / : and only then inside a word. The last of `max` lines ends in …. */
export function wrap(text: string, width: number, size: number, bold: boolean, measure: Measure, max = Infinity): string[] {
  const fits = (t: string) => measure(t, size, bold) <= width;
  const pieces = text.split(/(\s+)|(?<=[-._/:])/).filter(Boolean);
  const out: string[] = [];
  let cur = "";
  for (const [i, piece] of pieces.entries()) {
    if (fits((cur + piece).trimEnd())) cur += piece;
    else {
      if (cur.trim()) out.push(cur.trimEnd());
      if (out.length >= max) {
        out[max - 1] = cut(cur + pieces.slice(i).join(""), width, size, bold, measure);
        return out;
      }
      cur = piece.trimStart();
      if (fits(cur)) continue;
      const g = graphemes(cur);
      for (let at = 0; ; ) {
        const n = Math.max(1, take(g, at, fits)); // a glyph wider than the line has one of its own
        cur = g.slice(at).join("");
        if (at + n >= g.length) break;
        if (out.length + 1 >= max) return [...out, cut(cur + pieces.slice(i + 1).join(""), width, size, bold, measure)];
        out.push(g.slice(at, at + n).join(""));
        at += n;
      }
    }
  }
  if (cur.trim()) out.push(cur.trimEnd());
  return out;
}

/** A note's text in lines, `max` at most: more than its paper holds is never drawn. */
function noteLines(blocks: Block[], width: number, size: number, measure: Measure, max: number): { text: string; bold: boolean; scale: number; indent: number }[] {
  const out: { text: string; bold: boolean; scale: number; indent: number }[] = [];
  for (const b of blocks) {
    if (out.length >= max) break;
    if (b.type === "hr") continue;
    if (b.type === "code") {
      for (const l of b.text.split("\n").slice(0, max)) out.push({ text: cut(l.replace(/ /g, "\u00a0"), width, size * 0.9, false, measure), bold: false, scale: 0.9, indent: 0 });
      continue;
    }
    const bold = b.type === "h";
    const scale = b.type === "h" ? [1.45, 1.2, 1.05][b.level - 1]! : 1;
    const prefix = b.type === "li" ? `${b.checked === true ? "☑ " : b.checked === false ? "☐ " : b.ordered !== null ? `${b.ordered}. ` : "• "}` : "";
    const indent = b.type === "li" ? Math.min(b.depth * 14, width / 2) : 0;
    for (const l of wrap(prefix + plainInline(b.inlines), width - indent, size * scale, bold, measure, max - out.length)) out.push({ text: l, bold, scale, indent });
  }
  return out;
}

// ---- layout ----

const PAD = 16; // inside a card
const ICON = 22;
const ICON_GAP = 10;
const NAME = { size: 15, line: 20, max: 3 };
const ADDR = { size: 12, line: 17, max: 2 };
const VOL = { size: 11.5, line: 24 };
const CARD_W = { min: 224, max: 320 };
const GROUP = { pad: 12, header: 30, title: 13, icon: 15 + FOLDER.gap, corners: corners(16, 16, 12, 30) };
const NOTE = { pad: 14, size: 13 };
const INTERNET = { w: 124, h: 38, gap: 64 };

export interface PicCard extends Rect {
  node: ExportNode;
  name: string[];
  addresses: string[];
  volumes: { name: string; size?: string }[];
  /** A closed group: how wide its tab is. */
  tab?: number;
}
export interface PicWire {
  points: Pt[];
  /** From the Internet: drawn in the text colour. */
  entry: boolean;
  dashed: boolean;
  color?: string;
}
export interface Picture {
  cards: PicCard[];
  groups: (ExportGroup & { label: string; labelAt: Pt; tab: number })[];
  notes: ExportNote[];
  internet: Rect | null;
  wires: PicWire[];
  /** The whole picture, margin included. */
  box: Rect;
}

const hit = (a: Rect, b: Rect) => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
const host = (url: string) => url.replace(/^https?:\/\//, "").replace(/\/$/, "");

/** The name of a group of this width, and its tab. */
function folderTab(title: string, w: number, measure: Measure) {
  const rest = 2 * FOLDER.inset + GROUP.icon;
  const label = cut(title, Math.max(0, w - rest - GROUP.corners.body - GROUP.corners.bend), GROUP.title, true, measure);
  return { label, tab: measure(label, GROUP.title, true) + rest };
}

/** Everything in its place. Nothing drawn lies outside `box`, and no wire crosses a card that is not its own. */
export function layout(model: ExportModel, o: LayoutOptions, measure: Measure = roughly): Picture {
  const m = visible(model, o);

  // What each card says, and how wide the widest has to be.
  const says = m.nodes.map((n) => ({
    node: n,
    addresses: n.contains ? [n.contains.join(", ") || "Empty"] : o.ports ? [...(n.url ? [host(n.url) + (n.more ? ` +${n.more}` : "")] : []), ...(n.tcp ?? []), ...(n.internal ? [n.internal] : [])] : [],
    volumes: o.volumes ? (n.volumes ?? []) : [],
  }));
  const wish = Math.max(
    CARD_W.min,
    ...says.filter((c) => !c.node.contains).flatMap((c) => [
      measure(c.node.name, NAME.size, true) + ICON + ICON_GAP,
      ...c.addresses.map((a) => measure(a, ADDR.size, false)),
      ...c.volumes.map((v) => measure(v.name, VOL.size, false) + (v.size ? measure(v.size, VOL.size, false) + 12 : 0) + 20),
    ].map((w) => w + 2 * PAD + 2)),
  );
  const cardW = Math.max(1, ...m.nodes.map((n) => n.w));
  const sx = Math.max(1, Math.min(wish, CARD_W.max) / cardW);
  const drawn = says.map((c) => {
    const w = Math.round(c.node.w * sx);
    if (c.node.contains) {
      const f = folderTab(c.node.name, w, measure);
      const addresses = wrap(c.addresses[0]!, w - 2 * PAD, ADDR.size, false, measure, ADDR.max);
      return { ...c, name: [f.label], tab: f.tab, addresses, w, h: GROUP.header + 2 * GROUP.pad + addresses.length * ADDR.line };
    }
    const name = wrap(c.node.name || "Unnamed", w - 2 * PAD - ICON - ICON_GAP, NAME.size, true, measure, NAME.max);
    const addresses = c.addresses.flatMap((a) => wrap(a, w - 2 * PAD, ADDR.size, false, measure, ADDR.max));
    const h = 2 * PAD + Math.max(ICON, name.length * NAME.line) + (addresses.length ? 6 + addresses.length * ADDR.line : 0) + (c.volumes.length ? 4 + c.volumes.length * VOL.line : 0);
    return { ...c, name, addresses, w, h };
  });
  // Cards need less height here than on the canvas (no state, no charts), so rows may move closer; notes keep their room.
  const sy = Math.max(m.notes.length ? 1 : 0.8, ...drawn.map((c) => c.h / c.node.h));
  const place = (r: Rect): Rect => ({ x: Math.round(r.x * sx), y: Math.round(r.y * sy), w: Math.round(r.w * sx), h: Math.round(r.h * sy) });
  const cards: PicCard[] = drawn.map((c) => ({ ...c, x: Math.round(c.node.x * sx), y: Math.round(c.node.y * sy) }));
  const notes = m.notes.map((n) => ({ ...n, ...place(n) }));

  // Groups close in on their cards again; they only ever shrink, so they reach nothing new. Inner ones first.
  const groups: Picture["groups"] = [];
  for (const g of [...m.groups].sort((a, b) => a.w * a.h - b.w * b.h)) {
    const mine: Rect[] = [...cards.filter((c) => groupAt(centre(c.node), m.groups)?.id === g.id), ...notes.filter((_, i) => groupAt(centre(m.notes[i]!), m.groups)?.id === g.id)];
    const inner = groups.filter((x) => {
      const was = m.groups.find((y) => y.id === x.id)!;
      return was.x >= g.x && was.y >= g.y && was.x + was.w <= g.x + g.w && was.y + was.h <= g.y + g.h;
    });
    const box = place(g);
    const u = union([...mine, ...inner]);
    if (u) {
      const x = Math.max(box.x, u.x - GROUP.pad);
      const y = Math.max(box.y, u.y - GROUP.pad - GROUP.header);
      box.w = Math.min(box.x + box.w, u.x + u.w + GROUP.pad) - x;
      box.h = Math.min(box.y + box.h, u.y + u.h + GROUP.pad) - y;
      box.x = x;
      box.y = y;
    }
    groups.push({ ...g, ...box, ...folderTab(g.title, box.w, measure), labelAt: { x: box.x + FOLDER.inset, y: box.y + GROUP.header / 2 } });
  }
  groups.reverse(); // the big ones at the back

  const all = [...cards, ...notes, ...groups];
  const open = o.publicEntry ? cards.filter((c) => c.node.url || c.node.tcp?.length) : [];
  let internet: Rect | null = null;
  if (open.length) {
    const cx = open.reduce((n, c) => n + c.x + c.w / 2, 0) / open.length;
    internet = { x: Math.round(cx - INTERNET.w / 2), y: Math.min(...all.map((r) => r.y)) - INTERNET.gap - INTERNET.h, w: INTERNET.w, h: INTERNET.h };
    all.push(internet as (typeof all)[number]);
  }

  // Wires keep off cards, and off notes and group titles where these don't lie under a card themselves.
  const soft = [...notes, ...groups.map((g) => ({ x: Math.round(g.labelAt.x), y: Math.round(g.labelAt.y - 8), w: Math.ceil((measure(g.label, GROUP.title, true) + GROUP.icon) / 2) * 2, h: 16 }))].filter((r) => !cards.some((c) => hit(r, { x: c.x - 16, y: c.y - 16, w: c.w + 32, h: c.h + 32 })));
  // Wires end at the body of a closed group, and keep off its tab.
  const body = (c: PicCard): Rect => (c.tab ? { x: c.x, y: c.y + GROUP.header, w: c.w, h: c.h - GROUP.header } : c);
  const tabs = cards.flatMap((c) => (c.tab ? [{ x: c.x, y: c.y, w: Math.round(c.tab), h: GROUP.header }] : []));
  const byId = new Map(cards.map((c) => [c.node.id, c]));
  const list = [
    ...(internet ? open.map((c) => ({ from: internet!, to: body(c), net: "internet", down: true, entry: true, dashed: false, color: undefined })) : []),
    ...m.wires.filter((w) => w.a !== w.b).map((w) => ({ from: body(byId.get(w.a)!), to: body(byId.get(w.b)!), net: `${w.b}${w.refs}`, down: false, entry: false, dashed: !w.refs, color: byId.get(w.b)!.node.color })),
  ];
  const walls = [...cards.map(body), ...tabs, ...soft, ...(internet ? [internet] : [])];
  const ways = route(walls, list, groups);
  // Cards pushed almost together leave no room for the usual distance: closer past them, then.
  const stuck = list.flatMap((_, i) => (ways[i] ? [] : [i]));
  if (stuck.length) route(walls, stuck.map((i) => list[i]!), groups, 1).forEach((w, k) => (ways[stuck[k]!] = w));
  const wires = list.map((w, i): PicWire => ({ points: ways[i] ?? [centre(w.from), centre(w.to)], entry: w.entry, dashed: w.dashed, color: w.color }));

  const bends = wires.flatMap((w) => w.points.map((p) => ({ x: p.x - 6, y: p.y - 6, w: 12, h: 12 })));
  const u = union([...all, ...bends]);
  const p = o.padding;
  return { cards, groups, notes, internet, wires, box: u ? { x: Math.floor(u.x - p), y: Math.floor(u.y - p), w: Math.ceil(u.w + 2 * p) + 1, h: Math.ceil(u.h + 2 * p) + 1 } : { x: 0, y: 0, w: 1, h: 1 } };
}

// ---- drawing ----

const ROUND = 9; // corners of the wires
const TIP = { l: 9, w: 4.5 };

/** A line with round corners, ending `short` before its last point. */
function wirePath(p: readonly Pt[], short: number): string {
  let d = `M${r1(p[0]!.x)} ${r1(p[0]!.y)}`;
  for (let i = 1; i < p.length; i++) {
    const a = p[i - 1]!;
    const b = p[i]!;
    const len = Math.hypot(b.x - a.x, b.y - a.y) || 1;
    const ux = (b.x - a.x) / len;
    const uy = (b.y - a.y) / len;
    const c = p[i + 1];
    if (!c) {
      d += `L${r1(b.x - ux * short)} ${r1(b.y - uy * short)}`;
      break;
    }
    const on = Math.hypot(c.x - b.x, c.y - b.y) || 1;
    const r = Math.min(ROUND, len / 2, on / 2);
    d += `L${r1(b.x - ux * r)} ${r1(b.y - uy * r)}Q${r1(b.x)} ${r1(b.y)} ${r1(b.x + ((c.x - b.x) / on) * r)} ${r1(b.y + ((c.y - b.y) / on) * r)}`;
  }
  return d;
}

/** The arrowhead as a shape of its own: not every viewer draws SVG markers. */
function tip(p: readonly Pt[], color: string): string {
  const b = p.at(-1)!;
  const a = p.at(-2)!;
  const len = Math.hypot(b.x - a.x, b.y - a.y) || 1;
  const ux = (b.x - a.x) / len;
  const uy = (b.y - a.y) / len;
  const bx = b.x - ux * TIP.l;
  const by = b.y - uy * TIP.l;
  return `<path d="M${r1(b.x)} ${r1(b.y)}L${r1(bx - uy * TIP.w)} ${r1(by + ux * TIP.w)}L${r1(bx + uy * TIP.w)} ${r1(by - ux * TIP.w)}z" fill="${color}"/>`;
}

const GLOBE = `<circle cx="12" cy="12" r="10"/><path d="M12 2a14.5 14.5 0 0 0 0 20 14.5 14.5 0 0 0 0-20"/><path d="M2 12h20"/>`; // Lucide "globe"
const DISK = `<path d="M10 16h.01"/><path d="M2.212 11.577a2 2 0 0 0-.212.896V18a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-5.527a2 2 0 0 0-.212-.896L18.55 5.11A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"/><path d="M21.946 12.013H2.054"/><path d="M6 16h.01"/>`; // Lucide "hard-drive"

/** Paints `pic`, the layout() of the model. */
export function toSvg(model: ExportModel, o: Pick<ExportOptions, "background" | "grid" | "font">, pal: ExportPalette, assets: ExportAssets | undefined, pic: Picture): { svg: string; width: number; height: number } {
  const measure = assets?.measure ?? roughly;
  const b = pic.box;
  const parts: string[] = [];
  const rect = (r: Rect, more: string) => parts.push(`<rect x="${r1(r.x)}" y="${r1(r.y)}" width="${r1(r.w)}" height="${r1(r.h)}" ${more}/>`);
  const text = (x: number, y: number, size: number, fill: string, t: string, more = "") => parts.push(`<text x="${r1(x)}" y="${r1(y)}" font-size="${size}" fill="${fill}"${more}>${esc(t)}</text>`);
  const icon = (x: number, y: number, size: number, body: string) => parts.push(`<svg x="${r1(x)}" y="${r1(y)}" width="${size}" height="${size}" viewBox="0 0 24 24">${body}</svg>`);
  const stroked = (color: string, body: string) => `<g fill="none" stroke="${color}" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${body}</g>`;

  parts.push(`<svg xmlns="http://www.w3.org/2000/svg" role="img" width="${b.w}" height="${b.h}" viewBox="${b.x} ${b.y} ${b.w} ${b.h}" font-family="${esc(o.font)}">`, `<title>${esc(model.title)}</title>`);
  if (assets?.fontCss) parts.push(`<style>${assets.fontCss}</style>`);
  if (o.background) rect(b, `fill="${pal.canvas}"`);
  if (o.grid) {
    parts.push(`<defs><pattern id="k-grid" width="24" height="24" patternUnits="userSpaceOnUse"><circle cx="12" cy="12" r="1" fill="${pal.gridDot}"/></pattern></defs>`);
    rect(b, `fill="url(#k-grid)"`);
  }

  const folder = (r: Rect & { id: string; color: string; tab: number; label: string }) => {
    const own = assets?.icons.get(r.id);
    const d = folderPath({ w: r.w, h: r.h, strip: GROUP.header, tab: r.tab - (own ? 0 : GROUP.icon), c: GROUP.corners });
    parts.push(`<path transform="translate(${r1(r.x)} ${r1(r.y)})" d="${d}" fill="${r.color}" fill-opacity="${r1(100 * (pal.tint?.(r.color) ?? 0.16)) / 100}"/>`);
    const [x, y] = [r.x + FOLDER.inset, r.y + GROUP.header / 2];
    if (own) icon(x, y - 7.5, 15, own);
    text(x + (own ? GROUP.icon : 0), y + 4.6, GROUP.title, pal.fg, r.label, ' font-weight="600"');
  };
  pic.groups.forEach(folder);

  for (const n of pic.notes) {
    rect(n, `rx="8" fill="${pal.notes[n.color] ?? pal.notes.yellow}"`);
    let y = n.y + NOTE.pad;
    for (const l of noteLines(parseNote(n.text), n.w - 2 * NOTE.pad, NOTE.size, measure, Math.ceil(n.h / NOTE.size))) {
      y += NOTE.size * l.scale * 1.4;
      if (y > n.y + n.h - 6) break;
      text(n.x + NOTE.pad + l.indent, y - NOTE.size * 0.35, r1(NOTE.size * l.scale), pal.noteFg, l.text, l.bold ? ' font-weight="600"' : "");
    }
  }

  // Traffic without a reference has no known direction: dashed, and no arrow.
  for (const w of pic.wires) {
    const color = w.entry ? pal.muted : (w.color ?? pal.muted);
    parts.push(`<path d="${wirePath(w.points, w.dashed ? 0 : TIP.l - 1)}" fill="none" stroke="${color}" stroke-width="1.75"${w.dashed ? ' stroke-dasharray="5 5"' : ""}/>`);
    if (!w.dashed) parts.push(tip(w.points, color));
  }

  if (pic.internet) {
    const r = pic.internet;
    rect(r, `rx="${r.h / 2}" fill="${pal.surface}" stroke="${pal.line}"`);
    const w = 16 + 8 + measure("Internet", NOTE.size, true);
    icon(r.x + (r.w - w) / 2, r.y + r.h / 2 - 8, 16, stroked(pal.muted, GLOBE));
    text(r.x + (r.w - w) / 2 + 24, r.y + r.h / 2 + 4.6, NOTE.size, pal.fg, "Internet", ' font-weight="600"');
  }

  for (const c of pic.cards) {
    if (c.tab) {
      folder({ ...c, id: c.node.id, color: c.node.color, tab: c.tab, label: c.name[0]! });
      c.addresses.forEach((l, i) => text(c.x + PAD, c.y + GROUP.header + GROUP.pad + (i + 1) * ADDR.line - 4.5, ADDR.size, pal.muted, l));
      continue;
    }
    rect(c, `rx="16" fill="${pal.surface}" stroke="${pal.line}"`);
    const own = assets?.icons.get(c.node.id);
    const mid1 = c.y + PAD + 11; // the first line's middle
    if (own) icon(c.x + PAD, mid1 - ICON / 2, ICON, own);
    else parts.push(`<circle cx="${r1(c.x + PAD + 11)}" cy="${r1(mid1)}" r="8" fill="${c.node.color}"/>`);
    c.name.forEach((l, i) => text(c.x + PAD + ICON + ICON_GAP, mid1 + 5.3 + i * NAME.line, NAME.size, pal.fg, l, ' font-weight="600"'));
    let y = c.y + PAD + Math.max(ICON, c.name.length * NAME.line);
    if (c.addresses.length) y += 6;
    for (const l of c.addresses) text(c.x + PAD, (y += ADDR.line) - 4.5, ADDR.size, pal.muted, l);
    if (c.volumes.length) {
      y += 10;
      parts.push(`<path d="M${r1(c.x + 1)} ${r1(y)}H${r1(c.x + c.w - 1)}" stroke="${pal.line}"/>`);
      y += 2;
    }
    for (const v of c.volumes) {
      const size = v.size ? measure(v.size, VOL.size, false) : 0;
      y += VOL.line;
      icon(c.x + PAD, y - 17.5, 13, stroked(pal.muted, DISK));
      text(c.x + PAD + 20, y - 7, VOL.size, pal.muted, cut(v.name, c.w - 2 * PAD - 20 - (size ? size + 12 : 0), VOL.size, false, measure));
      if (v.size) text(c.x + c.w - PAD, y - 7, VOL.size, pal.muted, v.size, ' text-anchor="end"');
    }
  }
  parts.push(`</svg>`);
  return { svg: parts.join(""), width: b.w, height: b.h };
}

const mid = (id: string) => "n_" + id.replace(/[^A-Za-z0-9_]/g, "_");
const mlabel = (s: string) => s.replace(/"/g, "#quot;").replace(/[<>]/g, (c) => (c === "<" ? "#lt;" : "#gt;")).replace(/\n/g, "<br/>");

/** Mermaid flowchart: services as nodes, references as arrows (labelled with the variables), traffic dashed, notes as note-shaped nodes. */
export function toMermaid(model: ExportModel, o: ExportOptions, pal?: Pick<ExportPalette, "notes" | "noteFg">): string {
  const m = visible(model, o);
  const lines = ["flowchart LR", `  %% ${m.title}`];
  for (const n of m.nodes) {
    const sub = n.contains ? n.contains.join(", ") : o.ports ? (n.url ?? n.tcp?.[0] ?? n.internal) : undefined;
    const label = sub ? `${n.name}\n${sub}` : n.name;
    lines.push(n.kind === "database" ? `  ${mid(n.id)}[("${mlabel(label)}")]` : n.kind === "volume" || n.kind === "bucket" ? `  ${mid(n.id)}[/"${mlabel(label)}"/]` : `  ${mid(n.id)}["${mlabel(label)}"]`);
  }
  const open = o.publicEntry ? m.nodes.filter((n) => n.url || n.tcp?.length) : [];
  if (open.length) {
    lines.push(`  internet(("Internet"))`);
    for (const n of open) lines.push(`  internet --> ${mid(n.id)}`);
  }
  for (const w of m.wires) {
    const arrow = w.refs ? (w.label ? ` -->|"${mlabel(w.label)}"| ` : " --> ") : " -.-> ";
    lines.push(`  ${mid(w.a)}${arrow}${mid(w.b)}`);
  }
  for (const n of m.notes) {
    const text = parseNote(n.text)
      .map((b) => (b.type === "code" ? b.text : b.type === "hr" ? "" : plainInline(b.inlines)))
      .filter(Boolean)
      .join("\n");
    lines.push(`  ${mid(n.id)}>"${mlabel(text || " ")}"]:::note_${n.color}`);
  }
  for (const c of new Set(m.notes.map((n) => n.color))) {
    const fill = pal?.notes[c];
    lines.push(`  classDef note_${c} ${fill ? `fill:${fill},color:${pal!.noteFg},` : ""}stroke-width:0`);
  }
  return lines.join("\n") + "\n";
}

/** JSON: the model itself, versioned, for tools and diffs. */
export function toJson(model: ExportModel, o: ExportOptions): string {
  const m = visible(model, o);
  return JSON.stringify({ kildArchitecture: 1, ...m, nodes: m.nodes.map((n) => ({ ...n, ...(!o.ports && { url: undefined, more: undefined, tcp: undefined, internal: undefined }), ...(!o.volumes && { volumes: undefined }) })) }, null, 2) + "\n";
}

// What browsers allow a canvas: 16384 px a side in Chrome and Safari, about 268 million pixels in all
// (https://github.com/jhildenbiddle/canvas-size). iOS allows far less, see svgToPng.
const MAX_SIDE = 16384;
const MAX_AREA = 16384 * 16384;

/** `scale`, or the largest one a picture of this size can still be drawn at. */
export const pngScale = (width: number, height: number, scale: number) => Math.min(scale, MAX_SIDE / width, MAX_SIDE / height, Math.sqrt(MAX_AREA / (width * height)));

/** SVG → PNG at a scale (Excalidraw's "scale" option), in the browser. `width` and `height` of the answer: what it came to. */
export async function svgToPng(svg: string, width: number, height: number, scale: number): Promise<{ blob: Blob; width: number; height: number }> {
  const url = URL.createObjectURL(new Blob([svg], { type: "image/svg+xml" }));
  try {
    const img = new Image();
    img.src = url;
    await img.decode();
    // A browser with a smaller limit gives nothing back: half the size, twice.
    for (let s = pngScale(width, height, scale), tries = 0; tries < 3; s /= 2, tries++) {
      const c = document.createElement("canvas");
      c.width = Math.max(1, Math.round(width * s));
      c.height = Math.max(1, Math.round(height * s));
      const ctx = c.getContext("2d");
      if (!ctx) throw new Error("This browser can't draw the image (no 2-D canvas). Export as SVG instead.");
      ctx.drawImage(img, 0, 0, c.width, c.height);
      // Safari has the fonts inside an SVG ready only after its first drawing. No animation frame: a tab in the background has none.
      await new Promise((r) => setTimeout(r, 50));
      ctx.clearRect(0, 0, c.width, c.height);
      ctx.drawImage(img, 0, 0, c.width, c.height);
      const blob = await new Promise<Blob | null>((r) => c.toBlob(r, "image/png"));
      if (blob) return { blob, width: c.width, height: c.height };
    }
    throw new Error("The browser couldn't encode the PNG. Try a smaller scale or export as SVG.");
  } finally {
    URL.revokeObjectURL(url);
  }
}
