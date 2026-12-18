import { describe, expect, it } from "vitest";
import type { ComponentInstance } from "@/api/types";
import { instancesOf, matchInstance } from "./instance-control";

const inst = (id: string, component: string, name: string) => ({ id, component, name, kind: component.split("/")[0] }) as ComponentInstance;
const list = [inst("agent:container", "c/container", "container"), inst("cmp_1", "c/gvisor", "gVisor"), inst("cmp_2", "o/victoria", "Telemetry")];

describe("instance picker", () => {
  it("offers only the widget's kind", () => {
    expect(instancesOf(list, "instance:c").map((i) => i.id)).toEqual(["agent:container", "cmp_1"]);
    expect(instancesOf(list, "instance:o").map((i) => i.id)).toEqual(["cmp_2"]);
  });
  it("matches name, id or component, every word", () => {
    expect(matchInstance(list[1]!, "gvis")).toBe(true);
    expect(matchInstance(list[1]!, "c/gv cmp")).toBe(true);
    expect(matchInstance(list[1]!, "victoria")).toBe(false);
  });
});
