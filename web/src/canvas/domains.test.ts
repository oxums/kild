import { describe, expect, it } from "vitest";
import { uniqueHost } from "@/forms/widgets/Domains";
import { appliedDomainsOf, cardLinks } from "./domains";

describe("card domains (D75)", () => {
  it("lists web domains only, generated first, without repeats or empty hosts", () => {
    const doms = [
      { kind: "custom", host: "www.example.com" },
      { kind: "tcp", host: "tcp.kild.dev", port: 5432, publicPort: 23817 },
      { kind: "generated", host: "web-a1.kild.dev" },
      { kind: "udp", host: "udp.kild.dev", port: 53 },
      { kind: "generated", host: "" },
      { kind: "generated", host: "web-b2.kild.dev", targetPort: 9001 },
      { kind: "custom", host: "www.example.com" },
    ];
    expect(appliedDomainsOf(doms)).toEqual([
      { kind: "generated", host: "web-a1.kild.dev" },
      { kind: "generated", host: "web-b2.kild.dev" },
      { kind: "custom", host: "www.example.com" },
    ]);
    expect(appliedDomainsOf(undefined)).toEqual([]);
  });

  it("links the applied domains, not the staged config, and falls back to the legacy url", () => {
    expect(cardLinks({ appliedDomains: [{ kind: "custom", host: "*.example.com" }], url: "https://old.example.com" })).toEqual([
      { host: "*.example.com", url: "https://example.com", kind: "custom" },
    ]);
    expect(cardLinks({ url: "https://example.com/" })).toEqual([{ host: "example.com", url: "https://example.com/" }]);
    expect(cardLinks({ appliedDomains: [] })).toEqual([]);
    expect(cardLinks(undefined)).toEqual([]);
  });


  it("gives a second generated domain its own host", () => {
    const taken = new Set(["web.kild.dev", "web-2.kild.dev"]);
    expect(uniqueHost("web.kild.dev", taken)).toBe("web-3.kild.dev");
    expect(uniqueHost("api.kild.dev", taken)).toBe("api.kild.dev");
    const long = `${"a".repeat(63)}.kild.dev`;
    expect(uniqueHost(long, new Set([long]))).toBe(`${"a".repeat(61)}-2.kild.dev`);
  });
});
