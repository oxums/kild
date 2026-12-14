// Architecture export (P2b): the canvas as SVG, PNG, Mermaid or JSON. Pure
// builders from an ExportModel (gathered from the canvas by export-gather.ts),
// so they are unit-tested and the same model feeds every format.
//
// Modelled on Excalidraw's and tldraw's export: a padded bounding box of what
// is shown, background on or off, a fixed or current theme, a scale for PNG,
// and the option to export only the selection
// (https://docs.excalidraw.com/docs/@excalidraw/excalidraw/api/utils/export,
// https://tldraw.dev/sdk-features/image-export). Mermaid follows the flowchart
// syntax (https://mermaid.js.org/syntax/flowchart.html).
import { parseNote, plainInline, type Block } from "./notes-md";

export type ExportFormat = "png" | "svg" | "mermaid" | "json";

export interface ExportNode {
  id: string;
  name: string;
  kind: string;
  x: number;
  y: number;
  w: number;
  h: number;
  /** The service's brand colour (wire ends, the card's accent stripe). */
  color: string;
  url?: string;
  /** Private address, e.g. "api.internal:8080". */
  internal?: string;
}
export interface ExportWire {
  a: string;
  b: string;
  /** Variable references (solid) or traffic only (dashed). */
  refs: boolean;
  traffic: boolean;
  label?: string;
}
export interface ExportNote {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
  color: string;
  text: string;
}
export interface ExportModel {
  title: string;
  nodes: ExportNode[];
  wires: ExportWire[];
  notes: ExportNote[];
}

export interface ExportOptions {
  notes: boolean;
  ports: boolean;
  privateWires: boolean;
  publicEntry: boolean;
  background: boolean;
  grid: boolean;
  padding: number;
  font: string;
}

/** Theme colours the SVG is painted with (resolved from tokens by the caller). */
export interface ExportPalette {
  canvas: string;
  surface: string;
  line: string;
  fg: string;
  muted: string;
  gridDot: string;
  accent: string;
  noteFg: string;
  /** Note colour name → paper colour. */
  notes: Record<string, string>;
}

const esc = (s: string) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
const r1 = (n: number) => Math.round(n * 10) / 10;

/** The model cut down to what the options show (selection already applied by the gatherer). */
export function visible(m: ExportModel, o: Pick<ExportOptions, "notes" | "privateWires">): ExportModel {
  const ids = new Set(m.nodes.map((n) => n.id));
  return { ...m, notes: o.notes ? m.notes : [], wires: o.privateWires ? m.wires.filter((w) => ids.has(w.a) && ids.has(w.b)) : [] };
}

const INTERNET = { w: 128, h: 40, gap: 96 };

/** Bounding box of everything drawn (the Internet node sits above the public services). */
export function bounds(m: ExportModel, o: ExportOptions) {
  const rects = [...m.nodes, ...m.notes].map((r) => ({ x: r.x, y: r.y, w: r.w, h: r.h }));
  const pub = o.publicEntry ? m.nodes.filter((n) => n.url) : [];
  if (pub.length) {
    const top = Math.min(...m.nodes.map((n) => n.y));
    const cx = pub.reduce((s, n) => s + n.x + n.w / 2, 0) / pub.length;
    rects.push({ x: cx - INTERNET.w / 2, y: top - INTERNET.gap - INTERNET.h, w: INTERNET.w, h: INTERNET.h });
  }
  if (!rects.length) return { x: 0, y: 0, w: 1, h: 1, internet: null as null | { x: number; y: number } };
  const x0 = Math.min(...rects.map((r) => r.x));
  const y0 = Math.min(...rects.map((r) => r.y));
  const x1 = Math.max(...rects.map((r) => r.x + r.w));
  const y1 = Math.max(...rects.map((r) => r.y + r.h));
  const p = o.padding;
  const internet = pub.length ? rects.at(-1)! : null;
  return { x: x0 - p, y: y0 - p, w: x1 - x0 + 2 * p, h: y1 - y0 + 2 * p, internet: internet && { x: internet.x, y: internet.y } };
}

