import { describe, expect, it } from "vitest";
import { dnsLabelError, normalizeLabel, slugLabel } from "./dns";

describe("dnsLabelError (RFC 1123 label)", () => {
  it("accepts valid labels", () => {
    for (const s of ["a", "web-app", "api2", "9lives", "x".repeat(63)]) expect(dnsLabelError(s)).toBeNull();
  });
  it("explains invalid ones", () => {
    expect(dnsLabelError("")).toMatch(/Enter/);
    expect(dnsLabelError("x".repeat(64))).toMatch(/63/);
    expect(dnsLabelError("Web")).toMatch(/“W”/);
    expect(dnsLabelError("a b.c")).toMatch(/spaces “\.”/);
    expect(dnsLabelError("-a")).toMatch(/start/);
    expect(dnsLabelError("a-")).toMatch(/end/);
  });
});

describe("label helpers", () => {
  it("normalizes while typing", () => expect(normalizeLabel("My App_2")).toBe("my-app-2"));
  it("slugs names like core/domain.HostnameFor", () => {
    expect(slugLabel("Web app")).toBe("web-app");
    expect(slugLabel("2fa")).toBe("svc2fa");
    expect(slugLabel("!!!")).toBe("svc");
  });
});
