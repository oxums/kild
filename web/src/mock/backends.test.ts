import { describe, expect, it } from "vitest";
import type { ComponentInstance, Resource } from "@/api/types";
import { mockBackends } from "./backends";

const component = (id: string, more: Partial<ComponentInstance> = {}) =>
  ({ id, name: id, component: id, kind: id.split("/")[0], enabled: true, isDefault: id === "c/container", state: "serving", ...more }) as ComponentInstance;
const service = (volumes: unknown[]) => ({ id: "res_1", kind: "service", name: "api", volumes }) as unknown as Resource;
const reason = (list: ComponentInstance[], r: Resource) => mockBackends(list, r).options.find((o) => o.component === "c/microvm")!.reason;

describe("mockBackends", () => {
  const base = [component("c/container"), component("v/dir")];

  it("refuses a microVM what the server refuses it", () => {
    const vm = component("c/microvm");
    expect(reason([...base, vm], service([]))).toBeUndefined();
    expect(reason([...base, vm], service([{}]))).toMatch(/Add v\/image in Settings/);
    expect(reason([...base, vm, component("v/image")], service([{}]))).toBeUndefined();
    expect(reason([...base, component("c/microvm", { state: "degraded", stateMessage: "no KVM" })], service([]))).toMatch(/cannot start VMs on this machine: no KVM$/);
  });
});
