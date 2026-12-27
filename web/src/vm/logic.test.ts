import { describe, expect, it } from "vitest";
import { emptyDraft } from "@/canvas/add/plan";
import type { EnvironmentView, Resource } from "@/api/types";
import type { VmImageView } from "./api";
import { stopsOf } from "./config";
import { machinesKept } from "./kept";
import { awayWhy, byVersion, cannot, cloudInitError, groupSystems, isMade, keyError, machineOf, sameKey, snapshotTitle, stopIndex, systemName, troubleOf, usual } from "./logic";
import { noWayIn, vmDraftOf, vmPlan } from "./plan";

const image = (alias: string, release = ""): VmImageView => ({ alias, os: "", release, variant: alias.endsWith("/cloud") ? "cloud" : "default", cloudInit: alias.endsWith("/cloud"), sizeBytes: 1 });
const status = (state: string, extra = {}) => ({ state, deploymentId: "d", since: "", ...extra }) as Resource["status"];

describe("the systems", () => {
  it("groups releases under their system, cloud ones apart, known names first", () => {
    const { cloud, other } = groupSystems([image("voidlinux/current"), image("ubuntu/22.04/cloud"), image("debian/12/cloud", "bookworm"), image("debian/13/cloud", "trixie"), image("debian/13"), image("ubuntu/24.04/cloud")]);
    expect(cloud.map((s) => [s.name, s.releases.map((r) => r.version)])).toEqual([
      ["Debian", ["13", "12"]],
      ["Ubuntu", ["24.04", "22.04"]],
    ]);
    expect(other.map((s) => s.key)).toEqual(["debian", "voidlinux"]);
    expect(cloud[0]!.releases[0]!.codename).toBe("trixie");
  });
  it("starts Ubuntu at its newest release with long support, others at the newest", () => {
    const { cloud } = groupSystems([image("ubuntu/25.10/cloud"), image("ubuntu/25.04/cloud"), image("ubuntu/24.04/cloud"), image("ubuntu/22.04/cloud"), image("fedora/42/cloud"), image("fedora/43/cloud")]);
    expect(cloud.map((s) => usual(s).version)).toEqual(["24.04", "43"]);
    expect(usual(groupSystems([image("ubuntu/25.10/cloud")]).cloud[0]!).version).toBe("25.10");
  });
  it("sorts versions as numbers, then names", () => {
    expect(["9", "edge", "3.9", "3.23", "10", "current"].toSorted(byVersion)).toEqual(["10", "9", "3.23", "3.9", "current", "edge"]);
  });
  it("names a system from its alias", () => {
    expect(systemName("debian/13/cloud")).toBe("Debian 13");
    expect(systemName("archlinux/current")).toBe("Arch Linux");
    expect(systemName(undefined)).toBe("");
  });
});

describe("a machine's state", () => {
  it("follows the deployment, what was asked for, then the machine's own view", () => {
    expect(machineOf(undefined).state).toBe("none");
    expect(troubleOf({ state: "running", message: "It has no network" }, status("active"))).toBe("It has no network");
    expect(troubleOf({ state: "stopped", message: "Stopped by Ada" }, { ...status("paused")!, message: "Stopped by Ada" })).toBeUndefined();
    expect(troubleOf({ state: "unknown", message: "Incus does not answer" }, status("active"))).toBeUndefined();
    expect(machineOf(status("paused")).state).toBe("off");
    expect(machineOf(status("paused"), undefined, "start").state).toBe("starting");
    expect(machineOf(status("active", { restarting: true })).state).toBe("restarting");
    expect(machineOf(status("active"), { state: "stopping" }).state).toBe("stopping");
    expect(machineOf(status("active"), { state: "unknown" }).state).toBe("unknown");
    expect(machineOf(status("deploying")).state).toBe("creating");
  });
  it("says why something can't be done", () => {
    const m = (s: string) => machineOf(status(s));
    expect(cannot("start", m("active"))).toMatch(/runs already/);
    expect(cannot("start", m("failed"))).toMatch(/deploy it again/);
    expect(cannot("stop", m("active"))).toBe(false);
    expect(cannot("stop", m("paused"))).toMatch(/is off/);
    // The way out of a shutdown that hangs.
    expect(cannot("forceOff", machineOf(status("active"), undefined, "stop"), "stop")).toBe(false);
    expect(cannot("snapshot", m("paused"))).toBe(false);
    expect(cannot("snapshot", m("active"), "snapshot")).toMatch(/being taken/);
    // Without an answer it is neither off nor failed.
    for (const a of ["start", "stop", "restart", "forceOff", "snapshot"] as const) expect(cannot(a, machineOf(status("active"), { state: "unknown" }))).toMatch(/does not answer/);
    const hung = machineOf(status("active"), { state: "unknown", name: "kild-1" });
    expect([cannot("stop", hung), cannot("forceOff", hung)]).toEqual(["It does not answer: force it off, then start it", false]);
    expect(awayWhy({ message: "What runs this machine does not answer: Incus hangs. Restart it" })).toBe("Incus hangs. Restart it");
  });

  it("is made for good once it has a disk", () => {
    expect([isMade(status("active")), isMade(status("failed"), { state: "stopped" }), isMade(status("crashed"), { state: "failed" })]).toEqual([true, true, true]);
    expect([isMade(undefined), isMade(status("deploying"), { state: "creating" }), isMade(status("failed"), { state: "none" }), isMade(status("failed"), { state: "failed" })]).toEqual([false, false, false, false]);
  });
});