/** Word-wraps a line to a width, by an average glyph width (no DOM, so it runs in tests and workers). */
export function wrap(text: string, width: number, size: number): string[] {
  const per = Math.max(4, Math.floor(width / (size * 0.56)));
  const out: string[] = [];
  let cur = "";
  for (const word of text.split(/\s+/).filter(Boolean)) {
    if (!cur) cur = word;
    else if ((cur + " " + word).length <= per) cur += " " + word;
    else {
      out.push(cur);
      cur = word;
    }
    while (cur.length > per) {
      out.push(cur.slice(0, per));
      cur = cur.slice(per);
    }
  }
  if (cur) out.push(cur);
  return out;
}

function noteLines(blocks: Block[], width: number, size: number): { text: string; bold: boolean; scale: number }[] {
  const out: { text: string; bold: boolean; scale: number }[] = [];
  for (const b of blocks) {
    if (b.type === "hr") continue;
    if (b.type === "code") {
      for (const l of b.text.split("\n")) out.push({ text: l, bold: false, scale: 0.9 });
      continue;
    }
    const scale = b.type === "h" ? [1.45, 1.2, 1.05][b.level - 1]! : 1;
    const prefix = b.type === "li" ? `${"  ".repeat(b.depth)}${b.checked === true ? "☑ " : b.checked === false ? "☐ " : b.ordered !== null ? `${b.ordered}. ` : "• "}` : "";
    for (const l of wrap(prefix + plainInline(b.inlines), width, size * scale)) out.push({ text: l, bold: b.type === "h", scale });
  }
  return out;
}

/** Edge-to-edge anchor: the point on a's border facing b's centre. */
function anchor(a: { x: number; y: number; w: number; h: number }, b: { x: number; y: number; w: number; h: number }) {
  const ax = a.x + a.w / 2;
  const ay = a.y + a.h / 2;
  const dx = b.x + b.w / 2 - ax;
  const dy = b.y + b.h / 2 - ay;
  if (!dx && !dy) return { x: ax, y: ay };
  const t = Math.min(dx ? a.w / 2 / Math.abs(dx) : Infinity, dy ? a.h / 2 / Math.abs(dy) : Infinity);
  return { x: ax + dx * t, y: ay + dy * t };
}

