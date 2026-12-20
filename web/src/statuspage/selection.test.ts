import { describe, expect, it } from "vitest";
import { changeCount, countShown, defaultsOf, draftOf, groupByProject, payloadOf, type Choices } from "./selection";

const choices: Choices = {
  newServices: true,
  showComponents: true,
  components: [
    { key: "c1", name: "builder", shown: true },
    { key: "c2", name: "proxy", shown: false },
  ],
  environments: [
    { id: "p1", name: "production", projectId: "a", projectName: "Shop", production: true, shown: true, services: [
      { id: "web", key: "k1", name: "web", kind: "service", shown: true, chosen: false },
      { id: "db", key: "k2", name: "postgres", kind: "database", shown: false, chosen: true },
    ] },
    { id: "s1", name: "staging", projectId: "a", projectName: "Shop", production: false, shown: false, services: [{ id: "web", key: "k3", name: "web", kind: "service", shown: true, chosen: false }] },
    { id: "p2", name: "production", projectId: "b", projectName: "Blog", production: true, shown: true, services: [{ id: "ghost", key: "k4", name: "ghost", kind: "service", shown: true, chosen: true }] },
  ],
};

describe("status page selection", () => {
  it("counts only shown services of shown environments", () => {
    expect(countShown(choices, draftOf(choices))).toEqual({ services: 2, envs: 2 });
  });

  it("saves environments only where they differ from production, and every service", () => {
    const d = draftOf(choices);
    d.envs.s1 = true;
    d.envs.p2 = false;
    d.services["p1/web"] = false;
    d.components.c2 = true;
    expect(changeCount(choices, d)).toBe(4);
    expect(payloadOf(choices, d)).toEqual({
      environments: { s1: true, p2: false },
      services: { "p1/web": false, "p1/db": false, "s1/web": true, "p2/ghost": true },
      components: {},
    });
    d.components.c1 = false;
    expect(payloadOf(choices, d).components).toEqual({ c1: false });
    expect(countShown(choices, d)).toEqual({ services: 1, envs: 1 });
  });

  it("resets to production environments with every service on", () => {
    const d = defaultsOf(choices);
    expect(d.envs).toEqual({ p1: true, s1: false, p2: true });
    expect(Object.values(d.services).every(Boolean)).toBe(true);
    expect(d.components).toEqual({ c1: true, c2: true });
    expect(payloadOf(choices, d).environments).toEqual({});
  });

  it("groups by project in server order and searches every name", () => {
    expect(groupByProject(choices.environments, "").map((g) => [g.name, g.envs.length])).toEqual([["Shop", 2], ["Blog", 1]]);
    const hits = groupByProject(choices.environments, "POST");
    expect(hits).toHaveLength(1);
    expect(hits[0]!.envs.map((e) => e.services.map((s) => s.name))).toEqual([["postgres"]]);
    expect(groupByProject(choices.environments, "staging")[0]!.envs[0]!.services).toHaveLength(1);
    expect(groupByProject(choices.environments, "blog")[0]!.envs[0]!.services).toHaveLength(1);
    expect(groupByProject(choices.environments, "nothing")).toEqual([]);
  });
});