describe("the form", () => {
  const key = `ssh-ed25519 ${"A".repeat(60)} me@laptop`;
  const draft = (vm: object) => ({ ...emptyDraft(), vm: { ...vmDraftOf(emptyDraft()), ...vm } });
  it("checks a pasted key and never takes a private one", () => {
    expect(keyError(key)).toBeUndefined();
    expect(keyError("-----BEGIN OPENSSH PRIVATE KEY-----")).toMatch(/private key/);
    expect(keyError("hello")).toMatch(/not a public key/);
    expect(sameKey(key, `ssh-ed25519 ${"A".repeat(60)} other`)).toBe(true);
  });
  it("refuses cloud-init that would be ignored", () => {
    expect(cloudInitError("packages: [git]")).toBeTruthy();
    expect(cloudInitError("#cloud-config\npackages: [git]")).toBeUndefined();
    expect(cloudInitError("")).toBeUndefined();
  });
  it("stages a machine", () => {
    const p = vmPlan(draft({ image: "debian/13/cloud", keys: [key], cloudInit: "#!/bin/sh\ntrue" }), { names: ["debian"] });
    expect(p.error).toBeUndefined();
    expect(p.items[0]).toMatchObject({ name: "debian-2", kind: "vm", source: { image: "debian/13/cloud" }, config: { cpuLimit: 2, sshKeys: [key], cloudInit: "#!/bin/sh\ntrue" } });
    expect(vmPlan(draft({}), {}).error).toMatch(/Pick a system/);
  });
  it("leaves out what a system without cloud-init can't take, and says nobody could sign in", () => {
    const d = draft({ image: "archlinux/current", cloud: false, keys: [key], cloudInit: "#!/bin/sh", staticAddress: true });
    expect(vmPlan(d, {}).items[0]!.config).toEqual({ cpuLimit: 2, memoryLimit: 2 ** 31, sizeBytes: 20 * 2 ** 30 });
    expect(noWayIn(vmDraftOf(d))).toBe(true);
  });
  it("reads size stops", () => {
    expect(stopsOf("4, x, 1,2,")).toEqual([1, 2, 4]);
    expect(stopIndex([1, 2, 4], 3)).toBe(2);
    expect(stopIndex([1, 2, 4], 9)).toBe(2);
  });
});

it("a snapshot is called what it was given", () => {
  expect(snapshotTitle("before-the-upgrade-20261223-101500")).toBe("before the upgrade");
  expect(snapshotTitle("20261223-101500")).toBe("");
});

it("the delete confirmation says a machine's disk is kept", () => {
  const v = { changeset: { changes: [{ op: "delete", resourceName: "build-box", before: { kind: "vm" } }] } } as unknown as EnvironmentView;
  expect(machinesKept(v)).toContain("build-box is the exception");
  expect(machinesKept(undefined)).toBe("");
});
