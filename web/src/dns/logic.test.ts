import { describe, expect, it } from "vitest";
import type { DnsDomainStatus } from "@/gen/api/types.gen";
import { absName, allDone, ambiguousZones, groupZones, isMarker, permissionOf, primaryRecord, shouldPoll, stepsOf, zoneLine } from "./logic";

const st = (p: Partial<DnsDomainStatus>): DnsDomainStatus => ({ host: "shop.example.com", mode: "auto", state: "pending", created: false, visible: false, certificate: false, ...p });

describe("steps", () => {
  it("marks the first open step active and the done ones done", () => {
    const s = stepsOf(st({ created: true, visibleNote: "not yet" }));
    expect(s.map((x) => [x.key, x.done, x.active])).toEqual([
      ["created", true, false],
      ["visible", false, true],
      ["certificate", false, false],
    ]);
    expect(s[1]!.note).toBe("not yet");
  });
  it("shows the visible note only once the records exist", () => {
    expect(stepsOf(st({ visibleNote: "x" }))[1]!.note).toBeUndefined();
  });
  it("has no active step when all are done", () => {
    const s = stepsOf(st({ created: true, visible: true, certificate: true }));
    expect(s.every((x) => x.done && !x.active)).toBe(true);
    expect(allDone(st({ created: true, visible: true, certificate: true }))).toBe(true);
  });
});

describe("shouldPoll", () => {
  it("polls auto domains until every step is done", () => {
    expect(shouldPoll(st({}))).toBe(true);
    expect(shouldPoll(st({ created: true, visible: true, certificate: true }))).toBe(false);
  });
  it("never polls a domain no zone holds, and a manual one until it resolves", () => {
    expect(shouldPoll(st({ mode: "none", state: "none" }))).toBe(false);
    expect(shouldPoll(st({ mode: "manual", state: "manual" }))).toBe(true);
    expect(shouldPoll(st({ mode: "manual", state: "manual", visible: true }))).toBe(false);
    expect(shouldPoll(undefined)).toBe(false);
  });
});

describe("record formatting", () => {
  it("joins relative names to the zone", () => {
    expect(absName("@", "example.com")).toBe("example.com");
    expect(absName("shop", "example.com")).toBe("shop.example.com");
    expect(absName("shop.example.com.", "example.com")).toBe("shop.example.com");
    expect(absName("shop.example.com")).toBe("shop.example.com");
  });
  it("writes RFC 1035 zone-file lines", () => {
    expect(zoneLine({ name: "shop", type: "CNAME", data: "app.kild.example", ttl: 300 }, "example.com")).toBe("shop.example.com.\t300\tIN\tCNAME\tapp.kild.example.");
    expect(zoneLine({ name: "@", type: "A", data: "203.0.113.10" }, "example.com")).toBe("example.com.\tIN\tA\t203.0.113.10");
    expect(zoneLine({ name: "_kild.shop", type: "TXT", data: "kild-owner=a" }, "example.com")).toBe('_kild.shop.example.com.\tIN\tTXT\t"kild-owner=a"');
    expect(zoneLine({ name: "x", type: "TXT", data: '"quoted"' }, "example.com")).toContain('\t"quoted"');
    expect(zoneLine({ name: "@", type: "MX", data: "10 mail.example.com." }, "example.com")).toBe("example.com.\tIN\tMX\t10 mail.example.com.");
  });
  it("finds the ownership marker", () => {
    expect(isMarker({ name: "_kild.shop", type: "TXT", data: "" })).toBe(true);
    expect(isMarker({ name: "_kild", type: "txt", data: "" })).toBe(true);
    expect(isMarker({ name: "shop", type: "TXT", data: "" })).toBe(false);
    expect(isMarker({ name: "_kild.shop", type: "CNAME", data: "" })).toBe(false);
  });
  it("copies Kild's address record first, else the fallback", () => {
    const zone = { instance: "i", instanceName: "I", component: "dns/fake", zone: "example.com" };
    const records = [
      { name: "_kild.shop", type: "TXT", data: "m" },
      { name: "shop", type: "CNAME", data: "t" },
    ];
    expect(primaryRecord(st({ zone, records, fallback: [{ name: "shop.example.com", type: "CNAME", data: "t" }] }))).toEqual({ rec: records[1], zone: "example.com" });
    expect(primaryRecord(st({ mode: "none", records, fallback: [{ name: "shop.example.com", type: "CNAME", data: "t" }] }))?.rec.name).toBe("shop.example.com");
    expect(primaryRecord(st({ mode: "none" }))).toBeNull();
  });
});

describe("providers and zones", () => {
  const a = { instance: "a", instanceName: "A", component: "dns/cloudflare" };
  const b = { instance: "b", instanceName: "B", component: "dns/route53" };
  const zones = [
    { ...a, zone: "example.org" },
    { ...a, zone: "example.com" },
    { ...b, zone: "example.org" },
  ];
  it("finds zones two instances hold", () => {
    const amb = ambiguousZones(zones);
    expect([...amb.keys()]).toEqual(["example.org"]);
    expect(ambiguousZones([{ ...a, zone: "x.com" }, { ...a, zone: "x.com" }]).size).toBe(0);
  });
  it("groups zones by provider, sorted, with errors and silent instances", () => {
    const g = groupZones(zones, [{ instance: "c", instanceName: "C", component: "dns/hetzner", error: "boom" }], [{ id: "d", name: "D", component: "dns/rfc2136" }]);
    expect(g.map((x) => x.instance)).toEqual(["d", "a", "b", "c"]);
    expect(g[1]!.zones.map((z) => z.zone)).toEqual(["example.com", "example.org"]);
    expect(g[1]!.zones[1]!.others.map((o) => o.instance)).toEqual(["b"]);
    expect(g[1]!.zones[0]!.others).toEqual([]);
    expect(g[3]!.error).toBe("boom");
    expect(g[0]!.zones).toEqual([]);
  });
  it("says which permission is enough, the provider's own words first", () => {
    expect(permissionOf("dns/cloudflare")).toBe("Zone, DNS, Edit on the zones Kild may write");
    expect(permissionOf("dns/route53", { permissions: " custom " })).toBe("custom");
    expect(permissionOf("dns/unknown")).toBeUndefined();
  });
});
