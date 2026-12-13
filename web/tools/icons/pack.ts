// Packs the icon picker's Icons (Lucide) and Logos (SVGL) tabs into gzipped
// binary packs, the way the Twemoji packs are made (../twemoji/pack.ts, format
// notes in ./PACKS.md, after the owner's kalm icons.bin):
//   web/src/assets/icons/lucide.bin     every Lucide icon (KIC1): names, tags, shapes as varints
//   web/src/assets/icons/svgl.bin       the SVGL catalogue (KSL1): slugs, titles, categories, chunk
//   web/src/assets/icons/svgl-<n>.bin   the logos' SVG text (KSV1), ~SVGL_CHUNK logos each
// Sources, fetched here only (dev / release time, never at runtime):
//   Lucide   lucide-static on npm (icon-nodes.json, tags.json), ISC
//   SVGL     https://api.svgl.app catalogue and https://svgl.app/library/*.svg, MIT;
//            the logos are trademarks of their owners (NOTICE.md)
//
// usage (from web/): bun run gen:icons
import { mkdirSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { gunzipSync, gzipSync } from "node:zlib";

export const LUCIDE_VERSION = "1.91.0"; // keep equal to lucide-react in package.json
const SVGL_API = "https://api.svgl.app";
const SVGL_CHUNK = 48; // logos per chunk file: a brand tile downloads one chunk, not the catalogue
const SVGL_MAX_BYTES = 48 * 1024; // logos bigger than this (embedded bitmaps) are left out
const OUT = new URL("../../src/assets/icons/", import.meta.url);

// ---------------------------------------------------------------- writer

export class Writer {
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
  /** A coordinate: svarint of value × 100. */
  c(v: string | number | undefined) {
    if (v === undefined || v === "") throw new Error("missing coordinate");
    this.s(Math.round(Number(v) * 100));
  }
  byte(b: number) {
    this.bytes.push(b & 255);
  }
  text(t: string) {
    const b = Buffer.from(t, "utf8");
    this.u(b.length);
    for (const x of b) this.bytes.push(x);
  }
  done(magic: string): Buffer {
    return gzipSync(Buffer.concat([Buffer.from(magic, "ascii"), Buffer.from(this.bytes)]), { level: 9 });
  }
}

export const COMMANDS = "MmLlHhVvCcSsQqTtAaZz";
const ARGS: Record<string, number> = { m: 2, l: 2, t: 2, h: 1, v: 1, c: 6, s: 4, q: 4, a: 7, z: 0 };

/** A path's d as [command, args] runs. */
function segments(d: string): [string, string[]][] {
  const toks = d.match(/[a-zA-Z]|[-+]?(?:\d*\.\d+|\d+\.?)(?:e[-+]?\d+)?/gi) ?? [];
  const out: [string, string[]][] = [];
  let i = 0;
  while (i < toks.length) {
    const cmd = toks[i++]!;
    if (!COMMANDS.includes(cmd)) throw new Error(`bad path command ${cmd} in ${d}`);
    const args: string[] = [];
    while (i < toks.length && !/[a-z]/i.test(toks[i]!)) args.push(toks[i++]!);
    out.push([cmd, args]);
  }
  return out;
}

/**
 * Path data: uvarint segment count, then per segment one byte (command index in
 * COMMANDS, low 5 bits; repeats − 1, top 3 bits) and repeats × args coordinates.
 */
export function writePath(w: Writer, d: string) {
  const runs: [number, number, string[]][] = [];
  for (const [cmd, args] of segments(d)) {
    const n = ARGS[cmd.toLowerCase()]!;
    if (n === 0) {
      runs.push([COMMANDS.indexOf(cmd), 1, []]);
      continue;
    }
    if (args.length % n) throw new Error(`bad arg count for ${cmd} in ${d}`);
    let rest = args;
    let c = cmd;
    while (rest.length) {
      const take = Math.min(8, rest.length / n);
      runs.push([COMMANDS.indexOf(c), take, rest.slice(0, take * n)]);
      rest = rest.slice(take * n);
      if (c === "M") c = "L"; // an M run continues as L
      else if (c === "m") c = "l";
    }
  }
  w.u(runs.length);
  for (const [ci, rep, args] of runs) {
    w.byte(ci | ((rep - 1) << 5));
    for (const a of args) w.c(a);
  }
}

// ---------------------------------------------------------------- tar

function untar(tgz: Buffer): Map<string, Buffer> {
  const tar = gunzipSync(tgz);
  const out = new Map<string, Buffer>();
  for (let at = 0; at + 512 <= tar.length; ) {
    const head = tar.subarray(at, at + 512);
    if (head.every((b) => b === 0)) break;
    const str = (from: number, to: number) => head.subarray(from, to).toString("utf8").replace(/\0.*$/s, "");
    const size = Number.parseInt(str(124, 136).trim() || "0", 8);
    out.set(str(0, 100), tar.subarray(at + 512, at + 512 + size));
    at += 512 + Math.ceil(size / 512) * 512;
  }
  return out;
}

// ---------------------------------------------------------------- lucide (KIC1)

type Node = [string, Record<string, string | number>][];
// shape kinds; 0x80 on the kind byte: a fill string follows the shape
const SHAPES: Record<string, number> = { path: 1, circle: 2, ellipse: 3, rect: 4, line: 5, polyline: 6, polygon: 7 };

export function lucidePack(nodes: Record<string, Node>, tags: Record<string, string[]>, version: string): Buffer {
  const w = new Writer();
  w.text(version);
  const names = Object.keys(nodes).toSorted();
  w.u(names.length);
  for (const name of names) {
    w.text(name);
    w.text((tags[name] ?? []).join(","));
    const node = nodes[name]!;
    w.u(node.length);
    for (const [el, a] of node) {
      const kind = SHAPES[el];
      if (!kind) throw new Error(`${name}: unknown element ${el}`);
      const fill = a.fill === undefined ? undefined : String(a.fill);
      if (el === "rect") {
        // rect: bit 0x40 = rx present, 0x20 = ry present
        w.byte(kind | (fill ? 0x80 : 0) | (a.rx !== undefined ? 0x40 : 0) | (a.ry !== undefined ? 0x20 : 0));
        for (const k of ["x", "y", "width", "height"]) w.c(a[k] ?? 0);
        if (a.rx !== undefined) w.c(a.rx);
        if (a.ry !== undefined) w.c(a.ry);
      } else {
        w.byte(kind | (fill ? 0x80 : 0));
        if (el === "path") writePath(w, String(a.d));
        else if (el === "circle") for (const k of ["cx", "cy", "r"]) w.c(a[k] ?? 0);
        else if (el === "ellipse") for (const k of ["cx", "cy", "rx", "ry"]) w.c(a[k] ?? 0);
        else if (el === "line") for (const k of ["x1", "y1", "x2", "y2"]) w.c(a[k] ?? 0);
        else {
          const pts = String(a.points).trim().split(/[\s,]+/);
          w.u(pts.length);
          for (const p of pts) w.c(p);
        }
      }
      if (fill) w.text(fill);
    }
  }
  return w.done("KIC1");
}

async function lucideSources(): Promise<{ nodes: Record<string, Node>; tags: Record<string, string[]> }> {
  const url = `https://registry.npmjs.org/lucide-static/-/lucide-static-${LUCIDE_VERSION}.tgz`;
  const res = await fetch(url);
  if (!res.ok) throw new Error(`${url}: ${res.status}`);
  const files = untar(Buffer.from(await res.arrayBuffer()));
  const json = (n: string) => JSON.parse(files.get(`package/${n}`)?.toString("utf8") ?? "null");
  const nodes = json("icon-nodes.json");
  if (!nodes) throw new Error(`${url}: no icon-nodes.json`);
  return { nodes, tags: json("tags.json") ?? {} };
}

// ---------------------------------------------------------------- svgl (KSL1 + KSV1)

interface SvglEntry {
  title: string;
  category: string | string[];
  route: string | { light: string; dark: string };
  url?: string;
}

/** The logo's slug: its file name without .svg and a -light/-dark suffix. */
export const slugOf = (route: string) => route.replace(/^.*\//, "").replace(/\.svg$/, "").replace(/-(light|dark)$/, "");

/** SVG text as small as it renders the same: no prolog, comments, metadata or whitespace between tags. */
export function minifySvg(svg: string): string {
  let s = svg
    .replace(/<\?xml[^>]*\?>/g, "")
    .replace(/<!DOCTYPE[^>]*>/gi, "")
    .replace(/<!--[\s\S]*?-->/g, "")
    .replace(/<metadata[\s\S]*?<\/metadata>/gi, "")
    .replace(/<title[\s\S]*?<\/title>/gi, "")
    .replace(/>\s+</g, "><")
    .replace(/\s+/g, " ")
    .trim();
  if (!/^<svg[\s>]/.test(s)) throw new Error("not an SVG");
  if (!/xmlns="http:\/\/www\.w3\.org\/2000\/svg"/.test(s)) s = s.replace(/^<svg/, '<svg xmlns="http://www.w3.org/2000/svg"');
  return s;
}

async function fetchText(url: string, tries = 4): Promise<string> {
  for (let i = 1; ; i++) {
    try {
      const r = await fetch(url);
      if (r.ok) return await r.text();
      if (r.status === 404) throw new Error(`${url}: 404`);
      throw new Error(`${url}: ${r.status}`);
    } catch (e) {
      if (i >= tries || String(e).includes("404")) throw e;
      await new Promise((r) => setTimeout(r, 500 * i));
    }
  }
}

async function pool<T, R>(items: T[], n: number, f: (t: T) => Promise<R>): Promise<R[]> {
  const out: R[] = [];
  let next = 0;
  await Promise.all(
    Array.from({ length: n }, async () => {
      while (next < items.length) {
        const i = next++;
        out[i] = await f(items[i]!);
      }
    }),
  );
  return out;
}

export interface Logo {
  slug: string;
  title: string;
  categories: string[];
  /** The logo, or its variant for dark backgrounds when it has two. */
  dark: string;
  /** The variant for light backgrounds, when different. */
  light?: string;
}

export function svglPacks(logos: Logo[]): { list: Buffer; chunks: Buffer[] } {
  const cats = [...new Set(logos.flatMap((l) => l.categories))].toSorted();
  // Chunks follow the Logos tab's order (first category, biggest first), so its first
  // screen comes from one or two chunks rather than all of them.
  const size = new Map<string, number>();
  for (const l of logos) size.set(l.categories[0] ?? "", (size.get(l.categories[0] ?? "") ?? 0) + 1);
  const rank = (l: Logo) => size.get(l.categories[0] ?? "") ?? 0;
  const order = logos.toSorted((a, b) => rank(b) - rank(a) || (a.categories[0] ?? "").localeCompare(b.categories[0] ?? "") || logos.indexOf(a) - logos.indexOf(b));
  const chunkOf = new Map(order.map((l, i) => [l.slug, Math.floor(i / SVGL_CHUNK)]));
  const w = new Writer();
  w.u(cats.length);
  for (const c of cats) w.text(c);
  w.u(logos.length);
  for (const l of logos) {
    w.text(l.slug);
    w.text(l.title);
    w.u(l.categories.length);
    for (const c of l.categories) w.u(cats.indexOf(c));
    w.byte(l.light ? 1 : 0);
    w.u(chunkOf.get(l.slug)!);
  }
  const chunks: Buffer[] = [];
  for (let i = 0; i < order.length; i += SVGL_CHUNK) {
    const c = new Writer();
    const part = order.slice(i, i + SVGL_CHUNK);
    c.u(part.length);
    for (const l of part) {
      c.text(l.slug);
      c.text(l.dark);
      if (l.light) c.text(l.light);
    }
    chunks.push(c.done("KSV1"));
  }
  return { list: w.done("KSL1"), chunks };
}

async function svglSources(): Promise<Logo[]> {
  const list = JSON.parse(await fetchText(SVGL_API)) as SvglEntry[];
  const seen = new Set<string>();
  const logos = await pool(list, 8, async (e): Promise<Logo | null> => {
    const dark = typeof e.route === "string" ? e.route : e.route.dark;
    const light = typeof e.route === "string" ? undefined : e.route.light;
    const slug = slugOf(dark);
    try {
      const d = minifySvg(await fetchText(dark));
      const l = light ? minifySvg(await fetchText(light)) : undefined;
      if (d.length + (l?.length ?? 0) > SVGL_MAX_BYTES) {
        console.warn(`  skip ${slug}: ${d.length + (l?.length ?? 0)} bytes`);
        return null;
      }
      return { slug, title: e.title, categories: Array.isArray(e.category) ? e.category : [e.category], dark: d, light: l !== d ? l : undefined };
    } catch (err) {
      console.warn(`  skip ${slug}: ${err}`);
      return null;
    }
  });
  return logos
    .filter((l): l is Logo => !!l && !seen.has(l.slug) && !!seen.add(l.slug))
    .toSorted((a, b) => a.title.localeCompare(b.title, "en", { sensitivity: "base" }));
}

// ---------------------------------------------------------------- main

if (import.meta.main) {
  mkdirSync(OUT, { recursive: true });
  for (const f of readdirSync(OUT)) if (f.endsWith(".bin")) rmSync(new URL(f, OUT));
  const { nodes, tags } = await lucideSources();
  const lucide = lucidePack(nodes, tags, LUCIDE_VERSION);
  writeFileSync(new URL("lucide.bin", OUT), lucide);
  console.log(`lucide.bin  ${Object.keys(nodes).length} icons  ${(lucide.length / 1024).toFixed(0)} KiB`);
  const logos = await svglSources();
  const { list, chunks } = svglPacks(logos);
  writeFileSync(new URL("svgl.bin", OUT), list);
  chunks.forEach((c, i) => writeFileSync(new URL(`svgl-${i}.bin`, OUT), c));
  const total = chunks.reduce((n, c) => n + c.length, 0);
  console.log(`svgl.bin    ${logos.length} logos  ${(list.length / 1024).toFixed(0)} KiB list + ${chunks.length} chunks ${(total / 1024).toFixed(0)} KiB`);
}
