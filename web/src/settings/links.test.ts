import { describe, expect, it } from "vitest";
import { findSettingKeys, parseComponentKey, parseScope, resolveInstance, settingPath, targetOf } from "./links";
import type { SettingDef } from "./types";

const def = (scopes: SettingDef["scopes"]): SettingDef => ({ key: "router.maintenance.allow_team", kind: "bool", default: false, title: "t", group: "router.maintenance", scopes, client: false });

describe("setting links", () => {
  it("builds the hash link, with an optional scope", () => {
    expect(settingPath("ui.motion.speed")).toBe("/settings#ui.motion.speed");
    expect(settingPath("router.maintenance.allow_team", "project:prj_1")).toBe("/settings?scope=project%3Aprj_1#router.maintenance.allow_team");
  });

  it("parses scopes and refuses incomplete ones", () => {
    expect(parseScope("project:prj_1")).toEqual({ scope: "project", id: "prj_1" });
    expect(parseScope("instance")).toEqual({ scope: "instance" });
    expect(parseScope("project")).toBeUndefined();
    expect(parseScope("galaxy:1")).toBeUndefined();
  });

  it("writes at the linked scope only when the setting allows it", () => {
    const p = { scope: "project" as const, id: "prj_1" };
    expect(targetOf(def(["workspace", "project"]), p)).toEqual(p);
    expect(targetOf(def(null), p)).toEqual({ scope: "instance" });
    expect(targetOf(def(["user"]), undefined)).toEqual({ scope: "user" });
  });

  it("reads component field keys and finds the instance by id or component", () => {
    expect(parseComponentKey("c/container:prepareProgressMs")).toEqual({ instance: "c/container", field: "prepareProgressMs" });
    expect(parseComponentKey("ui.motion.speed")).toBeUndefined();
    const list = [
      { id: "cmp_podman", component: "c/container", isDefault: false },
      { id: "cmp_docker", component: "c/container", isDefault: true },
    ];
    expect(resolveInstance(list, "cmp_podman")?.id).toBe("cmp_podman");
    expect(resolveInstance(list, "c/container")?.id).toBe("cmp_docker");
    expect(resolveInstance(list, "b/s3")).toBeUndefined();
  });

  it("links only keys it knows, not domains or file names", () => {
    const known = (k: string) => k === "router.maintenance.max_bypass" || k === "registry.mirror.upstreams";
    expect(findSettingKeys("60 addresses; at most 50 (router.maintenance.max_bypass).", known)).toEqual(["60 addresses; at most 50 (", { key: "router.maintenance.max_bypass" }, ")."]);
    expect(findSettingKeys("Fix registry.mirror.upstreams", known)).toEqual(["Fix ", { key: "registry.mirror.upstreams" }]);
    expect(findSettingKeys("see apps.example.com and /etc/registry.mirror.upstreams", known)).toEqual(["see apps.example.com and /etc/registry.mirror.upstreams"]);
  });
});
