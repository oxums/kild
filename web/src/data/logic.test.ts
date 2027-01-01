import { describe, expect, it } from "vitest";
import {
  confirmKind,
  quoteArg,
  readCommand,
  scanPattern
} from "./logic";

describe("badgeOf / confirmKind", () => {
  it("asks for the name only when dangerous", () => {
    expect(confirmKind({ write: true, dangerous: true })).toBe("typed");
    expect(confirmKind({ write: true, dangerous: false })).toBe("plain");
    expect(confirmKind(null)).toBe("plain");
  });
});

describe("redis", () => {
  it("builds scan patterns and read commands", () => {
    expect(scanPattern("")).toBe("*");
    expect(scanPattern("user")).toBe("*user*");
    expect(scanPattern("user:*")).toBe("user:*");
    expect(quoteArg("a b")).toBe('"a b"');
    expect(quoteArg('x"y')).toBe('"x\\"y"');
    expect(readCommand({ key: "s", type: "string" })).toBe("GET s");
    expect(readCommand({ key: "z", type: "zset" })).toBe("ZRANGE z 0 99 WITHSCORES");
    expect(readCommand({ key: "my key", type: "hash" })).toBe('HGETALL "my key"');
    expect(readCommand({ key: "k", type: "weird" })).toBe("TYPE k");
  });
});
