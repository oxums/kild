import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { toRows } from "@/buckets/logic";
import { loadResolved } from "@/settings/store";
import { mockBuckets, resetMockBuckets } from "./buckets";
import { startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.api_failure_rate", 0)]);
  startMock();
  resetMockBuckets();
});
afterEach(() => stopMock());

describe("mock buckets", () => {
  it("lists one folder level and pages through it without gaps or repeats", async () => {
    const b = mockBuckets();
    const root = await b.objects("env_prod", "bkt_media", { prefix: "" });
    expect(root.folders).toEqual(expect.arrayContaining(["avatars/", "uploads/", "drafts/"]));
    expect(root.objects.every((o) => !o.key.includes("/"))).toBe(true);

    const seen: string[] = [];
    let after: string | undefined;
    do {
      const p = await b.objects("env_prod", "bkt_media", { prefix: "avatars/", limit: 10, after });
      seen.push(...p.objects.map((o) => o.key), ...p.folders);
      after = p.next;
    } while (after);
    expect(seen.length).toBe(64);
    expect(new Set(seen).size).toBe(64);
  });

  it("returns an empty folder's marker like S3 does, and the browser shows no rows for it", async () => {
    const p = await mockBuckets().objects("env_prod", "bkt_media", { prefix: "drafts/" });
    expect(p.objects.map((o) => o.key)).toEqual(["drafts/"]);
    expect(p.folders).toEqual([]);
    expect(toRows(p.prefix, p.folders, p.objects)).toEqual([]);
  });

  it("refuses to revoke the key in the bucket's variables", async () => {
    const b = mockBuckets();
    const keys = await b.keys("env_prod", "bkt_media");
    expect(keys).toHaveLength(2);
    const current = keys.find((k) => k.current)!;
    await expect(b.revokeKey("env_prod", "bkt_media", current.id)).rejects.toThrow();
  });
});