export function toSvg(model: ExportModel, o: ExportOptions, pal: ExportPalette): { svg: string; width: number; height: number } {
  const m = visible(model, o);
  const bb = bounds(m, o);
  const byId = new Map(m.nodes.map((n) => [n.id, n]));
  const parts: string[] = [];
  const fs = 13;
  parts.push(`<svg xmlns="http://www.w3.org/2000/svg" width="${r1(bb.w)}" height="${r1(bb.h)}" viewBox="${r1(bb.x)} ${r1(bb.y)} ${r1(bb.w)} ${r1(bb.h)}" font-family="${esc(o.font)}">`);
  parts.push(`<title>${esc(m.title)}</title>`);
  const defs: string[] = [`<marker id="k-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0 0L10 5L0 10z" fill="${pal.muted}"/></marker>`];
  if (o.grid) defs.push(`<pattern id="k-grid" width="24" height="24" patternUnits="userSpaceOnUse"><circle cx="12" cy="12" r="1" fill="${pal.gridDot}"/></pattern>`);
  m.wires.forEach((w, i) => {
    const a = byId.get(w.a)!;
    const b = byId.get(w.b)!;
    defs.push(`<linearGradient id="k-w${i}" gradientUnits="userSpaceOnUse" x1="${r1(a.x + a.w / 2)}" y1="${r1(a.y + a.h / 2)}" x2="${r1(b.x + b.w / 2)}" y2="${r1(b.y + b.h / 2)}"><stop offset="0" stop-color="${a.color}"/><stop offset="1" stop-color="${b.color}"/></linearGradient>`);
  });
  parts.push(`<defs>${defs.join("")}</defs>`);
  if (o.background) parts.push(`<rect x="${r1(bb.x)}" y="${r1(bb.y)}" width="${r1(bb.w)}" height="${r1(bb.h)}" fill="${pal.canvas}"/>`);
  if (o.grid) parts.push(`<rect x="${r1(bb.x)}" y="${r1(bb.y)}" width="${r1(bb.w)}" height="${r1(bb.h)}" fill="url(#k-grid)"/>`);

  // Notes under everything else, like on the canvas.
  for (const n of m.notes) {
    parts.push(`<g><rect x="${r1(n.x)}" y="${r1(n.y)}" width="${r1(n.w)}" height="${r1(n.h)}" rx="6" fill="${pal.notes[n.color] ?? pal.notes.yellow}"/>`);
    let y = n.y + 14;
    parts.push(`<g fill="${pal.noteFg}" font-size="${fs}">`);
    for (const l of noteLines(parseNote(n.text), n.w - 28, fs)) {
      y += fs * l.scale * 1.4;
      if (y > n.y + n.h - 8) break;
      parts.push(`<text x="${r1(n.x + 14)}" y="${r1(y - fs * 0.35)}" font-size="${r1(fs * l.scale)}"${l.bold ? ' font-weight="600"' : ""}>${esc(l.text)}</text>`);
    }
    parts.push(`</g></g>`);
  }

  // Wires: a slight sag, like the canvas ropes at rest; dashed when only traffic was seen.
  m.wires.forEach((w, i) => {
    const a = byId.get(w.a)!;
    const b = byId.get(w.b)!;
    const p = anchor(a, b);
    const q = anchor(b, a);
    const sag = Math.min(40, Math.hypot(q.x - p.x, q.y - p.y) * 0.08);
    const d = `M${r1(p.x)} ${r1(p.y)}Q${r1((p.x + q.x) / 2)} ${r1((p.y + q.y) / 2 + sag)} ${r1(q.x)} ${r1(q.y)}`;
    parts.push(`<path d="${d}" fill="none" stroke="url(#k-w${i})" stroke-width="2"${w.refs ? "" : ' stroke-dasharray="6 5"'} stroke-linecap="round"/>`);
    if (w.label) parts.push(`<text x="${r1((p.x + q.x) / 2)}" y="${r1((p.y + q.y) / 2 + sag / 2 - 6)}" text-anchor="middle" font-size="11" fill="${pal.muted}">${esc(w.label)}</text>`);
  });

  // The public entry: one Internet node with an arrow to each service that has a URL.
  if (bb.internet) {
    const ix = bb.internet.x;
    const iy = bb.internet.y;
    const box = { x: ix, y: iy, w: INTERNET.w, h: INTERNET.h };
    for (const n of m.nodes.filter((x) => x.url)) {
      const p = anchor(box, n);
      const q = anchor(n, box);
      parts.push(`<path d="M${r1(p.x)} ${r1(p.y)}L${r1(q.x)} ${r1(q.y)}" stroke="${pal.muted}" stroke-width="1.5" marker-end="url(#k-arrow)"/>`);
    }
    parts.push(`<rect x="${r1(ix)}" y="${r1(iy)}" width="${INTERNET.w}" height="${INTERNET.h}" rx="${INTERNET.h / 2}" fill="${pal.surface}" stroke="${pal.line}"/>`);
    parts.push(`<text x="${r1(ix + INTERNET.w / 2)}" y="${r1(iy + INTERNET.h / 2 + 4.5)}" text-anchor="middle" font-size="${fs}" font-weight="600" fill="${pal.fg}">Internet</text>`);
  }

  for (const n of m.nodes) {
    const sub = o.ports ? (n.url ?? n.internal ?? "") : "";
    parts.push(`<g><rect x="${r1(n.x)}" y="${r1(n.y)}" width="${r1(n.w)}" height="${r1(n.h)}" rx="14" fill="${pal.surface}" stroke="${pal.line}"/>`);
    parts.push(`<circle cx="${r1(n.x + 22)}" cy="${r1(n.y + 24)}" r="7" fill="${n.color}"/>`);
    parts.push(`<text x="${r1(n.x + 38)}" y="${r1(n.y + 29)}" font-size="15" font-weight="600" fill="${pal.fg}">${esc(n.name)}</text>`);
    parts.push(`<text x="${r1(n.x + 16)}" y="${r1(n.y + n.h - 14)}" font-size="11" fill="${pal.muted}">${esc(n.kind)}</text>`);
    if (sub) {
      const max = Math.floor((n.w - 32) / (11 * 0.6));
      parts.push(`<text x="${r1(n.x + 16)}" y="${r1(n.y + 50)}" font-size="11" fill="${pal.muted}">${esc(sub.length > max ? sub.slice(0, max - 1) + "…" : sub)}</text>`);
    }
    parts.push(`</g>`);
  }
  parts.push(`</svg>`);
  return { svg: parts.join(""), width: bb.w, height: bb.h };
}

