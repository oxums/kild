import { describe, expect, it } from "vitest";
import { serverDefs } from "../server-defs.gen";
import { allowedBy, GROUPS, isShared, ownOf, readHosts, toEntry, withGroup } from "./hosts";

const defaults = serverDefs.find((d) => d.key === "coding.egress.allow")!.default as string[];
const group = (n: string) => GROUPS.find((g) => g.name === n)!;

describe("hosts of coding sandboxes", () => {
  it("knows every default host, and turns whole groups on by default", () => {
    expect(ownOf(defaults)).toEqual([]);
    const some = GROUPS.filter((g) => g.hosts.some((h) => defaults.includes(h)) && !g.hosts.every((h) => defaults.includes(h)));
    expect(some.map((g) => g.name)).toEqual([]);
    for (const h of GROUPS.flatMap((g) => g.hosts)) expect(toEntry(h)).toBe(h);
    expect(defaults.filter(isShared)).toEqual([]);
  });
  it("reads what people paste", () => {
    for (const [text, want] of [
      ["https://user:pw@Repo.Example.com:8443/maven/x?y#z", "repo.example.com"],
      ["git@git.example.com:acme/web.git", "git.example.com"],
      ["repo.example.com/path", "repo.example.com"],
      ["*.example.com", "*.example.com"],
      ["10.1.0.0/16", "10.1.0.0/16"],
      ["http://10.1.2.3:80/16", "10.1.2.3"],
      ["2001:db8::/32", "2001:db8::/32"],
      ["http://[2001:db8::1]:80/", "2001:db8::1"],
      ["example", undefined],
      ["*.com", undefined],
      ["a.*.com", undefined],
      ["300.1.1.1", undefined],
      ["10.0.0.0/33", undefined],
      ["-a.example.com", undefined],
    ] as const)
      expect(toEntry(text), text).toBe(want);
    expect(readHosts('"a.example.com", b.example.com\nhttps://a.example.com/x')).toEqual({ hosts: ["a.example.com", "b.example.com"], bad: undefined });
    expect(readHosts("a.example.com nope").bad).toBe("nope");
  });
  it("leaves a host that another group needs", () => {
    expect(withGroup(defaults, group("Go"), false)).toContain("dl.google.com");
    const noJava = withGroup(defaults, group("Java, Kotlin and Scala"), false);
    expect(withGroup(noJava, group("Go"), false)).not.toContain("dl.google.com");
    expect(withGroup(noJava, group("Java, Kotlin and Scala"), true).toSorted()).toEqual(defaults.toSorted());
  });
  it("sees what a wildcard covers", () => {
    expect(allowedBy(["*.gradle.org"], "plugins.gradle.org")).toBe("*.gradle.org");
    expect(allowedBy(["*.gradle.org"], "gradle.org")).toBeUndefined();
    expect(isShared("*.amazonaws.com")).toBe(true);
    expect(isShared("mine.s3.amazonaws.com")).toBe(false);
  });
});
