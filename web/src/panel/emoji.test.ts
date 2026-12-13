// @vitest-environment node
// Round trip of the Twemoji packs (web/tools/twemoji/PACKS.md): the packer's
// output read back by the app gives the same drawing as the source SVG, for
// fixtures copied from jdecked/twemoji (CC-BY 4.0) and for the committed packs.
// Adapted from the owner's kalm project (interfaces/web/app/lib/twemoji.test.ts).
import { readdirSync, readFileSync } from "node:fs";
import { gunzipSync } from "node:zlib";
import { describe, expect, test } from "vitest";
import { pack, packEmojiList, type ListGroup } from "../../tools/twemoji/pack";
import { expandTwemoji, parseEmojiList, parseTwemojiPack, SKIN_TONES, twemojiCode, withTone } from "./emoji";

const fixtures = new URL("./__fixtures__/twemoji/", import.meta.url);
const packs = new URL("../assets/twemoji/", import.meta.url);
const fixture = (code: string) => readFileSync(new URL(`${code}.svg`, fixtures), "utf8");
const committed = (name: string) => gunzipSync(readFileSync(new URL(`${name}.bin`, packs)));

// plain, ZWJ sequence, skin tone, defs + clipPath, flag
const CASES: [string, string][] = [
  ["😀", "1f600"],
  ["👩‍💻", "1f469-200d-1f4bb"],
  ["👍🏽", "1f44d-1f3fd"],
  ["🫨", "1fae8"],
  ["🇯🇵", "1f1ef-1f1f5"],
];

const ARGS: Record<string, number> = { m: 2, l: 2, t: 2, h: 1, v: 1, c: 6, s: 4, q: 4, a: 7, z: 0 };
const GEOMETRY = new Set(["d", "cx", "cy", "r", "rx", "ry", "fill", "xmlns", "viewBox", "xml:space"]);

