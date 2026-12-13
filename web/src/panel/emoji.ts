// Twemoji, shipped as gzipped binary packs (docs/18-ui-design.md "Packing",
// D33; format in web/tools/twemoji/PACKS.md, built by web/tools/twemoji/pack.ts):
// the emoji list (KEL1: groups, names, keywords, skin tones) and one KTW1 pack
// per group (plus one per group and skin tone). A pack is fetched the first
// time one of its emoji shows, the rest are preloaded in the background one at
// a time (ui.emoji.preload*), and each emoji is expanded to an SVG blob URL
// once. Vite content-hashes the packs into /assets/, which the Go server embeds
// and serves as immutable, so emoji work with no internet access.
// Reader adapted from the owner's kalm project (interfaces/web/app/lib/eventLook.ts).
import { getSetting } from "@/settings/store";

/** No modifier, then light to dark. */
export const SKIN_TONES = ["", "\u{1F3FB}", "\u{1F3FC}", "\u{1F3FD}", "\u{1F3FE}", "\u{1F3FF}"] as const;
/** localStorage key of the picker's skin tone (an index into SKIN_TONES). */
export const TONE_KEY = "kild.icons.tone";

/**
 * The emoji with a skin tone: the modifier follows its first code point
 * (which drops a variation selector there), so ZWJ people take it too.
 */
export function withTone(emoji: string, tone: string): string {
  if (!tone) return emoji;
  const [first, ...rest] = Array.from(emoji);
  return first + tone + (rest[0] === "️" ? rest.slice(1) : rest).join("");
}

/** Twemoji's name for an emoji: hex code points joined by "-", U+FE0F dropped unless it is a ZWJ sequence. */
export function twemojiCode(emoji: string): string {
  const raw = emoji.includes("‍") ? emoji : emoji.replace(/️/g, "");
  return Array.from(raw, (c) => c.codePointAt(0)?.toString(16) ?? "").join("-");
}

// ---------------------------------------------------------------- formats

/** Reads varints from `bytes` at `at.i`. */
function reader(bytes: Uint8Array, at = { i: 0 }) {
  const u = () => {
    let n = 0;
    let mul = 1;
    for (;;) {
      const b = bytes[at.i++];
      if (b === undefined) throw new Error("emoji pack: truncated");
      n += (b & 127) * mul;
      if (b < 128) return n;
      mul *= 128;
    }
  };
  const sv = () => {
    const n = u();
    return n % 2 ? -(n + 1) / 2 : n / 2;
  };
  const take = (n: number) => {
    const out = bytes.subarray(at.i, at.i + n);
    at.i += n;
    return out;
  };
  const utf8 = new TextDecoder();
  const text = () => utf8.decode(take(u()));
  return { at, u, sv, take, text, byte: () => bytes[at.i++] ?? 0 };
}

const asBytes = (b: ArrayBuffer | Uint8Array) => (b instanceof Uint8Array ? b : new Uint8Array(b));
const magic = (bytes: Uint8Array) => String.fromCharCode(...bytes.subarray(0, 4));

export interface EmojiItem {
  e: string;
  name: string;
  /** Search keywords, space separated, lower case. */
  words: string;
  tone: boolean;
}
export interface EmojiGroup {
  id: string;
  label: string;
  items: EmojiItem[];
}

/** A KEL1 emoji list, read. */
export function parseEmojiList(buffer: ArrayBuffer | Uint8Array): EmojiGroup[] {
  const bytes = asBytes(buffer);
  if (magic(bytes) !== "KEL1") throw new Error("emoji list: bad magic");
  const r = reader(bytes, { i: 4 });
  const heads: [string, number][] = [];
  for (let n = r.u(); n > 0; n--) heads.push([r.text(), r.u()]);
  let prev = 0;
  const emoji = heads.map(([, count]) => {
    const list: [string, boolean][] = [];
    for (let k = 0; k < count; k++) {
      const head = r.u();
      prev += r.sv();
      const cps = [prev];
      for (let i = (head >> 1) - 1; i > 0; i--) {
        const c = r.u();
        cps.push(c === 0 ? 0x200d : c === 1 ? 0xfe0f : c);
      }
      list.push([String.fromCodePoint(...cps), (head & 1) === 1]);
    }
    return list;
  });
  const names = r.text().split("\n");
  const words = r.at.i < bytes.length ? r.text().split("\n") : [];
  let at = 0;
  return heads.map(([head], i) => {
    const tab = head.indexOf("\t");
    return {
      id: tab < 0 ? head : head.slice(0, tab),
      label: tab < 0 ? head : head.slice(tab + 1),
      items: (emoji[i] ?? []).map(([e, tone]) => {
        const k = at++;
        return { e, name: names[k] ?? "", words: words[k] ?? "", tone };
      }),
    };
  });
}

