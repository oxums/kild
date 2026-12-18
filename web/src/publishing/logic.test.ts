import { describe, expect, it } from "vitest";
import type { PublisherView } from "./api";
import { budgetOf, certificateUnknown, dnsRecordOf, publisherForHost, relabel, wildcardError } from "./logic";

const p = (x: Partial<PublisherView>): PublisherView => ({ via: "router", kind: "router", name: "Router", enabled: true, base: "", problems: [], ...x });

describe("publishing logic", () => {
  it("finds a host's publisher by the base one label under it", () => {
    const list = [p({ base: "example.com" }), p({ via: "cf", kind: "cf", base: "apps.example.com" })];
    expect(publisherForHost(list, "web-ab12.apps.example.com")?.via).toBe("cf");
    expect(publisherForHost(list, "web.example.com")?.via).toBe("router");
    expect(publisherForHost(list, "a.b.apps.example.com")).toBeUndefined();
    expect(relabel("web-ab12.kild.localhost", "apps.example.com")).toBe("web-ab12.apps.example.com");
  });

  it("says the Tailscale budget in plain words", () => {
    const now = new Date("2026-12-18T12:00:00Z");
    expect(budgetOf({ certificatesWeek: 10, certificateLimit: 50 }, now)).toMatchObject({ tone: "ok", text: "10 of 50 new certificates this week; 40 left." });
    const full = budgetOf({ certificatesWeek: 50, certificateLimit: 50, nextCertificateAt: "2026-12-20T12:00:00Z" }, now)!;
    expect(full.tone).toBe("full");
    expect(full.text).toContain("in 2 days");
    expect(budgetOf({}, now)).toBeUndefined();
  });

  it("offers the certificate override only when Kild can't tell", () => {
    expect(certificateUnknown([{ id: "certificate", state: "ok", what: "covered" }])).toBe(false);
    expect(certificateUnknown([{ id: "certificate", state: "warn", what: "Kild can't tell whether Cloudflare has a certificate" }])).toBe(true);
    expect(certificateUnknown([{ id: "certificate", state: "error", what: "No certificate covers it" }])).toBe(false);
    expect(certificateUnknown([], p({ kind: "cf", certificate: "unknown" }))).toBe(true);
  });

  it("checks a wildcard against its zone", () => {
    expect(wildcardError("apps.example.com", "example.com")).toBeNull();
    expect(wildcardError("example.com", "example.com")).toBeNull();
    expect(wildcardError("apps.example.org", "example.com")).toContain("example.com");
    expect(wildcardError("", "example.com")).toBeTruthy();
  });

  it("gives the DNS record each publisher needs", () => {
    expect(dnsRecordOf(p({ base: "apps.example.com" }), { serverAddress: "203.0.113.7" })).toEqual({ text: "*.apps.example.com A 203.0.113.7" });
    expect("why" in dnsRecordOf(p({ base: "kild.localhost" }))).toBe(true);
    expect(dnsRecordOf(p({ kind: "cf", base: "apps.example.com" }), { tunnelId: "abc" })).toEqual({ text: "*.apps.example.com CNAME abc.cfargotunnel.com (proxied)" });
  });
});
