import { afterEach, describe, expect, it } from "vitest";
import type { JsonSchema } from "@/api/types";
import { boardReport, missing, runsHere } from "@/mock/images";
import { quickAdds } from "@/templates/picker";
import type { TemplateView } from "@/templates/types";
import { withArchitectures } from "./platforms";

afterEach(() => localStorage.clear());

const schema: JsonSchema = {
  type: "object",
  properties: {
    architecture: { type: "string", enum: ["default", "amd64", "riscv64"], "x-ui": { widget: "richselect", options: [{ value: "default", badge: "Default" }, { value: "amd64", description: "Intel and AMD." }, { value: "riscv64" }] } },
    replicas: { type: "integer" },
  },
};

describe("withArchitectures", () => {
  it("says how each choice runs, and leaves Project default alone", () => {
    const out = withArchitectures(schema, [
      { architecture: "amd64", runs: "native", detail: "Runs natively on the server." },
      { architecture: "riscv64", runs: "none", detail: "No machine here runs it." },
    ]);
    const o = out.properties!.architecture!["x-ui"]!.options!;
    expect(o[0]).toEqual({ value: "default", badge: "Default" });
    expect(o[1]).toMatchObject({ badge: "Native", description: "Runs natively on the server." });
    expect(o[2]).toMatchObject({ badge: "No machine", badgeTone: "warn" });
    expect(out.properties!.replicas).toBe(schema.properties!.replicas);
  });
  it("is the same schema while nobody answered, or without the field", () => {
    expect(withArchitectures(schema, undefined)).toBe(schema);
    const other: JsonSchema = { type: "object", properties: {} };
    expect(withArchitectures(other, [{ architecture: "amd64", runs: "native", detail: "" }])).toBe(other);
  });
});

describe("the demo's images", () => {
  it("names what to use instead, and says nothing about what it does not know", () => {
    expect(missing("mariadb:11", "riscv64")).toBe("`mariadb:11` has no riscv64 build. Use `postgres:17`, which has one, or run this service on x86-64 or ARM64.");
    expect(missing("docker.io/library/node:24@sha256:00", "riscv64")).toContain("Use an image that has one");
    expect(missing("mariadb:11", "arm64")).toBe("");
    expect(missing("ghcr.io/acme/private:1", "riscv64")).toBe("");
  });
  it("is a riscv64 board only when asked to", () => {
    expect(runsHere(["amd64"])).toBe(true);
    expect(boardReport(["host"])).toBeNull();
    localStorage.setItem("kild.mock.machine", "riscv64");
    expect(runsHere(["amd64"])).toBe(false);
    expect(boardReport(["host"])!.checks!.find((c) => c.id === "host.parts")!.parts!.some((p) => !p.works)).toBe(true);
    expect(boardReport(["network"])!.checks).toEqual([]);
  });
});

it("quick-add databases that cannot run here come last", () => {
  const t = (id: string, order: number, unavailable?: string) => ({ id, order, unavailable, quickAdd: true }) as TemplateView;
  expect(quickAdds([t("mysql", 1, "no"), t("redis", 3), t("postgres", 2)]).map((x) => x.id)).toEqual(["postgres", "redis", "mysql"]);
});
