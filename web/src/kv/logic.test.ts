import { describe, expect, it } from "vitest";
import {
  byteLength,
  connectVariables,
  countdown,
  decodeValue,
  downloadName,
  durationLabel,
  exportName,
  flatten,
  formatJson,
  isJsonType,
  jsonProblem,
  keyError,
  keyText,
  keyWarning,
  msLeft,
  namespaceError,
  nextCursor,
  parseDuration,
  parsePresets,
  patchKey,
  previewOf,
  reference,
  shownKey,
  snippet,
  toBase64,
  valueBytes,
  valueText,
  visibleSelection,
  withoutKeys,
} from "./logic";
import type { KVKey, KVKeyPage } from "./types";

const b64 = (s: string) => toBase64(new TextEncoder().encode(s));
const k = (key: string, o: Partial<KVKey> = {}): KVKey => ({ key, ns: "", version: 1, size: 3, contentType: "text/plain", preview: "abc", ...o });
const page = (keys: string[], next?: string): KVKeyPage => ({ items: keys.map((x) => k(x)), next });

describe("connect variables", () => {
  it("uses the shared envnames rule with the KV word", () => {
    expect(connectVariables("cache")).toEqual({ CACHE_KV_URL: "KV_URL", CACHE_KV_TOKEN: "KV_TOKEN" });
    expect(connectVariables("sessions-kv")).toEqual({ SESSIONS_KV_URL: "KV_URL", SESSIONS_KV_TOKEN: "KV_TOKEN" });
    expect(connectVariables("kv")).toEqual({ KV_URL: "KV_URL", KV_TOKEN: "KV_TOKEN" });
  });
  it("writes a reference", () => expect(reference("cache", "KV_URL")).toBe("${{ cache.KV_URL }}"));
});

