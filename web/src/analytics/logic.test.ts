import { describe, expect, it } from "vitest";
import { expand6, explorerQuery } from "./logic";

describe("addresses", () => {
  it("expands IPv6", () => {
    expect(expand6("::1")).toEqual([0, 0, 0, 0, 0, 0, 0, 1]);
    expect(expand6("::ffff:192.0.2.1")).toEqual([0, 0, 0, 0, 0, 0xffff, 0xc000, 0x0201]);
    expect(expand6("1:2:3:4:5:6:7:8:9")).toBeNull();
    expect(expand6("fe80::1%eth0")).toBeNull();
    expect(expand6("1::2::3")).toBeNull();
  });
});

describe("explorerQuery", () => {
  it("builds one filter per dimension, quoted", () => {
    expect(explorerQuery("svc", "path", '/a"b')).toBe('http{service=svc path="/a\\"b"} rollup count | rate');
    expect(explorerQuery("svc", "path", "/files/*")).toContain('path="/files/\\*"}');
    expect(explorerQuery("svc", "status", "503")).toBe("http{service=svc http_status=503} rollup count | rate");
    expect(explorerQuery("svc", "country", "(unknown)")).toBe('http{service=svc country=""} rollup count | rate');
    expect(explorerQuery("svc", "referrer", "(direct)")).toBe('http{service=svc referer=""} rollup count | rate');
    expect(explorerQuery("svc", "referrer", "news.ycombinator.com")).toContain("referer=~");
    expect(explorerQuery("svc", "path", "(other)")).toBeNull();
  });
});
