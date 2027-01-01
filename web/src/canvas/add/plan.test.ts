import { describe, expect, it } from "vitest";
import { detect } from "../detect";
import { emptyDraft, fromDetected, plan, type Draft } from "./plan";

const o = { branch: "main", tag: "latest", version: (e: string) => ({ postgres: "17", redis: "8" })[e] ?? "1", maxCompose: 3 };
const d = (p: Partial<Draft>) => ({ ...emptyDraft(), ...p });

describe("plan", () => {
  it("no branch anywhere: left empty, so builds use the repository's default branch (HEAD)", () => {
    const p = plan("git", d({ repo: "https://git.acme.dev/team/api.git" }), { ...o, branch: "" });
    expect(p.items[0]!.source).toMatchObject({ branch: "" });
    expect(p.lines[0]).toBe("Builds git.acme.dev/team/api from its default branch");
  });

  it("Compose: services, skips, wires, databases and the limit", () => {
    const text = "services:\n  web:\n    build: .\n    depends_on: [db]\n  db:\n    image: postgres:17\n  cache:\n    image: redis:7\n";
    const p = plan("compose", d({ text }), o);
    expect(p.items.map((i) => [i.name, i.kind, i.dependsOn])).toEqual([
      ["web", "service", ["db"]],
      ["db", "database", []],
      ["cache", "database", []],
    ]);
    expect(p.lines.join(" ")).toMatch(/give it a repository/);
    // Skipping db drops its wire too.
    expect(plan("compose", d({ text, skip: ["db"] }), o).items.map((i) => [i.name, i.dependsOn])).toEqual([
      ["web", []],
      ["cache", []],
    ]);
    expect(plan("compose", d({ text, skip: ["web", "db", "cache"] }), o).error).toMatch(/at least one/);
    expect(plan("compose", d({ text: text + "  a:\n    image: a\n" }), o).error).toMatch(/at most 3/);
  });

  it("Empty services always stage something", () => {
    expect(plan("empty", d({}), o).items[0]).toMatchObject({ name: "service", kind: "service" });
    expect(plan("function", d({}), o).error).toBeTruthy();
  });
});

describe("fromDetected", () => {
  const to = (s: string) => fromDetected(detect(s), s);
  it("sends each paste to its form, prefilled", () => {
    expect(to("https://github.com/acme/web/tree/dev")).toMatchObject({ type: "repo", patch: { repo: "https://github.com/acme/web", branch: "dev" } });
    expect(to("git@gitlab.com:acme/api.git")).toMatchObject({ type: "git" });
    expect(to("ghcr.io/acme/api:2")).toMatchObject({ type: "image", patch: { image: "ghcr.io/acme/api", tag: "2" } });
    expect(to("postgres:16")).toMatchObject({ type: "database", patch: { engine: "postgres", version: "16" } });
    expect(to("docker run redis")).toMatchObject({ type: "compose" });
    expect(to("services:\n  a:\n    image: x")).toMatchObject({ type: "compose", label: "Compose file · 1 service" });
    expect(to("hello world")).toBeNull();
  });
});
