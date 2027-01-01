import { describe, expect, it } from "vitest";
import { freshByDefault, riskOf } from "./image-switch";
import type { DatabaseImages } from "./types";

const pg: DatabaseImages = {
  image: "postgres:16",
  repo: "postgres",
  tag: "16",
  major: "16",
  templateId: "postgres",
  engine: "postgres",
  images: [
    { image: "postgres:16", repo: "postgres", templateId: "postgres", title: "PostgreSQL", current: true, risk: "none" },
    { image: "pgvector/pgvector:pg16", repo: "pgvector/pgvector", templateId: "postgres", title: "PostgreSQL", risk: "none" },
  ],
  types: [],
  references: [],
  volumes: ["postgres-data"],
};

describe("riskOf", () => {
  it("keeps the data on the same major, warns on another", () => {
    expect(riskOf(pg, "pgvector/pgvector:pg16")).toBe("none");
    expect(riskOf(pg, "postgres:16-alpine")).toBe("none");
    expect(riskOf(pg, "postgres:17")).toBe("major");
    expect(riskOf(pg, "example.com/pg:16")).toBe("unknown");
  });
  it("calls another product a product whatever the tag", () => {
    const redis: DatabaseImages = { ...pg, image: "redis:8", repo: "redis", templateId: "redis", images: [{ image: "valkey/valkey:8", repo: "valkey/valkey", templateId: "valkey", title: "Valkey", risk: "product" }] };
    expect(riskOf(redis, "valkey/valkey:8")).toBe("product");
  });
  it("starts fresh by default only when the data may not carry over and there is a volume", () => {
    expect(freshByDefault("major", true, 1)).toBe(true);
    expect(freshByDefault("none", true, 1)).toBe(false);
    expect(freshByDefault("product", false, 1)).toBe(false);
    expect(freshByDefault("product", true, 0)).toBe(false);
  });
});
