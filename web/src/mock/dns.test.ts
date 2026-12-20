import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { loadResolved } from "@/settings/store";
import { MOCK_STEPS, mockDns } from "./dns";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

let t = 1_000_000;
const now = () => t;
beforeEach(() => {
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0)]);
});
afterEach(() => vi.useRealTimers());

const run = async <T>(p: Promise<T>) => {
  await vi.advanceTimersByTimeAsync(1000);
  return p;
};

describe("mock DNS providers", () => {
  it("lists zones, the zone two providers hold, and a provider's error", async () => {
    const d = mockDns(now);
    const z = await run(d.zones(true));
    expect(z.zones.filter((x) => x.zone === "example.org")).toHaveLength(2);
    expect(z.errors[0]?.error).toMatch(/route53:ListHostedZones/);
  });

  it("walks a new domain through the three steps", async () => {
    const d = mockDns(now);
    const first = await run(d.plan("blog.example.com", { target: "web.kild.example", probe: true }));
    expect(first).toMatchObject({ mode: "auto", state: "pending", created: false });
    expect(first.records?.[0]).toMatchObject({ name: "blog", type: "CNAME", data: "web.kild.example" });
    expect(first.records?.at(-1)?.name).toBe("_kild.blog");
    t += MOCK_STEPS.created + 1;
    expect(await run(d.plan("blog.example.com", { probe: true }))).toMatchObject({ state: "created", created: true, visible: false });
    t += MOCK_STEPS.certificate;
    expect(await run(d.plan("blog.example.com", { probe: true }))).toMatchObject({ created: true, visible: true, certificate: true });
    const recs = await run(d.records("example.com"));
    expect(recs.records.some((r) => r.managed && r.host === "blog.example.com" && r.type === "CNAME")).toBe(true);
  });

  it("answers mode none outside connected zones, with the record to add by hand", async () => {
    const s = await run(mockDns(now).plan("shop.elsewhere.net", { target: "web.kild.example" }));
    expect(s).toMatchObject({ mode: "none", fallback: [{ name: "shop.elsewhere.net", type: "CNAME", data: "web.kild.example" }] });
  });

  it("needs a pick for a zone two providers hold", async () => {
    const d = mockDns(now);
    expect((await run(d.plan("a.example.org"))).state).toBe("ambiguous");
    await run(d.setProvider("example.org", "cmp_dns_cf"));
    expect((await run(d.plan("a.example.org"))).zone?.instance).toBe("cmp_dns_cf");
    const err = await run(d.setProvider("example.org", "nope").catch((e: unknown) => e));
    expect(err).toBeInstanceOf(ApiError);
  });

  it("repairs drift, refuses a conflict, and hands a domain over", async () => {
    const d = mockDns(now);
    expect((await run(d.drift())).map((x) => x.state).sort()).toEqual(["conflict", "drift", "orphan"]);
    expect((await run(d.repair("shop.example.com"))).state).toBe("created");
    expect((await run(d.drift())).some((x) => x.host === "shop.example.com")).toBe(false);
    const err = (await run(d.repair("api.example.com").catch((e: unknown) => e))) as ApiError;
    expect(err.code).toBe("dns_conflict");
    expect((await run(d.manual("api.example.com"))).mode).toBe("manual");
    expect((await run(d.apply("api.example.com"))).mode).toBe("auto");
  });

  it("rejects what is not a domain name", async () => {
    const err = (await run(mockDns(now).plan("not a host").catch((e: unknown) => e))) as ApiError;
    expect(err.code).toBe("invalid_domain");
  });
});