/** A KTW1 pack's header: its colours and where each emoji's record is. */
export interface TwemojiPack {
  bytes: Uint8Array;
  colors: string[];
  index: Map<string, [number, number]>;
}

export function parseTwemojiPack(buffer: ArrayBuffer | Uint8Array): TwemojiPack {
  const bytes = asBytes(buffer);
  if (magic(bytes) !== "KTW1") throw new Error("twemoji pack: bad magic");
  const r = reader(bytes, { i: 4 });
  const hex = (n: number) => Array.from(r.take(n), (b) => b.toString(16).padStart(2, "0")).join("");
  const colors: string[] = [];
  for (let n = r.u(); n > 0; n--) {
    const tag = r.byte();
    colors.push(tag === 3 || tag === 4 ? `#${hex(tag)}` : r.text());
  }
  const entries: [string, number][] = [];
  for (let n = r.u(); n > 0; n--) {
    const cps: string[] = [];
    for (let k = r.u(); k > 0; k--) cps.push(r.u().toString(16));
    entries.push([cps.join("-"), r.u()]);
  }
  const index = new Map<string, [number, number]>();
  let at = r.at.i;
  for (const [code, length] of entries) {
    index.set(code, [at, at + length]);
    at += length;
  }
  return { bytes, colors, index };
}

