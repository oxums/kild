import { describe, expect, it } from "vitest";
import type { ComponentCatalogItem, ComponentInstance } from "@/api/types";
import { kindDefault, pickerGroups } from "./component-picker";
import type { ComponentProposal } from "./doctor-api";

const item = (component: string, displayName: string, description?: string) => ({ component, displayName, description, schema: {}, defaults: {} }) as ComponentCatalogItem;
const inst = (component: string, name: string, isDefault = false) => ({ id: name, kind: component.split("/")[0], component, name, isDefault }) as ComponentInstance;
const prop = (component: string, p: Partial<ComponentProposal>) => ({ component, available: true, ...p }) as ComponentProposal;

const catalog = [
  item("c/docker", "Docker / Podman", "Runs containers through the Docker socket."),
  item("c/container", "Containers"),
  item("c/fake", "Fake containers"),
  item("b/railpack", "Railpack", "Builds most apps without a Dockerfile."),
  item("s/r2", "Cloudflare R2 buckets"),
  item("g/github", "GitHub"),
];

describe("pickerGroups", () => {
  it("groups by kind in deployment order, hides fakes, puts what this host can't run last", () => {
    const groups = pickerGroups(catalog, [], [prop("c/container", { available: false, reason: "Needs Linux" })]);
    expect(groups.map((g) => g.kind)).toEqual(["g", "b", "c", "s"]);
    const c = groups.find((g) => g.kind === "c")!;
    expect(c.label).toBe("Container backends");
    expect(c.rows.map((r) => r.item.component)).toEqual(["c/docker", "c/container"]);
    expect(c.rows[1]!.unavailable).toBe("Needs Linux");
  });

  it("filters on every word across name, id, kind and description", () => {
    const ids = (q: string) => pickerGroups(catalog, [], [], q).flatMap((g) => g.rows.map((r) => r.item.component));
    expect(ids("docker")).toEqual(["b/railpack", "c/docker"]); // Railpack's description mentions Dockerfile
    expect(ids("docker socket")).toEqual(["c/docker"]);
    expect(ids("builders")).toEqual(["b/railpack"]);
    expect(ids("s/")).toEqual(["s/r2"]);
    expect(ids("fake")).toEqual([]);
    expect(ids("nothing-like-this")).toEqual([]);
  });

  it("counts instances, marks the default and what needs setup", () => {
    const instances = [inst("c/docker", "docker"), inst("c/docker", "docker-2", true)];
    const groups = pickerGroups(catalog, instances, [prop("s/r2", { needsSetup: true, reason: "Needs an R2 token" })]);
    const docker = groups.flatMap((g) => g.rows).find((r) => r.item.component === "c/docker")!;
    expect(docker).toMatchObject({ installed: 2, isDefault: true });
    expect(groups.flatMap((g) => g.rows).find((r) => r.item.component === "s/r2")!.needsSetup).toBe("Needs an R2 token");
    expect(kindDefault(instances, "c")?.name).toBe("docker-2");
    expect(kindDefault(instances, "b")).toBeUndefined();
  });
});
