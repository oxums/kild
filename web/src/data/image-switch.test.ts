import { describe, expect, it } from "vitest";
import { freshByDefault, majorOf, repoOf, riskOf, tagOf, validImage } from "./image-switch";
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

describe("image references", () => {
  it("reads repositories, tags and majors like core/templates", () => {
    expect(repoOf("docker.io/library/postgres:17")).toBe("postgres");
    expect(repoOf("ghcr.io/owner/img:1.2@sha256:abc")).toBe("ghcr.io/owner/img");
    expect(repoOf("localhost:5000/pg")).toBe("localhost:5000/pg");
    expect(tagOf("localhost:5000/pg")).toBe("");
    expect(tagOf("timescale/timescaledb:latest-pg17")).toBe("latest-pg17");
    expect(majorOf("timescale/timescaledb:latest-pg17")).toBe("17");
    expect(majorOf("docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0")).toBe("2");
    expect(majorOf("postgres")).toBe("");
  });
  it("refuses what the server refuses", () => {
    expect(validImage("postgres:17")).toBe(true);
    expect(validImage("postgres 17")).toBe(false);
    expect(validImage("postgres:")).toBe(false);
    expect(validImage("  ")).toBe(false);
  });
});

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