const mid = (id: string) => "n_" + id.replace(/[^A-Za-z0-9_]/g, "_");
const mlabel = (s: string) => s.replace(/"/g, "#quot;").replace(/[<>]/g, (c) => (c === "<" ? "#lt;" : "#gt;")).replace(/\n/g, "<br/>");

/** Mermaid flowchart: services as nodes, references as arrows (labelled with the variables), traffic dashed, notes as note-shaped nodes. */
export function toMermaid(model: ExportModel, o: ExportOptions, pal?: Pick<ExportPalette, "notes" | "noteFg">): string {
  const m = visible(model, o);
  const lines = ["flowchart LR", `  %% ${m.title}`];
  for (const n of m.nodes) {
    const sub = o.ports ? (n.url ?? n.internal) : undefined;
    const label = sub ? `${n.name}\n${sub}` : n.name;
    lines.push(n.kind === "database" ? `  ${mid(n.id)}[("${mlabel(label)}")]` : n.kind === "volume" || n.kind === "bucket" ? `  ${mid(n.id)}[/"${mlabel(label)}"/]` : `  ${mid(n.id)}["${mlabel(label)}"]`);
  }
  if (o.publicEntry && m.nodes.some((n) => n.url)) {
    lines.push(`  internet(("Internet"))`);
    for (const n of m.nodes.filter((x) => x.url)) lines.push(`  internet --> ${mid(n.id)}`);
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
  return JSON.stringify({ kildArchitecture: 1, ...m, nodes: m.nodes.map((n) => (o.ports ? n : { ...n, url: undefined, internal: undefined })) }, null, 2) + "\n";
}

/** SVG → PNG at a scale (Excalidraw's "scale" option), in the browser. */
export async function svgToPng(svg: string, width: number, height: number, scale: number): Promise<Blob> {
  // shortcut: an <img> can't use the page's web fonts, so PNG text falls back to installed fonts; embed the font as a data URL if exact type matters.
  const url = URL.createObjectURL(new Blob([svg], { type: "image/svg+xml" }));
  try {
    const img = new Image();
    img.decoding = "async";
    img.src = url;
    await img.decode();
    const c = document.createElement("canvas");
    const max = 16384; // browsers refuse bigger canvases
    const s = Math.min(scale, max / width, max / height);
    c.width = Math.max(1, Math.round(width * s));
    c.height = Math.max(1, Math.round(height * s));
    const ctx = c.getContext("2d");
    if (!ctx) throw new Error("This browser can't draw the image (no 2-D canvas). Export as SVG instead.");
    ctx.drawImage(img, 0, 0, c.width, c.height);
    return await new Promise<Blob>((res, rej) => c.toBlob((b) => (b ? res(b) : rej(new Error("The browser couldn't encode the PNG. Try a smaller scale or export as SVG."))), "image/png"));
  } finally {
    URL.revokeObjectURL(url);
  }
}
