import { describe, expect, it } from "vitest";
import type { EnvironmentView } from "@/api/types";
import { appliedPorts } from "./logic";

describe("which ports can get an address", () => {
  const tcp = (publicPort: number) => ({ kind: "tcp", publicPort });
  const view = (domains: unknown, changes: unknown[] = []) => ({ resources: [{ id: "r", config: { domains } }], changeset: { changes } }) as unknown as EnvironmentView;

  it("takes the applied settings, not the staged ones merged into the view", () => {
    expect(appliedPorts(view([tcp(1), { kind: "udp", publicPort: 2 }]), "r")).toEqual(["tcp:1", "udp:2"]);
    expect(appliedPorts(view([tcp(1), tcp(2)], [{ resourceId: "r", op: "update", path: "config.domains", before: [tcp(1)] }]), "r")).toEqual(["tcp:1"]);
    expect(appliedPorts(view([tcp(1)], [{ resourceId: "r", op: "update", path: "config", before: { domains: [] } }]), "r")).toEqual([]);
    expect(appliedPorts(view([tcp(1)], [{ resourceId: "r", op: "create", path: "" }]), "r")).toEqual([]);
    expect(appliedPorts(view([tcp(1)], [{ resourceId: "other", op: "create", path: "" }]), "r")).toEqual(["tcp:1"]);
    expect(appliedPorts(view([]), "gone")).toBeUndefined();
  });
});
