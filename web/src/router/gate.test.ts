import { describe, expect, it } from "vitest";
import { allowOnly } from "./gate";

describe("firewall presets are ordinary rules", () => {
  it("lets only some addresses in", () => {
    expect(allowOnly(["203.0.113.0/24 ", "2001:db8::/32"]).when).toEqual({ field: "ip", op: "cidr", values: ["203.0.113.0/24", "2001:db8::/32"], not: true });
  });
});
