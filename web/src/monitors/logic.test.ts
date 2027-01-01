import { describe, expect, it } from "vitest";
import { blank, changeKind } from "./logic";

describe("monitor logic", () => {
  it("keeps shared fields when the kind changes", () => {
    const d = changeKind({ ...blank("metric", { serviceId: "res_1" }), name: "n", severity: "critical", windowSeconds: 60 }, "logs");
    expect(d).toMatchObject({ kind: "logs", name: "n", severity: "critical", windowSeconds: 60, serviceId: "res_1", query: "level>=error service=res_1" });
  });
});
