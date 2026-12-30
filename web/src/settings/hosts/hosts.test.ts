import { describe, expect, it } from "vitest";
import { serverDefs } from "../server-defs.gen";
import { allowedBy, GROUPS, isShared, ownOf, readHosts, tidy, toEntry, withGroup } from "./hosts";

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
      ["10.0.0.0/08", undefined],
      ["[1]", undefined],
      ["-a.example.com", undefined],
    ] as const)
      expect(toEntry(text), text).toBe(want);
    expect(readHosts('"a.example.com", b.example.com\nhttps://a.example.com/x')).toEqual({ hosts: ["a.example.com", "b.example.com"], bad: undefined });
    expect(readHosts(JSON.stringify(["a.example.com", "2001:db8::/32"], null, 2)).hosts).toEqual(["a.example.com", "2001:db8::/32"]);
    expect(readHosts("[]")).toEqual({ hosts: [], bad: "[]" });
    expect(tidy(["GitHub.com", "github.com "])).toEqual(["github.com"]);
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
  });
  it("warns of places where anybody can receive code", () => {
    for (const h of ["*.amazonaws.com", "*.s3.amazonaws.com", "*.googleapis.com", "*.windows.net", "storage.googleapis.com", "s3.dualstack.us-east-1.amazonaws.com", "nyc3.digitaloceanspaces.com", "s3.us-west-004.backblazeb2.com", "*.run.app", "jitpack.io", "0.0.0.0/0", "::/0"]) expect(isShared(h), h).toBe(true);
    for (const h of ["mine.s3.amazonaws.com", "mine.nyc3.digitaloceanspaces.com", "app.vercel.app", "*.example.com", "10.0.0.0/8", "*.gradle.org"]) expect(isShared(h), h).toBe(false);
  });
});
