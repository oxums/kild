import { describe, expect, it } from "vitest";
import { blank, changeCheck, checkErrors, describeCheck, draftErrors } from "./logic";
import { parseFallback } from "./Probes";

describe("uptime checks", () => {
  const http = { ...blank("uptime"), name: "Shop", url: "https://shop.example.com/health" };

  it("keeps the host when switching type, and drops the old type's fields", () => {
    const tcp = changeCheck(http, "tcp");
    expect(tcp).toMatchObject({ checkType: "tcp", host: "shop.example.com", name: "Shop" });
    expect(tcp.url).toBeUndefined();
    expect(changeCheck(tcp, "cert")).toMatchObject({ checkType: "cert", host: "shop.example.com", port: 443 });
    expect(changeCheck(tcp, "dns")).toMatchObject({ record: "A" });
    const back = changeCheck(tcp, "http");
    expect(back).toMatchObject({ checkType: "http", url: "https://shop.example.com" });
    expect(back.host).toBeUndefined();
  });

  it("asks for what each type needs", () => {
    expect(checkErrors({ ...http, url: "shop" }).url).toBeTruthy();
    const tcp = changeCheck(http, "tcp");
    expect(checkErrors(tcp).port).toBeTruthy();
    expect(checkErrors({ ...tcp, port: 5432 })).toEqual({});
    expect(checkErrors({ ...tcp, host: "not a host", port: 1 }).host).toBeTruthy();
    expect(checkErrors({ ...tcp, port: 1, retries: 11 }).retries).toBeTruthy();
    expect(draftErrors({ ...tcp, port: 5432 })).toEqual({});
  });

  it("says what it checks in one line", () => {
    expect(describeCheck(http)).toBe("GET https://shop.example.com/health");
    expect(describeCheck({ ...changeCheck(http, "tcp"), port: 25, expect: "220" })).toBe("TCP shop.example.com:25 answers “220”");
    expect(describeCheck({ ...changeCheck(http, "dns"), record: "MX", expect: "mx.example.com" })).toBe("DNS MX shop.example.com has mx.example.com");
    expect(describeCheck({ ...changeCheck(http, "cert"), expiresWithinDays: 21 })).toBe("Certificate of shop.example.com valid for over 21 days");
  });

  it("takes only https fallbacks", () => {
    expect(parseFallback("https://hooks.slack.com/x\n\nhttps://discord.com/api/webhooks/1")).toEqual({ urls: ["https://hooks.slack.com/x", "https://discord.com/api/webhooks/1"], bad: undefined });
    expect(parseFallback("http://hooks.example.com/x").bad).toMatch(/not an https/);
  });
});
