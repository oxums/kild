import { describe, expect, it } from "vitest";
import type { BackendChoices, BackendOption, JsonSchema } from "@/api/types";
import { isVisible } from "@/forms/validate";
import { backendRows, backendStatus, cannotPauseOn, DEFAULT, driverAfter, driverRows, effective, mergeBindings, withPause } from "./backend-logic";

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

it("hides Pause when sleeping only where the picked backend is known not to have it", () => {
  const c: BackendChoices = { ...choices, options: [opt("agent:container", "c/container", { provides: ["pause"] }), opt("dock", "c/docker")] };
  expect([cannotPauseOn(c, DEFAULT), cannotPauseOn(c, "dock")?.name, cannotPauseOn(undefined, "dock")]).toEqual([undefined, "dock", undefined]);
  const schema: JsonSchema = { type: "object", properties: { replicas: { type: "integer" }, pauseWhenSleeping: { type: "boolean", "x-ui": { order: 6 } } } };
  const shown = (yes: boolean) => isVisible(withPause(schema, yes).properties!.pauseWhenSleeping!, { pauseWhenSleeping: true });
  expect([shown(true), shown(false), withPause(schema, false).properties!.replicas]).toEqual([true, false, { type: "integer" }]);
});

describe("driverRows", () => {
  const dir = { id: "agent:dir", name: "dir", component: "v/dir", usable: true, warnings: [] };
  const zfs = { id: "tank", name: "tank", component: "v/zfs", usable: true, warnings: ["db starts on empty volumes there."] };
  const off = { id: "old", name: "old", component: "v/dir", usable: false, reason: "old (v/dir) is turned off.", warnings: [] };
  const c: BackendChoices = {
    ...choices,
    servingDriver: "agent:dir",
    options: [opt("agent:container", "c/container", { driver: "agent:dir", drivers: [dir, zfs, off] }), opt("agent:microvm", "c/microvm", { driver: "img", drivers: [{ ...dir, id: "img", name: "image", component: "v/image" }] }), opt("dock", "c/docker", { drivers: [] })],
  };

  it("offers what the picked backend can mount from, and says where the data is", () => {
    const rows = driverRows(c, DEFAULT, "");
    expect(rows.map((r) => r.value)).toEqual([DEFAULT, "agent:dir", "tank", "old"]);
    expect(rows[0]).toMatchObject({ label: "Default · dir", warnings: [] });
    expect(rows[1]!.badge).toBe("has the data");
    expect(rows[2]!.warnings).toHaveLength(1);
    expect(rows[3]).toMatchObject({ disabled: true, description: "Turned off." });
    expect(driverRows(c, "agent:microvm", "").map((r) => r.value)).toEqual([DEFAULT, "img"]);
    const moved = { ...c, options: [opt("agent:container", "c/container", { driver: "tank", drivers: [dir, zfs] })] };
    expect(driverRows(moved, DEFAULT, "")[0]!.description).toMatch(/refused until you pick/);
  });
  it("has nothing to pick where the backend keeps volumes itself, but shows a name that no longer fits", () => {
    expect(driverRows(c, "dock", "")).toHaveLength(1);
    expect(driverRows(c, "agent:container", "gone").at(-1)).toMatchObject({ value: "gone", disabled: true });
    expect(driverRows(undefined, DEFAULT, "tank")[0]).toMatchObject({ value: "tank", disabled: true });
  });
  it("keeps the picked driver on another backend only where it fits", () => {
    expect(driverAfter(c, "agent:container", "tank")).toBe("tank");
    expect(driverAfter(c, "agent:microvm", "tank")).toBe(DEFAULT);
    expect(driverAfter(c, "agent:container", "old")).toBe(DEFAULT);
  });
});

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