describe("keyError (the contract's key rules)", () => {
  it("accepts any UTF-8, as Redis clients write it", () => {
    for (const ok of ["a", "user/42", "café/☕", "dir/", "a.b", "...x", "x/.hidden", "cache:http://host/", "/user", "a//b", "..", "a/../b", "a\tb", " "]) expect(keyError(ok)).toBeNull();
  });
  it("warns about keys a URL path can't carry, which Kild's SDKs use", () => {
    for (const ok of ["", "a", "user/42", "dir/", "...x", "x/.hidden"]) expect(keyWarning(ok)).toBeNull();
    for (const odd of ["/user", "a//b", ".", "..", "a/./b", "a/..", "a\tb", "a\u0085b"]) expect(keyWarning(odd)).toMatch(/SDKs can't/);
  });
  it("refuses an empty key", () => expect(keyError("")).toMatch(/Name the key/));
  it("counts bytes, not characters", () => {
    expect(keyError("é".repeat(1024))).toBeNull(); // 2048 bytes
    expect(keyError("é".repeat(1025))).toMatch(/2050 bytes/);
    expect(keyError("abcd", 3)).toMatch(/at most 3/);
  });
  it("refuses a lone surrogate (not valid UTF-8)", () => expect(keyError("a\uD800b")).toMatch(/UTF-8/));
});

describe("shownKey and keyText", () => {
  it("shows bytes that were not UTF-8 as \\xNN, in the copy too", () => {
    expect(shownKey("a\u{10FF80}\u{10FFFF}")).toBe("a\\x80\\xff");
    expect(keyText("a\u{10FF80}\u{10FFFF}")).toBe("a\\x80\\xff");
    expect(shownKey("\u{10FF7F}")).toBe("\u{10FF7F}"); // just below: an ordinary code point
  });
  it("leaves ordinary keys as they are, slashes, dots and emoji included", () => {
    for (const k of ["user/42", "cache:http://h//a/../b", "..", "café/☕", "👨‍👩‍👧", "two words"]) expect(shownKey(k)).toBe(k);
  });
  it("makes invisible names visible; only the shown name, never the copy", () => {
    expect(shownKey(" ")).toBe("␣");
    expect(shownKey(" a b ")).toBe("␣a b␣");
    expect(shownKey("\n")).toBe("\\n");
    expect(shownKey("a\u0000\t\u200Bb\u202E")).toBe("a\\x00\\t\\u200bb\\u202e");
    expect(keyText(" a\n")).toBe(" a\n");
  });
});

describe("namespaceError", () => {
  it("allows the default and printable names up to 128 bytes", () => {
    expect(namespaceError("")).toBeNull();
    expect(namespaceError("x".repeat(128))).toBeNull();
    expect(namespaceError("x".repeat(129))).toMatch(/128/);
    expect(namespaceError("a\nb")).toMatch(/control/);
  });
});

describe("values", () => {
  it("detects JSON content types", () => {
    expect(isJsonType("application/json")).toBe(true);
    expect(isJsonType("application/json; charset=utf-8")).toBe(true);
    expect(isJsonType("application/vnd.api+json")).toBe(true);
    expect(isJsonType("text/plain")).toBe(false);
    expect(isJsonType("application/jsonl")).toBe(false);
  });
  it("decodes JSON (null included), text, base64 text, binary and empty", () => {
    expect(decodeValue({ value: { a: 1 } })).toEqual({ kind: "json", text: '{\n  "a": 1\n}' });
    expect(decodeValue({ value: null })).toEqual({ kind: "json", text: "null" });
    expect(decodeValue({ text: "hi" })).toEqual({ kind: "text", text: "hi" });
    expect(decodeValue({ text: "" })).toEqual({ kind: "empty" });
    expect(decodeValue({ data: b64("plain") })).toEqual({ kind: "text", text: "plain" });
    expect(decodeValue({ data: toBase64(Uint8Array.of(0, 1, 2, 255)) }).kind).toBe("binary");
    expect(decodeValue({})).toEqual({ kind: "empty" });
  });
  it("copies binary as base64 and downloads JSON compact", () => {
    const bin = toBase64(Uint8Array.of(0, 159, 146, 150));
    expect(valueText({ data: bin })).toBe(bin);
    expect(new TextDecoder().decode(valueBytes({ value: { a: [1, 2] } }))).toBe('{"a":[1,2]}');
  });
  it("explains a JSON problem, says nothing for valid JSON", () => {
    expect(jsonProblem('{"a": 1}')).toBeNull();
    expect(jsonProblem("null")).toBeNull();
    expect(jsonProblem('{"a": }')).toMatch(/^Not valid JSON\./);
    expect(jsonProblem("")).toMatch(/^Not valid JSON\./);
  });
  it("formats JSON and leaves broken JSON alone", () => {
    expect(formatJson('{"a":1}')).toBe('{\n  "a": 1\n}');
    expect(formatJson("{nope")).toBe("{nope");
  });
  it("previews on one line, cut with an ellipsis; binary and empty say so", () => {
    expect(previewOf(k("x", { preview: "a\n  b\tc" }))).toBe("a b c");
    expect(previewOf(k("x", { preview: "abcdefghij" }), 5)).toBe("abcd…");
    expect(previewOf(k("x", { preview: undefined, size: 2048, contentType: "image/png" }))).toBe("2.0kb binary");
    expect(previewOf(k("x", { size: 0, preview: "" }))).toBe("(empty)");
  });
  it("names downloads and exports safely", () => {
    expect(downloadName("blob/avatar.png", "image/png")).toBe("avatar.png");
    expect(downloadName("config/flags", "application/json")).toBe("flags.json");
    expect(downloadName("a b/ü?", "text/plain")).toBe("_.txt");
    expect(exportName("cache")).toBe("cache.ndjson");
    expect(exportName("cache", "user sessions")).toBe("cache-user_sessions.ndjson");
  });
  it("measures UTF-8 bytes", () => expect(byteLength("é☕")).toBe(5));
});

describe("expiry", () => {
  it("counts down in at most 7 characters", () => {
    expect(countdown(null)).toBe("never");
    expect(countdown(0)).toBe("expired");
    expect(countdown(-5)).toBe("expired");
    expect(countdown(1)).toBe("1s");
    expect(countdown(42_000)).toBe("42s");
    expect(countdown(243_000)).toBe("4m 03s");
    expect(countdown(3 * 3_600_000 + 12 * 60_000)).toBe("3h 12m");
    expect(countdown(5 * 86_400_000 + 4 * 3_600_000)).toBe("5d 04h");
    expect(countdown(400 * 86_400_000).length).toBeLessThanOrEqual(7);
  });
  it("measures what is left", () => {
    expect(msLeft(undefined, 0)).toBeNull();
    expect(msLeft("1970-01-01T00:00:10.000Z", 4000)).toBe(6000);
  });
  it("parses durations and refuses zero, negatives and junk", () => {
    expect(parseDuration("90s")).toBe(90_000);
    expect(parseDuration("5m")).toBe(300_000);
    expect(parseDuration("1.5h")).toBe(5_400_000);
    expect(parseDuration("2D")).toBe(172_800_000);
    expect(parseDuration("1w")).toBe(604_800_000);
    expect(parseDuration("30")).toBe(30_000);
    for (const bad of ["", "0", "0s", "-5m", "5 minutes", "m"]) expect(parseDuration(bad)).toBeNull();
  });
  it("labels durations with the largest whole unit", () => {
    expect(durationLabel(60_000)).toBe("1m");
    expect(durationLabel(90_000)).toBe("90s");
    expect(durationLabel(86_400_000)).toBe("1d");
    expect(durationLabel(604_800_000)).toBe("1w");
  });
  it("reads the presets setting: valid, at least a second, each once, shortest first", () => {
    expect(parsePresets("1h, 1m,bogus,1m,500ms,0,7d")).toEqual([60_000, 3_600_000, 604_800_000]);
  });
});

describe("paging", () => {
  it("flattens pages and hides a key a store repeats", () => {
    expect(flatten([page(["a", "b"]), page(["b", "c"])]).map((x) => x.key)).toEqual(["a", "b", "c"]);
    expect(flatten(undefined)).toEqual([]);
  });
  it("stops at no cursor, an empty page or a cursor seen before", () => {
    expect(nextCursor(page(["a"], "c1"), [page(["a"], "c1")])).toBe("c1");
    expect(nextCursor(page(["a"]), [page(["a"])])).toBeUndefined();
    expect(nextCursor(page([], "c2"), [page([], "c2")])).toBeUndefined();
    const first = page(["a"], "c1");
    const again = page(["b"], "c1");
    expect(nextCursor(again, [first, again])).toBeUndefined();
  });
  it("drops and patches keys in every page", () => {
    const pages = [page(["a", "b"]), page(["c"])];
    expect(withoutKeys(pages, new Set(["b", "c"])).flatMap((p) => p.items.map((x) => x.key))).toEqual(["a"]);
    const patched = patchKey(pages, "c", { version: 9 });
    expect(patched[1]!.items[0]!.version).toBe(9);
    expect(patched[0]).toBe(pages[0]); // untouched pages keep their identity
  });
  it("keeps only selected keys still on screen", () => {
    expect(visibleSelection(new Set(["a", "gone"]), [k("a"), k("b")])).toEqual(["a"]);
  });
});

describe("snippets", () => {
  it("name the variables Connect stages", () => {
    for (const lang of ["go", "ts", "python", "curl"] as const) {
      const s = snippet(lang, "user-cache");
      expect(s).toContain("USER_CACHE_KV_URL");
      expect(s).toContain("USER_CACHE_KV_TOKEN");
    }
  });
});