/** A drawing as comparable lines: shapes, fills, other attributes, path segments one per argument group, numbers to 2 decimals. */
function drawing(svg: string): string[] {
  const out: string[] = [];
  for (const m of svg.matchAll(/<(\/?)([a-zA-Z]+)([^>]*?)\/?>/g)) {
    const [, close, tag = "", rest = ""] = m;
    if (tag === "svg") continue;
    if (close) {
      out.push(`/${tag}`);
      continue;
    }
    const attrs = Object.fromEntries([...rest.matchAll(/([a-zA-Z:-]+)="([^"]*)"/g)].map((a) => [a[1]!, a[2]!]));
    const fill = attrs.fill?.toLowerCase().replace(/^#([0-9a-f])([0-9a-f])([0-9a-f])$/, "#$1$1$2$2$3$3");
    out.push(`${tag} ${fill ?? "-"}`);
    for (const k of ["cx", "cy", "r", "rx", "ry"]) if (attrs[k] !== undefined) out.push(`${k} ${Number(attrs[k]).toFixed(2)}`);
    for (const k of Object.keys(attrs).sort()) if (!GEOMETRY.has(k)) out.push(`${k}=${attrs[k]}`);
    const toks = attrs.d?.match(/[a-zA-Z]|[-+]?(?:\d*\.\d+|\d+\.?)(?:e[-+]?\d+)?/gi) ?? [];
    for (let i = 0; i < toks.length; ) {
      const cmd = toks[i++]!;
      const nums: number[] = [];
      while (i < toks.length && !/[a-z]/i.test(toks[i]!)) nums.push(Number(toks[i++]));
      const n = ARGS[cmd.toLowerCase()]!;
      if (!n) out.push(cmd);
      else
        for (let k = 0; k < nums.length; k += n) {
        const c = k > 0 && cmd === "M" ? "L" : k > 0 && cmd === "m" ? "l" : cmd;
        out.push(`${c} ${nums.slice(k, k + n).map((v) => v.toFixed(2)).join(" ")}`);
      }
    }
  }
  return out;
}

/** Same drawing; 2-decimal rounding may tip a value by a hundredth. */
function expectSameDrawing(got: string, want: string) {
  const a = drawing(got);
  const b = drawing(want);
  expect(a.length).toBe(b.length);
  a.forEach((line, i) => {
    if (line === b[i]) return;
    const [x, ...xs] = line.split(" ");
    const [y, ...ys] = (b[i] ?? "").split(" ");
    expect(x).toBe(y);
    xs.forEach((v, k) => expect(Math.abs(Number(v) - Number(ys[k]))).toBeLessThan(0.0101));
  });
}

describe("Twemoji naming", () => {
  test("FE0F dropped unless the emoji is a ZWJ sequence; tone after the first code point", () => {
    expect(twemojiCode("🏋️")).toBe("1f3cb");
    expect(twemojiCode("🏋️‍♀️")).toBe("1f3cb-fe0f-200d-2640-fe0f");
    expect(twemojiCode("⚙️")).toBe("2699");
    for (const [e, code] of CASES) expect(twemojiCode(e)).toBe(code);
    expect(withTone("👍", SKIN_TONES[3])).toBe("👍🏽");
    expect(withTone("✌️", SKIN_TONES[1])).toBe("✌🏻");
  });
});

describe("KTW1 pack round trip", () => {
  test("pack → parse → expand gives each fixture's drawing", () => {
    const parsed = parseTwemojiPack(pack(CASES.map(([e]) => e), (c) => fixture(c)));
    expect([...parsed.index.keys()]).toEqual(CASES.map(([, c]) => c));
    for (const [, code] of CASES) expectSameDrawing(expandTwemoji(parsed, code) ?? "", fixture(code));
    expect(expandTwemoji(parsed, "1f601")).toBeNull();
  });

  test("the committed packs hold the same drawings", () => {
    const where: Record<string, string> = { "1f600": "smileys", "1f469-200d-1f4bb": "people", "1f44d-1f3fd": "people-3", "1fae8": "smileys", "1f1ef-1f1f5": "flags" };
    for (const [, code] of CASES) expectSameDrawing(expandTwemoji(parseTwemojiPack(committed(where[code]!)), code) ?? "", fixture(code));
  });

  test("every listed emoji (and each of its skin tones) is in its group's pack", () => {
    const groups = parseEmojiList(committed("emoji"));
    const tonedGroups = groups.filter((g) => g.items.some((it) => it.tone)).length;
    expect(readdirSync(packs).filter((f) => f.endsWith(".bin")).length).toBe(groups.length + 1 + 5 * tonedGroups);
    let checked = 0;
    for (const g of groups) {
      const plain = parseTwemojiPack(committed(g.id));
      for (const it of g.items) expect(plain.index.has(twemojiCode(it.e)), `${it.e} ${it.name}`).toBe(true);
      SKIN_TONES.forEach((t, i) => {
        if (!t || !g.items.some((it) => it.tone)) return;
        const toned = parseTwemojiPack(committed(`${g.id}-${i}`));
        for (const it of g.items) if (it.tone) expect(toned.index.has(twemojiCode(withTone(it.e, t))), `${it.e} tone ${i}`).toBe(true);
      });
      checked += g.items.length;
    }
    expect(checked).toBeGreaterThan(1800);
  });
});

describe("KEL1 emoji list", () => {
  test("round trip keeps groups, emoji, names, keywords and tones", () => {
    const groups: ListGroup[] = [
      { id: "smileys", label: "Smileys & emotion", e: [["😀", "grinning face", "face grin", false]] },
      { id: "people", label: "People & body", e: [["👍", "thumbs up", "+1 hand thumb up", true], ["👩‍💻", "woman technologist", "coder woman", true], ["🏋️‍♀️", "woman lifting weights", "", false]] },
    ];
    expect(parseEmojiList(packEmojiList(groups))).toEqual(
      groups.map((g) => ({ id: g.id, label: g.label, items: g.e.map(([e, name, words, tone]) => ({ e, name, words, tone })) })),
    );
  });

  test("the committed list has names and keywords to search", () => {
    const items = parseEmojiList(committed("emoji")).flatMap((g) => g.items);
    const grin = items.find((it) => it.e === "😀");
    expect(grin?.name).toBe("grinning face");
    expect(grin?.words).toContain("smile");
    expect(items.find((it) => it.e === "👍")?.tone).toBe(true);
    expect(items.find((it) => it.e === "👩‍💻")?.tone).toBe(true);
  });
});
