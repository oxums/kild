import { describe, expect, it } from "vitest";
import type { JsonSchema, Resource } from "@/api/types";
import { actionLabel, changeImpact, configImpact, maxImpact } from "./impact";

const schema: JsonSchema = { properties: { cpuLimit: { "x-kild-impact": "restart" }, autoDeploy: { "x-kild-impact": "none" }, builder: {} } };
const res = (over: Partial<Resource> = {}) => ({ id: "res_a", kind: "service", name: "Web app", hostnameAuto: true, configSchema: schema, config: {}, ...over }) as Resource;
const up = (path: string, before?: unknown, after?: unknown) => ({ op: "update" as const, path, before, after });

describe("change impact (D74)", () => {
  it("reads the schema's annotation, deploy when absent", () => {
    expect(configImpact(schema, "cpuLimit")).toBe("restart");
    expect(configImpact(schema, "autoDeploy")).toBe("none");
    expect(configImpact(schema, "builder")).toBe("deploy");
    expect(configImpact(schema, "routerRules")).toBe("none");
  });

  it("classifies resource fields like the server", () => {
    expect(changeImpact(up("icon"), res())).toBe("none");
    expect(changeImpact(up("name", "Web app", "WEB APP"), res())).toBe("none"); // same hostname
    expect(changeImpact(up("name", "Web app", "Shop"), res())).toBe("restart"); // the automatic hostname moves
    expect(changeImpact(up("name", "Web app", "Shop"), res({ hostnameAuto: false }))).toBe("none");
    expect(changeImpact(up("variables.PORT"), res())).toBe("restart");
    expect(changeImpact(up("variables.PORT"), res({ source: { repo: "acme/web" } }))).toBe("deploy");
    expect(changeImpact(up("source"), res())).toBe("deploy");
    expect(changeImpact({ op: "create", path: "" }, res())).toBe("deploy");
  });

  it("labels the action by the most a draft needs", () => {
    expect(maxImpact([])).toBe("none");
    expect(maxImpact(["none", "restart"])).toBe("restart");
    expect(maxImpact(["restart", "deploy", "none"])).toBe("deploy");
    expect(actionLabel[maxImpact(["none", "restart"])]).toBe("Restart");
    expect(actionLabel[maxImpact(["none"])]).toBe("Apply");
  });
});
