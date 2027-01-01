import { describe, expect, it } from "vitest";
import {
  keyText,
  nextCursor,
  shownKey,
  visibleSelection
} from "./logic";
import type { KVKey, KVKeyPage } from "./types";

const k = (key: string, o: Partial<KVKey> = {}): KVKey => ({ key, ns: "", version: 1, size: 3, contentType: "text/plain", preview: "abc", ...o });
const page = (keys: string[], next?: string): KVKeyPage => ({ items: keys.map((x) => k(x)), next });

describe("shownKey and keyText", () => {
  it("makes invisible names visible; only the shown name, never the copy", () => {
    expect(shownKey(" ")).toBe("␣");
    expect(shownKey(" a b ")).toBe("␣a b␣");
    expect(shownKey("\n")).toBe("\\n");
    expect(shownKey("a\u0000\t\u200Bb\u202E")).toBe("a\\x00\\t\\u200bb\\u202e");
    expect(keyText(" a\n")).toBe(" a\n");
  });
});

describe("paging", () => {
  it("stops at no cursor, an empty page or a cursor seen before", () => {
    expect(nextCursor(page(["a"], "c1"), [page(["a"], "c1")])).toBe("c1");
    expect(nextCursor(page(["a"]), [page(["a"])])).toBeUndefined();
    expect(nextCursor(page([], "c2"), [page([], "c2")])).toBeUndefined();
    const first = page(["a"], "c1");
    const again = page(["b"], "c1");
    expect(nextCursor(again, [first, again])).toBeUndefined();
  });
  it("keeps only selected keys still on screen", () => {
    expect(visibleSelection(new Set(["a", "gone"]), [k("a"), k("b")])).toEqual(["a"]);
  });
});
