import { describe, expect, it } from "vitest";
import type { BackendChoices, BackendOption } from "@/api/types";
import { backendRows, backendStatus, DEFAULT, effective, mergeBindings } from "./backend-logic";

const opt = (id: string, component: string, more: Partial<BackendOption> = {}): BackendOption => ({
  id,
  name: id,
  component,
  provides: [],
  enabled: true,
  isDefault: false,
  usable: true,
  warnings: [],
  ...more,
});

const choices: BackendChoices = {
  default: { id: "agent:container", name: "container", from: "default" },
  serving: "agent:container",
  options: [
    opt("agent:container", "c/container", { name: "container", isDefault: true }),
    opt("agent:gvisor", "c/gvisor", { name: "gvisor" }),
    opt("dock", "c/docker", { usable: false, reason: "c/docker can't join this environment's private network." }),
    opt("dock2", "c/docker", { name: "docker", warnings: ["Its volumes' data stays where c/container keeps it."] }),
  ],
};

describe("backendRows", () => {
  it("offers Default naming what it resolves to, then every instance", () => {
    const rows = backendRows(choices, "");
    expect(rows.map((r) => r.value)).toEqual([DEFAULT, "agent:container", "agent:gvisor", "dock", "dock2"]);
    expect(rows[0]!.label).toBe("Default · container");
    expect(rows[0]!.description).toMatch(/^The instance marked default: Hardened containers/);
    expect(rows[1]!.badge).toBe("running");
    expect(rows[2]!.description).toMatch(/gVisor/);
  });

  it("disables what can't run it, with the reason", () => {
    const dock = backendRows(choices, "").find((r) => r.value === "dock")!;
    expect(dock.disabled).toBe(true);
    expect(dock.description).toMatch(/private network/);
  });

  it("says what a microVM costs, and on a machine without KVM why there are none", () => {
    const vm = opt("agent:microvm", "c/microvm", { name: "microvm" });
    expect(backendRows({ default: {}, options: [vm] }, "")[1]!.description).toMatch(/own kernel\. .*KVM/);
    const why = "microvm (c/microvm) cannot start VMs on this machine: this machine is a virtual one. Proxmox: CPU type host.";
    expect(backendRows({ default: {}, options: [{ ...vm, usable: false, reason: why }] }, "")[1]).toMatchObject({ disabled: true, description: "Cannot start VMs on this machine: this machine is a virtual one. Proxmox: CPU type host." });
  });

  it("says what a cluster is", () => {
    expect(backendRows({ default: {}, options: [opt("k8s", "c/kubernetes")] }, "")[1]!.description).toMatch(/cluster you already have/);
  });

  it("keeps a binding to a deleted instance visible", () => {
    const rows = backendRows(choices, "gone");
    expect(rows.at(-1)).toMatchObject({ value: "gone", disabled: true });
  });

  it("shows the current value while loading", () => {
    expect(backendRows(undefined, "agent:gvisor")).toEqual([expect.objectContaining({ value: "agent:gvisor", disabled: true })]);
    expect(backendRows(undefined, "")[0]!.value).toBe(DEFAULT);
  });

  it("says when nothing is set up", () => {
    const rows = backendRows({ default: {}, options: [] }, "");
    expect(rows[0]!.description).toMatch(/Settings → Components/);
  });
});

describe("backendStatus", () => {
  it("describes the move, or what to know first", () => {
    expect(backendStatus(choices, DEFAULT, DEFAULT)).toEqual({ text: "Running on container.", tone: "muted" });
    expect(backendStatus(choices, "agent:gvisor", DEFAULT).text).toBe("Redeploys from container onto gvisor when you deploy.");
    expect(backendStatus(choices, "dock2", DEFAULT)).toMatchObject({ tone: "warn" });
    expect(backendStatus(choices, "agent:container", DEFAULT).text).toMatch(/Already running/);
    expect(backendStatus({ ...choices, serving: undefined }, "agent:gvisor", "agent:gvisor").text).toBe("Runs on gvisor from its first deploy.");
    expect(backendStatus({ default: {}, options: [] }, DEFAULT, DEFAULT).tone).toBe("danger");
  });

  it("says when the running deployment is on another backend than the binding", () => {
    expect(backendStatus(choices, "agent:gvisor", "agent:gvisor").text).toBe("Running on container; the next deploy moves it to gvisor.");
  });
});

describe("helpers", () => {
  it("effective resolves Default", () => {
    expect(effective(choices, DEFAULT)).toBe("agent:container");
    expect(effective(choices, "dock")).toBe("dock");
  });

  it("mergeBindings drops cleared aspects like the server's merge patch", () => {
    expect(mergeBindings(undefined, { backend: "x" })).toEqual({ backend: "x" });
    expect(mergeBindings({ backend: "x" }, { backend: null })).toBeUndefined();
    expect(mergeBindings({ backend: "x", builder: "b" }, { backend: "" })).toEqual({ builder: "b" });
  });
});
