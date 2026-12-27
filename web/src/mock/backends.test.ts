import { describe, expect, it } from "vitest";
import type { ComponentInstance, Resource } from "@/api/types";
import { mockBackends } from "./backends";

const component = (id: string, more: Partial<ComponentInstance> = {}) =>
  ({ id, name: id, component: id, kind: id.startsWith("c/") ? "container" : "volume", enabled: true, isDefault: id === "c/container", state: "serving", ...more }) as ComponentInstance;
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

  it("offers a cluster, which needs volumes of its own", () => {
    const k8s = component("c/kubernetes");
    const of = (list: ComponentInstance[], r: Resource) => mockBackends(list, r).options.find((o) => o.component === "c/kubernetes")!;
    expect(of([...base, k8s], service([]))).toMatchObject({ usable: true, warnings: [expect.stringMatching(/Run as user/), expect.stringMatching(/private names/)] });
    expect(of([...base, k8s], service([{}])).reason).toMatch(/Add v\/csi in Settings/);
    expect(of([...base, k8s, component("v/csi")], service([{}])).usable).toBe(true);
    const bot = { ...service([]), name: "Bot", environmentId: "env_1", bindings: { backend: "c/kubernetes" }, status: { state: "active" } } as unknown as Resource;
    expect(mockBackends([...base, k8s], bot).kubectl).toBe("kubectl -n kild-env-1 exec -it job/bot-3f9c1a -- sh");
    expect(mockBackends([...base, k8s], { ...bot, bindings: {} }).kubectl).toBeUndefined();
  });
});
