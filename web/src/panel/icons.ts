// Readers for the Lucide (KIC1) and SVGL (KSL1 list + KSV1 chunks) packs built by
// web/tools/icons/pack.ts (format: web/tools/icons/PACKS.md). Like the Twemoji
// packs (./emoji.ts): gzipped, content-hashed by Vite, embedded in the binary,
// unzipped with DecompressionStream and expanded on first draw.
//   Lucide: one 158 KiB pack, parsed once into an index; an icon's inner SVG is
//           expanded the first time it is drawn and cached (drawn inline, so it
//           takes currentColor and the stroke width).
//   SVGL:   the catalogue (8 KiB) plus chunks of logos; a logo becomes a blob URL
//           (drawn as <img>, so its ids and styles never clash with the page).
import { useSyncExternalStore } from "react";

// ---------------------------------------------------------------- bytes

function reader(bytes: Uint8Array) {
  let i = 4; // after the magic
  const u = () => {
    let n = 0;
    let mul = 1;
    for (;;) {
      const b = bytes[i++];
      if (b === undefined) throw new Error("icon pack: truncated");
      n += (b & 127) * mul;
      if (b < 128) return n;
      mul *= 128;
    }
  };
  const sv = () => {
    const n = u();
    return n % 2 ? -(n + 1) / 2 : n / 2;
  };
  const utf8 = new TextDecoder();
  const text = () => {
    const n = u();
    const s = utf8.decode(bytes.subarray(i, i + n));
    i += n;
    return s;
  };
  return { u, sv, text, byte: () => bytes[i++] ?? 0, c: () => fmt(sv() / 100), get at() { return i; }, set at(v: number) { i = v; } };
}

const fmt = (n: number) => String(Math.round(n * 100) / 100);
const magic = (b: Uint8Array) => String.fromCharCode(...b.subarray(0, 4));

const urls: Record<string, string> = Object.fromEntries(
  Object.entries(import.meta.glob<string>("../assets/icons/*.bin", { query: "?url", import: "default", eager: true })).map(([p, url]) => [p.replace(/^.*\/|\.bin$/g, ""), url]),
);

async function gunzip(url: string | undefined): Promise<Uint8Array> {
  if (!url) throw new Error("icon pack missing from the build");
  const r = await fetch(url);
  if (!r.ok || !r.body) throw new Error(`${url}: ${r.status}`);
  return new Uint8Array(await new Response(r.body.pipeThrough(new DecompressionStream("gzip"))).arrayBuffer());
}

// ---------------------------------------------------------------- lucide

const COMMANDS = "MmLlHhVvCcSsQqTtAaZz";
const ARGS: Record<string, number> = { m: 2, l: 2, t: 2, h: 1, v: 1, c: 6, s: 4, q: 4, a: 7, z: 0 };

export interface LucidePack {
  version: string;
  /** Kebab-case names, sorted. */
  names: string[];
  /** Search words per icon: the name's words plus Lucide's tags. */
  words: string[];
  /** Byte offset of each icon's shapes. */
  offsets: number[];
  bytes: Uint8Array;
}

export function parseLucidePack(buf: ArrayBuffer | Uint8Array): LucidePack {
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  if (magic(bytes) !== "KIC1") throw new Error("not a Lucide pack (KIC1)");
  const r = reader(bytes);
  const version = r.text();
  const n = r.u();
  const names: string[] = [];
  const words: string[] = [];
  const offsets: number[] = [];
  for (let k = 0; k < n; k++) {
    const name = r.text();
    const tags = r.text();
    names.push(name);
    words.push(`${name.replace(/-/g, " ")} ${tags.replace(/,/g, " ")}`.toLowerCase());
    offsets.push(r.at);
    skipShapes(r);
  }
  return { version, names, words, offsets, bytes };
}

function shapes(r: ReturnType<typeof reader>, emit: (s: string) => void) {
  const count = r.u();
  for (let s = 0; s < count; s++) {
    const kb = r.byte();
    const kind = kb & 0x1f;
    let el = "";
    if (kind === 1) {
      let d = "";
      const segs = r.u();
      for (let g = 0; g < segs; g++) {
        const b = r.byte();
        const cmd = COMMANDS[b & 0x1f]!;
        const reps = (b >> 5) + 1;
        const n = ARGS[cmd.toLowerCase()]! * reps;
        d += cmd;
        for (let a = 0; a < n; a++) d += (a ? " " : "") + r.c();
      }
      el = `<path d="${d}"`;
    } else if (kind === 2) el = `<circle cx="${r.c()}" cy="${r.c()}" r="${r.c()}"`;
    else if (kind === 3) el = `<ellipse cx="${r.c()}" cy="${r.c()}" rx="${r.c()}" ry="${r.c()}"`;
    else if (kind === 4) {
      el = `<rect x="${r.c()}" y="${r.c()}" width="${r.c()}" height="${r.c()}"`;
      if (kb & 0x40) el += ` rx="${r.c()}"`;
      if (kb & 0x20) el += ` ry="${r.c()}"`;
    } else if (kind === 5) el = `<line x1="${r.c()}" y1="${r.c()}" x2="${r.c()}" y2="${r.c()}"`;
    else if (kind === 6 || kind === 7) {
      const n = r.u();
      const pts: string[] = [];
      for (let p = 0; p < n; p += 2) pts.push(`${r.c()} ${r.c()}`);
      el = `<${kind === 6 ? "polyline" : "polygon"} points="${pts.join(" ")}"`;
    } else throw new Error(`icon pack: unknown shape ${kind}`);
    if (kb & 0x80) el += ` fill="${r.text().replace(/"/g, "&quot;")}"`;
    emit(`${el}/>`);
  }
}

