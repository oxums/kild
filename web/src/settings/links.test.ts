import { describe, expect, it } from "vitest";
import { targetOf } from "./links";
import type { SettingDef } from "./types";

const def = (scopes: SettingDef["scopes"]): SettingDef => ({ key: "router.maintenance.allow_team", kind: "bool", default: false, title: "t", group: "router.maintenance", scopes, client: false });

describe("setting links", () => {
  it("writes at the linked scope only when the setting allows it", () => {
    const p = { scope: "project" as const, id: "prj_1" };
    expect(targetOf(def(["workspace", "project"]), p)).toEqual(p);
    expect(targetOf(def(null), p)).toEqual({ scope: "instance" });
    expect(targetOf(def(["user"]), undefined)).toEqual({ scope: "user" });
  });
});
