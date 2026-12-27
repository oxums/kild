import { expect, it } from "vitest";
import { checkEntry, entryName, joinIndexes, parseIndexes, readPaste } from "./indexes";

const K = `RW${"Qa1+/".repeat(10)}abcd`;

it("reads and writes component.index.urls", () => {
  const l = parseIndexes(`official, https://example.com/index.json ${K}\n/srv/my index  ${K}\r\n`);
  expect(l.map((e) => [e.official, e.location, e.key])).toEqual([[true, "", ""], [false, "https://example.com/index.json", K], [false, "/srv/my index", K]]);
  expect(joinIndexes(l)).toBe(`official, https://example.com/index.json ${K}, /srv/my index ${K}`);
  expect(parseIndexes(" , ")).toEqual([]);
  expect(joinIndexes(parseIndexes("https://example.com/no-key.json"))).toBe("https://example.com/no-key.json");
});

it("names an index that was not read yet", () => {
  expect(parseIndexes(`https://example.com/a/index.json ${K}, /srv/lab/ ${K}, C:\\kild\\lab ${K}`).map(entryName)).toEqual(["example.com", "lab", "lab"]);
});

it("takes an address with its key, and a whole .pub file", () => {
  expect(readPaste(`https://example.com/index.json ${K}`)).toEqual({ location: "https://example.com/index.json", key: K });
  expect(readPaste(`untrusted comment: minisign public key AB12\n${K}\n`)).toEqual({ location: undefined, key: K });
  expect(readPaste("https://example.com/index.json")).toEqual({ location: "https://example.com/index.json", key: undefined });
});

it("says what is wrong before the server does", () => {
  const have = parseIndexes(`https://example.com/index.json ${K}`);
  const other = K.replace("Qa", "Zz");
  expect(checkEntry("https://other.example/index.json", other, have)).toEqual({});
  expect(checkEntry("/srv/index", other, have)).toEqual({});
  expect(checkEntry("http://a.example/i.json", other, have).location).toContain("https");
  expect(checkEntry("https://a.example/i.json?x=1", other, have).location).toContain("?");
  expect(checkEntry("index", other, have).location).toContain("https://");
  expect(checkEntry("/srv/a,b", other, have).location).toContain("comma");
  expect(checkEntry("https://example.com/index.json", K, have)).toEqual({ location: expect.stringContaining("already"), key: expect.stringContaining("same key") });
  expect(checkEntry("https://a.example/i.json", "RWshort", have).key).toContain("56 characters");
});
