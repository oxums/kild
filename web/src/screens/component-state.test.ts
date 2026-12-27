import { expect, it } from "vitest";
import type { ComponentInstance } from "@/api/types";
import { byKind, kindLabel, onePerKind } from "./component-state";

const c = (id: string, kind: string, o: Partial<ComponentInstance> = {}) => ({ id, kind, enabled: true, isDefault: false, ...o }) as ComponentInstance;

it("names a type by the server's word and by its prefix", () => {
  expect([kindLabel.buildcache, kindLabel.bc, kindLabel.container, kindLabel.c]).toEqual(["Build cache", "Build cache", "Container backends", "Container backends"]);
});

it("picks one component per type, the default first, in the order of types", () => {
  const list = [c("zzz", "zeta"), c("vol", "volume"), c("off", "container", { enabled: false }), c("podman", "container"), c("docker", "container", { isDefault: true }), c("gh", "source"), c("bk", "builder"), c("ai", "ai"), c("cache", "buildcache")];
  expect(onePerKind(list, 5).map((x) => x.id)).toEqual(["docker", "gh", "bk", "ai", "cache"]);
  expect(onePerKind(list, 50).map((x) => x.id)).toEqual(["docker", "gh", "bk", "ai", "cache", "vol", "zzz"]);
  expect(onePerKind([c("a", "chat", { enabled: false }), c("b", "chat")], 5).map((x) => x.id)).toEqual(["b"]);
  expect(["queue", "zeta", "container", "alpha"].toSorted(byKind)).toEqual(["container", "queue", "alpha", "zeta"]);
});