function skipShapes(r: ReturnType<typeof reader>) {
  shapes(r, () => {});
}

/** The icon's inner SVG markup (24×24 box, stroked with currentColor by the caller). */
export function expandLucide(pack: LucidePack, index: number): string {
  const r = reader(pack.bytes);
  r.at = pack.offsets[index]!;
  let out = "";
  shapes(r, (s) => (out += s));
  return out;
}

/** "ChartLine", "chart-line", "Gamepad2" and "gamepad-2" all name the same icon. */
export const lucideKey = (name: string) => name.toLowerCase().replace(/[^a-z0-9]/g, "");

let lucide: LucidePack | null = null;
let lucideIndex: Map<string, number> | null = null;
let lucidePending: Promise<LucidePack> | null = null;
const inner = new Map<number, string>();
const lucideListeners = new Set<() => void>();

export function loadLucidePack(): Promise<LucidePack> {
  lucidePending ??= gunzip(urls.lucide)
    .then(parseLucidePack)
    .then((p) => {
      lucide = p;
      lucideIndex = new Map(p.names.map((n, i) => [lucideKey(n), i]));
      lucideListeners.forEach((f) => f());
      return p;
    })
    .catch((e: unknown) => {
      lucidePending = null; // the next draw retries
      throw e;
    });
  return lucidePending;
}

/** The pack once loaded (the first call starts loading), else null. */
export function useLucidePack(): LucidePack | null {
  return useSyncExternalStore(
    (f) => {
      lucideListeners.add(f);
      void loadLucidePack().catch(() => {});
      return () => lucideListeners.delete(f);
    },
    () => lucide,
    () => null,
  );
}

/** The icon's inner SVG, or undefined while the pack loads, or null when there is no such icon. */
export function lucideSvg(name: string): string | null | undefined {
  if (!lucide || !lucideIndex) return undefined;
  const i = lucideIndex.get(lucideKey(name));
  if (i === undefined) return null;
  let s = inner.get(i);
  if (s === undefined) inner.set(i, (s = expandLucide(lucide, i)));
  return s;
}

// ---------------------------------------------------------------- svgl

export interface Logo {
  slug: string;
  title: string;
  categories: string[];
  /** Has a separate light-background variant. */
  light: boolean;
  chunk: number;
}

export interface SvglList {
  categories: string[];
  logos: Logo[];
  /** Lowercased slug → logo, plus aliases without SVGL's file suffixes ("mysql" → mysql-icon, "rust" → rust_dark). */
  bySlug: Map<string, Logo>;
}

// Names services use that SVGL files under another slug.
const SVGL_ALIASES: Record<string, string> = { postgres: "postgresql", node: "nodejs", go: "golang_dark", kafka: "apache-kafka", mssql: "sql-server" };

export function parseSvglList(buf: ArrayBuffer | Uint8Array): SvglList {
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  if (magic(bytes) !== "KSL1") throw new Error("not an SVGL list (KSL1)");
  const r = reader(bytes);
  const categories = Array.from({ length: r.u() }, () => r.text());
  const logos: Logo[] = Array.from({ length: r.u() }, () => {
    const slug = r.text();
    const title = r.text();
    const cats = Array.from({ length: r.u() }, () => categories[r.u()]!);
    const light = r.byte() === 1;
    return { slug, title, categories: cats, light, chunk: r.u() };
  });
  const bySlug = new Map(logos.map((l) => [l.slug.toLowerCase(), l]));
  for (const l of logos) {
    let alias = l.slug.toLowerCase();
    while (alias !== (alias = alias.replace(/[-_](icon|dark|light|wordmark)$/, "")));
    if (!bySlug.has(alias)) bySlug.set(alias, l);
  }
  for (const [alias, slug] of Object.entries(SVGL_ALIASES)) {
    const l = bySlug.get(slug);
    if (l && !bySlug.has(alias)) bySlug.set(alias, l);
  }
  return { categories, logos, bySlug };
}

