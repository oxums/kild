import { describe, expect, it } from "vitest";
import type { PublisherView } from "./api";
import { budgetOf, certificateUnknown, coverNote, wildcardCover, dnsFreeHostError, dnsRecordOf, publisherForHost, relabel, suggestUnder, tunnelLine, underWildcard, wildcardError, wildcardRecordFields } from "./logic";

const p = (x: Partial<PublisherView>): PublisherView => ({ via: "router", kind: "router", name: "Router", enabled: true, base: "", problems: [], ...x });

describe("publishing logic", () => {
  it("covers a custom domain one label under a wildcard (D153), preferring an enabled exposure over the router", () => {
    const list = [p({ base: "apps.example.com" }), p({ via: "cf", kind: "cf", base: "apps.example.com" }), p({ via: "off", kind: "cf", enabled: false, base: "off.example.com" })];
    expect(wildcardCover(list, "Web.Apps.Example.com.")?.via).toBe("cf");
    expect(wildcardCover(list.slice(0, 1), "web.apps.example.com")?.via).toBe("router");
    expect(wildcardCover(list, "a.b.apps.example.com")).toBeUndefined();
    expect(wildcardCover(list, "apps.example.com")).toBeUndefined();
    expect(wildcardCover(list, "*.apps.example.com")).toBeUndefined();
    expect(wildcardCover(list, "x.off.example.com")).toBeUndefined();
    expect(coverNote(list, "a.b.apps.example.com")).toContain("a-b.apps.example.com");
    expect(coverNote(list, "apps.example.com")).toContain("apex");
    expect(coverNote(list, "web.apps.example.com")).toBeUndefined();
  });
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

  it("shows a DNS-free tunnel's * record as Cloudflare's form asks for it (D137)", () => {
    const target = "abc.cfargotunnel.com";
    expect(wildcardRecordFields(p({ kind: "cf", base: "apps.example.com", recordTarget: target }), "example.com")).toEqual({
      type: "CNAME",
      name: "*.apps",
      fullName: "*.apps.example.com",
      target,
      text: "*.apps.example.com CNAME abc.cfargotunnel.com (proxied)",
    });
    expect(wildcardRecordFields(p({ kind: "cf", base: "example.com", recordTarget: target }), "example.com")?.name).toBe("*");
    expect(wildcardRecordFields(p({ kind: "cf", base: "apps.example.com", recordTarget: target }))?.name).toBe("*.apps.example.com");
    expect(wildcardRecordFields(p({ kind: "cf", base: "apps.example.com" }), "example.com")).toBeUndefined();
    expect(dnsRecordOf(p({ kind: "cf", base: "apps.example.com", recordTarget: target }))).toEqual({ text: "*.apps.example.com CNAME abc.cfargotunnel.com (proxied)" });
    expect(dnsRecordOf(p({ kind: "cf", base: "apps.example.com", dnsFree: true }))).toEqual({ why: expect.stringContaining("isn't made yet") });
  });

  it("lets a DNS-free tunnel publish only names one label under its wildcard", () => {
    expect(underWildcard("web.apps.example.com", "apps.example.com")).toBe(true);
    expect(underWildcard("WEB.apps.example.com", "apps.example.com")).toBe(true);
    for (const h of ["apps.example.com", "a.b.apps.example.com", "app.example.com", "xapps.example.com"]) expect(underWildcard(h, "apps.example.com")).toBe(false);
    expect(suggestUnder("app.example.com", "apps.example.com")).toBe("app.apps.example.com");
    const x = { name: "Cloudflare", wildcard: "*.apps.example.com" };
    expect(dnsFreeHostError("web.apps.example.com", x)).toBeNull();
    const err = dnsFreeHostError("app.example.com", x)!;
    expect(err).toContain("*.apps.example.com");
    expect(err).toContain("app.apps.example.com");
    expect(err).toContain("turn DNS-free off");
    expect(dnsFreeHostError("web.example.com", { name: "Cloudflare" })).toContain("no wildcard");
  });

  it("says the tunnel leg in one line (D168): RTT and loss only over QUIC", () => {
    expect(tunnelLine({ connections: 4, locations: ["ams01", "fra06"], protocol: "quic", rttMs: 23.4, lostPackets: 2 })).toBe("4 connections · ams01, fra06 · QUIC · RTT 23 ms · 2 lost");
    expect(tunnelLine({ connections: 1, locations: [], protocol: "http2", lostPackets: 0 })).toBe("1 connection · HTTP/2");
  });
});
