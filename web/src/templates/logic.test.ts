import { describe, expect, it } from "vitest";
import type { Changeset, StagedChange } from "@/api/types";
import {
  connectKey,
  looksSecret,
  newChanges
  } from "./logic";

describe("connect", () => {
  const keys = (...n: [string, "export" | "user" | "platform"][]) => ({ keys: n.map(([name, kind]) => ({ name, kind, sealed: false })) });
  it("prefers DATABASE_URL, skips public URLs and platform keys", () => {
    expect(connectKey(keys(["REDIS_URL", "export"], ["DATABASE_URL", "user"]))).toBe("DATABASE_URL");
    expect(connectKey(keys(["DATABASE_PUBLIC_URL", "export"], ["MONGO_URL", "export"]))).toBe("MONGO_URL");
    expect(connectKey(keys(["KILD_URL", "platform"]))).toBeUndefined();
    expect(connectKey(undefined)).toBeUndefined();
  });
});

describe("newChanges", () => {
  const ch = (id: string, op: StagedChange["op"] = "update"): StagedChange => ({ id, resourceId: id.split(":")[0]!, resourceName: "x", op, path: "", summary: "" });
  const cs = (...changes: StagedChange[]) => ({ id: "cs", environmentId: "e", baseRevision: 1, state: "draft", changes }) as Changeset;
  it("returns only what the operation added, edits before creates", () => {
    expect(newChanges(cs(ch("a:/x")), cs(ch("a:/x"), ch("b", "create"), ch("b:/variables/K"))).map((c) => c.id)).toEqual(["b:/variables/K", "b"]);
    expect(newChanges(null, null)).toEqual([]);
    expect(newChanges(undefined, cs(ch("a")))).toHaveLength(1);
  });
});

describe(".env import", () => {
  const words = ["PASSWORD", "SECRET", "TOKEN", "KEY", "PASS"];
  it("spots secret-looking names by word, not by any substring", () => {
    expect(looksSecret("DB_PASSWORD", words)).toBe(true);
    expect(looksSecret("stripe_secret_key", words)).toBe(true);
    expect(looksSecret("APIKEY", words)).toBe(false); // KEY is short: whole parts only
    expect(looksSecret("GITHUB_TOKEN", words)).toBe(true);
    expect(looksSecret("PORT", words)).toBe(false);
    expect(looksSecret("BYPASS_CACHE", words)).toBe(false);
  });
});