const COMMANDS = "MmLlHhVvCcSsQqTtAaZz";
const ARGS: Record<string, number> = { m: 2, l: 2, t: 2, h: 1, v: 1, c: 6, s: 4, q: 4, a: 7, z: 0 };
const TAGS = ["", "path", "circle", "ellipse", "g", "", "defs", "clipPath"];
const esc = (v: string) => v.replace(/[&<>"]/g, (c) => `&#${c.charCodeAt(0)};`);

/** One emoji of a pack as an SVG document, or null when the pack doesn't have it. */
export function expandTwemoji(pack: TwemojiPack, code: string): string | null {
  const range = pack.index.get(code);
  if (!range) return null;
  const r = reader(pack.bytes, { i: range[0] });
  const num = (v: number) => `${v / 100}`;
  let out = '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 36 36">';
  const open: string[] = [];
  let start = [0, 0];
  for (let shapes = r.u(); shapes > 0; shapes--) {
    const kindByte = r.byte();
    const kind = kindByte & 0x7f;
    if (kind === 5) {
      out += `</${open.pop() ?? "g"}>`;
      continue;
    }
    const tag = TAGS[kind];
    if (!tag) throw new Error(`twemoji pack: bad shape ${kind}`);
    const fill = r.u();
    let attrs = fill ? ` fill="${esc(pack.colors[fill - 1] ?? "")}"` : "";
    if (kind === 2) attrs += ` cx="${num(r.sv())}" cy="${num(r.sv())}" r="${num(r.sv())}"`;
    if (kind === 3) attrs += ` cx="${num(r.sv())}" cy="${num(r.sv())}" rx="${num(r.sv())}" ry="${num(r.sv())}"`;
    if (kind === 1) {
      let d = "";
      for (let seg = 0, n = r.u(); seg < n; seg++) {
        const b = r.byte();
        const cmd = COMMANDS[b & 31] ?? "Z";
        const count = (ARGS[cmd.toLowerCase()] ?? 0) * ((b >> 5) + 1);
        const args: number[] = [];
        for (let k = 0; k < count; k++) args.push(r.sv());
        if (seg === 0 && cmd === "M") {
          // the first point is relative to the previous path's start
          args[0] = (args[0] ?? 0) + (start[0] ?? 0);
          args[1] = (args[1] ?? 0) + (start[1] ?? 0);
          start = [args[0], args[1]];
        }
        d += cmd + args.map(num).join(" ");
      }
      attrs += ` d="${d}"`;
    }
    if (kindByte & 0x80)
      for (const pair of r.text().split(";")) {
        const eq = pair.indexOf("=");
        if (eq > 0) attrs += ` ${pair.slice(0, eq)}="${esc(pair.slice(eq + 1))}"`;
      }
    if (kind >= 4) {
      open.push(tag);
      out += `<${tag}${attrs}>`;
    } else out += `<${tag}${attrs}/>`;
  }
  return `${out}</svg>`;
}

// ---------------------------------------------------------------- loading

// The packs, content-hashed by Vite: "smileys" -> "/assets/smileys-3f2a….bin".
const urls: Record<string, string> = Object.fromEntries(
  Object.entries(import.meta.glob<string>("../assets/twemoji/*.bin", { query: "?url", import: "default", eager: true })).map(([path, url]) => [
    path.replace(/^.*\/|\.bin$/g, ""),
    url,
  ]),
);

async function gunzip(url: string | undefined): Promise<Uint8Array> {
  if (!url) throw new Error("emoji pack missing from the build");
  const r = await fetch(url);
  if (!r.ok || !r.body) throw new Error(`${url}: ${r.status}`);
  return new Uint8Array(await new Response(r.body.pipeThrough(new DecompressionStream("gzip"))).arrayBuffer());
}

let listPending: Promise<EmojiGroup[]> | null = null;
let list: EmojiGroup[] | null = null;
/** The emoji list, fetched once (a failed fetch is retried on the next call). */
export function loadEmojiList(): Promise<EmojiGroup[]> {
  listPending ??= gunzip(urls.emoji)
    .then(parseEmojiList)
    .then((groups) => (list = groups))
    .catch((e: unknown) => {
      listPending = null;
      throw e;
    });
  return listPending;
}
export const loadedEmojiList = () => list;

// Which pack holds each emoji: its group, and for a toned one "<group>-<tone>".
let packOf: Map<string, string> | null = null;
function packIndex(groups: EmojiGroup[]): Map<string, string> {
  const index = new Map<string, string>();
  for (const g of groups)
    for (const it of g.items) {
      index.set(twemojiCode(it.e), g.id);
      if (it.tone) SKIN_TONES.forEach((t, i) => t && index.set(twemojiCode(withTone(it.e, t)), `${g.id}-${i}`));
    }
  return index;
}

const packs = new Map<string, Promise<TwemojiPack | null>>();
function loadPack(name: string): Promise<TwemojiPack | null> {
  let pending = packs.get(name);
  if (!pending) {
    pending = gunzip(urls[name])
      .then(parseTwemojiPack)
      .catch(() => {
        packs.delete(name); // a later emoji retries
        return null;
      });
    packs.set(name, pending);
  }
  return pending;
}

// code -> blob URL (null: Twemoji has none, draw the native glyph)
const ready = new Map<string, string | null>();
const srcs = new Map<string, Promise<string | null>>();
const listeners = new Set<() => void>();
let flush = 0;
// One notification per frame however many emoji resolved in it: a picker full of them stays cheap.
function changed() {
  if (flush) return;
  const run = () => {
    flush = 0;
    listeners.forEach((f) => f());
  };
  flush = typeof requestAnimationFrame === "function" ? requestAnimationFrame(run) : (setTimeout(run, 16) as unknown as number);
}

export function subscribeTwemoji(f: () => void): () => void {
  listeners.add(f);
  return () => listeners.delete(f);
}

/** The emoji's Twemoji URL if already expanded: a URL, null (none: draw the glyph) or undefined (not loaded yet). */
export const twemojiReady = (emoji: string): string | null | undefined => ready.get(twemojiCode(emoji));

/** The emoji's Twemoji as a blob URL of its expanded SVG, or null when Twemoji has none (or its pack failed). */
export function twemojiSrc(emoji: string): Promise<string | null> {
  const code = twemojiCode(emoji);
  let pending = srcs.get(code);
  if (!pending) {
    pending = loadEmojiList()
      .then(async (groups) => {
        packOf ??= packIndex(groups);
        const name = packOf.get(code);
        const pack = name ? await loadPack(name) : null;
        const svg = pack && expandTwemoji(pack, code);
        return svg ? URL.createObjectURL(new Blob([svg], { type: "image/svg+xml" })) : null;
      })
      // offline or a failed pack: the native glyph stands in (a reload retries)
      .catch(() => null)
      .then((src) => {
        ready.set(code, src);
        changed();
        return src;
      });
    srcs.set(code, pending);
  }
  return pending;
}

let preloading = false;
/**
 * Fetches every pack in the background, one at a time with
 * ui.emoji.preload_delay between them (plain packs in picker order, then the
 * user's skin tone's), so the picker is instant when it opens. Packs on screen
 * don't wait for it: their emoji ask directly. Only the first call starts it.
 */
export function preloadTwemoji(): void {
  if (preloading || typeof window === "undefined" || !getSetting("ui.emoji.preload")) return;
  preloading = true;
  const idle = () =>
    new Promise<void>((done) => {
      const later = () => setTimeout(done, getSetting("ui.emoji.preload_delay"));
      if ("requestIdleCallback" in window) window.requestIdleCallback(later, { timeout: 2000 });
      else later();
    });
  void (async () => {
    await idle();
    const groups = await loadEmojiList().catch(() => null);
    if (!groups) {
      preloading = false; // the next draw tries again
      return;
    }
    const tone = Number(localStorage.getItem(TONE_KEY) ?? 0) || 0;
    const names = [...groups.map((g) => g.id), ...(tone > 0 ? groups.filter((g) => g.items.some((it) => it.tone)).map((g) => `${g.id}-${tone}`) : [])];
    for (const name of names)
      if (!packs.has(name)) {
        await idle();
        await loadPack(name);
      }
  })();
}
