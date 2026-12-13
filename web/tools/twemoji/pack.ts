// Packs Twemoji into the web app's binary emoji packs (format: PACKS.md, next
// to this file), adapted from the owner's kalm project
// (interfaces/shared/tools/pack_twemoji.mjs):
//   web/src/assets/twemoji/<group>.bin      one per emoji group, plain emoji
//   web/src/assets/twemoji/<group>-<n>.bin  that group's emoji in skin tone n
//   web/src/assets/twemoji/emoji.bin        the emoji list (KEL1)
// Sources, fetched here only (dev / release time, never at runtime):
//   graphics  jdecked/twemoji (the maintained fork), CC-BY 4.0; code MIT
//   list      emojibase-data (names, keywords, groups, skin tones), MIT
//
// usage (from web/): bun run gen:twemoji
import { mkdirSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { gunzipSync, gzipSync } from "node:zlib";

export const TWEMOJI_VERSION = "17.0.3";
export const EMOJIBASE_VERSION = "18.0.0";
const OUT = new URL("../../src/assets/twemoji/", import.meta.url);

/** Twemoji's file name: hex code points, FE0F dropped unless it's a ZWJ sequence. */
export const code = (e: string) =>
  Array.from(e.includes("‍") ? e : e.replace(/️/g, ""), (c) => c.codePointAt(0)!.toString(16)).join("-");

/** The skin-toned emoji: the modifier right after the first code point (a variation selector there goes). */
export const withTone = (e: string, tone: string) => {
  if (!tone) return e;
  const [first, ...rest] = Array.from(e);
  return first + tone + (rest[0] === "️" ? rest.slice(1) : rest).join("");
};
export const TONES = ["\u{1F3FB}", "\u{1F3FC}", "\u{1F3FD}", "\u{1F3FE}", "\u{1F3FF}"];

export const COMMANDS = "MmLlHhVvCcSsQqTtAaZz";
const ARGS: Record<string, number> = { m: 2, l: 2, t: 2, h: 1, v: 1, c: 6, s: 4, q: 4, a: 7, z: 0 };
const SCALE = 100;
// 5 closes the innermost open g / defs / clipPath
const KINDS: Record<string, number> = { path: 1, circle: 2, ellipse: 3, g: 4, defs: 6, clipPath: 7 };

class Writer {
  bytes: number[] = [];
  u(n: number) {
    if (!Number.isSafeInteger(n) || n < 0) throw new Error(`bad uvarint ${n}`);
    while (n > 127) {
      this.bytes.push((n % 128) | 128);
      n = Math.floor(n / 128);
    }
    this.bytes.push(n);
  }
  s(n: number) {
    this.u(n < 0 ? -2 * n - 1 : 2 * n);
  }
  coord(v: string | undefined) {
    if (v === undefined) throw new Error("missing coordinate");
    this.s(Math.round(Number(v) * SCALE));
  }
  raw(b: ArrayLike<number>) {
    for (let i = 0; i < b.length; i++) this.bytes.push(b[i]!);
  }
  text(t: string) {
    const b = Buffer.from(t, "utf8");
    this.u(b.length);
    this.raw(b);
  }
}

/** A path's d as [command, args] runs, numbers as written. */
function segments(d: string): [string, string[]][] {
  const toks = d.match(/[a-zA-Z]|[-+]?(?:\d*\.\d+|\d+\.?)(?:e[-+]?\d+)?/gi) ?? [];
  const out: [string, string[]][] = [];
  let i = 0;
  while (i < toks.length) {
    const cmd = toks[i++]!;
    if (!COMMANDS.includes(cmd)) throw new Error(`bad path command ${cmd}`);
    const args: string[] = [];
    while (i < toks.length && !/[a-z]/i.test(toks[i]!)) args.push(toks[i++]!);
    out.push([cmd, args]);
  }
  return out;
}

/** "#fff" -> "ffffff"; other fills as written. */
function normalColor(f: string) {
  const hex = /^#([0-9a-f]{3,8})$/i.exec(f)?.[1]?.toLowerCase();
  if (hex?.length === 3 || hex?.length === 4) return [...hex].map((c) => c + c).join("");
  return hex ?? f;
}

/** One emoji's SVG as a record (adding its colours to the pack's table). */
export function record(svg: string, colors: Map<string, number>): number[] {
  const shapes: ((w: Writer) => void)[] = [];
  let start = [0, 0];
  for (const m of svg.matchAll(/<(\/?)([a-zA-Z]+)([^>]*?)\/?>/g)) {
    const [, close, tag = "", rest = ""] = m;
    if (tag === "svg") continue;
    if (close) {
      if (KINDS[tag]! >= 4) shapes.push((x) => x.raw([5]));
      continue;
    }
    const kind = KINDS[tag];
    if (!kind) throw new Error(`unexpected <${tag}>`);
    const attrs: Record<string, string | undefined> = Object.fromEntries(
      [...rest.matchAll(/([a-zA-Z:-]+)="([^"]*)"/g)].map((a) => [a[1]!, a[2]!]),
    );
    const take = (k: string) => {
      const v = attrs[k];
      delete attrs[k];
      return v;
    };
    let fill = 0;
    const f = take("fill");
    if (f !== undefined) {
      const key = normalColor(f);
      if (!colors.has(key)) colors.set(key, colors.size);
      fill = colors.get(key)! + 1;
    }
    const data = new Writer();
    if (tag === "circle") for (const k of ["cx", "cy", "r"]) data.coord(take(k) ?? "0");
    if (tag === "ellipse") for (const k of ["cx", "cy", "rx", "ry"]) data.coord(take(k) ?? "0");
    if (tag === "path") {
      const runs: [string, string[]][] = [];
      for (const [cmd, args] of segments(take("d") ?? "")) {
        const n = ARGS[cmd.toLowerCase()]!;
        if (n === 0) {
          runs.push([cmd, []]);
          continue;
        }
        if (args.length % n) throw new Error(`odd arguments for ${cmd}`);
        for (let k = 0; k < args.length; k += 8 * n) {
          // a moveto's extra pairs are linetos; so is a split moveto run
          const c = k > 0 && (cmd === "M" || cmd === "m") ? (cmd === "M" ? "L" : "l") : cmd;
          runs.push([c, args.slice(k, k + 8 * n)]);
        }
      }
      data.u(runs.length);
      runs.forEach(([cmd, args], r) => {
        const n = ARGS[cmd.toLowerCase()]!;
        const reps = n ? args.length / n : 1;
        data.raw([COMMANDS.indexOf(cmd) | ((reps - 1) << 5)]);
        const ints = args.map((a) => Math.round(Number(a) * SCALE));
        if (r === 0 && cmd === "M") {
          // the first point: relative to the previous path's start
          const [x = 0, y = 0] = ints;
          ints[0] = x - start[0]!;
          ints[1] = y - start[1]!;
          start = [x, y];
        }
        for (const v of ints) data.s(v);
      });
    }
    const extra = Object.entries(attrs)
      .map(([k, v]) => `${k}=${v}`)
      .join(";");
    shapes.push((x) => {
      x.raw([kind | (extra ? 0x80 : 0)]);
      x.u(fill);
      x.raw(data.bytes);
      if (extra) x.text(extra);
    });
  }
  const w = new Writer();
  w.u(shapes.length);
  for (const write of shapes) write(w);
  return w.bytes;
}

/** A whole KTW1 pack (before gzip) for these emoji, skipping those `read` has no SVG for. */
export function pack(emoji: string[], read: (code: string) => string | undefined): Buffer {
  const colors = new Map<string, number>();
  const entries: [string, number[]][] = [];
  for (const e of emoji) {
    const svg = read(code(e));
    if (svg !== undefined) entries.push([code(e), record(svg, colors)]);
  }
  const w = new Writer();
  w.raw(Buffer.from("KTW1"));
  w.u(colors.size);
  for (const c of colors.keys()) {
    if (/^[0-9a-f]{6}$/.test(c)) w.raw([3, ...Buffer.from(c, "hex")]);
    else if (/^[0-9a-f]{8}$/.test(c)) w.raw([4, ...Buffer.from(c, "hex")]);
    else {
      w.raw([0]);
      w.text(c);
    }
  }
  w.u(entries.length);
  for (const [c, bytes] of entries) {
    const cps = c.split("-").map((h) => Number.parseInt(h, 16));
    w.u(cps.length);
    for (const cp of cps) w.u(cp);
    w.u(bytes.length);
  }
  for (const [, bytes] of entries) w.raw(bytes);
  return Buffer.from(w.bytes);
}

/** [emoji, name, keywords, takes a skin tone] */
export type ListEntry = [string, string, string, boolean];
export interface ListGroup {
  id: string;
  label: string;
  e: ListEntry[];
}

/** The emoji list as KEL1 (before gzip): "Emoji list" in PACKS.md. */
export function packEmojiList(groups: ListGroup[]): Buffer {
  const w = new Writer();
  w.raw(Buffer.from("KEL1"));
  w.u(groups.length);
  for (const g of groups) {
    w.text(`${g.id}\t${g.label}`);
    w.u(g.e.length);
  }
  let prev = 0;
  const names: string[] = [];
  const keywords: string[] = [];
  for (const g of groups)
    for (const [e, name, words, tones] of g.e) {
      const cps = Array.from(e, (c) => c.codePointAt(0)!);
      w.u(cps.length * 2 + (tones ? 1 : 0));
      cps.forEach((c, i) => {
        if (i === 0) {
          w.s(c - prev);
          prev = c;
        } else w.u(c === 0x200d ? 0 : c === 0xfe0f ? 1 : c);
      });
      if (/\n/.test(name + words)) throw new Error(`newline in ${name}`);
      names.push(name);
      keywords.push(words);
    }
  w.text(names.join("\n"));
  w.text(keywords.join("\n"));
  return Buffer.from(w.bytes);
}

// ---------------------------------------------------------------- sources

/** The SVG files of jdecked/twemoji's release tarball, by Twemoji code. */
export async function twemojiSvgs(): Promise<Map<string, string>> {
  const url = `https://codeload.github.com/jdecked/twemoji/tar.gz/refs/tags/v${TWEMOJI_VERSION}`;
  const res = await fetch(url);
  if (!res.ok) throw new Error(`${url}: ${res.status}`);
  const tar = gunzipSync(Buffer.from(await res.arrayBuffer()));
  const out = new Map<string, string>();
  // ustar: 512-byte headers, data padded to 512; GitHub adds a global pax header first
  let longName: string | undefined;
  for (let at = 0; at + 512 <= tar.length; ) {
    const head = tar.subarray(at, at + 512);
    if (head.every((b) => b === 0)) break;
    const str = (from: number, to: number) => head.subarray(from, to).toString("utf8").replace(/\0.*$/s, "");
    const size = Number.parseInt(str(124, 136).trim() || "0", 8);
    const type = String.fromCharCode(head[156]!);
    const prefix = str(345, 500);
    const body = tar.subarray(at + 512, at + 512 + size);
    const name = longName ?? (prefix ? `${prefix}/${str(0, 100)}` : str(0, 100));
    longName = undefined;
    if (type === "x") longName = /(?:^|\n)\d+ path=([^\n]*)/.exec(body.toString("utf8"))?.[1];
    const m = /\/assets\/svg\/([0-9a-f-]+)\.svg$/.exec(name);
    if ((type === "0" || type === "\0") && m) out.set(m[1]!, body.toString("utf8"));
    at += 512 + Math.ceil(size / 512) * 512;
  }
  if (out.size < 3000) throw new Error(`only ${out.size} SVGs in ${url}`);
  return out;
}

interface Emojibase {
  label: string;
  emoji: string;
  group?: number;
  order?: number;
  tags?: string[];
  skins?: { emoji: string; tone: number | number[] }[];
}

// emojibase group numbers -> picker groups, in Apple's order
const GROUPS: [number, string, string][] = [
  [0, "smileys", "Smileys & emotion"],
  [1, "people", "People & body"],
  [3, "nature", "Animals & nature"],
  [4, "food", "Food & drink"],
  [6, "activity", "Activities"],
  [5, "travel", "Travel & places"],
  [7, "objects", "Objects"],
  [8, "symbols", "Symbols"],
  [9, "flags", "Flags"],
];

/** The picker's groups: every emojibase emoji Twemoji draws. */
export function listGroups(data: Emojibase[], has: (code: string) => boolean): ListGroup[] {
  return GROUPS.map(([n, id, label]) => ({
    id,
    label,
    e: data
      .filter((d) => d.group === n && has(code(d.emoji)))
      .sort((a, b) => (a.order ?? 0) - (b.order ?? 0))
      .map((d): ListEntry => {
        // a tone only where every tone is the single-modifier form Twemoji draws
        // shortcut: mixed-tone pairs (🧑🏻‍🤝‍🧑🏿) and same-tone pairs whose tone sits on both people are left plain
        const tones = TONES.every((t, i) => {
          const skin = d.skins?.find((s) => s.tone === i + 1);
          return skin && skin.emoji === withTone(d.emoji, t) && has(code(skin.emoji));
        });
        return [d.emoji, d.label, (d.tags ?? []).join(" ").toLowerCase(), tones];
      }),
  }));
}

async function main() {
  const [svgs, data] = await Promise.all([
    twemojiSvgs(),
    fetch(`https://cdn.jsdelivr.net/npm/emojibase-data@${EMOJIBASE_VERSION}/en/data.json`).then((r) => {
      if (!r.ok) throw new Error(`emojibase-data: ${r.status}`);
      return r.json() as Promise<Emojibase[]>;
    }),
  ]);
  const read = (c: string) => svgs.get(c);
  const groups = listGroups(data, (c) => svgs.has(c));
  mkdirSync(OUT, { recursive: true });
  for (const f of readdirSync(OUT)) if (f.endsWith(".bin")) rmSync(new URL(f, OUT));
  let total = 0;
  const sizes: string[] = [];
  const write = (name: string, raw: Buffer) => {
    // gzipped here: servers rarely compress binary, the browser unzips it
    const bin = gzipSync(raw, { level: 9 });
    writeFileSync(new URL(`${name}.bin`, OUT), bin);
    total += bin.length;
    sizes.push(`${name} ${(bin.length / 1024).toFixed(1)} KB`);
  };
  for (const g of groups) {
    write(g.id, pack(g.e.map(([e]) => e), read));
    const toned = g.e.filter(([, , , t]) => t);
    if (toned.length) TONES.forEach((t, i) => write(`${g.id}-${i + 1}`, pack(toned.map(([e]) => withTone(e, t)), read)));
  }
  write("emoji", packEmojiList(groups));
  const count = groups.reduce((n, g) => n + g.e.length, 0);
  console.log(`${sizes.join("\n")}\n${count} emoji, ${(total / 1024).toFixed(0)} KB in all`);
}

if ((import.meta as { main?: boolean }).main) await main();