/** A chunk: slug → [svg for dark backgrounds, svg for light backgrounds?]. */
export function parseSvglChunk(buf: ArrayBuffer | Uint8Array, list: SvglList): Map<string, [string, string?]> {
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  if (magic(bytes) !== "KSV1") throw new Error("not an SVGL chunk (KSV1)");
  const r = reader(bytes);
  const out = new Map<string, [string, string?]>();
  for (let n = r.u(), k = 0; k < n; k++) {
    const slug = r.text();
    const dark = r.text();
    out.set(slug, list.bySlug.get(slug.toLowerCase())?.light ? [dark, r.text()] : [dark]);
  }
  return out;
}

let svgl: SvglList | null = null;
let svglPending: Promise<SvglList> | null = null;
const svglListeners = new Set<() => void>();
let svglFlush = 0;
function svglChanged() {
  if (svglFlush) return;
  svglFlush = requestAnimationFrame(() => {
    svglFlush = 0;
    svglListeners.forEach((f) => f());
  });
}

export function loadSvglList(): Promise<SvglList> {
  svglPending ??= gunzip(urls.svgl)
    .then(parseSvglList)
    .then((l) => {
      svgl = l;
      svglChanged();
      return l;
    })
    .catch((e: unknown) => {
      svglPending = null;
      throw e;
    });
  return svglPending;
}

/** The logo list if it has loaded, else null (no fetch). */
export const svglList = () => svgl;

export const subscribeSvgl = (f: () => void) => {
  svglListeners.add(f);
  return () => svglListeners.delete(f);
};

export function useSvglList(): SvglList | null {
  return useSyncExternalStore(
    (f) => {
      const off = subscribeSvgl(f);
      void loadSvglList().catch(() => {});
      return off;
    },
    () => svgl,
    () => null,
  );
}

const chunks = new Map<number, Promise<Map<string, [string, string?]>>>();
function loadChunk(list: SvglList, n: number) {
  let p = chunks.get(n);
  if (!p) {
    p = gunzip(urls[`svgl-${n}`])
      .then((b) => parseSvglChunk(b, list))
      .catch((e: unknown) => {
        chunks.delete(n);
        throw e;
      });
    chunks.set(n, p);
  }
  return p;
}

const logoText = new Map<string, string>();
/** A loaded logo's SVG text (for its brand colour), else undefined. */
export const svglText = (slug: string) => logoText.get(slug.toLowerCase());

// slug → blob URL (null: no such logo, or its chunk failed)
const logoReady = new Map<string, string | null>();
const logoLight = new Map<string, string>(); // those with a variant for light backgrounds
const logoPending = new Map<string, Promise<string | null>>();

/** A logo's URL if loaded: string, null (none) or undefined (not yet). Slugs are case-insensitive. light: for a light background. */
export const svglReady = (slug: string, light = false) => (light ? logoLight.get(slug.toLowerCase()) : undefined) ?? logoReady.get(slug.toLowerCase());
const logoUrl = (svg: string) => URL.createObjectURL(new Blob([svg], { type: "image/svg+xml" }));

/** The logo (its dark-background variant) as a blob URL, or null when SVGL has none. */
export function svglSrc(slug: string): Promise<string | null> {
  const key = slug.toLowerCase();
  let p = logoPending.get(key);
  if (!p) {
    p = loadSvglList()
      .then(async (list) => {
        const logo = list.bySlug.get(key);
        if (!logo) return null;
        const [svg, light] = (await loadChunk(list, logo.chunk)).get(logo.slug) ?? [];
        if (svg) logoText.set(key, svg);
        if (light) logoLight.set(key, logoUrl(light));
        return svg ? logoUrl(svg) : null;
      })
      .catch(() => null)
      .then((src) => {
        logoReady.set(key, src);
        svglChanged();
        return src;
      });
    logoPending.set(key, p);
  }
  return p;
}

/**
 * Fetches every logo chunk in the background, one at a time while the browser is
 * idle, so scrolling the Logos tab never waits. Logos on screen don't wait for it:
 * each asks for its own chunk. Only the bytes are fetched here; a logo becomes a
 * blob URL when it is drawn.
 */
export async function preloadSvgl(): Promise<void> {
  const list = await loadSvglList();
  const last = Math.max(0, ...list.logos.map((l) => l.chunk));
  for (let n = 0; n <= last; n++) {
    if (chunks.has(n)) continue;
    await new Promise<void>((done) => (typeof requestIdleCallback === "function" ? requestIdleCallback(() => done(), { timeout: 1000 }) : setTimeout(done, 0)));
    await loadChunk(list, n).catch(() => {});
  }
}
